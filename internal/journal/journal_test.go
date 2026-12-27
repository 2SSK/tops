package journal

import (
	"reflect"
	"testing"
	"time"

	"github.com/2SSK/tops/internal/wire"
)

var at = time.Date(2026, 12, 25, 14, 35, 47, 664000000, time.UTC)

// zapLine is a line of history's journal as Temporal's zap logger writes it.
const zapLine = `{"level":"error","ts":"2026-12-25T14:35:47.664Z","msg":"Queue reader unable to retrieve tasks","shard-id":473,"component":"timer-queue-processor","error":"shard status unknown","logging-call-at":"/home/runner/work/temporal/service/history/queues/reader.go:403","stacktrace":"go.temporal.io/server/...\n\tqueues/reader.go:403"}`

func entry(node, unit, level, raw string, ts time.Time) wire.JournalEntry {
	return wire.JournalEntry{TS: ts, Node: node, Unit: unit, Level: level, Msg: raw, Fields: map[string]string{}, Raw: raw}
}

// TestParse: a zap line gives its level, msg and fields, numbers and all as text, ts left to
// journald; a line that is not JSON, or JSON that is not an object, keeps journald's level.
func TestParse(t *testing.T) {
	got := Parse(entry("vps-01", "temporal@history.service", "info", zapLine, at))
	want := map[string]string{
		"shard-id": "473", "component": "timer-queue-processor", "error": "shard status unknown",
		"logging-call-at": "/home/runner/work/temporal/service/history/queues/reader.go:403",
		"stacktrace":      "go.temporal.io/server/...\n\tqueues/reader.go:403",
	}
	if got.Level != "error" || got.Msg != "Queue reader unable to retrieve tasks" || !reflect.DeepEqual(got.Fields, want) || got.Raw != zapLine {
		t.Errorf("zap: %+v", got)
	}
	for _, raw := range []string{"Started temporal@history.service - Temporal history.", "{not json", "[1, 2]", `{"level":"warn"`} {
		if got := Parse(entry("vps-01", "temporal@history.service", "info", raw, at)); got.Level != "info" || got.Msg != raw || len(got.Fields) != 0 {
			t.Errorf("%q: %+v", raw, got)
		}
	}
}

// TestFilter: -E keeps errors and worse, --warn warnings and worse, -q drops info lines of a
// lifecycle or a task queue and keeps the rest; an unknown level counts as info.
func TestFilter(t *testing.T) {
	with := func(level string, fields ...string) wire.JournalEntry {
		e := entry("vps-01", "temporal@matching.service", level, "m", at)
		for _, k := range fields {
			e.Fields[k] = "x"
		}
		return e
	}
	tests := []struct {
		name string
		f    Filter
		e    wire.JournalEntry
		keep bool
	}{
		{"all", Filter{}, with("debug"), true},
		{"-E error", Filter{Errors: true}, with("error"), true},
		{"-E fatal", Filter{Errors: true}, with("fatal"), true},
		{"-E warn", Filter{Errors: true}, with("warn"), false},
		{"--warn warn", Filter{Warn: true}, with("warn"), true},
		{"--warn dpanic", Filter{Warn: true}, with("dpanic"), true},
		{"--warn info", Filter{Warn: true}, with("info"), false},
		{"--warn unknown", Filter{Warn: true}, with("notice"), false},
		{"-q lifecycle", Filter{Quiet: true}, with("info", "lifecycle"), false},
		{"-q task queue", Filter{Quiet: true}, with("info", "wf-task-queue-name"), false},
		{"-q debug lifecycle", Filter{Quiet: true}, with("debug", "lifecycle"), false},
		{"-q other info", Filter{Quiet: true}, with("info", "component"), true},
		{"-q warn of a task queue", Filter{Quiet: true}, with("warn", "wf-task-queue-name"), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.f.Keep(tt.e); got != tt.keep {
				t.Errorf("Keep = %v, want %v", got, tt.keep)
			}
		})
	}
}

// TestMerge: oldest first across nodes; two lines of the same time keep the order they came.
func TestMerge(t *testing.T) {
	es := []wire.JournalEntry{
		entry("vps-02", "u", "info", "c", at.Add(time.Second)),
		entry("vps-01", "u", "info", "a", at),
		entry("vps-03", "u", "info", "b", at),
	}
	Merge(es)
	if es[0].Msg != "a" || es[1].Msg != "b" || es[2].Msg != "c" {
		t.Errorf("%+v", es)
	}
}

// TestLine: UTC to the millisecond, the node padded, the role, the level, the msg, then the
// fields by name, quoted when they need it, without where it was logged or a stack trace.
func TestLine(t *testing.T) {
	e := Parse(entry("vps-01", "temporal@history.service", "info", zapLine, at.In(time.FixedZone("IST", 5*3600+1800))))
	e.Fields["empty"] = ""
	want := `12-25 14:35:47.664  vps-01   history   ERROR  Queue reader unable to retrieve tasks  component=timer-queue-processor  empty=""  error="shard status unknown"  shard-id=473`
	if got := Line(e, 7); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	plain := entry("vps-03", "temporal@frontend.service", "info", "Started temporal@frontend.service - Temporal frontend.", at)
	if got := Line(plain, 6); got != "12-25 14:35:47.664  vps-03  frontend  INFO   Started temporal@frontend.service - Temporal frontend." {
		t.Errorf("plain: %s", got)
	}
}

// TestSummarize: every level counted; the top messages most frequent first, then worst level,
// then by msg; at most top of them.
func TestSummarize(t *testing.T) {
	var es []wire.JournalEntry
	add := func(n int, level, msg string) {
		for range n {
			e := entry("vps-01", "u", level, msg, at)
			es = append(es, e)
		}
	}
	add(3, "info", "none")
	add(2, "error", "b fails")
	add(2, "warn", "a slow")
	add(2, "error", "a fails")
	add(1, "info", "started")
	s := Summarize(es, 4)
	want := Summary{Total: 10, Levels: map[string]int{"info": 4, "error": 4, "warn": 2}, Top: []Message{
		{Level: "info", Msg: "none", Count: 3},
		{Level: "error", Msg: "a fails", Count: 2},
		{Level: "error", Msg: "b fails", Count: 2},
		{Level: "warn", Msg: "a slow", Count: 2},
	}}
	if !reflect.DeepEqual(s, want) {
		t.Errorf("got  %+v\nwant %+v", s, want)
	}
	if s := Summarize(nil, 10); s.Total != 0 || s.Top == nil || len(s.Levels) != 0 {
		t.Errorf("none: %+v", s)
	}
}

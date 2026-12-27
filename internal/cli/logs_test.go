package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/2SSK/tops/internal/journal"
	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
)

var logsAt = time.Date(2026, 12, 25, 14, 35, 47, 0, time.UTC)

// labLines is what the lab's history and matching wrote, out of order across nodes, as
// journal.Parse has them: shard lifecycle chatter, an error, a warning, systemd's own line.
func labLines() []wire.JournalEntry {
	at := func(ms int) time.Time { return logsAt.Add(time.Duration(ms) * time.Millisecond) }
	e := func(ms int, node, role, level, msg string, fields map[string]string) wire.JournalEntry {
		if fields == nil {
			fields = map[string]string{}
		}
		return wire.JournalEntry{TS: at(ms), Node: node, Unit: "temporal@" + role + ".service", Level: level, Msg: msg, Fields: fields, Raw: msg}
	}
	return []wire.JournalEntry{
		e(300, "vps-02", "history", "error", "Queue reader unable to retrieve tasks", map[string]string{"component": "timer-queue-processor", "error": "shard status unknown", "shard-id": "473"}),
		e(100, "vps-01", "history", "info", "none", map[string]string{"component": "shard-engine", "lifecycle": "Started", "shard-id": "12"}),
		e(200, "vps-01", "matching", "warn", "Failed to cancel outstanding poller.", map[string]string{"wf-task-queue-name": "orders"}),
		e(50, "vps-03", "matching", "info", "Started temporal@matching.service - Temporal matching.", nil),
		e(400, "vps-01", "history", "info", "none", map[string]string{"component": "shard-engine", "lifecycle": "Stopped", "shard-id": "12"}),
	}
}

// printed is what a logPrinter with f writes of entries: each added as the nodes sent them,
// then flushed.
func printed(t *testing.T, f logsFlags, entries []wire.JournalEntry) string {
	t.Helper()
	var b bytes.Buffer
	p := &logPrinter{out: &b, f: f, width: 6}
	for _, e := range entries {
		if err := p.add(e); err != nil {
			t.Fatal(err)
		}
	}
	if !f.follow {
		if err := p.flush(); err != nil {
			t.Fatal(err)
		}
	}
	return b.String()
}

// TestLogsLines: merged by time across nodes, every line printed; -q drops the lifecycle
// chatter and keeps the rest; -E the error alone; --warn the warning and the error.
func TestLogsLines(t *testing.T) {
	for name, f := range map[string]logsFlags{
		"all.txt":    {},
		"quiet.txt":  {filter: journal.Filter{Quiet: true}},
		"errors.txt": {filter: journal.Filter{Errors: true}},
		"warn.txt":   {filter: journal.Filter{Warn: true}},
	} {
		checkGolden(t, "testdata/logs", name, printed(t, f, labLines()))
	}
}

// TestLogsFollow: following, each line goes out as it comes, not sorted.
func TestLogsFollow(t *testing.T) {
	got := printed(t, logsFlags{follow: true}, labLines())
	if lines := strings.Split(strings.TrimSpace(got), "\n"); len(lines) != 5 || !strings.Contains(lines[0], "Queue reader unable") {
		t.Errorf("not as they came:\n%s", got)
	}
}

// TestLogsRaw: --raw is one JournalEntry per line, the node included, merged by time.
func TestLogsRaw(t *testing.T) {
	got := printed(t, logsFlags{raw: true}, labLines())
	lines := strings.Split(strings.TrimSpace(got), "\n")
	for i, line := range lines {
		var e wire.JournalEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil || e.Node == "" {
			t.Errorf("line %d: %v: %s", i, err, line)
		}
	}
	if len(lines) != 5 || !strings.Contains(lines[0], `"node":"vps-03"`) {
		t.Errorf("%s", got)
	}
}

// TestLogsSummary: -s counts the lines per level, worst first, and lists the most frequent
// messages; none is said so.
func TestLogsSummary(t *testing.T) {
	checkGolden(t, "testdata/logs", "summary.txt", printed(t, logsFlags{summary: true}, labLines()))
	if got := printed(t, logsFlags{summary: true}, nil); got != "no lines\n" {
		t.Errorf("none: %q", got)
	}
}

// TestLogsFlags: what logs cannot do is usage.invalid; the rest is its journal request.
func TestLogsFlags(t *testing.T) {
	env := labEnv(t)
	for name, tt := range map[string]struct {
		opts Options
		f    logsFlags
	}{
		"--json":        {Options{JSON: true}, logsFlags{}},
		"unknown node":  {Options{}, logsFlags{node: "vps-09"}},
		"unknown role":  {Options{}, logsFlags{role: "ui"}},
		"-E and --warn": {Options{}, logsFlags{filter: journal.Filter{Errors: true, Warn: true}}},
		"-s with -f":    {Options{}, logsFlags{summary: true, follow: true}},
		"-s with --raw": {Options{}, logsFlags{summary: true, raw: true}},
		"negative -n":   {Options{}, logsFlags{lines: -1}},
		"-t not a time": {Options{}, logsFlags{since: "yesterday"}},
		"-t of nothing": {Options{}, logsFlags{since: "0s"}},
	} {
		if _, err := checkLogsFlags(&tt.opts, env, tt.f); codeOf(err) != "usage.invalid" {
			t.Errorf("%s: %v", name, err)
		}
	}
	args, err := checkLogsFlags(&Options{}, env, logsFlags{node: "vps-01", role: "history", grep: "shard", since: "1d", lines: 50, follow: true})
	if err != nil || !reflect.DeepEqual(args, wire.JournalArgs{Lines: 50, SinceSeconds: 86400, Grep: "shard", Follow: true}) {
		t.Errorf("%+v, %v", args, err)
	}
}

// TestLogsSelection: the units of each node's roles, of one role or node only when asked;
// the header counts the nodes read.
func TestLogsSelection(t *testing.T) {
	env := labEnv(t)
	vps03 := env.Cluster.Nodes[2]
	if got := logUnits(vps03, logsFlags{}); strings.Join(got, ",") != "temporal@frontend.service,temporal@matching.service" {
		t.Errorf("vps-03: %q", got)
	}
	if got := logUnits(vps03, logsFlags{role: "history"}); got != nil {
		t.Errorf("vps-03 history: %q", got)
	}
	if got := logUnits(vps03, logsFlags{node: "vps-01"}); got != nil {
		t.Errorf("vps-03, --node vps-01: %q", got)
	}
	for f, want := range map[logsFlags]string{
		{}:                "every role on 3 nodes",
		{role: "history"}: "history on 2 nodes",
		{node: "vps-03"}:  "every role on vps-03",
	} {
		if got := logsHeader(env, f); got != fmt.Sprintf("lab (tops-e2e)  logs  %s · each node's own clock, UTC\n\n", want) {
			t.Errorf("%+v: %q", f, got)
		}
	}
}

// TestLogsEnd: a reader that went away ends logs silently; a node not read is named on stderr
// and is unhealthy.unreachable, 5; else the write's error.
func TestLogsEnd(t *testing.T) {
	cmd := &cobra.Command{}
	var errOut bytes.Buffer
	cmd.SetErr(&errOut)
	opts := &Options{Getenv: func(string) string { return "" }}
	if err := logsEnd(cmd, opts, []string{"vps-01: write: broken pipe"}, fmt.Errorf("write: %w", syscall.EPIPE)); err != nil || errOut.Len() != 0 {
		t.Errorf("closed: %v, %q", err, errOut.String())
	}
	err := logsEnd(cmd, opts, []string{"vps-02 is unreachable: no route to host"}, nil)
	if codeOf(err) != "unhealthy.unreachable" || term.ExitCode(err) != 5 || !strings.Contains(errOut.String(), "vps-02 is unreachable") {
		t.Errorf("unreachable: %v, %q", err, errOut.String())
	}
	if err := logsEnd(cmd, opts, nil, nil); err != nil {
		t.Errorf("all read: %v", err)
	}
}

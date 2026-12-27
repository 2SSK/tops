// Package journal reads role units' journal entries: Temporal's JSON
// lines for their level, message and fields, the filters of tops logs, the merge of several
// nodes' entries by time, the line it prints, and the summary. It does no I/O.
package journal

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/2SSK/tops/internal/wire"
)

// Parse is e with what its message says when that is one of Temporal's JSON lines: its
// level, its msg, and every other filed as text. Any other line keeps journald's level, and
// is its own msg.
func Parse(e wire.JournalEntry) wire.JournalEntry {
	var line map[string]any
	if !strings.HasPrefix(e.Raw, "{") || json.Unmarshal([]byte(e.Raw), &line) != nil {
		return e
	}
	e.Fields = map[string]string{}
	for k, v := range line {
		switch k {
		case "level":
			e.Level = text(v)
		case "msg":
			e.Msg = text(v)
		case "ts": // journald's time is the entry's
		default:
			e.Fields[k] = text(v)
		}
	}
	return e
}

// text is a JSON value as text: a string as it is, anything else as JSON.
func text(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v) // a value json.Unmarshal made always marshals
	return string(b)
}

// rank orders levels, debug lowest; one zap does not have counts as info.
var rank = map[string]int{"debug": 0, "info": 1, "warn": 2, "error": 3, "dpanic": 4, "panic": 5, "fatal": 6}

func rankOf(level string) int {
	if r, ok := rank[level]; ok {
		return r
	}
	return rank["info"]
}

// Filter is which entries tops logs prints: errors and worse, or warnings and worse, and
// without Temporal's chatter.
type Filter struct {
	Errors bool // -E: error, dpanic, panic, fatal
	Warn   bool // --warn: warn and worse
	Quiet  bool // -q: no info line about a lifecycle or a task queue
}

// Keep reports whether f prints e. Quiet hides the info lines that start and stop shards,
// queue processors and task queue managers: the bulk of a healthy cluster's journal.
func (f Filter) Keep(e wire.JournalEntry) bool {
	switch {
	case f.Errors && rankOf(e.Level) < rank["error"]:
		return false
	case f.Warn && rankOf(e.Level) < rank["warn"]:
		return false
	}
	if f.Quiet && rankOf(e.Level) <= rank["info"] {
		_, lifecycle := e.Fields["lifecycle"]
		_, taskQueue := e.Fields["wf-task-queue-name"]
		return !lifecycle && !taskQueue
	}
	return true
}

// Merge sorts entries by time, oldest first, each node's by its own clock; entries of the
// same time keep their order.
func Merge(entries []wire.JournalEntry) {
	slices.SortStableFunc(entries, func(a, b wire.JournalEntry) int { return a.TS.Compare(b.TS) })
}

// Role is the role of an entry's unit: history for temporal@history.service.
func Role(e wire.JournalEntry) string {
	return strings.TrimSuffix(strings.TrimPrefix(e.Unit, "temporal@"), ".service")
}

// hidden are the fields Line leaves out: where in Temopral's source the line was logged, and
// a strack trace, which --raw keeps.
var hidden = []string{"logging-call-at", "stacktrace"}

// Line is e as tops logs prints it, in UTC: "12-25 14:35:47:664 vps-01 history INFO msg
// key=value ...", node padded to width.
func Line(e wire.JournalEntry, width int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s  %-*s  %-8s  %-5s  %s", e.TS.UTC().Format("01-02 15:04:05.000"), width, e.Node, Role(e), strings.ToUpper(e.Level), e.Msg)
	for _, k := range slices.Sorted(maps.Keys(e.Fields)) {
		if !slices.Contains(hidden, k) {
			b.WriteString("  " + k + "=" + quote(e.Fields[k]))
		}
	}
	return b.String()
}

// quote is v, quoted when it has a space, a quote or an = in it, or is empty.
func quote(v string) string {
	if v == "" || strings.ContainsAny(v, " \t\"=") {
		return strconv.Quote(v)
	}
	return v
}

// Summary is what entries say in short: how many of each level, and their most frequent
// messages.
type Summary struct {
	Total  int            `json:"total"`
	Levels map[string]int `json:"levels"`
	Top    []Message      `json:"top"` // most frequent first, then worse level, then by msg
}

// Message is one message and how often it came, at one level.
type Message struct {
	Level string `json:"level"`
	Msg   string `json:"msg"`
	Count int    `json:"count"`
}

// Summarize is entries' summary with their top most frequent messages.
func Summarize(entries []wire.JournalEntry, top int) Summary {
	s := Summary{Total: len(entries), Levels: map[string]int{}, Top: []Message{}}
	counts := map[Message]int{}
	for _, e := range entries {
		s.Levels[e.Level]++
		counts[Message{Level: e.Level, Msg: e.Msg}]++
	}
	for m, n := range counts {
		m.Count = n
		s.Top = append(s.Top, m)
	}
	slices.SortFunc(s.Top, func(a, b Message) int {
		return cmp.Or(b.Count-a.Count, rankOf(b.Level)-rankOf(a.Level), strings.Compare(a.Msg, b.Msg))
	})
	s.Top = s.Top[:min(top, len(s.Top))]
	return s
}

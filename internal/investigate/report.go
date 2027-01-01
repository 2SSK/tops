package investigate

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/2SSK/tops/internal/cluster"
	"github.com/2SSK/tops/internal/datastore/postgres"
	"github.com/2SSK/tops/internal/journal"
	"github.com/2SSK/tops/internal/wire"
)

// The most of each a report lists: the rest are counted.
const (
	lastEvents = 10
	maxLines   = 100
)

// Margin widens the workflow's time window on both sides: each node has its own clock.
const Margin = time.Minute

// Report is what tops read about one workflow: each section's value, or why it could not be
// read. A section with an error still has its heading.
type Report struct {
	Env, Cluster, Version string
	At                    time.Time // when tops read it
	Target                Target
	Through               string // the frontend node that answered

	Workflow    cluster.Workflow
	WorkflowErr error

	Placement    cluster.Placement
	HostNode     string // the node of Placement.Host, when it is one of env's
	PlacementErr error

	History    []cluster.Event
	HistoryErr error

	Queues    []cluster.TaskQueue
	QueueErrs []error

	Visibility    *cluster.Execution // nil: no row
	VisibilityErr error

	StoreVia    string // the node tops reached PostgreSQL through
	Sessions    []postgres.Session
	SessionsErr error

	Logs       []wire.JournalEntry // merged by time, inside Window
	LogsFailed []string            // a line per node whose journal could not be read
	LogsErr    error               // why there is no window
}

// Window is the time the workflow's log lines fall in: from its start to its close, or to At
// while it runs, Margin wider on both sides.
func Window(w cluster.Workflow, at time.Time) (from, to time.Time) {
	to = at
	if !w.Close.IsZero() {
		to = w.Close.Add(Margin)
	}
	return w.Start.Add(-Margin), to
}

// Markdown is r as the report file holds it.
func Markdown(r Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Workflow %s in %s\n\n", code(r.Target.WorkflowID), code(r.Target.Namespace))
	fmt.Fprintf(&b, "%s (%s), read %s by tops %s", r.Env, r.Cluster, stamp(r.At), r.Version)
	if r.Through != "" {
		b.WriteString(" through the frontend on " + r.Through)
	}
	b.WriteString(".\n")
	for _, s := range []func(*strings.Builder, Report){executionSection, pendingSection, historySection, queuesSection, visibilitySection, sessionsSection, logsSection} {
		b.WriteString("\n")
		s(&b, r)
	}
	return b.String()
}

func executionSection(b *strings.Builder, r Report) {
	b.WriteString("## Execution\n\n")
	if r.WorkflowErr != nil {
		unread(b, r.WorkflowErr)
		return
	}
	w := r.Workflow
	closed := "open"
	if !w.Close.IsZero() {
		closed = stamp(w.Close) + " (after " + took(w.Close.Sub(w.Start)) + ")"
	}
	shard := "not read: " + fmt.Sprint(r.PlacementErr)
	if r.PlacementErr == nil {
		shard = r.Placement.Shard + " on " + cmp.Or(r.HostNode, "?") + " (" + r.Placement.Host + ")"
	}
	b.WriteString(table([]string{"", ""}, [][]string{
		{"Run", code(w.RunID)},
		{"Type", w.Type},
		{"Status", "**" + w.Status + "**"},
		{"Task queue", w.TaskQueue},
		{"Started", stamp(w.Start)},
		{"Closed", closed},
		{"History", strconv.FormatInt(w.HistoryLength, 10) + " events, " + kib(w.HistoryBytes)},
		{"Shard", shard},
	}))

}

func pendingSection(b *strings.Builder, r Report) {
	b.WriteString("## Pending\n\n")
	if r.WorkflowErr != nil {
		unread(b, r.WorkflowErr)
		return
	}
	w := r.Workflow
	switch {
	case !w.Close.IsZero(): // its last workflow task may still be described as pending
		b.WriteString("Nothing pending: the workflow is closed.\n")
		return
	case w.WorkflowTask == nil && len(w.Activities) == 0 && w.Children == 0:
		b.WriteString("Nothing pending.\n")
		return
	}
	if t := w.WorkflowTask; t != nil {
		fmt.Fprintf(b, "Workflow task %s, attempt %d, scheduled %s (%s ago).\n\n", t.State, t.Attempt, stamp(t.Scheduled), took(r.At.Sub(t.Scheduled)))
	}
	if len(w.Activities) > 0 {
		b.WriteString(activities(w.Activities) + "\n")
	}
	if w.Children > 0 {
		fmt.Fprintf(b, "Child workflows pending: %d.\n", w.Children)
	}
}

// activities is the table of a workflow's pending activities.
func activities(pending []cluster.Activity) string {
	rows := [][]string{}
	for _, a := range pending {
		attempts := strconv.Itoa(int(a.Attempt))
		if a.MaxAttempts > 0 {
			attempts += " of " + strconv.Itoa(int(a.MaxAttempts))
		}
		rows = append(rows, []string{a.ID, a.Type, a.State, attempts, stamp(a.Scheduled), dash(a.LastWorker), dash(a.LastFailure)})
	}
	return table([]string{"activity", "type", "state", "attempt", "scheduled", "last worker", "last failure"}, rows)
}

func historySection(b *strings.Builder, r Report) {
	b.WriteString("## History\n\n")
	if r.HistoryErr != nil {
		unread(b, r.HistoryErr)
		return
	}
	counts := map[string]int{}
	var failures [][]string
	for _, e := range r.History {
		counts[e.Type]++
		if failed(e) {
			failures = append(failures, []string{strconv.FormatInt(e.ID, 10), stamp(e.Time), e.Type, dash(e.Failure)})
		}
	}
	rows := [][]string{}
	for _, t := range slices.SortedFunc(maps.Keys(counts), func(a, b string) int { return cmp.Or(counts[b]-counts[a], strings.Compare(a, b)) }) {
		rows = append(rows, []string{t, strconv.Itoa(counts[t])})
	}
	fmt.Fprintf(b, "%d events.\n\n%s\n### Failures\n\n", len(r.History), table([]string{"event", "count"}, rows))
	if len(failures) == 0 {
		b.WriteString("None.\n")
	} else {
		b.WriteString(table([]string{"id", "time", "event", "failure"}, failures))
	}
	last := [][]string{}
	for _, e := range r.History[max(0, len(r.History)-lastEvents):] {
		last = append(last, []string{strconv.FormatInt(e.ID, 10), stamp(e.Time), e.Type})
	}
	fmt.Fprintf(b, "\n### Last %d events\n\n%s", len(last), table([]string{"id", "time", "event"}, last))
}

// failed says whether e is a failure: failed, timed out or terminated.
func failed(e cluster.Event) bool {
	return strings.HasSuffix(e.Type, "Failed") || strings.HasSuffix(e.Type, "TimedOut") || strings.HasSuffix(e.Type, "Terminated")
}

func queuesSection(b *strings.Builder, r Report) {
	b.WriteString("## Task queues\n")
	for _, err := range r.QueueErrs {
		b.WriteString("\n")
		unread(b, err)
	}
	for _, q := range r.Queues {
		fmt.Fprintf(b, "\n### %s (%s)\n\n", q.Name, q.Type)
		fmt.Fprintf(b, "Backlog %d", q.Backlog)
		if q.Backlog > 0 {
			b.WriteString(", the oldest " + took(q.BacklogAge))
		}
		fmt.Fprintf(b, "; %.1f tasks/s added, %.1f dispatched.\n\n", q.AddRate, q.DispatchRate)
		if len(q.Pollers) == 0 {
			b.WriteString("No worker polled it lately.\n")
			continue
		}
		rows := [][]string{}
		for _, p := range q.Pollers {
			rows = append(rows, []string{p.Identity, stamp(p.LastAccess)})
		}
		b.WriteString(table([]string{"poller", "last poll"}, rows))
	}
}

func visibilitySection(b *strings.Builder, r Report) {
	b.WriteString("## Visibility\n\n")
	switch {
	case r.VisibilityErr != nil:
		unread(b, r.VisibilityErr)
		return
	case r.Visibility == nil:
		b.WriteString("No row of this run: visibility has not caught up with it, or lost it.\n")
		return
	}
	v, w := *r.Visibility, r.Workflow.Execution
	rows := [][]string{
		{"Status", w.Status, v.Status},
		{"Started", stamp(w.Start), stamp(v.Start)},
		{"Closed", closeStamp(w.Close), closeStamp(v.Close)},
	}
	b.WriteString(table([]string{"", "execution", "visibility"}, rows))
	if v.Status != w.Status {
		b.WriteString("\nVisibility is behind the execution: its row is written after the history, by a queue of the history host.\n")
	}
}

func sessionsSection(b *strings.Builder, r Report) {
	b.WriteString("## PostgreSQL sessions\n\n")
	if r.SessionsErr != nil {
		unread(b, r.SessionsErr)
		return
	}
	total := 0
	rows := [][]string{}
	for _, s := range r.Sessions {
		total += s.Count
		wait := strings.Trim(s.WaitEventType+" "+s.WaitEvent, " ")
		oldest := "-"
		if s.Oldest > 0 {
			oldest = took(s.Oldest)
		}
		rows = append(rows, []string{s.Database, s.State, dash(wait), strconv.Itoa(s.Count), oldest})
	}
	fmt.Fprintf(b, "%d sessions of Temporal's role now, through %s.\n", total, r.StoreVia)
	if total > 0 {
		b.WriteString("\n" + table([]string{"database", "state", "waits on", "sessions", "oldest query"}, rows))
	}
}

func logsSection(b *strings.Builder, r Report) {
	b.WriteString("## Logs\n\n")
	if r.LogsErr != nil {
		unread(b, r.LogsErr)
		return
	}
	for _, f := range r.LogsFailed {
		unread(b, fmt.Errorf("%s", f))
	}
	from, to := Window(r.Workflow, r.At)
	s := journal.Summarize(r.Logs, 0)
	levels := []string{}
	for _, l := range []string{"fatal", "panic", "dpanic", "error", "warn", "info", "debug"} {
		if n := s.Levels[l]; n > 0 {
			levels = append(levels, strconv.Itoa(n)+" "+l)
		}
	}
	fmt.Fprintf(b, "%d lines of every role mention the workflow id from %s to %s", len(r.Logs), stamp(from), stamp(to))
	if len(levels) > 0 {
		b.WriteString(" (" + strings.Join(levels, ", ") + ")")
	}
	if len(r.Logs) == 0 {
		b.WriteString(".\n")
		return
	}
	shown := r.Logs[max(0, len(r.Logs)-maxLines):]
	fmt.Fprintf(b, "; the last %d:\n\n```\n", len(shown))
	for _, e := range shown {
		b.WriteString(journal.Line(e, 0) + "\n")
	}
	b.WriteString("```\n")
}

// unread is a section's line for what could not be read.
func unread(b *strings.Builder, err error) {
	b.WriteString("> could not read: " + cell(err.Error()) + "\n")
}

// table is a Markdown table of head and rows, their cells escaped.
func table(head []string, rows [][]string) string {
	var b strings.Builder
	line := func(cells []string) {
		for _, c := range cells {
			b.WriteString("| " + cell(c) + " ")
		}
		b.WriteString("|\n")
	}
	line(head)
	b.WriteString(strings.Repeat("| --- ", len(head)) + "|\n")
	for _, r := range rows {
		line(r)
	}
	return b.String()
}

// cell is s on one line, its pipes escaped, to stay one table cell.
func cell(s string) string {
	return strings.NewReplacer("|", `\|`, "\r", " ", "\n", " ").Replace(s)
}

// code is s as inline code, which shows a workflow id as it is.
func code(s string) string {
	return "`" + strings.ReplaceAll(s, "`", "'") + "`"
}

// stamp is t in UTC to the millisecond; - when it is not set.
func stamp(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02 15:04:05.000Z")
}

// closeStamp is a close time, open when there is none.
func closeStamp(t time.Time) string {
	if t.IsZero() {
		return "open"
	}
	return stamp(t)
}

// took is d to the millisecond under a minute, else to the second.
func took(d time.Duration) string {
	if d < time.Minute {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}

// kib is n bytes in KiB, rounded up.
func kib(n int64) string {
	return strconv.FormatInt((n+1023)/1024, 10) + " KiB"
}

// dash is s, or - when it is empty.
func dash(s string) string {
	return cmp.Or(s, "-")
}

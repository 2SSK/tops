package investigate

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/2SSK/tops/internal/cluster"
	"github.com/2SSK/tops/internal/datastore/postgres"
	"github.com/2SSK/tops/internal/wire"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

// at is when the reports are read: 10 s after the workflow started.
var (
	start = time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	at    = start.Add(10 * time.Second)
)

// golden compares got with testdata/name; with -update it rewrites it.
func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s differs; after a deliberate change: go test ./internal/investigate -update\n%s", path, got)
	}
}

// stuck is a workflow whose activity keeps failing: the report of every section read.
func stuck() Report {
	w := cluster.Workflow{
		Execution: cluster.Execution{
			WorkflowID: "order/42", RunID: run, Type: "Order", TaskQueue: "orders", Status: "Running",
			Start: start, HistoryLength: 14, HistoryBytes: 3300,
		},
		Activities: []cluster.Activity{{
			ID: "5", Type: "Charge", State: "Scheduled", Attempt: 4, MaxAttempts: 10, Scheduled: start.Add(8 * time.Second),
			LastWorker: "4242@worker-1@", LastFailure: "card | declined\nretry later",
		}},
		Children: 1,
	}
	events := []cluster.Event{{ID: 1, Time: start, Type: "WorkflowExecutionStarted"}}
	for i := int64(2); i <= 13; i++ {
		events = append(events, cluster.Event{ID: i, Time: start.Add(time.Duration(i) * 100 * time.Millisecond), Type: []string{"WorkflowTaskScheduled", "WorkflowTaskStarted", "WorkflowTaskCompleted"}[(i-2)%3]})
	}
	events = append(events, cluster.Event{ID: 14, Time: start.Add(2 * time.Second), Type: "WorkflowTaskFailed", Failure: "nondeterminism"})
	visible := w.Execution
	visible.HistoryLength = 2
	return Report{
		Env: "lab", Cluster: "tops-e2e", Version: "0.5.0", At: at, Through: "vps-01",
		Target:    Target{Namespace: "default", WorkflowID: "order/42", RunID: run},
		Workflow:  w,
		Placement: cluster.Placement{Shard: "212", Host: "10.80.0.12:7234"}, HostNode: "vps-02",
		History: events,
		Queues: []cluster.TaskQueue{
			{Name: "orders", Type: "Workflow", Pollers: []cluster.Poller{{Identity: "4242@worker-1@", LastAccess: start.Add(9 * time.Second)}}, AddRate: 0.5, DispatchRate: 0.5},
			{Name: "orders", Type: "Activity", Backlog: 3, BacklogAge: 75 * time.Second, AddRate: 1.25},
		},
		Visibility: &visible,
		StoreVia:   "vps-01",
		Sessions: []postgres.Session{
			{Database: "temporal", State: "active", WaitEventType: "Lock", WaitEvent: "transactionid", Count: 2, Oldest: 1500 * time.Millisecond},
			{Database: "temporal", State: "idle", Count: 18, Oldest: 3 * time.Minute},
			{Database: "temporal_visibility", State: "idle", WaitEventType: "Client", WaitEvent: "ClientRead", Count: 4},
		},
		Logs: []wire.JournalEntry{
			{TS: start.Add(2 * time.Second), Node: "vps-02", Unit: "temporal@history.service", Level: "error", Msg: "workflow task failed", Fields: map[string]string{"wf-id": "order/42"}},
			{TS: start.Add(3 * time.Second), Node: "vps-01", Unit: "temporal@frontend.service", Level: "info", Msg: "describe", Fields: map[string]string{"wf-id": "order/42"}},
		},
	}
}

// TestMarkdown: every section of a workflow that is stuck on a failing activity.
func TestMarkdown(t *testing.T) {
	golden(t, "stuck.md", Markdown(stuck()))
}

// TestMarkdownClosed: a closed workflow, nothing pending though a workflow task is described, no failures, visibility caught up,
// no sessions and no log lines; its window is to its close.
func TestMarkdownClosed(t *testing.T) {
	r := stuck()
	r.Workflow.Status, r.Workflow.Close = "Completed", start.Add(4*time.Second)
	r.Workflow.WorkflowTask = &cluster.WorkflowTask{State: "Scheduled", Scheduled: start}
	r.History = r.History[:13]
	v := r.Workflow.Execution
	r.Visibility = &v
	r.Queues = r.Queues[1:]
	r.Queues[0].Backlog = 0
	r.Sessions, r.Logs = nil, nil
	golden(t, "closed.md", Markdown(r))
}

// TestMarkdownIdle: an open workflow that waits on nothing says so.
func TestMarkdownIdle(t *testing.T) {
	r := stuck()
	r.Workflow.Activities, r.Workflow.Children = nil, 0
	if got := Markdown(r); !strings.Contains(got, "## Pending\n\nNothing pending.\n") {
		t.Errorf("no nothing pending in\n%s", got)
	}
}

// TestMarkdownUnreachable: every section is there when no source could be read, with why.
func TestMarkdownUnreachable(t *testing.T) {
	down := errors.New("no frontend described the workflow")
	r := Report{
		Env: "lab", Cluster: "tops-e2e", Version: "0.5.0", At: at,
		Target:       Target{Namespace: "default", WorkflowID: "order/42"},
		WorkflowErr:  errors.New("describe workflow order/42 through vps-01: rpc error: code = Unavailable"),
		PlacementErr: down, HistoryErr: down, QueueErrs: []error{down}, VisibilityErr: down,
		SessionsErr: errors.New("connect to 10.80.0.22:5432 as temporal: dial tcp: connection refused"),
		LogsErr:     down,
	}
	got := Markdown(r)
	golden(t, "unreachable.md", got)
	for _, h := range []string{"## Execution", "## Pending", "## History", "## Task queues", "## Visibility", "## PostgreSQL sessions", "## Logs"} {
		if !strings.Contains(got, "\n"+h+"\n\n> could not read: ") {
			t.Errorf("%s does not say why it is empty", h)
		}
	}
}

// TestMarkdownLogsCapped: only the last 100 lines are shown, all of them counted; a node whose
// journal was not read is named.
func TestMarkdownLogsCapped(t *testing.T) {
	r := stuck()
	r.Logs = nil
	for i := range 130 {
		r.Logs = append(r.Logs, wire.JournalEntry{TS: start.Add(time.Duration(i) * time.Millisecond), Node: "vps-01", Unit: "temporal@history.service", Level: "info", Msg: "line"})
	}
	r.LogsFailed = []string{"vps-03 is unreachable"}
	got := Markdown(r)
	for _, want := range []string{"> could not read: vps-03 is unreachable\n", "130 lines of every role", "(130 info); the last 100:"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	if n := strings.Count(got, "vps-01  history"); n != 100 {
		t.Errorf("%d lines shown, want 100", n)
	}
}

// TestWindow: from a minute before the start; to a minute after the close, or now while open.
func TestWindow(t *testing.T) {
	w := cluster.Workflow{Execution: cluster.Execution{Start: start}}
	if from, to := Window(w, at); !from.Equal(start.Add(-time.Minute)) || !to.Equal(at) {
		t.Errorf("open: %s to %s", from, to)
	}
	w.Close = start.Add(time.Hour)
	if _, to := Window(w, at.Add(2*time.Hour)); !to.Equal(start.Add(time.Hour + time.Minute)) {
		t.Errorf("closed: to %s", to)
	}
}

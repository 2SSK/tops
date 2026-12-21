package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/2SSK/tops/internal/gate"
	"github.com/2SSK/tops/internal/plan"
	"github.com/2SSK/tops/internal/rollout"
	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
)

var labNodes = []string{"vps-01", "vps-02", "vps-03"}

// at is 2026-12-19 at hour:minute, the workstation's time.
func at(hour, minute int) time.Time {
	return time.Date(2026, 12, 19, hour, minute, 0, 0, time.Local)
}

// rec is one node's record of a run that changed files there when changed, with its
// snapshot still on the node when kept.
func rec(id, command, result string, started time.Time, changed, kept bool) wire.History {
	h := wire.History{ApplyID: id, Command: command, By: "ssk@archbtw", StartedAt: started, Result: result, Snapshot: kept, Changes: []wire.Change{}, Started: []string{}, Stopped: []string{}}
	if changed {
		h.Changes = []wire.Change{{Path: "/etc/temporal/dynamicconfig-history.yaml", Role: "history", Action: wire.ChangeUpdate}}
	}
	return h
}

// labRecords is the records of four runs on the lab's nodes, as each node lists them.
func labRecords() [][]wire.History {
	boot := rec("20261218T090000Z-d4d4", "bootstrap", "ok", at(9, 0).AddDate(0, 0, -1), true, true)
	boot.Started = []string{"frontend"}
	return [][]wire.History{
		{
			rec("20261219T100000Z-a1a1", "apply", "ok", at(10, 0), true, true),
			rec("20261219T093000Z-b2b2", "restart", "ok", at(9, 30), false, false),
			rec("20261219T090000Z-c3c3", "apply", "ok", at(9, 0), true, true),
			boot,
		},
		{
			rec("20261219T100000Z-a1a1", "apply", "failed", at(10, 1), true, true),
			rec("20261219T093000Z-b2b2", "restart", "ok", at(9, 30), false, false),
			boot,
		},
		{
			rec("20261219T090000Z-c3c3", "apply", "ok", at(9, 0), true, false),
			boot,
		},
	}
}

// TestApplyRows: one row per run, newest first, on the nodes that recorded it, with the
// worst result; it can be rolled back when it changed something, every changed node kept
// its snapshot, and it started and stopped no role.
func TestApplyRows(t *testing.T) {
	got := applyRows(labNodes, labRecords())
	want := []struct {
		id, result, why string
		nodes           []string
	}{
		{"20261219T100000Z-a1a1", "failed", "", []string{"vps-01", "vps-02"}},
		{"20261219T093000Z-b2b2", "ok", "nothing changed", []string{"vps-01", "vps-02"}},
		{"20261219T090000Z-c3c3", "ok", "snapshot rotated on vps-03", []string{"vps-01", "vps-03"}},
		{"20261218T090000Z-d4d4", "ok", "it started or stopped roles", labNodes},
	}
	if len(got) != len(want) {
		t.Fatalf("%d rows, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		g := got[i]
		if g.ApplyID != w.id || g.Result != w.result || g.Why != w.why || g.Rollbackable != (w.why == "") || !reflect.DeepEqual(g.Nodes, w.nodes) {
			t.Errorf("row %d = %+v\nwant %+v", i, g, w)
		}
	}
	if !got[0].StartedAt.Equal(at(10, 0)) {
		t.Errorf("started %s, want the first record's", got[0].StartedAt)
	}
}

// TestApplyRowsSorted: every run, the newest first; list shows the first of them.
func TestApplyRowsSorted(t *testing.T) {
	var rs []wire.History
	for i := range listed + 5 {
		rs = append(rs, rec(fmt.Sprintf("20261219T%02d0000Z-0000", i), "apply", "ok", at(i, 0), true, true))
	}
	got := applyRows(labNodes[:1], [][]wire.History{rs})
	if len(got) != listed+5 || got[0].ApplyID != "20261219T240000Z-0000" || got[len(got)-1].ApplyID != "20261219T000000Z-0000" {
		t.Errorf("%d rows, %s to %s", len(got), got[0].ApplyID, got[len(got)-1].ApplyID)
	}
}

func historyDoc(rows []applyRow) *historyDocument {
	return &historyDocument{Kind: "ApplyHistory", TopsVersion: "0.3.0", Env: "lab", Cluster: "tops-e2e", Applies: rows}
}

// TestHistoryPage: the lab's runs; and none yet.
func TestHistoryPage(t *testing.T) {
	checkGolden(t, "testdata/rollback", "list.txt", historyPage(historyDoc(applyRows(labNodes, labRecords())), term.Style{Unicode: true}))
	checkGolden(t, "testdata/rollback", "none.txt", historyPage(historyDoc([]applyRow{}), term.Style{Unicode: true}))
}

// TestHistoryJSON: one ApplyHistory document; why only when it cannot be rolled back.
func TestHistoryJSON(t *testing.T) {
	var b bytes.Buffer
	if err := term.WriteJSON(&b, historyDoc(applyRows(labNodes, labRecords())[:2])); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Kind    string           `json:"kind"`
		Applies []map[string]any `json:"applies"`
	}
	if err := json.Unmarshal(b.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	first, second := doc.Applies[0], doc.Applies[1]
	if doc.Kind != "ApplyHistory" || first["rollbackable"] != true || first["why"] != nil || second["why"] != "nothing changed" || first["nodes"].([]any)[1] != "vps-02" {
		t.Errorf("document %s", b.String())
	}
}

// TestRollbackNeedsEnv: rollback reads a cluster, so it needs one; it takes one apply id.
func TestRollbackNeedsEnv(t *testing.T) {
	for _, args := range [][]string{{"rollback"}, {"rollback", "list"}, {"rollback", "20261219T1000"}, {"-e", "lab", "rollback", "20261219T1000", "20261219T0900"}} {
		if _, err := run(t, fixtureFleet(t), args...); codeOf(err) != "usage.invalid" {
			t.Errorf("%v: err = %v, want usage.invalid", args, err)
		}
	}
}

// TestPick: a unique prefix names its run; one naming several lists them, one naming none
// points at the list; a run that cannot be rolled back is refused, saying why.
func TestPick(t *testing.T) {
	env := labEnv(t)
	rows := applyRows(labNodes, labRecords())
	if run, err := pick(env, rows, "20261219T10"); err != nil || run.ApplyID != "20261219T100000Z-a1a1" {
		t.Errorf("pick = %s, %v", run.ApplyID, err)
	}
	for prefix, want := range map[string]string{
		"2026":         "usage.invalid: 2026 names 4 runs: 20261219T100000Z-a1a1, 20261219T093000Z-b2b2, 20261219T090000Z-c3c3, 20261218T090000Z-d4d4",
		"20251219":     "usage.invalid: no run 20251219 on lab: no node of it has a record of one",
		"20261219T09":  "usage.invalid: 20261219T09 names 2 runs: 20261219T093000Z-b2b2, 20261219T090000Z-c3c3",
		"20261219T090": "refused.not_rollbackable: cannot roll back 20261219T090000Z-c3c3: snapshot rotated on vps-03",
		"20261218":     "refused.not_rollbackable: cannot roll back 20261218T090000Z-d4d4: it started or stopped roles",
		"20261219T093": "refused.not_rollbackable: cannot roll back 20261219T093000Z-b2b2: nothing changed",
	} {
		_, err := pick(env, rows, prefix)
		r := toRefusal(err)
		if got := r.Code + ": " + r.What + ": " + r.Why; got != want {
			t.Errorf("%s: %s\nwant %s", prefix, got, want)
		}
	}
}

// TestRollbackPage: what comes back on each node and what restarts, and the question that
// names the nodes it changes.
func TestRollbackPage(t *testing.T) {
	env := labEnv(t)
	undo := wire.History{
		ApplyID: "20261219T100000Z-a1a1", Command: "apply",
		Changes: []wire.Change{
			{Path: "/etc/temporal/history.yaml", Role: "history", Action: wire.ChangeUpdate, Effect: "restart role"},
			{Path: "/etc/temporal/dynamicconfig-frontend.yaml", Role: "frontend", Action: wire.ChangeUpdate, Effect: "hot or restart role"},
		},
		Restarted: []string{"history"},
	}
	run := applyRows(labNodes, labRecords())[0]
	nodes := []plan.NodePlan{rollout.Undo(env.Cluster.Nodes[0], 0, undo).Plan, rollout.Undo(env.Cluster.Nodes[1], 1, undo).Plan}
	checkGolden(t, "testdata/rollback", "page.txt", rollbackPage(env, run, nodes, gate.Gate{Nodes: env.Cluster.Nodes}, term.Style{Unicode: true}))
	if got := rollbackQuestion(env, run.ApplyID, nodes[1:]); got != "roll back 20261219T100000Z-a1a1 on lab (tops-e2e: vps-02)?" {
		t.Errorf("question %q", got)
	}
}

// TestRunRollback: a rollback restores instead of writing, then says what it rolled back,
// that the spec still describes it, and how to undo the rollback.
func TestRunRollback(t *testing.T) {
	env := labEnv(t)
	undo := wire.History{Changes: []wire.Change{{Path: "/etc/temporal/history.yaml", Role: "history", Action: wire.ChangeUpdate, Effect: "restart role"}}, Restarted: []string{"history"}}
	targets := []rollout.Target{rollout.Undo(env.Cluster.Nodes[0], 0, undo)}
	out, _, doc, err := runRolling(t.Context(), t, targets, "20261219T100000Z-a1a1", rolling{}, "rollback")
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Steps) != 4 || doc.Steps[1].Action != "write" {
		t.Errorf("steps %+v, want gate, write, restart, gate", doc.Steps)
	}
	contains(t, out, "\n✓ rollback 20261215T101500Z-9c1e done in 0s · 1 nodes changed · 1 restarts\n"+
		"  rolled back 20261219T100000Z-a1a1; environments/lab still describes it, so plan shows it as pending: fix the spec too\n"+
		"undo with: tops -e lab rollback 20261215T101500Z-9c1e\n")
}

// TestUndoTargets: the nodes whose record of the run changed files, in spec order.
func TestUndoTargets(t *testing.T) {
	got := undoTargets(labEnv(t), labRecords(), "20261219T090000Z-c3c3")
	if len(got) != 2 || got[0].Name != "vps-01" || got[1].Name != "vps-03" || got[1].Index != 2 || len(got[1].Undo) != 1 {
		t.Errorf("targets %+v", got)
	}
	if got := undoTargets(labEnv(t), labRecords(), "20261219T093000Z-b2b2"); len(got) != 0 {
		t.Errorf("a restart: %d targets, want none", len(got))
	}
}

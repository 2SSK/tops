package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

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

// TestApplyRowsNewest: of more runs than it lists, the newest.
func TestApplyRowsNewest(t *testing.T) {
	var rs []wire.History
	for i := range listed + 5 {
		rs = append(rs, rec(fmt.Sprintf("20261219T%02d0000Z-0000", i), "apply", "ok", at(i, 0), true, true))
	}
	got := applyRows(labNodes[:1], [][]wire.History{rs})
	if len(got) != listed || got[0].ApplyID != "20261219T240000Z-0000" || got[listed-1].ApplyID != "20261219T050000Z-0000" {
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

// TestRollbackNeedsEnv: rollback list reads a cluster, so it needs one.
func TestRollbackNeedsEnv(t *testing.T) {
	for _, args := range [][]string{{"rollback"}, {"rollback", "list"}} {
		if _, err := run(t, fixtureFleet(t), args...); codeOf(err) != "usage.invalid" {
			t.Errorf("%v: err = %v, want usage.invalid", args, err)
		}
	}
}

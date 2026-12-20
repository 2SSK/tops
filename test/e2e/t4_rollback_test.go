//go:build e2e

package e2e

import (
	"slices"
	"strings"
	"testing"
)

// historyJSON is the part of rollback list --json these tests read.
type historyJSON struct {
	Applies []struct {
		ApplyID      string   `json:"applyId"`
		Command      string   `json:"command"`
		Nodes        []string `json:"nodes"`
		Rollbackable bool     `json:"rollbackable"`
		Why          string   `json:"why"`
	} `json:"applies"`
}

// TestRollbackList: the runs the earlier tests made, newest first, each on the nodes that
// recorded it, and an apply that changed files among those that can be rolled back.
func TestRollbackList(t *testing.T) {
	needCluster(t)
	r := tops(t, fleetRoot(t), "-e", "lab", "rollback", "list", "--json")
	doc := decode[historyJSON](t, r)
	if r.exit != 0 || len(doc.Applies) == 0 {
		t.Fatalf("exit %d, %d runs\n%s", r.exit, len(doc.Applies), r.stderr)
	}
	ids := make([]string, len(doc.Applies))
	undoable := false
	for i, a := range doc.Applies {
		ids[i] = a.ApplyID
		undoable = undoable || a.Command == "apply" && a.Rollbackable
		if len(a.Nodes) == 0 || a.Rollbackable != (a.Why == "") {
			t.Errorf("%+v", a)
		}
	}
	if !slices.IsSortedFunc(ids, func(a, b string) int { return strings.Compare(b, a) }) {
		t.Errorf("not newest first: %q", ids)
	}
	if !undoable {
		t.Errorf("no apply can be rolled back: %+v", doc.Applies)
	}
}

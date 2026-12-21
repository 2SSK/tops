//go:build e2e

package e2e

import (
	"maps"
	"path/filepath"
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

// configs is each node's /etc/temporal by sha256, as it is now.
func configs(t *testing.T) map[string]string {
	t.Helper()
	sums := map[string]string{}
	for _, node := range []string{"vps-01", "vps-02", "vps-03"} {
		sums[node] = onNode(t, node, "cd /etc/temporal && sha256sum *")
	}
	return sums
}

// rolledBack runs rollback id -y, which must go well and restart history on vps-01, then
// vps-02, each between its gates, and leave the lab healthy. It returns the rollback's id.
func rolledBack(t *testing.T, root, id string) string {
	t.Helper()
	r := tops(t, root, "-e", "lab", "rollback", id, "-y", "--json")
	doc := decode[rolloutJSON](t, r)
	if r.exit != 0 {
		t.Fatalf("rollback %s: exit %d, error %+v\nsteps:\n%s\nstderr:\n%s", id, r.exit, doc.Error, doc.steps(), r.stderr)
	}
	if got := stepsOf(doc, "restart"); !slices.Equal(got, []string{"vps-01 history", "vps-02 history"}) {
		t.Errorf("rollback %s restarted %q, want history on vps-01, then vps-02", id, got)
	}
	if got := slices.Sorted(slices.Values(stepsOf(doc, "hot"))); !slices.Equal(got, []string{"vps-01", "vps-02", "vps-03"}) {
		t.Errorf("rollback %s: hot on %q, want every frontend node", id, got)
	}
	if s := tops(t, root, "-e", "lab", "status"); s.exit != 0 {
		t.Errorf("after rollback %s: status exit %d\n%s", id, s.exit, s.stdout)
	}
	return doc.ApplyID
}

// TestRollbackAndUndo is "Rollback and undo": an apply of a hot frontend key and a history
// restart key is rolled back, bringing every node's files back byte for byte; rolling back
// the rollback brings the apply's back. Each rolls as apply did.
func TestRollbackAndUndo(t *testing.T) {
	needCluster(t)
	root := fleetRoot(t)
	before := configs(t)
	edit(t, filepath.Join(root, "environments/lab/overrides.yaml"), "frontend.namespaceRPS:", "frontend.shutdownDrainDuration:\n  - value: 2s\nfrontend.namespaceRPS:")
	edit(t, filepath.Join(root, "base/history.yaml"), "history.cacheTTL:\n  - value: 1h", "history.cacheTTL:\n  - value: 2h")
	defer labBack(t)
	id := applied(t, root).ApplyID
	after := configs(t)
	if maps.Equal(after, before) {
		t.Fatal("the apply changed no file")
	}
	undo := rolledBack(t, root, id)
	if got := configs(t); !maps.Equal(got, before) {
		t.Errorf("after rollback %s:\n%v\nwant as before the apply:\n%v", id, got, before)
	}
	rolledBack(t, root, undo)
	if got := configs(t); !maps.Equal(got, after) {
		t.Errorf("after rollback %s:\n%v\nwant as the apply left them:\n%v", undo, got, after)
	}
}

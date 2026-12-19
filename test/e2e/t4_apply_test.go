//go:build e2e

package e2e

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// applied runs apply -y on the fleet at root, which must go well, and returns its Rollout.
func applied(t *testing.T, root string) rolloutJSON {
	t.Helper()
	r := tops(t, root, "-e", "lab", "apply", "-y", "--json")
	doc := decode[rolloutJSON](t, r)
	if r.exit != 0 {
		t.Fatalf("exit %d, result %q, error %+v\nsteps:\n%s\nstderr:\n%s", r.exit, doc.Result, doc.Error, doc.steps(), r.stderr)
	}
	return doc
}

// stepsOf is the steps of doc whose action is action, each as "<node> <role>".
func stepsOf(doc rolloutJSON, action string) []string {
	var out []string
	for _, s := range doc.Steps {
		if s.Action == action {
			out = append(out, strings.TrimSpace(s.Node+" "+s.Role))
		}
	}
	return out
}

// changeAndBack applies the fleet with file's old replaced, checks that a second apply has
// nothing to do, and puts the lab back as it was. It returns the first apply's Rollout.
func changeAndBack(t *testing.T, file, old, replacement string) rolloutJSON {
	t.Helper()
	root := fleetRoot(t)
	edit(t, filepath.Join(root, file), old, replacement)
	doc := applied(t, root)
	if again := applied(t, root); again.Result != "nothing" || len(again.Steps) != 0 {
		t.Errorf("second apply: result %q, steps:\n%s\nwant nothing to do", again.Result, again.steps())
	}
	applied(t, fleetRoot(t))
	return doc
}

// TestApplyHotKey is "Hot key, no restart": a hot frontend key is written on every frontend
// node and no role restarts.
func TestApplyHotKey(t *testing.T) {
	needCluster(t)
	doc := changeAndBack(t, "environments/lab/overrides.yaml", "frontend.namespaceRPS:", "frontend.shutdownDrainDuration:\n  - value: 2s\nfrontend.namespaceRPS:")
	if got := stepsOf(doc, "restart"); len(got) != 0 {
		t.Errorf("restarted %q, want none", got)
	}
	if got := slices.Sorted(slices.Values(stepsOf(doc, "hot"))); !slices.Equal(got, []string{"vps-01", "vps-02", "vps-03"}) {
		t.Errorf("hot on %q, want every frontend node", got)
	}
}

// TestApplyRestartKey is "Restart key restarts each reader once, in order": history reads
// the key, and only the two history nodes restart, one after the other.
func TestApplyRestartKey(t *testing.T) {
	needCluster(t)
	doc := changeAndBack(t, "base/history.yaml", "history.cacheTTL:\n  - value: 1h", "history.cacheTTL:\n  - value: 2h")
	if got := stepsOf(doc, "restart"); !slices.Equal(got, []string{"vps-01 history", "vps-02 history"}) {
		t.Errorf("restarted %q, want history on vps-01, then vps-02", got)
	}
	t.Logf("steps:\n%s", doc.steps())
}

// TestRestartHistory: restart history goes through the history nodes one at a time, each
// between its gates, and writes nothing.
func TestRestartHistory(t *testing.T) {
	needCluster(t)
	r := tops(t, fleetRoot(t), "-e", "lab", "restart", "history", "-y", "--json")
	doc := decode[rolloutJSON](t, r)
	if r.exit != 0 || doc.Result != "ok" {
		t.Fatalf("exit %d, result %q, error %+v\nsteps:\n%s", r.exit, doc.Result, doc.Error, doc.steps())
	}
	if got := stepsOf(doc, "restart"); !slices.Equal(got, []string{"vps-01 history", "vps-02 history"}) {
		t.Errorf("restarted %q, want history on vps-01, then vps-02", got)
	}
	if got := stepsOf(doc, "write"); len(got) != 0 {
		t.Errorf("wrote on %q, want nothing", got)
	}
}

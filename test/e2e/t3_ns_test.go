//go:build e2e

package e2e

import (
	"path/filepath"
	"testing"
)

// nsJSON is the part of ns list --json these tests read.
type nsJSON struct {
	Namespaces []struct {
		Name        string `json:"name"`
		State       string `json:"state"`
		RetentionMs int64  `json:"retentionMs"`
		Managed     string `json:"managed"`
		Change      *struct {
			Action string `json:"action"`
		} `json:"change"`
	} `json:"namespaces"`
}

// TestNsList: after bootstrap the spec's namespaces are registered as it says, nothing for ns
// ensure to do, and Temporal's own is listed as system.
func TestNsList(t *testing.T) {
	needCluster(t)
	r := tops(t, fleetRoot(t), "-e", "lab", "ns", "list", "--json")
	doc := decode[nsJSON](t, r)
	if r.exit != 0 {
		t.Fatalf("exit %d\n%s", r.exit, r.stderr)
	}
	managed := map[string]string{}
	for _, ns := range doc.Namespaces {
		managed[ns.Name] = ns.Managed
		if ns.Change != nil || ns.State != "registered" {
			t.Errorf("%s: state %q, change %+v; want registered, none", ns.Name, ns.State, ns.Change)
		}
	}
	if managed["default"] != "spec" || managed["drills"] != "spec" || managed["temporal-system"] != "system" {
		t.Errorf("managed %v", managed)
	}
}

// TestNsEnsure is "ns ensure idempotent", through a change both ways: with drills at 48h and
// a new perf in the spec, ns ensure -y updates one and creates the other, and every frontend
// lists them so; back to the lab's spec it updates drills again, and leaves perf alone, which
// is now unmanaged; a second run has nothing to do.
func TestNsEnsure(t *testing.T) {
	needCluster(t)
	changed := fleetRoot(t)
	edit(t, filepath.Join(changed, "environments", "lab", "cluster.yaml"), "  - { name: drills, retention: 24h }\n",
		"  - { name: drills, retention: 48h }\n  - { name: perf, retention: 12h }\n")
	ensure(t, changed, "ok", 1)
	r := tops(t, changed, "-e", "lab", "ns", "list", "--json")
	for _, ns := range decode[nsJSON](t, r).Namespaces {
		if ns.Change != nil {
			t.Errorf("after ns ensure, %s still has %s to do", ns.Name, ns.Change.Action)
		}
	}
	lab := fleetRoot(t)
	ensure(t, lab, "ok", 1)
	ensure(t, lab, "nothing", 0)
	managed := map[string]string{}
	for _, ns := range decode[nsJSON](t, tops(t, lab, "-e", "lab", "ns", "list", "--json")).Namespaces {
		managed[ns.Name] = ns.Managed
	}
	if managed["perf"] != "unmanaged" {
		t.Errorf("perf is %q, want unmanaged: tops never deletes a namespace", managed["perf"])
	}
}

// ensure runs ns ensure -y --json on the fleet at root and wants it to exit 0 with result
// and that many steps, each ok.
func ensure(t *testing.T, root, result string, steps int) {
	t.Helper()
	r := tops(t, root, "-e", "lab", "ns", "ensure", "-y", "--json")
	doc := decode[rolloutJSON](t, r)
	if r.exit != 0 || doc.Result != result || len(doc.Steps) != steps {
		t.Fatalf("exit %d, result %q, %d steps; want 0, %q, %d\n%s%s", r.exit, doc.Result, len(doc.Steps), result, steps, doc.steps(), r.stderr)
	}
	for _, s := range doc.Steps {
		if s.Result != "ok" {
			t.Errorf("step %s: %s %s", s.Action, s.Result, s.Error)
		}
	}
}

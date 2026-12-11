//go:build e2e

package e2e

import "testing"

// nsJSON is the part of ns list --json these tests read.
type nsJSON struct {
	Namespaces []struct {
		Name    string `json:"name"`
		State   string `json:"state"`
		Managed string `json:"managed"`
		Change  *struct {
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

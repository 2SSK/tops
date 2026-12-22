//go:build e2e

package e2e

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// driftJSON is the part of drift --json these tests read.
type driftJSON struct {
	Drift bool `json:"drift"`
	Nodes []struct {
		Name      string `json:"name"`
		Reachable bool   `json:"reachable"`
		Files     []struct {
			Path    string `json:"path"`
			Finding string `json:"finding"`
		} `json:"files"`
		Units []struct {
			Unit    string `json:"unit"`
			Finding string `json:"finding"`
		} `json:"units"`
	} `json:"nodes"`
	UnknownMembers []string `json:"unknownMembers"`
}

// drifted runs drift --json, which must exit exit, and is every finding on every node as
// "<node> <path or unit> <finding>", sorted.
func drifted(t *testing.T, root string, exit int) []string {
	t.Helper()
	r := tops(t, root, "-e", "lab", "drift", "--json")
	doc := decode[driftJSON](t, r)
	var found []string
	for _, n := range doc.Nodes {
		for _, f := range n.Files {
			found = append(found, n.Name+" "+f.Path+" "+f.Finding)
		}
		for _, u := range n.Units {
			found = append(found, n.Name+" "+u.Unit+" "+u.Finding)
		}
	}
	slices.Sort(found)
	if r.exit != exit || doc.Drift != (exit == 2) {
		t.Fatalf("drift exit %d (drift %v), want %d; found %q\n%s", r.exit, doc.Drift, exit, found, r.stderr)
	}
	return found
}

// driftIs fails unless drift exits 2 and finds exactly want.
func driftIs(t *testing.T, root string, want ...string) {
	t.Helper()
	if found := drifted(t, root, 2); !slices.Equal(found, want) {
		t.Errorf("found %q, want %q", found, want)
	}
}

// TestDriftEdited is the T4 acceptance row "Drift": a rendered file edited by hand on vps-02
// is drift, exit 2, named with the apply that wrote it; apply restores it, and then there is
// none.
func TestDriftEdited(t *testing.T) {
	needCluster(t)
	root := fleetRoot(t)
	drifted(t, root, 0)
	onNode(t, "vps-02", `echo "# by hand" >> /etc/temporal/dynamicconfig-history.yaml`)
	driftIs(t, root, "vps-02 /etc/temporal/dynamicconfig-history.yaml edited")
	if r := tops(t, root, "-e", "lab", "drift"); !strings.Contains(r.stdout, "~ /etc/temporal/dynamicconfig-history.yaml  edited since 20") {
		t.Errorf("page:\n%s", r.stdout)
	}
	if r := tops(t, root, "-e", "lab", "apply", "-y"); r.exit != 0 {
		t.Fatalf("apply exit %d:\n%s%s", r.exit, r.stdout, r.stderr)
	}
	drifted(t, root, 0)
}

// TestDriftMissing: a file tops wrote, deleted on vps-03, is drift until it is back. The test
// puts things back with defer, not t.Cleanup: by then t.Context(), which onNode runs under,
// is done.
func TestDriftMissing(t *testing.T) {
	needCluster(t)
	root := fleetRoot(t)
	onNode(t, "vps-03", "mv /etc/temporal/dynamicconfig-matching.yaml /root/drift-test.yaml")
	defer onNode(t, "vps-03", "mv /root/drift-test.yaml /etc/temporal/dynamicconfig-matching.yaml")
	driftIs(t, root, "vps-03 /etc/temporal/dynamicconfig-matching.yaml missing")
}

// TestDriftUnits: on vps-03, a role tops enabled, stopped or disabled by hand, and one it
// never enabled, enabled: each is drift until put back, a stopped role by the restart the
// page names. A binary not current's has no row: the lab's containers lack CAP_SYS_PTRACE,
// so root cannot read a role's /proc/<pid>/exe there, and drift sees no binary;
// internal/drift's tests cover it.
func TestDriftUnits(t *testing.T) {
	needCluster(t)
	root := fleetRoot(t)
	t.Run("stopped", func(t *testing.T) {
		onNode(t, "vps-03", "systemctl stop temporal@matching")
		driftIs(t, root, "vps-03 temporal@matching.service stopped")
		if r := tops(t, root, "-e", "lab", "restart", "matching", "--node", "vps-03", "-y"); r.exit != 0 {
			t.Fatalf("restart exit %d:\n%s%s", r.exit, r.stdout, r.stderr)
		}
		drifted(t, root, 0)
	})
	t.Run("disabled", func(t *testing.T) {
		onNode(t, "vps-03", "systemctl disable temporal@matching")
		defer onNode(t, "vps-03", "systemctl enable temporal@matching")
		driftIs(t, root, "vps-03 temporal@matching.service disabled")
	})
	t.Run("unmanaged", func(t *testing.T) {
		onNode(t, "vps-03", "systemctl enable temporal@history")
		defer onNode(t, "vps-03", "systemctl disable temporal@history")
		driftIs(t, root, "vps-03 temporal@history.service unmanaged")
	})
	drifted(t, root, 0)
}

// TestDriftRings: with vps-03 gone from the spec, its frontend and matching are ring members
// the spec does not run.
func TestDriftRings(t *testing.T) {
	needCluster(t)
	root := fleetRoot(t)
	edit(t, filepath.Join(root, "environments/lab/cluster.yaml"), "  - name: vps-03\n    address: 10.80.0.13\n    roles: [frontend, matching]\n", "")
	r := tops(t, root, "-e", "lab", "drift", "--json")
	doc := decode[driftJSON](t, r)
	if r.exit != 2 || len(doc.Nodes) != 2 || !slices.Equal(doc.UnknownMembers, []string{"10.80.0.13:7233", "10.80.0.13:7235"}) {
		t.Errorf("exit %d, %d nodes, unknown %q", r.exit, len(doc.Nodes), doc.UnknownMembers)
	}
}

// TestDriftUnreachable: with vps-03's container stopped, drift still reads the others, names
// vps-03 unreachable and exits 5.
func TestDriftUnreachable(t *testing.T) {
	needCluster(t)
	root := fleetRoot(t)
	container(t, "stop", "vps-03")
	r := tops(t, root, "-e", "lab", "drift", "--json")
	container(t, "start", "vps-03")
	doc := decode[driftJSON](t, r)
	if r.exit != 5 || len(doc.Nodes) != 3 || doc.Nodes[2].Reachable || !doc.Nodes[0].Reachable {
		t.Errorf("exit %d, nodes %+v", r.exit, doc.Nodes)
	}
	waitHealthy(t, root)
	drifted(t, root, 0)
}

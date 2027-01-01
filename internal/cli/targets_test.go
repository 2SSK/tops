package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/2SSK/tops/internal/term"
)

// TestTargetsGolden: the lab's ten role instances, a group per line; --json and --job temporal
// print the same bytes; the spec alone is read, so no secrets.env is needed.
func TestTargetsGolden(t *testing.T) {
	root := fixtureFleet(t)
	if err := os.Remove(filepath.Join(root, "environments", "lab", "secrets.env")); err != nil {
		t.Fatal(err)
	}
	out, err := run(t, root, "-e", "lab", "targets")
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "testdata/targets", "lab.json", out)
	for _, args := range [][]string{{"--json"}, {"--job", "temporal"}} {
		if again, err := run(t, root, append([]string{"-e", "lab", "targets"}, args...)...); err != nil || again != out {
			t.Errorf("%v: %v\n%s", args, err, again)
		}
	}

	groupsOK(t, out)
}

// groupsOK is T5.6's verify on out: ten groups, each one target of its own, with a role and the
// environment's labels.
func groupsOK(t *testing.T, out string) {
	t.Helper()
	var groups []targetGroup
	if err := json.Unmarshal([]byte(out), &groups); err != nil || len(groups) != 10 {
		t.Fatalf("%d groups, %v", len(groups), err)
	}
	seen := map[string]bool{}
	for _, g := range groups {
		l := g.Labels
		if len(g.Targets) != 1 || seen[g.Targets[0]] || l["role"] == "" || l["job"] != "temporal" || l["env"] != "lab" || l["cluster"] != "tops-e2e" {
			t.Errorf("group %+v", g)
		}
		seen[g.Targets[0]] = true
	}
}

// TestTargetsSorted: by node, then role, whatever order the spec lists them in.
func TestTargetsSorted(t *testing.T) {
	env := labEnv(t)
	want := temporalTargets(env)
	slices.Reverse(env.Cluster.Nodes)
	for _, n := range env.Cluster.Nodes {
		slices.Reverse(n.Roles)
	}
	if got := temporalTargets(env); !reflect.DeepEqual(got, want) {
		t.Errorf("reordered spec:\n%+v\nwant\n%+v", got, want)
	}
	if want[0].Targets[0] != "10.80.0.11:9233" || want[1].Labels["role"] != "history" || want[9].Targets[0] != "10.80.0.13:9235" {
		t.Errorf("order: %+v", want)
	}
}

// TestTargetsRefused: a job targets does not know, an argument, and a spec that is not valid.
func TestTargetsRefused(t *testing.T) {
	root := fixtureFleet(t)
	if _, err := run(t, root, "-e", "lab", "targets", "--job", "node"); !strings.Contains(usageWhat(err), "node is not a job") {
		t.Errorf("--job node: %v", err)
	}
	if _, err := run(t, root, "-e", "lab", "targets", "lab"); usageWhat(err) == "" {
		t.Errorf("an argument: %v", err)
	}
	file := filepath.Join(root, "environments", "lab", "cluster.yaml") // vps-03 given vps-02's address
	b, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		t.Fatal(err)
	}
	twice := strings.Replace(string(b), "address: 10.80.0.13", "address: 10.80.0.12", 1)
	if err := os.WriteFile(file, []byte(twice), 0o600); err != nil { //nolint:gosec // a test's own temp fleet
		t.Fatal(err)
	}
	out, err := run(t, root, "-e", "lab", "targets")
	var ue *term.UserError
	if out != "" || !errors.As(err, &ue) || ue.Code != "spec.invalid" || term.ExitCode(err) != 4 {
		t.Errorf("invalid spec: %q, %v", out, err)
	}
}

// TestFileSDEmpty: no group is an empty array, which Prometheus reads as no target.
func TestFileSDEmpty(t *testing.T) {
	if got := fileSD(nil); got != "[]\n" {
		t.Errorf("%q", got)
	}
}

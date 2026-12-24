//go:build e2e

package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fixtureFleet is internal/fleet's fixture: lab, and staging, files only.
const fixtureFleet = "../../internal/fleet/testdata/fleet"

// TestPromoteFixture is the T4 acceptance row "Promote": on a git checkout of the fixture
// fleet, promote lab staging -y changes cluster.yaml by the one line it adds and creates
// overrides.yaml, after which tops diff lab staging exits 0. No node is contacted.
func TestPromoteFixture(t *testing.T) {
	root := t.TempDir()
	err := filepath.WalkDir(fixtureFleet, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path) //nolint:gosec // the suite's own fixture
		if err != nil {
			return err
		}
		dst := filepath.Join(root, strings.TrimPrefix(path, fixtureFleet))
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return err
		}
		return os.WriteFile(dst, data, 0o600) //nolint:gosec // under the test's own directory
	})
	if err != nil {
		t.Fatal(err)
	}
	git(t, root, "init", "-q")
	git(t, root, "add", ".")
	git(t, root, "-c", "user.name=e2e", "-c", "user.email=e2e@localhost", "commit", "-qm", "fixture")

	if r := tops(t, root, "promote", "lab", "staging", "-y"); r.exit != 0 {
		t.Fatalf("promote exit %d:\n%s%s", r.exit, r.stdout, r.stderr)
	}
	if got := git(t, root, "diff", "--numstat"); got != "1\t0\tenvironments/staging/cluster.yaml\n" {
		t.Errorf("numstat %q, want the one line added to cluster.yaml", got)
	}
	if got := git(t, root, "status", "--porcelain"); got != " M environments/staging/cluster.yaml\n?? environments/staging/overrides.yaml\n" {
		t.Errorf("status %q", got)
	}
	if r := tops(t, root, "diff", "lab", "staging"); r.exit != 0 {
		t.Errorf("diff exit %d:\n%s", r.exit, r.stdout)
	}
}

// git runs git in dir and is its output.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...).Output() //nolint:gosec // fixed test commands
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return string(out)
}

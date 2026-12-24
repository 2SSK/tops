package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/2SSK/tops/internal/term"
)

// fixtureCopy is a copy of the fixture fleet that a test may write to, with files replaced.
func fixtureCopy(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	err := filepath.WalkDir(fixture, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path) //nolint:gosec // the test's own fixture
		if err != nil {
			return err
		}
		dst := filepath.Join(root, strings.TrimPrefix(path, fixture))
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return err
		}
		return os.WriteFile(dst, data, 0o600) //nolint:gosec // under the test's own directory
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func readFile(t *testing.T, root, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, name)) //nolint:gosec // under the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestPromote is the T4 acceptance row "Promote" on the fixture fleet: promote lab staging -y
// writes both files, after which tops diff lab staging exits 0 and promoting again finds
// nothing.
func TestPromote(t *testing.T) {
	t.Setenv("HOME", "/home/ops")
	root := fixtureCopy(t, nil)
	out, err := run(t, root, "promote", "lab", "staging", "-y")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	checkGolden(t, "testdata/promote", "lab-staging.txt", out)
	if !strings.Contains(readFile(t, root, "environments/staging/cluster.yaml"), "  - { name: drills, retention: 24h }\n") {
		t.Errorf("no drills:\n%s", readFile(t, root, "environments/staging/cluster.yaml"))
	}
	if _, err := run(t, root, "diff", "lab", "staging"); err != nil {
		t.Errorf("diff after promote: %v", err)
	}
	if out, err := run(t, root, "promote", "lab", "staging"); err != nil || !strings.HasSuffix(out, "nothing to promote\n") {
		t.Errorf("again: %v\n%s", err, out)
	}
}

// TestPromotePage: temporal.version shown and not written, with the upgrade to run; scalars
// with both values.
func TestPromotePage(t *testing.T) {
	staging := strings.NewReplacer("version: 1.31.3", "version: 1.31.1", "cli: 1.9.1", "cli: 1.8.0").Replace(readFile(t, fixture, "environments/staging/cluster.yaml"))
	root := fixtureCopy(t, map[string]string{"environments/staging/cluster.yaml": staging})
	out, err := run(t, root, "promote", "lab", "staging", "--only", "versions", "-y")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	checkGolden(t, "testdata/promote", "versions.txt", out)
	if !strings.Contains(readFile(t, root, "environments/staging/cluster.yaml"), "version: 1.31.1\n  cli: 1.9.1\n") {
		t.Errorf("cluster.yaml:\n%s", readFile(t, root, "environments/staging/cluster.yaml"))
	}
}

// TestPromoteAsks: without a terminal and without -y it refuses and writes nothing; a group
// --only does not know is a usage error.
func TestPromoteAsks(t *testing.T) {
	root := fixtureCopy(t, nil)
	before := readFile(t, root, "environments/staging/cluster.yaml")
	_, err := run(t, root, "promote", "lab", "staging")
	if codeOf(err) != "refused.no_tty" || readFile(t, root, "environments/staging/cluster.yaml") != before {
		t.Errorf("no tty: %v", err)
	}
	if _, err := run(t, root, "promote", "lab", "staging", "--only", "secrets"); codeOf(err) != "usage.invalid" {
		t.Errorf("--only secrets: %v", err)
	}
}

// TestPromoteJSON: one Promotion document, written, with each file's edits.
func TestPromoteJSON(t *testing.T) {
	out, err := run(t, fixtureCopy(t, nil), "promote", "lab", "staging", "-y", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Kind    string `json:"kind"`
		Written bool   `json:"written"`
		Files   []struct {
			File  string `json:"file"`
			Edits []struct {
				Path   string `json:"path"`
				Action string `json:"action"`
			} `json:"edits"`
		} `json:"files"`
	}
	if err := json.Unmarshal(bytes.TrimSpace([]byte(out)), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Kind != "Promotion" || !doc.Written || len(doc.Files) != 2 || doc.Files[1].Edits[0].Path != "frontend.namespaceRPS" {
		t.Errorf("%+v", doc)
	}
}

// TestPromoteRestores: staging invalid after the edits, here a flow item over three lines
// whose removal leaves its closing brace, is spec.invalid, exit 4, with every file as it was.
func TestPromoteRestores(t *testing.T) {
	staging := strings.Replace(readFile(t, fixture, "environments/staging/cluster.yaml"),
		"  - { name: default, retention: 72h }\n",
		"  - { name: default, retention: 72h }\n  - { name: legacy,\n      retention: 24h\n    }\n", 1)
	root := fixtureCopy(t, map[string]string{"environments/staging/cluster.yaml": staging})
	_, err := run(t, root, "promote", "lab", "staging", "-y")
	var ue *term.UserError
	if !errors.As(err, &ue) || ue.Code != "spec.invalid" || term.ExitCode(err) != 4 {
		t.Errorf("err %v, exit %d", err, term.ExitCode(err))
	}
	if readFile(t, root, "environments/staging/cluster.yaml") != staging {
		t.Error("cluster.yaml not restored")
	}
	if _, err := os.Stat(filepath.Join(root, "environments/staging/overrides.yaml")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("overrides.yaml left behind: %v", err)
	}
}

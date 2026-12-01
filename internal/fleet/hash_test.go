package fleet

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/2SSK/tops/internal/term"
)

// copyFleet is a copy of the fixture fleet that a test may change, loaded as lab.
func copyFleet(t *testing.T) *Env {
	t.Helper()
	root := t.TempDir()
	if err := os.CopyFS(root, os.DirFS(fixture)); err != nil {
		t.Fatal(err)
	}
	env, err := Load(root, "lab")
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// put writes content to file, named relative to env's fleet root.
func put(t *testing.T, env *Env, file, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(env.Root, file), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func hash(t *testing.T, env *Env) string {
	t.Helper()
	sum, err := env.SpecSHA256()
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

// TestSpecSHA256: the hash is of the spec's files, not of where the fleet is or of files tops
// does not load.
func TestSpecSHA256(t *testing.T) {
	env := copyFleet(t)
	want := hash(t, env)
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(want) {
		t.Fatalf("hash = %q, want 64 hex digits", want)
	}
	if got := hash(t, copyFleet(t)); got != want {
		t.Errorf("the same spec elsewhere hashes to %s, want %s", got, want)
	}
	put(t, env, filepath.Join("base", "README.md"), "notes\n")
	if got := hash(t, env); got != want {
		t.Errorf("a file tops does not load changed the hash to %s", got)
	}
}

// TestSpecSHA256Changes: a change to any file tops loads changes the hash.
func TestSpecSHA256Changes(t *testing.T) {
	want := hash(t, copyFleet(t))
	tests := []struct {
		name   string
		change func(t *testing.T, env *Env)
	}{
		{"cluster.yaml", func(t *testing.T, env *Env) { put(t, env, env.File, "cluster: other\n") }},
		{"base/common.yaml", func(t *testing.T, env *Env) { put(t, env, filepath.Join("base", "common.yaml"), "") }},
		{"a role's base file", func(t *testing.T, env *Env) { put(t, env, filepath.Join("base", "frontend.yaml"), "# a note\n") }},
		{"overrides.yaml removed", func(t *testing.T, env *Env) {
			if err := os.Remove(filepath.Join(env.Root, "environments", "lab", "overrides.yaml")); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := copyFleet(t)
			tt.change(t, env)
			if got := hash(t, env); got == want {
				t.Errorf("hash unchanged after a change to %s", tt.name)
			}
		})
	}
}

func TestSpecSHA256Unreadable(t *testing.T) {
	env := copyFleet(t)
	overrides := filepath.Join(env.Root, "environments", "lab", "overrides.yaml")
	if err := os.Remove(overrides); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(overrides, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := env.SpecSHA256()
	var ue *term.UserError
	if !errors.As(err, &ue) || ue.Code != "spec.unreadable" || ue.What != "cannot read environments/lab/overrides.yaml" {
		t.Errorf("err = %v, want spec.unreadable for environments/lab/overrides.yaml", err)
	}
}

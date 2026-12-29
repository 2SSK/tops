//go:build e2e

package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// profileJSON is the part of pprof --json these tests read.
type profileJSON struct {
	Profile string `json:"profile"`
	Seconds int    `json:"seconds"`
	Path    string `json:"path"`
	Bytes   int64  `json:"bytes"`
}

// profileOf is the profile pprof wrote in dir for args, checked the way the plan verifies it:
// one file, of the size it reported, that go tool pprof reads.
func profileOf(t *testing.T, dir string, args ...string) (profileJSON, result) {
	t.Helper()
	r := topsIn(t, dir, fleetRoot(t), append([]string{"-e", "lab", "pprof", "--json"}, args...)...)
	if r.exit != 0 {
		t.Fatalf("pprof exit %d:\n%s", r.exit, r.stderr)
	}
	doc := decode[profileJSON](t, r)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || filepath.Join(dir, entries[0].Name()) != doc.Path {
		t.Fatalf("wrote %v (%v), want only %s", entries, err, doc.Path)
	}
	if info, err := os.Stat(doc.Path); err != nil || info.Size() != doc.Bytes || info.Size() == 0 {
		t.Errorf("%s: %v, %v bytes, reported %d", doc.Path, err, info, doc.Bytes)
	}
	out, err := exec.CommandContext(t.Context(), "go", "tool", "pprof", "-top", doc.Path).CombinedOutput() //nolint:gosec // the file pprof wrote
	if err != nil || !strings.Contains(string(out), "flat%") {
		t.Errorf("go tool pprof -top %s: %v\n%s", doc.Path, err, out)
	}
	return doc, r
}

// TestPprofHeap is the T5 acceptance row "Profile saved and readable": history's heap on
// vps-01, through the tunnel to its loopback port.
func TestPprofHeap(t *testing.T) {
	needCluster(t)
	if doc, _ := profileOf(t, t.TempDir(), "history", "--node", "vps-01", "heap"); doc.Profile != "heap" || doc.Seconds != 0 {
		t.Errorf("%+v", doc)
	}
}

// TestPprofCPU: a cpu profile says how long it samples before it starts, and takes that long.
func TestPprofCPU(t *testing.T) {
	needCluster(t)
	start := time.Now()
	doc, r := profileOf(t, t.TempDir(), "matching", "--node", "vps-03", "--seconds", "5")
	if took := time.Since(start); doc.Profile != "cpu" || doc.Seconds != 5 || took < 5*time.Second {
		t.Errorf("%+v in %s", doc, took)
	}
	if !strings.Contains(r.stderr, "cpu profile of matching on vps-03 for 5s") {
		t.Errorf("no notice before it started:\n%s", r.stderr)
	}
}

// TestPprofNotOnNode: a role the node does not run is a usage error naming what it runs, and
// writes nothing.
func TestPprofNotOnNode(t *testing.T) {
	dir := t.TempDir()
	r := topsIn(t, dir, fleetRoot(t), "-e", "lab", "pprof", "history", "--node", "vps-03", "heap")
	if entries, _ := os.ReadDir(dir); r.exit != 4 || !strings.Contains(r.stderr, "vps-03 does not run history") || !strings.Contains(r.stderr, "frontend, matching") || len(entries) != 0 {
		t.Errorf("exit %d, wrote %v:\n%s", r.exit, entries, r.stderr)
	}
}

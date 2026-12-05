package runlog

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/2SSK/tops/internal/secret"
)

func TestDir(t *testing.T) {
	env := map[string]string{"HOME": "/home/ssk"}
	if got := Dir(func(k string) string { return env[k] }); got != "/home/ssk/.local/state/tops/runs" {
		t.Errorf("without XDG_STATE_HOME: %s", got)
	}
	env["XDG_STATE_HOME"] = "/state"
	if got := Dir(func(k string) string { return env[k] }); got != "/state/tops/runs" {
		t.Errorf("with XDG_STATE_HOME: %s", got)
	}
}

const runID = "r-20261129T101500Z-9c1e"

// records is every record in run's log file, decoded.
func records(t *testing.T, dir string) []map[string]any {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, runID+".jsonl")) //nolint:gosec // the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var recs []map[string]any
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var r map[string]any
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("%s: %v", sc.Text(), err)
		}
		recs = append(recs, r)
	}
	return recs
}

// has fails the test when rec lacks one of want's fields, or has another value there.
func has(t *testing.T, rec, want map[string]any) {
	t.Helper()
	for k, v := range want {
		if rec[k] != v {
			t.Errorf("%s = %v, want %v, in %v", k, rec[k], v, rec)
		}
	}
}

// TestOpen: every record names the run, env, cluster and command; a step adds where, what,
// how long and how it ended; a secret is ***; times are UTC. Path is the file.
func TestOpen(t *testing.T) {
	local := time.Local
	time.Local = time.FixedZone("IST", 5*3600+1800) // the operator's zone, not UTC
	defer func() { time.Local = local }()
	dir := t.TempDir()
	r, err := Open(dir, runID, "lab", "tops-e2e", "bootstrap", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Debug("connect", "password", secret.New("hunter2"))
	r.Step("vps-01", "history", "start", "ok", "", 1500*time.Millisecond)
	r.Step("vps-02", "", "stage", "failed", "checksum mismatch", 20*time.Millisecond)
	r.Step("vps-03", "matching", "start", "skipped", "", 0)
	if r.Path() != filepath.Join(dir, runID+".jsonl") {
		t.Errorf("Path() = %s", r.Path())
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	recs := records(t, dir)
	if len(recs) != 4 {
		t.Fatalf("%d records, want 4", len(recs))
	}
	for _, rec := range recs {
		has(t, rec, map[string]any{"run_id": runID, "env": "lab", "cluster": "tops-e2e", "command": "bootstrap"})
		if at, _ := rec["time"].(string); !strings.HasSuffix(at, "Z") {
			t.Errorf("time %q, want UTC", at)
		}
	}
	has(t, recs[0], map[string]any{"level": "DEBUG", "password": "***"})
	has(t, recs[1], map[string]any{"level": "INFO", "msg": "step", "node": "vps-01", "role": "history", "action": "start", "duration_ms": 1500.0, "result": "ok"})
	has(t, recs[2], map[string]any{"level": "ERROR", "node": "vps-02", "action": "stage", "duration_ms": 20.0, "result": "failed", "error": "checksum mismatch"})
	has(t, recs[3], map[string]any{"level": "INFO", "node": "vps-03", "action": "start", "result": "skipped"})
	if _, ok := recs[3]["error"]; ok {
		t.Errorf("a skipped step has an error: %v", recs[3])
	}
}

// TestOpenModes: the log is 0600 in a 0700 directory it creates: it names nodes and commands.
func TestOpenModes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tops", "runs")
	r, err := Open(dir, runID, "lab", "tops-e2e", "bootstrap", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	for path, want := range map[string]os.FileMode{dir: 0o700 | os.ModeDir, filepath.Join(dir, runID+".jsonl"): 0o600} {
		if fi, err := os.Stat(path); err != nil {
			t.Error(err)
		} else if fi.Mode() != want {
			t.Errorf("%s: %v; want %v", path, fi.Mode(), want)
		}
	}
}

// TestOpenTwice: a run id is a run's own; a second log of it is a bug.
func TestOpenTwice(t *testing.T) {
	dir := t.TempDir()
	r, err := Open(dir, runID, "lab", "tops-e2e", "bootstrap", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if _, err := Open(dir, runID, "lab", "tops-e2e", "bootstrap", nil); err == nil {
		t.Error("a second log of the same run opened")
	}
}

// TestDebug: --debug gets each record as text too, the file still gets JSON.
func TestDebug(t *testing.T) {
	dir := t.TempDir()
	var stderr bytes.Buffer
	r, err := Open(dir, runID, "lab", "tops-e2e", "bootstrap", &stderr)
	if err != nil {
		t.Fatal(err)
	}
	r.Step("vps-01", "frontend", "write", "ok", "", time.Second)
	_ = r.Close()
	if !strings.Contains(stderr.String(), "msg=step run_id="+runID+" env=lab cluster=tops-e2e command=bootstrap node=vps-01") {
		t.Errorf("stderr = %q", stderr.String())
	}
	if len(records(t, dir)) != 1 {
		t.Error("the file lost its record to stderr")
	}
}

// fill writes n run logs named older than runID, and one other file.
func fill(t *testing.T, dir string, n int) {
	t.Helper()
	for i := range n {
		name := fmt.Sprintf("r-20261028T%06dZ-0000.jsonl", i)
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func logs(t *testing.T, dir string) []string {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for i, n := range names {
		names[i] = filepath.Base(n)
	}
	return names
}

// TestPrune: the newest 100 stay, the run's own among them; the oldest go; other files stay.
func TestPrune(t *testing.T) {
	dir := t.TempDir()
	fill(t, dir, 105)
	r, err := Open(dir, runID, "lab", "tops-e2e", "bootstrap", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	got := logs(t, dir)
	if len(got) != 100 || got[0] != "r-20261028T000006Z-0000.jsonl" || !slices.Contains(got, runID+".jsonl") {
		t.Errorf("%d logs from %s, want 100 from the 7th oldest, with the run's own", len(got), got[0])
	}
	if _, err := os.Stat(filepath.Join(dir, "notes.txt")); err != nil {
		t.Error("prune removed a file that is not a run log")
	}
}

// TestPruneKeepsOwn: a run whose id sorts oldest (its clock was behind) keeps its own log.
func TestPruneKeepsOwn(t *testing.T) {
	dir := t.TempDir()
	for i := range 100 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("r-20261201T%06dZ-0000.jsonl", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r, err := Open(dir, runID, "lab", "tops-e2e", "bootstrap", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	if got := logs(t, dir); len(got) != 101 || got[0] != runID+".jsonl" {
		t.Errorf("%d logs from %s, want 101 with the run's own first", len(got), got[0])
	}
}

// TestOpenFails: a directory that cannot be made, or read for pruning, is an error.
func TestOpenFails(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(filepath.Join(file, "runs"), runID, "lab", "tops-e2e", "bootstrap", nil); err == nil {
		t.Error("a log under a file opened")
	}
}

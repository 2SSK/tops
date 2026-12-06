//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The T3 acceptance (implementation plan "T3 acceptance"). These run after the T2 tests, which
// need the lab bare: go test runs a package's tests file by file, in the order of the names.

// bootstrapped says TestBootstrapFreshLab left a running cluster, also when it failed for
// taking too long: the tests after it need one, and without it they would only repeat its
// failure.
var bootstrapped bool

// needCluster skips t when the fresh bootstrap left no cluster.
func needCluster(t *testing.T) {
	t.Helper()
	if !bootstrapped {
		t.Skip("no cluster: TestBootstrapFreshLab left none")
	}
}

// rolloutJSON is the Rollout of a command that changes the cluster.
type rolloutJSON struct {
	ApplyID string `json:"applyId"`
	Result  string `json:"result"`
	Steps   []struct {
		Node       string `json:"node"`
		Role       string `json:"role"`
		Action     string `json:"action"`
		DurationMs int64  `json:"durationMs"`
		Result     string `json:"result"`
		Error      string `json:"error"`
	} `json:"steps"`
	Error *struct {
		Code string `json:"code"`
		What string `json:"what"`
		Why  string `json:"why"`
	} `json:"error"`
}

// steps is doc's steps, one per line with how long each took, for a failure message.
func (doc rolloutJSON) steps() string {
	var b strings.Builder
	for _, s := range doc.Steps {
		took := time.Duration(s.DurationMs) * time.Millisecond
		fmt.Fprintf(&b, "%s %s %s: %s %s %s\n", s.Node, s.Role, s.Action, s.Result, took.Round(time.Second), s.Error)
	}
	return b.String()
}

// TestBootstrapFreshLab is "Fresh lab to healthy, < 5 min": bootstrap -y on the reset lab
// exits 0 within 5 minutes with every step ok, and leaves one active unit per role.
func TestBootstrapFreshLab(t *testing.T) {
	start := time.Now()
	r := tops(t, fleetRoot(t), "-e", "lab", "bootstrap", "-y", "--json")
	took := time.Since(start)
	doc := decode[rolloutJSON](t, r)
	if r.exit != 0 || doc.Result != "ok" {
		t.Fatalf("exit %d, result %q, error %+v\nsteps:\n%s\nstderr:\n%s", r.exit, doc.Result, doc.Error, doc.steps(), r.stderr)
	}
	for node, roles := range labRoles {
		active := strings.TrimSpace(onNode(t, node, `systemctl list-units --state=active --no-legend "temporal@*" | wc -l`))
		if active != fmt.Sprint(len(roles)) {
			t.Errorf("%s: %s active temporal@ units, want %d", node, active, len(roles))
		}
	}
	bootstrapped = !t.Failed()
	t.Logf("bootstrap took %s; steps:\n%s", took.Round(time.Second), doc.steps()) // where a lab's time goes
	if took > 5*time.Minute {
		t.Errorf("bootstrap took %s, want under 5m", took.Round(time.Second))
	}
	for _, s := range doc.Steps {
		if s.Result != "ok" {
			t.Errorf("%s %s %s: %s, want ok on a fresh lab", s.Node, s.Role, s.Action, s.Result)
		}
	}
}

// TestBootstrapSecondPlanClean is "Second plan clean": what bootstrap wrote is what plan
// renders, and every role runs: nothing to do, exit 0.
func TestBootstrapSecondPlanClean(t *testing.T) {
	needCluster(t)
	if r := tops(t, fleetRoot(t), "-e", "lab", "plan"); r.exit != 0 {
		t.Errorf("plan exit %d, want 0\n%s%s", r.exit, r.stdout, r.stderr)
	}
}

// TestBootstrapAgain: a second bootstrap resumes the cluster the store names and starts
// nothing: every start is skipped, and it still exits 0.
func TestBootstrapAgain(t *testing.T) {
	needCluster(t)
	r := tops(t, fleetRoot(t), "-e", "lab", "bootstrap", "-y", "--json")
	doc := decode[rolloutJSON](t, r)
	if r.exit != 0 || doc.Result != "ok" {
		t.Fatalf("exit %d, result %q, error %+v\nsteps:\n%s", r.exit, doc.Result, doc.Error, doc.steps())
	}
	for _, s := range doc.Steps {
		if s.Action == "start" && s.Result != "skipped" {
			t.Errorf("%s %s start: %s, want skipped: an earlier run started it", s.Node, s.Role, s.Result)
		}
	}
}

// TestBootstrapReaderGone: a reader that leaves once the run started (tops … | head) does not
// stop it. tops is not killed by SIGPIPE, the run ends, it exits 0 and its run log says ok.
func TestBootstrapReaderGone(t *testing.T) {
	needCluster(t)
	stdout, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	cmd := exec.CommandContext(t.Context(), *topsBin, "-e", "lab", "bootstrap", "-y") //nolint:gosec // the binary under test
	cmd.Env, cmd.Stdout = topsEnv(fleetRoot(t), state), w
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = w.Close() // tops has its own copy
	readUntil(stdout, "bootstrap ")
	_ = stdout.Close() // the run has started: leave
	if err := cmd.Wait(); err != nil {
		t.Fatalf("tops: %v, want exit 0\n%s", err, stderr.String())
	}
	if end := lastRecord(t, state); end["msg"] != "end" || end["result"] != "ok" {
		t.Errorf("the run log ends with %v, want the end, ok", end)
	}
}

// readUntil reads r until a line that starts with prefix, or its end.
func readUntil(r io.Reader, prefix string) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), prefix) {
			return
		}
	}
}

// lastRecord is the last record of the one run log under state.
func lastRecord(t *testing.T, state string) map[string]any {
	t.Helper()
	logs, err := filepath.Glob(filepath.Join(state, "tops", "runs", "*.jsonl"))
	if err != nil || len(logs) != 1 {
		t.Fatalf("run logs %v (%v), want one", logs, err)
	}
	data, err := os.ReadFile(logs[0]) //nolint:gosec // the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &rec); err != nil {
		t.Fatalf("%s: %v", lines[len(lines)-1], err)
	}
	return rec
}

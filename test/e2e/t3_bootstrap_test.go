//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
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
	checkActive(t)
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

// TestBootstrapResumes is "Bootstrap resumes": with matching and worker stopped everywhere, as
// a run killed after the history stage leaves them, a bootstrap is killed (SIGTERM) once it
// started matching on vps-01. It stops, exit 130, and leaves the lock free: the next run
// exits 0, starts only what is not active, and leaves every role running.
func TestBootstrapResumes(t *testing.T) {
	needCluster(t)
	for node, roles := range labRoles {
		onNode(t, node, "systemctl stop "+strings.Join(units(roles, "matching", "worker"), " "))
	}
	root := fleetRoot(t)
	killAfter(t, root, regexp.MustCompile(`vps-01\s+matching\s+start`))
	r := tops(t, root, "-e", "lab", "bootstrap", "-y", "--json")
	doc := decode[rolloutJSON](t, r)
	if r.exit != 0 || doc.Result != "ok" {
		t.Fatalf("exit %d, result %q, error %+v\nsteps:\n%s", r.exit, doc.Result, doc.Error, doc.steps())
	}
	started := 0
	for _, s := range doc.Steps {
		if s.Action != "start" {
			continue
		}
		if wasActive(s.Node, s.Role) != (s.Result == "skipped") {
			t.Errorf("%s %s start: %s; it was active: %v", s.Node, s.Role, s.Result, wasActive(s.Node, s.Role))
		}
		if s.Result == "ok" {
			started++
		}
	}
	if started != 4 { // matching on vps-02 and vps-03, worker on vps-01 and vps-02
		t.Errorf("%d roles started, want 4\n%s", started, doc.steps())
	}
	checkActive(t)
}

// wasActive says the role ran on node when the killed run stopped: every frontend and
// history, and matching on vps-01, which it started.
func wasActive(node, role string) bool {
	return role == "frontend" || role == "history" || node == "vps-01" && role == "matching"
}

// killAfter starts bootstrap -y on the fleet at root and kills it (SIGTERM) once it wrote a
// line that re matches: it must exit 130, interrupted.
func killAfter(t *testing.T, root string, re *regexp.Regexp) {
	t.Helper()
	cmd, stdout := startTops(t, root, "-e", "lab", "bootstrap", "-y")
	readUntilMatch(stdout, re)
	go func() { _, _ = io.Copy(io.Discard, stdout) }() // tops may write more before it stops
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 130 {
		t.Fatalf("killed bootstrap: %v, want exit 130", err)
	}
}

// checkActive wants one active temporal@ unit per role of each node.
func checkActive(t *testing.T) {
	t.Helper()
	for node, roles := range labRoles {
		if active := strings.TrimSpace(onNode(t, node, `systemctl list-units --state=active --no-legend "temporal@*" | wc -l`)); active != fmt.Sprint(len(roles)) {
			t.Errorf("%s: %s active temporal@ units, want %d", node, active, len(roles))
		}
	}
}

// TestLockRefusesSecond is "Lock refuses a second run": while one bootstrap runs, a second
// exits 3 with lock.held and changes nothing; the first still ends well.
func TestLockRefusesSecond(t *testing.T) {
	needCluster(t)
	root := fleetRoot(t)
	first, stdout := startTops(t, root, "-e", "lab", "bootstrap", "-y")
	readUntil(stdout, "bootstrap ") // the run started, under the lock
	go func() { _, _ = io.Copy(io.Discard, stdout) }()
	r := tops(t, root, "-e", "lab", "bootstrap", "-y", "--json")
	doc := decode[rolloutJSON](t, r)
	if r.exit != 3 || doc.Result != "refused" || doc.Error == nil || doc.Error.Code != "lock.held" || len(doc.Steps) != 0 {
		t.Errorf("second: exit %d, result %q, error %+v, %d steps; want 3, refused, lock.held, none", r.exit, doc.Result, doc.Error, len(doc.Steps))
	}
	if err := first.Wait(); err != nil {
		t.Errorf("first: %v, want exit 0", err)
	}
}

// startTops starts the binary under test on the fleet at root and gives its stdout to read;
// stderr goes to the test's log when it fails. Wait for it.
func startTops(t *testing.T, root string, args ...string) (*exec.Cmd, io.ReadCloser) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), *topsBin, args...) //nolint:gosec // the binary under test
	cmd.Env = topsEnv(root, t.TempDir())
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("tops %s stderr:\n%s", strings.Join(args, " "), stderr.String())
		}
	})
	return cmd, stdout
}

// units is the temporal@ units of roles that are among only.
func units(roles []string, only ...string) []string {
	var out []string
	for _, r := range roles {
		if slices.Contains(only, r) {
			out = append(out, "temporal@"+r)
		}
	}
	return out
}

// readUntilMatch reads r until a line that re matches, or its end.
func readUntilMatch(r io.Reader, re *regexp.Regexp) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		if re.MatchString(sc.Text()) {
			return
		}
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

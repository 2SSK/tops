//go:build e2e

package e2e

import (
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// applied runs apply -y on the fleet at root, which must go well, and returns its Rollout.
func applied(t *testing.T, root string) rolloutJSON {
	t.Helper()
	r := tops(t, root, "-e", "lab", "apply", "-y", "--json")
	doc := decode[rolloutJSON](t, r)
	if r.exit != 0 {
		t.Fatalf("exit %d, result %q, error %+v\nsteps:\n%s\nstderr:\n%s", r.exit, doc.Result, doc.Error, doc.steps(), r.stderr)
	}
	return doc
}

// stepsOf is the steps of doc whose action is action, each as "<node> <role>".
func stepsOf(doc rolloutJSON, action string) []string {
	var out []string
	for _, s := range doc.Steps {
		if s.Action == action {
			out = append(out, strings.TrimSpace(s.Node+" "+s.Role))
		}
	}
	return out
}

// labBack applies the lab's own fleet, as the tests found it. Defer it: by a test's
// cleanup, its context, and so tops, is already canceled.
func labBack(t *testing.T) {
	t.Helper()
	applied(t, fleetRoot(t))
}

// changeAndBack applies the fleet with file's old replaced, checks that a second apply has
// nothing to do, and puts the lab back as it was. It returns the first apply's Rollout.
func changeAndBack(t *testing.T, file, old, replacement string) rolloutJSON {
	t.Helper()
	root := fleetRoot(t)
	edit(t, filepath.Join(root, file), old, replacement)
	doc := applied(t, root)
	if again := applied(t, root); again.Result != "nothing" || len(again.Steps) != 0 {
		t.Errorf("second apply: result %q, steps:\n%s\nwant nothing to do", again.Result, again.steps())
	}
	labBack(t)
	return doc
}

// TestApplyHotKey is "Hot key, no restart": a hot frontend key is written on every frontend
// node and no role restarts.
func TestApplyHotKey(t *testing.T) {
	needCluster(t)
	doc := changeAndBack(t, "environments/lab/overrides.yaml", "frontend.namespaceRPS:", "frontend.shutdownDrainDuration:\n  - value: 2s\nfrontend.namespaceRPS:")
	if got := stepsOf(doc, "restart"); len(got) != 0 {
		t.Errorf("restarted %q, want none", got)
	}
	if got := slices.Sorted(slices.Values(stepsOf(doc, "hot"))); !slices.Equal(got, []string{"vps-01", "vps-02", "vps-03"}) {
		t.Errorf("hot on %q, want every frontend node", got)
	}
}

// TestApplyRestartKey is "Restart key restarts each reader once, in order": history reads
// the key, and only the two history nodes restart, one after the other.
func TestApplyRestartKey(t *testing.T) {
	needCluster(t)
	doc := changeAndBack(t, "base/history.yaml", "history.cacheTTL:\n  - value: 1h", "history.cacheTTL:\n  - value: 2h")
	if got := stepsOf(doc, "restart"); !slices.Equal(got, []string{"vps-01 history", "vps-02 history"}) {
		t.Errorf("restarted %q, want history on vps-01, then vps-02", got)
	}
	t.Logf("steps:\n%s", doc.steps())
}

// TestRestartHistory: restart history goes through the history nodes one at a time, each
// between its gates, and writes nothing.
func TestRestartHistory(t *testing.T) {
	needCluster(t)
	r := tops(t, fleetRoot(t), "-e", "lab", "restart", "history", "-y", "--json")
	doc := decode[rolloutJSON](t, r)
	if r.exit != 0 || doc.Result != "ok" {
		t.Fatalf("exit %d, result %q, error %+v\nsteps:\n%s", r.exit, doc.Result, doc.Error, doc.steps())
	}
	if got := stepsOf(doc, "restart"); !slices.Equal(got, []string{"vps-01 history", "vps-02 history"}) {
		t.Errorf("restarted %q, want history on vps-01, then vps-02", got)
	}
	if got := stepsOf(doc, "write"); len(got) != 0 {
		t.Errorf("wrote on %q, want nothing", got)
	}
}

// restartKey is the base change that restarts history on vps-01, then vps-02.
var restartKey = [3]string{"base/history.yaml", "history.cacheTTL:\n  - value: 1h", "history.cacheTTL:\n  - value: 2h"}

// rolling starts command -y on the fleet at root, with restartKey applied to it, and returns
// once the run started under the lock, with the rest of its stdout to read. Put the lab back
// with labBack.
func rolling(t *testing.T, root string, command ...string) (*exec.Cmd, io.ReadCloser) {
	t.Helper()
	edit(t, filepath.Join(root, restartKey[0]), restartKey[1], restartKey[2])
	cmd, stdout := startTops(t, root, append([]string{"-e", "lab"}, append(command, "-y")...)...)
	readUntilMatch(stdout, regexp.MustCompile(`^`+command[0]+` \d{8}T\d{6}Z-`))
	return cmd, stdout
}

// TestApplyStopsWhenNodeDies is "Killing a node stops the rollout": vps-02 is killed as
// history restarts on vps-01. The apply stops at its first step on vps-02 that fails, exit 1,
// and vps-02 keeps its files as they were.
func TestApplyStopsWhenNodeDies(t *testing.T) {
	needCluster(t)
	defer labBack(t)
	root := fleetRoot(t)
	cmd, stdout := rolling(t, root, "apply")
	readUntilMatch(stdout, regexp.MustCompile(`vps-01\s+history\s+gate`))
	container(t, "kill", "vps-02")
	killed := time.Now()
	defer revive(t, killed) // before the lab is put back
	rest, _ := io.ReadAll(stdout)
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Errorf("apply: %v, want exit 1\n%s", err, rest)
	}
	if touched := regexp.MustCompile(`✓ vps-02\s+history\s+(write|restart)`).Find(rest); touched != nil {
		t.Errorf("%s, want vps-02 untouched:\n%s", touched, rest)
	}
	revive(t, killed)
	if ttl := onNode(t, "vps-02", "grep -A1 history.cacheTTL /etc/temporal/dynamicconfig-history.yaml"); !strings.Contains(ttl, "value: 1h") {
		t.Errorf("vps-02 has %q, want the 1h it had", ttl)
	}
	t.Logf("after the kill:\n%s", rest)
}

// revive starts vps-02 again, waits until the lab is healthy, then until the lease the
// killed run left on vps-02 expired: 2 min after its last renewal, at most killed.
func revive(t *testing.T, killed time.Time) {
	t.Helper()
	container(t, "start", "vps-02")
	waitHealthy(t, fleetRoot(t))
	time.Sleep(time.Until(killed.Add(2*time.Minute + 5*time.Second)))
}

// TestApplyLockHeld is "Lock refuses a second run" for apply: while one apply restarts
// history, a second exits 3 with lock.held and changes nothing; the first still ends well.
func TestApplyLockHeld(t *testing.T) {
	needCluster(t)
	defer labBack(t)
	root := fleetRoot(t)
	first, stdout := rolling(t, root, "apply")
	go func() { _, _ = io.Copy(io.Discard, stdout) }()
	r := tops(t, root, "-e", "lab", "apply", "-y", "--json")
	doc := decode[rolloutJSON](t, r)
	if r.exit != 3 || doc.Result != "refused" || doc.Error == nil || doc.Error.Code != "lock.held" || len(doc.Steps) != 0 {
		t.Errorf("second: exit %d, result %q, error %+v, %d steps; want 3, refused, lock.held, none", r.exit, doc.Result, doc.Error, len(doc.Steps))
	}
	if err := first.Wait(); err != nil {
		t.Errorf("first: %v, want exit 0", err)
	}
}

// TestApplyLockLost is the fencing half of "Lock": once the lease of a run expired on a node,
// as when it stopped renewing, its next renewal or write there is refused, and it stops with
// lock.lost, exit 1. vps-02 is the one: the run must still write there.
func TestApplyLockLost(t *testing.T) {
	needCluster(t)
	defer labBack(t)
	root := fleetRoot(t)
	cmd, stdout := rolling(t, root, "apply")
	onNode(t, "vps-02", `sed -i "s/\"renewedAt\":\"[^\"]*\"/\"renewedAt\":\"2000-01-01T00:00:00Z\"/" /var/lib/tops/lock`)
	rest, _ := io.ReadAll(stdout)
	err := cmd.Wait()
	var exit *exec.ExitError
	if stderr := fmt.Sprint(cmd.Stderr); !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(stderr, "(code: lock.lost") {
		t.Errorf("apply: %v, want exit 1, lock.lost\n%s%s", err, rest, stderr) // cmd.Stderr is startTops' buffer
	}
	waitHealthy(t, root)
}

//go:build e2e

package e2e

import (
	"bufio"
	"encoding/json"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestLogsMerged is T5.2's check: the newest 50 lines of history on each node come from both
// nodes that run it, merged oldest first.
func TestLogsMerged(t *testing.T) {
	needCluster(t)
	r := tops(t, fleetRoot(t), "-e", "lab", "logs", "--role", "history", "-n", "50")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")[2:] // after the header
	var nodes, times []string
	for _, l := range lines {
		f := strings.Fields(l)
		times, nodes = append(times, f[0]+" "+f[1]), append(nodes, f[2])
	}
	slices.Sort(nodes)
	if r.exit != 0 || len(lines) != 100 || !slices.Equal(slices.Compact(nodes), []string{"vps-01", "vps-02"}) || !slices.IsSorted(times) {
		t.Errorf("exit %d, %d lines, nodes %q, sorted %v", r.exit, len(lines), slices.Compact(nodes), slices.IsSorted(times))
	}
}

// TestLogsRaw: --raw is valid NDJSON, one entry per line, every node in it.
func TestLogsRaw(t *testing.T) {
	needCluster(t)
	r := tops(t, fleetRoot(t), "-e", "lab", "logs", "-n", "20", "--raw")
	nodes := map[string]bool{}
	for line := range strings.Lines(r.stdout) {
		var e struct {
			Node string `json:"node"`
			Unit string `json:"unit"`
			Raw  string `json:"raw"`
		}
		if err := json.Unmarshal([]byte(line), &e); err != nil || e.Unit == "" {
			t.Fatalf("%v: %s", err, line)
		}
		nodes[e.Node] = true
	}
	if r.exit != 0 || len(nodes) != 3 {
		t.Errorf("exit %d, nodes %v", r.exit, nodes)
	}
}

// TestLogsFollow: logs -f across the three nodes prints what a restart of vps-01's worker logs
// as it logs it, and Ctrl-C ends it with exit 0, no journalctl left on any node.
func TestLogsFollow(t *testing.T) {
	needCluster(t)
	root := fleetRoot(t)
	cmd, stdout := startTops(t, root, "-e", "lab", "logs", "-f", "-n", "1")
	lines := make(chan string)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()
	if r := tops(t, root, "-e", "lab", "restart", "worker", "--node", "vps-01", "-y"); r.exit != 0 {
		t.Fatalf("restart exit %d:\n%s%s", r.exit, r.stdout, r.stderr)
	}
	waitForLine(t, lines, "vps-01", "Started temporal@worker.service")
	interrupt(t, cmd, lines)
	for _, n := range []string{"vps-01", "vps-02", "vps-03"} {
		if got := strings.TrimSpace(onNode(t, n, "pgrep -c journalctl || true")); got != "0" {
			t.Errorf("%s: %s journalctl left", n, got)
		}
	}
}

// waitForLine reads lines until one has every part, for a minute at most.
func waitForLine(t *testing.T, lines <-chan string, parts ...string) {
	t.Helper()
	deadline := time.After(time.Minute)
	for {
		select {
		case l := <-lines:
			if !slices.ContainsFunc(parts, func(p string) bool { return !strings.Contains(l, p) }) {
				return
			}
		case <-deadline:
			t.Fatalf("no line with %q within a minute", parts)
		}
	}
}

// interrupt is Ctrl-C to cmd: it must end with exit 0 within 15 s, lines drained meanwhile.
func interrupt(t *testing.T, cmd *exec.Cmd, lines <-chan string) {
	t.Helper()
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	go func() {
		for range lines {
		}
	}()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("after Ctrl-C: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("it did not end within 15s of Ctrl-C")
	}
}

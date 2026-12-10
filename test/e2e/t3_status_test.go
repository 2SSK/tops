//go:build e2e

package e2e

import (
	"os/exec"
	"strings"
	"testing"
	"time"
)

// statusJSON is the part of status --json these tests read.
type statusJSON struct {
	Healthy  bool `json:"healthy"`
	Problems []struct {
		What string `json:"what"`
		Next string `json:"next"`
	} `json:"problems"`
	Temporal *struct {
		Shards struct {
			Owned int `json:"owned"`
		} `json:"shards"`
		Rings map[string]struct {
			Members []string `json:"members"`
		} `json:"rings"`
	} `json:"temporal"`
}

// TestStatusHealthy is "Fresh lab to healthy" and "Rings per role match the spec": after
// bootstrap, status is healthy, every shard owned, and each ring has its spec's members.
func TestStatusHealthy(t *testing.T) {
	needCluster(t)
	r := tops(t, fleetRoot(t), "-e", "lab", "status", "--json")
	doc := decode[statusJSON](t, r)
	if r.exit != 0 || !doc.Healthy || doc.Temporal == nil {
		t.Fatalf("exit %d, healthy %v, problems %+v", r.exit, doc.Healthy, doc.Problems)
	}
	if doc.Temporal.Shards.Owned != 512 || len(doc.Temporal.Rings["history"].Members) != 2 || len(doc.Temporal.Rings["matching"].Members) != 3 {
		t.Errorf("owned %d, rings %+v; want 512, history 2, matching 3", doc.Temporal.Shards.Owned, doc.Temporal.Rings)
	}
}

// TestStatusRoleDown: with history stopped on vps-02, status exits 5 and names it first, with
// the journal to read; once it runs again, status is healthy again.
func TestStatusRoleDown(t *testing.T) {
	needCluster(t)
	root := fleetRoot(t)
	onNode(t, "vps-02", "systemctl stop temporal@history")
	r := tops(t, root, "-e", "lab", "status")
	onNode(t, "vps-02", "systemctl start temporal@history")
	if r.exit != 5 || !strings.Contains(r.stdout, "unhealthy: history on vps-02 is inactive") || !strings.Contains(r.stdout, "next: journalctl -u temporal@history on vps-02") {
		t.Errorf("exit %d, want 5 naming history on vps-02:\n%s%s", r.exit, r.stdout, r.stderr)
	}
	waitHealthy(t, root)
}

// TestStatusNodeDown is "Status exits 5 with a node down": with vps-02's container stopped,
// status still reads the rest, names vps-02 unreachable first and exits 5; once it runs
// again, its roles start with it and status is healthy again.
func TestStatusNodeDown(t *testing.T) {
	needCluster(t)
	root := fleetRoot(t)
	container(t, "stop", "vps-02")
	r := tops(t, root, "-e", "lab", "status")
	container(t, "start", "vps-02")
	if r.exit != 5 || !strings.Contains(r.stdout, "unhealthy: vps-02 is unreachable") || !strings.Contains(r.stdout, "✓ vps-01  history") {
		t.Errorf("exit %d, want 5 naming vps-02 and vps-01's history fine:\n%s%s", r.exit, r.stdout, r.stderr)
	}
	waitHealthy(t, root)
}

// container stops or starts one of the lab's containers.
func container(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.CommandContext(t.Context(), "docker", args...).CombinedOutput(); err != nil { //nolint:gosec // fixed lab commands
		t.Fatalf("docker %s: %v: %s", strings.Join(args, " "), err, out)
	}
}

// waitHealthy waits, up to two minutes, until status is healthy: history takes its shards back.
func waitHealthy(t *testing.T, root string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		r := tops(t, root, "-e", "lab", "status")
		if r.exit == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("not healthy after 2m:\n%s", r.stdout)
		}
		time.Sleep(5 * time.Second)
	}
}

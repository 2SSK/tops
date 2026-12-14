//go:build e2e

package e2e

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The T4 acceptance (implementation plan "T4 acceptance").

// otherStore is an empty PostgreSQL the test starts on the lab's network, as an operator
// would bring up a new store: same user, same password, its own address.
const otherStore = "10.80.0.22"

// startOtherStore runs postgres:17.11 at otherStore until the test ends, and waits until it
// takes TCP connections: the image's first boot runs a socket-only server, then restarts.
// Its max_connections is vps-pg's, so the DB budget passes and only the identity is checked.
func startOtherStore(t *testing.T, root string) {
	t.Helper()
	name := "tops-e2e-other-store"
	run := exec.CommandContext(t.Context(), "docker", "run", "--detach", "--rm", "--name", name, //nolint:gosec // fixed arguments
		"--network", "vpslab", "--ip", otherStore, "--memory", "512m", "--cpus", "1",
		"--env", "POSTGRES_USER=temporal", "--env", "POSTGRES_PASSWORD",
		"postgres:17.11", "postgres", "-c", "max_connections=300")
	run.Env = append(os.Environ(), "POSTGRES_PASSWORD="+labPassword(t, root))
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("docker run %s: %v: %s", name, err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "--force", name).Run() }) //nolint:noctx // t.Context is done by then
	deadline := time.Now().Add(60 * time.Second)
	for exec.CommandContext(t.Context(), "docker", "exec", name, "pg_isready", "-h", "127.0.0.1", "-U", "temporal").Run() != nil { //nolint:gosec // fixed arguments
		if time.Now().After(deadline) {
			t.Fatalf("%s not ready after 60s", name)
		}
		time.Sleep(time.Second)
	}
}

// labPassword is TOPS_PG_PASSWORD from the fleet's secrets.env. It goes to docker through
// the environment, never on a command line.
func labPassword(t *testing.T, root string) string {
	t.Helper()
	f, err := os.Open(filepath.Join(root, "environments", "lab", "secrets.env")) //nolint:gosec // the test's own fleet
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	s := bufio.NewScanner(f)
	for s.Scan() {
		if v, ok := strings.CutPrefix(s.Text(), "TOPS_PG_PASSWORD="); ok {
			return v
		}
	}
	t.Fatal("no TOPS_PG_PASSWORD in secrets.env")
	return ""
}

// TestPlanStoreIdentity is "Store identity": a spec whose postgres.host reaches a store that
// does not hold the running cluster is refused before anything changes, exit 3.
func TestPlanStoreIdentity(t *testing.T) {
	needCluster(t)
	root := fleetRoot(t)
	startOtherStore(t, root)
	edit(t, filepath.Join(root, "environments", "lab", "cluster.yaml"), "host: 10.80.0.20", "host: "+otherStore)
	r := tops(t, root, "-e", "lab", "plan", "--json")
	doc := decode[planJSON](t, r)
	if r.exit != 3 || len(doc.Refusals) != 1 || doc.Refusals[0].Code != "refused.store_identity" {
		t.Errorf("exit %d, refusals %+v, want 3 and refused.store_identity\nstderr: %s", r.exit, doc.Refusals, r.stderr)
	}
}

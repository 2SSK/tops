//go:build e2e

package e2e

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// auditJSON is the part of audit --json these tests read.
type auditJSON struct {
	Verdict string `json:"verdict"`
	Closest string `json:"closest"`
	Layers  []struct {
		Name  string `json:"name"`
		Level string `json:"level"`
	} `json:"layers"`
}

// underLoad runs omes at rate workflows/s against vps-01's frontend, as
// internal/audit/testdata/README.md does, and is tops audit's document 75 s in.
func underLoad(t *testing.T, rate int) auditJSON {
	t.Helper()
	omes := filepath.Join(*repoDir, ".cache", "omes")
	if _, err := os.Stat(omes); err != nil {
		t.Skipf("no omes at %s (T2.1b clones it): %v", omes, err)
	}
	omesReady(t)
	load := exec.CommandContext(t.Context(), "go", "-C", omes, "run", "./cmd/omes", "run-scenario-with-worker", //nolint:gosec // fixed arguments
		"--scenario", "workflow_with_single_noop_activity", "--language", "go",
		"--run-id", "e2e-audit-"+strconv.Itoa(rate)+"-"+strconv.FormatInt(time.Now().Unix(), 10),
		"--server-address", "10.80.0.11:7233", "--namespace", "default",
		"--duration", "2m", "--max-iterations-per-second", strconv.Itoa(rate), "--max-concurrent", "200")
	var out bytes.Buffer
	load.Stdout, load.Stderr = &out, &out
	if err := load.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := load.Wait(); err != nil {
			b := out.Bytes()
			t.Errorf("omes at %d/s: %v; the end of its output:\n%s", rate, err, b[max(0, len(b)-4096):])
		}
	}()
	time.Sleep(75 * time.Second)
	r := tops(t, fleetRoot(t), "-e", "lab", "audit", "--json")
	if r.exit != 0 {
		t.Fatalf("audit exit %d:\n%s", r.exit, r.stderr)
	}
	return decode[auditJSON](t, r)
}

// TestAuditIdle: the idle lab, before the runs below load it, is a report of five layers, none
// failing, exit 0.
func TestAuditIdle(t *testing.T) {
	needCluster(t)
	r := tops(t, fleetRoot(t), "-e", "lab", "audit", "--json", "--window", "5s")
	doc := decode[auditJSON](t, r)
	if r.exit != 0 || len(doc.Layers) != 5 || doc.Verdict == "fail" {
		t.Errorf("exit %d, %+v", r.exit, doc)
	}
}

// TestAuditBaseline is the T5 acceptance row "Audit healthy at the baseline": at the reference
// rate every layer is healthy.
func TestAuditBaseline(t *testing.T) {
	needCluster(t)
	if doc := underLoad(t, 5); doc.Verdict != "ok" || doc.Closest != "" {
		t.Errorf("at 5/s: verdict %s, closest %q, layers %+v", doc.Verdict, doc.Closest, doc.Layers)
	}
}

// TestAuditSaturated is the T5 acceptance row "Audit names the busy layer": at double the rate
// a layer needs attention, and audit names the first.
func TestAuditSaturated(t *testing.T) {
	needCluster(t)
	if doc := underLoad(t, 10); doc.Verdict == "ok" || doc.Closest == "" {
		t.Errorf("at 10/s: verdict %s, closest %q, layers %+v", doc.Verdict, doc.Closest, doc.Layers)
	}
}

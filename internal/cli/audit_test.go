package cli

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/2SSK/tops/internal/audit"
	"github.com/2SSK/tops/internal/metrics"
	"github.com/2SSK/tops/internal/term"
)

// auditFixture is internal/audit's recorded run name, as scrapeTwice would have read it.
func auditFixture(t *testing.T, name string) []audit.Role {
	t.Helper()
	dir := filepath.Join("..", "audit", "testdata", name)
	firsts, err := filepath.Glob(filepath.Join(dir, "*-a.prom.gz"))
	if err != nil || len(firsts) == 0 {
		t.Fatalf("no scrapes in %s: %v", dir, err)
	}
	read := func(file string) metrics.Scrape {
		f, err := os.Open(file) //nolint:gosec // the test's own fixture
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		z, err := gzip.NewReader(f)
		if err != nil {
			t.Fatal(err)
		}
		s, err := metrics.Parse(z)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	var roles []audit.Role
	for _, a := range firsts {
		base := strings.TrimSuffix(filepath.Base(a), "-a.prom.gz")
		cut := strings.LastIndex(base, "-")
		roles = append(roles, audit.Role{Node: base[:cut], Role: base[cut+1:], Window: metrics.Window{A: read(a), B: read(strings.TrimSuffix(a, "a.prom.gz") + "b.prom.gz"), Seconds: 15}})
	}
	return roles
}

func auditDoc(t *testing.T, name string, unread ...string) *auditDocument {
	t.Helper()
	return &auditDocument{Kind: "Audit", TopsVersion: "0.5.0", Env: "lab", Cluster: "tops-e2e", Nodes: 3, WindowMs: 15000, Unread: append([]string{}, unread...), Report: audit.Run(auditFixture(t, name), audit.Measured)}
}

// TestAuditPage: the healthy run, every layer healthy; the saturated run, its four layers
// marked and their figures per node and role with -v; a role not read named under them.
func TestAuditPage(t *testing.T) {
	checkGolden(t, "testdata/audit", "healthy.txt", auditPage(auditDoc(t, "healthy"), false, term.Style{Unicode: true}))
	checkGolden(t, "testdata/audit", "saturated-v.txt", auditPage(auditDoc(t, "saturated", "vps-03 matching: scrape 127.0.0.1:9235: connection refused"), true, term.Style{Unicode: true}))
}

// TestAuditJSON: the Audit document: the window in ms, the verdict and the closest layer the
// T5 acceptance reads, each layer's level, figures and advice.
func TestAuditJSON(t *testing.T) {
	for name, want := range map[string]struct{ verdict, closest string }{"healthy": {"ok", ""}, "saturated": {"fail", "frontend"}} {
		var b bytes.Buffer
		if err := term.WriteJSON(&b, auditDoc(t, name)); err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Kind     string `json:"kind"`
			WindowMs int64  `json:"windowMs"`
			Verdict  string `json:"verdict"`
			Closest  string `json:"closest"`
			Layers   []struct {
				Name    string             `json:"name"`
				Level   string             `json:"level"`
				Figures map[string]float64 `json:"figures"`
				Advice  string             `json:"advice"`
			} `json:"layers"`
		}
		if err := json.Unmarshal(b.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Kind != "Audit" || doc.WindowMs != 15000 || doc.Verdict != want.verdict || doc.Closest != want.closest {
			t.Errorf("%s: %+v", name, doc)
		}
		checkLayers(t, name, len(doc.Layers), doc.Layers[0].Figures["rps"], doc.Layers[0].Advice)
	}
}

// checkLayers fails unless there are five layers and the first has its rate and its advice.
func checkLayers(t *testing.T, name string, layers int, rps float64, advice string) {
	t.Helper()
	if layers != 5 || rps == 0 || advice == "" {
		t.Errorf("%s: %d layers, frontend %v req/s, advice %q", name, layers, rps, advice)
	}
}

// TestAuditExit: audit is a report, 0 whatever it finds; a role not read is
// unhealthy.unreachable, 5.
func TestAuditExit(t *testing.T) {
	if err := auditDoc(t, "saturated").exit(); err != nil {
		t.Errorf("saturated: %v", err)
	}
	err := auditDoc(t, "healthy", "vps-02 is unreachable: no route to host").exit()
	if codeOf(err) != "unhealthy.unreachable" || term.ExitCode(err) != 5 {
		t.Errorf("unread: %v", err)
	}
}

// TestAuditWindow: a window too short for a rate, or too long to wait for, is usage.invalid.
func TestAuditWindow(t *testing.T) {
	for _, w := range []string{"1s", "10m"} {
		if _, err := run(t, fixture, "-e", "lab", "audit", "--window", w); codeOf(err) != "usage.invalid" {
			t.Errorf("--window %s: %v", w, err)
		}
	}
}

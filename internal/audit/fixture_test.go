package audit

import (
	"compress/gzip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/2SSK/tops/internal/metrics"
)

// fixture is a run test/e2e/audit-fixture.sh recorded: every role's two scrapes, the window
// between them.
func fixture(t *testing.T, name string) []Role {
	t.Helper()
	dir := filepath.Join("testdata", name)
	b, err := os.ReadFile(filepath.Join(dir, "window")) //nolint:gosec // the test's own fixture
	if err != nil {
		t.Fatal(err)
	}
	seconds, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
	if err != nil {
		t.Fatal(err)
	}
	firsts, err := filepath.Glob(filepath.Join(dir, "*-a.prom.gz"))
	if err != nil || len(firsts) == 0 {
		t.Fatalf("no scrapes in %s: %v", dir, err)
	}
	var roles []Role
	for _, a := range firsts {
		name := strings.TrimSuffix(filepath.Base(a), "-a.prom.gz") // vps-01-history
		cut := strings.LastIndex(name, "-")
		roles = append(roles, Role{Node: name[:cut], Role: name[cut+1:], Window: metrics.Window{A: scrape(t, a), B: scrape(t, strings.TrimSuffix(a, "a.prom.gz")+"b.prom.gz"), Seconds: seconds}})
	}
	return roles
}

func scrape(t *testing.T, file string) metrics.Scrape {
	t.Helper()
	f, err := os.Open(file) //nolint:gosec // the test's own fixture
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	s, err := metrics.Parse(z)
	if err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	return s
}

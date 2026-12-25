package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
)

var topAt = time.Date(2026, 12, 24, 13, 13, 20, 0, time.UTC)

// labTop is vps-01 and vps-03 as top read them on the lab: vps-01's history near its
// memory.high and OOM-killed once, its worker stopped, its matching's metrics port not
// answering; vps-02 unreachable.
func labTop() *topDocument {
	running := func(cpu float64, weight int, current, high, hard int64, limit string) wire.Top {
		return wire.Top{Active: "active", CPUPercentOfCore: cpu, CPUWeight: weight, MemCurrent: current << 20, MemHigh: high << 20, MemMax: hard << 20, GoMemLimit: limit, Events: map[string]int64{}}
	}
	history := running(37.4, 209, 470, 491, 515, "270MiB")
	history.MemPressure10, history.Events["oom_kill"], history.NRestarts = 2.5, 1, 1
	return &topDocument{Kind: "Top", TopsVersion: "0.5.0", Env: "lab", Cluster: "tops-e2e", Nodes: []topNode{
		{Name: "vps-01", Reachable: true, Roles: []topRole{
			{Role: "frontend", Top: running(1.2, 115, 44, 159, 168, "73MiB"), GoHeapBytes: 25 << 20, GoMaxProcs: 2},
			{Role: "history", Top: history, GoHeapBytes: 240 << 20, GoMaxProcs: 2},
			{Role: "matching", Top: running(0.8, 62, 35, 74, 80, "39MiB"), MetricsError: "scrape 127.0.0.1:9235: connection refused"},
			{Role: "worker", Top: wire.Top{Active: "inactive", NRestarts: 3}},
		}},
		{Name: "vps-02", Error: "dial tcp 10.80.0.12:22: connect: no route to host", Roles: []topRole{}},
		{Name: "vps-03", Reachable: true, Roles: []topRole{
			{Role: "frontend", Top: running(0.9, 115, 36, 0, 0, ""), GoHeapBytes: 21 << 20, GoMaxProcs: 1},
		}},
	}}
}

// TestTopPage: a row per role, the share of memory.high only when it is set, a stopped role
// with its state, a role whose metrics did not answer without heap, and the unreachable node
// under the table.
func TestTopPage(t *testing.T) {
	checkGolden(t, "testdata/top", "lab.txt", topPage(labTop(), term.Style{Unicode: true}, topAt))
}

// TestTopExit: every node read exits 0; an unreachable one is unhealthy.unreachable, 5.
func TestTopExit(t *testing.T) {
	doc := labTop()
	if err := doc.exit(); codeOf(err) != "unhealthy.unreachable" || term.ExitCode(err) != 5 {
		t.Errorf("vps-02 unreachable: %v, exit %d", err, term.ExitCode(err))
	}
	doc.Nodes = append(doc.Nodes[:1], doc.Nodes[2:]...)
	if err := doc.exit(); err != nil {
		t.Errorf("all read: %v", err)
	}
}

// TestTopFlags: a node or role the spec does not have, and a negative -w, are usage errors.
func TestTopFlags(t *testing.T) {
	env := labEnv(t)
	for name, f := range map[string]topFlags{
		"unknown node": {node: "vps-09"},
		"unknown role": {role: "ui"},
		"negative -w":  {every: -1},
	} {
		if err := checkTopFlags(env, f); codeOf(err) != "usage.invalid" {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := checkTopFlags(env, topFlags{node: "vps-01", role: "history", every: 5}); err != nil {
		t.Errorf("valid: %v", err)
	}
}

// TestWriteTop: JSON is one Top document per read; the page redraws in place only when asked.
func TestWriteTop(t *testing.T) {
	var b bytes.Buffer
	if err := writeTop(&b, &Options{JSON: true}, labTop(), term.Style{}, true); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Kind  string `json:"kind"`
		Nodes []struct {
			Roles []struct {
				Top struct {
					MemHigh int64 `json:"memHighBytes"`
				} `json:"top"`
				GoMaxProcs int `json:"goMaxProcs"`
			} `json:"roles"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(b.Bytes(), &doc); err != nil || doc.Kind != "Top" || doc.Nodes[0].Roles[1].Top.MemHigh != 491<<20 || doc.Nodes[0].Roles[1].GoMaxProcs != 2 {
		t.Errorf("%v %+v", err, doc)
	}
	for redraw, prefix := range map[bool]string{true: "\x1b[H\x1b[2Jlab (tops-e2e)", false: "lab (tops-e2e)"} {
		b.Reset()
		if err := writeTop(&b, &Options{}, labTop(), term.Style{}, redraw); err != nil || !strings.HasPrefix(b.String(), prefix) {
			t.Errorf("redraw %v: %v %q", redraw, err, b.String()[:20])
		}
	}
}

// TestScrapeRuntime: memory_heap and gomaxprocs from the metrics text, through the node's
// dial; a port that answers badly is an error.
func TestScrapeRuntime(t *testing.T) {
	metrics := "# HELP memory_heap memory_heap gauge\n# TYPE memory_heap gauge\nmemory_heap{service_name=\"history\"} 6.360804e+07\n" +
		"# HELP gomaxprocs gomaxprocs gauge\n# TYPE gomaxprocs gauge\ngomaxprocs{service_name=\"history\"} 2\n" +
		"num_goroutines{service_name=\"history\"} 7790\n"
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(metrics))
	}))
	defer srv.Close()
	var dialed string
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialed = addr
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	heap, procs, err := scrapeRuntime(t.Context(), dial, 9234)
	if err != nil || heap != 63608040 || procs != 2 || dialed != "127.0.0.1:9234" {
		t.Errorf("heap %d, procs %d, dialed %s, %v", heap, procs, dialed, err)
	}
	metrics = "memory_heap 1\n" // untyped
	if heap, _, err = scrapeRuntime(t.Context(), dial, 9234); err != nil || heap != 1 {
		t.Errorf("untyped: %d, %v", heap, err)
	}
	for _, c := range []struct {
		name string
		set  func()
	}{
		{"bad text", func() { metrics = "memory_heap{ 1\n" }},
		{"not 200", func() { status = http.StatusServiceUnavailable }},
		{"no connect", srv.Close},
	} {
		name, set := c.name, c.set
		set()
		if _, _, err := scrapeRuntime(t.Context(), dial, 9234); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

package investigate

import (
	"strings"
	"testing"
	"time"
)

const run = "0193f0c2-7b1e-7c3a-9d4e-5f6a7b8c9d0e"

// TestParseURL: the namespace, id and run of every URL shape the UI shows a workflow at,
// wherever it is served; ids URL-decoded, a / of one encoded or bare.
func TestParseURL(t *testing.T) {
	for _, c := range []struct{ url, ns, id, run string }{
		{"http://10.80.0.11/namespaces/default/workflows/order-42/" + run + "/history", "default", "order-42", run},
		{"http://10.80.0.11/namespaces/default/workflows/order-42/" + run, "default", "order-42", run},
		{"http://10.80.0.11/namespaces/default/workflows/order-42", "default", "order-42", ""},
		{"https://ui.example/namespaces/default/workflows/order%2F42%2Fretry/" + run + "/history/feed?order=desc#top", "default", "order/42/retry", run},
		{"http://10.80.0.11/namespaces/default/workflows/order/42/" + run + "/pending-activities", "default", "order/42", run},
		{"http://10.80.0.11/temporal/namespaces/billing%20eu/workflows/pay%20%25%3F/" + run + "/history", "billing eu", "pay %?", run},
		{"http://10.80.0.11/namespaces/default/workflows/" + run + "/" + strings.ToUpper(run) + "/history", "default", run, strings.ToUpper(run)},
		{"http://10.80.0.11/namespaces/default/workflows/a+b%C3%A9/" + run, "default", "a+bé", run},
		{"  http://10.80.0.11/namespaces/default/workflows/x/" + run + "  \n", "default", "x", run},
	} {
		got, err := ParseURL(c.url)
		if err != nil || got != (Target{Namespace: c.ns, WorkflowID: c.id, RunID: c.run}) {
			t.Errorf("%s: %+v, %v; want %s %q %s", c.url, got, err, c.ns, c.id, c.run)
		}
	}
}

// TestParseURLNotWorkflow: a URL that names no workflow says which.
func TestParseURLNotWorkflow(t *testing.T) {
	for _, u := range []string{
		"http://10.80.0.11/namespaces/default/workflows",
		"http://10.80.0.11/namespaces/default/workflows/",
		"http://10.80.0.11/namespaces/default/schedules/nightly",
		"http://10.80.0.11/workflows/order-42",
		"http://10.80.0.11/namespaces//workflows/order-42",
		"http://10.80.0.11/namespaces/default/workflows/bad%zz/" + run,
		"order-42",
		"http://[::1",
	} {
		if got, err := ParseURL(u); err == nil || !strings.Contains(err.Error(), u) {
			t.Errorf("%s: %+v, %v", u, got, err)
		}
	}
}

// TestFileName: the id as it is when it is safe, else each other character as _; at most 64.
func TestFileName(t *testing.T) {
	at := time.Date(2026, 12, 29, 10, 4, 5, 0, time.FixedZone("IST", 19800))
	for id, want := range map[string]string{
		"order-42.v2_x":         "investigate-order-42.v2_x-20261229T043405Z.md",
		"order/42 é":            "investigate-order_42__-20261229T043405Z.md",
		strings.Repeat("a", 70): "investigate-" + strings.Repeat("a", 64) + "-20261229T043405Z.md",
	} {
		if got := FileName(id, at); got != want {
			t.Errorf("%q: %s, want %s", id, got, want)
		}
	}
}

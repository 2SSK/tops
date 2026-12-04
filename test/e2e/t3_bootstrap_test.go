//go:build e2e

package e2e

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// The T3 acceptance (implementation plan "T3 acceptance"). These run after the T2 tests, which
// need the lab bare: go test runs a package's tests file by file, in the order of the names.

// bootstrapped says TestBootstrapFreshLab left a running cluster: the tests after it need one,
// and without it they would only repeat its failure.
var bootstrapped bool

// needCluster skips t when the fresh bootstrap failed.
func needCluster(t *testing.T) {
	t.Helper()
	if !bootstrapped {
		t.Skip("no cluster: TestBootstrapFreshLab failed")
	}
}

// rolloutJSON is the Rollout of a command that changes the cluster.
type rolloutJSON struct {
	ApplyID string `json:"applyId"`
	Result  string `json:"result"`
	Steps   []struct {
		Node   string `json:"node"`
		Role   string `json:"role"`
		Action string `json:"action"`
		Result string `json:"result"`
		Error  string `json:"error"`
	} `json:"steps"`
	Error *struct {
		Code string `json:"code"`
		What string `json:"what"`
		Why  string `json:"why"`
	} `json:"error"`
}

// steps is doc's steps, one per line, for a failure message.
func (doc rolloutJSON) steps() string {
	var b strings.Builder
	for _, s := range doc.Steps {
		fmt.Fprintf(&b, "%s %s %s: %s %s\n", s.Node, s.Role, s.Action, s.Result, s.Error)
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
	if took > 5*time.Minute {
		t.Errorf("bootstrap took %s, want under 5m", took.Round(time.Second))
	}
	for _, s := range doc.Steps {
		if s.Result != "ok" {
			t.Errorf("%s %s %s: %s, want ok on a fresh lab", s.Node, s.Role, s.Action, s.Result)
		}
	}
	for node, roles := range labRoles {
		active := strings.TrimSpace(onNode(t, node, `systemctl list-units --state=active --no-legend "temporal@*" | wc -l`))
		if active != fmt.Sprint(len(roles)) {
			t.Errorf("%s: %s active temporal@ units, want %d", node, active, len(roles))
		}
	}
	bootstrapped = !t.Failed()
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

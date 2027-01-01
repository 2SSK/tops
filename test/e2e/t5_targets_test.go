//go:build e2e

package e2e

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// targetGroup is one group of targets' file_sd array.
type targetGroup struct {
	Targets []string          `json:"targets"`
	Labels  map[string]string `json:"labels"`
}

// TestTargets is the T5 acceptance row "Targets": a group per role instance of the lab, each
// with a role, and every target a metrics port Prometheus can scrape: Temporal's metrics,
// served by that role.
func TestTargets(t *testing.T) {
	needCluster(t)
	r := tops(t, fleetRoot(t), "-e", "lab", "targets", "--job", "temporal")
	var groups []targetGroup
	if err := json.Unmarshal([]byte(r.stdout), &groups); r.exit != 0 || err != nil || len(groups) != 10 {
		t.Fatalf("exit %d, %d groups, %v:\n%s%s", r.exit, len(groups), err, r.stdout, r.stderr)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	for _, g := range groups {
		if g.Labels["role"] == "" || len(g.Targets) != 1 {
			t.Errorf("group %+v", g)
			continue
		}
		resp, err := client.Get("http://" + g.Targets[0] + "/metrics") //nolint:noctx // a short scrape under the client's timeout
		if err != nil {
			t.Errorf("%s (%s on %s): %v", g.Targets[0], g.Labels["role"], g.Labels["node"], err)
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `service_name="`+g.Labels["role"]+`"`) {
			t.Errorf("%s (%s on %s): %s, not its role's metrics", g.Targets[0], g.Labels["role"], g.Labels["node"], resp.Status)
		}
	}
}

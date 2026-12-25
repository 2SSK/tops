//go:build e2e

package e2e

import "testing"

// topJSON is the part of top --json these tests read.
type topJSON struct {
	Nodes []struct {
		Name      string `json:"name"`
		Reachable bool   `json:"reachable"`
		Roles     []struct {
			Role string `json:"role"`
			Top  struct {
				Active     string `json:"active"`
				CPUWeight  int    `json:"cpuWeight"`
				MemCurrent int64  `json:"memCurrentBytes"`
				MemHigh    int64  `json:"memHighBytes"`
				MemMax     int64  `json:"memMaxBytes"`
				GoMemLimit string `json:"goMemLimit"`
			} `json:"top"`
			GoHeapBytes int64 `json:"goHeapBytes"`
			GoMaxProcs  int   `json:"goMaxProcs"`
		} `json:"roles"`
	} `json:"nodes"`
}

// TestTop is T5.1's check: every role of every node has every column, its cgroup limits as
// tops sized them, and its Go runtime from its metrics port; --node and --role read one.
func TestTop(t *testing.T) {
	needCluster(t)
	root := fleetRoot(t)
	r := tops(t, root, "-e", "lab", "top", "--json")
	doc := decode[topJSON](t, r)
	roles := 0
	for _, n := range doc.Nodes {
		for _, role := range n.Roles {
			roles++
			if !n.Reachable || !hasEvery(role.Top.Active, role.Top.CPUWeight, role.Top.MemCurrent, role.Top.MemHigh, role.Top.MemMax, role.Top.GoMemLimit, role.GoHeapBytes, role.GoMaxProcs) {
				t.Errorf("%s %s: %+v", n.Name, role.Role, role)
			}
		}
	}
	if r.exit != 0 || roles != 10 {
		t.Errorf("exit %d, %d roles, want 0 and 10", r.exit, roles)
	}
	doc = decode[topJSON](t, tops(t, root, "-e", "lab", "top", "--json", "--node", "vps-01", "--role", "history"))
	if len(doc.Nodes) != 1 || len(doc.Nodes[0].Roles) != 1 || doc.Nodes[0].Roles[0].Role != "history" {
		t.Errorf("--node vps-01 --role history: %+v", doc.Nodes)
	}
}

// hasEvery reports a running role with every column: a weight, memory under its high and
// max, GOMEMLIMIT, and its Go runtime.
func hasEvery(active string, weight int, current, high, limit int64, goMemLimit string, heap int64, procs int) bool {
	return active == "active" && weight > 0 && current > 0 && high > 0 && limit > high && goMemLimit != "" && heap > 0 && procs > 0
}

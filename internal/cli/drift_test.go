package cli

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/2SSK/tops/internal/drift"
	"github.com/2SSK/tops/internal/term"
)

// labDrift is the lab as tops left it after 20261023T140155Z-3b7d: no drift.
func labDrift() drift.Report {
	node := func(name string) drift.Node {
		return drift.Node{Name: name, Reachable: true, ApplyID: "20261023T140155Z-3b7d", Release: "1.31.3", Files: []drift.File{}, Units: []drift.Unit{}}
	}
	return drift.Report{
		Nodes:          []drift.Node{node("vps-01"), node("vps-02"), node("vps-03")},
		RingsRead:      true,
		UnknownMembers: []string{},
	}
}

func driftDoc(r drift.Report) *driftDocument {
	return &driftDocument{Kind: "Drift", TopsVersion: "0.4.0", Env: "lab", Cluster: "tops-e2e", Report: r}
}

// drifted is the lab with a finding of each kind: vps-02's history config edited and its
// matching config deleted, history stopped and matching disabled, a worker it never enabled
// on vps-03, which also runs another release's frontend; and a history host in the rings
// that the spec does not run.
func drifted() drift.Report {
	r := labDrift()
	r.Drift = true
	r.Nodes[1].Files = []drift.File{
		{Path: "/etc/temporal/dynamicconfig-history.yaml", Finding: drift.Edited},
		{Path: "/etc/temporal/dynamicconfig-matching.yaml", Finding: drift.Missing},
	}
	r.Nodes[1].Units = []drift.Unit{
		{Unit: "temporal@history.service", Finding: drift.Stopped, Active: "inactive"},
		{Unit: "temporal@matching.service", Finding: drift.Disabled, Active: "active"},
	}
	r.Nodes[2].Units = []drift.Unit{
		{Unit: "temporal@frontend.service", Finding: drift.Binary, Active: "active", Release: "1.30.2"},
		{Unit: "temporal@worker.service", Finding: drift.Unmanaged, Active: "active"},
	}
	r.UnknownMembers = []string{"10.80.0.14:7234"}
	return r
}

// TestDriftPage: none; one finding of each kind; vps-03 unreachable and no frontend serving.
func TestDriftPage(t *testing.T) {
	dark := labDrift()
	dark.Nodes[2] = drift.Node{Name: "vps-03", Error: "dial tcp 10.80.0.13:22: connect: no route to host", Files: []drift.File{}, Units: []drift.Unit{}}
	dark.RingsRead = false
	for name, r := range map[string]drift.Report{"clean.txt": labDrift(), "drifted.txt": drifted(), "unreachable.txt": dark} {
		checkGolden(t, "testdata/drift", name, driftPage(driftDoc(r), term.Style{Unicode: true}))
	}
}

// TestDriftExit: none exits 0; drift is pending.drift, 2; a node or the rings not read is
// unhealthy.unreachable, 5, also with drift elsewhere: the check is not whole.
func TestDriftExit(t *testing.T) {
	down := drifted()
	down.Nodes[0].Reachable = false
	dark := labDrift()
	dark.RingsRead = false
	tests := []struct {
		name string
		r    drift.Report
		code string
		exit int
	}{
		{"clean", labDrift(), "", 0},
		{"drift", drifted(), "pending.drift", 2},
		{"a node unreachable", down, "unhealthy.unreachable", 5},
		{"no ring read", dark, "unhealthy.unreachable", 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := driftDoc(tt.r).exit()
			if code := codeOf(err); code != tt.code || term.ExitCode(err) != tt.exit {
				t.Errorf("code %q, exit %d; want %q, %d", code, term.ExitCode(err), tt.code, tt.exit)
			}
		})
	}
}

// TestDriftJSON: one Drift document, the findings at its top level.
func TestDriftJSON(t *testing.T) {
	var b bytes.Buffer
	if err := term.WriteJSON(&b, driftDoc(drifted())); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Kind  string `json:"kind"`
		Drift bool   `json:"drift"`
		Nodes []struct {
			Name  string `json:"name"`
			Files []struct {
				Path    string `json:"path"`
				Finding string `json:"finding"`
			} `json:"files"`
		} `json:"nodes"`
		UnknownMembers []string `json:"unknownMembers"`
	}
	if err := json.Unmarshal(b.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Kind != "Drift" || !doc.Drift || len(doc.Nodes) != 3 || doc.Nodes[1].Files[0].Finding != "edited" || len(doc.UnknownMembers) != 1 {
		t.Errorf("document %+v", doc)
	}
}

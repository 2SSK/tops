package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/2SSK/tops/internal/status"
	"github.com/2SSK/tops/internal/term"
)

var statusAt = time.Date(2026, 12, 6, 15, 30, 12, 0, time.UTC)

// labStatus is the lab healthy, as status.Read has it: every role up, 263 and 249 shards.
func labStatus() status.Status {
	yes, own1, own2 := true, 263, 249
	full := func(owns *int) []status.Role {
		return []status.Role{
			{Role: "frontend", Unit: "active", Version: "1.31.3", Serving: &yes, InRing: true},
			{Role: "history", Unit: "active", Version: "1.31.3", InRing: true, Shards: owns},
			{Role: "matching", Unit: "active", Version: "1.31.3", InRing: true},
			{Role: "worker", Unit: "active", Version: "1.31.3", InRing: true},
		}
	}
	return status.Status{
		Healthy: true, Problems: []status.Problem{},
		Temporal: &status.Temporal{
			ClusterName: "tops-e2e", ClusterID: "6b0e", ServerVersion: "1.31.3", PersistenceStore: "postgres12", VisibilityStore: "postgres12",
			Shards: status.Shards{Spec: 512, Live: 512, Owned: 512},
			Rings: map[string]status.Ring{
				"frontend": {Expected: 3, Members: []string{"10.80.0.11:7233", "10.80.0.12:7233", "10.80.0.13:7233"}},
				"history":  {Expected: 2, Members: []string{"10.80.0.11:7234", "10.80.0.12:7234"}},
				"matching": {Expected: 3, Members: []string{"10.80.0.11:7235", "10.80.0.12:7235", "10.80.0.13:7235"}},
				"worker":   {Expected: 2, Members: []string{"10.80.0.11:7239", "10.80.0.12:7239"}},
			},
			UnknownMembers: []string{},
		},
		Datastore: status.Store{Kind: "postgres", Host: "10.80.0.20:5432", Reachable: true, Via: "vps-01",
			Schemas: map[string]string{"temporal": "1.19", "temporal_visibility": "1.14"}},
		Nodes: []status.Node{
			{Name: "vps-01", Address: "10.80.0.11", Reachable: true, ClockSynced: true, Roles: full(&own1)},
			{Name: "vps-02", Address: "10.80.0.12", Reachable: true, ClockSynced: true, Roles: full(&own2)},
			{Name: "vps-03", Address: "10.80.0.13", Reachable: true, ClockSynced: true, Roles: []status.Role{
				{Role: "frontend", Unit: "active", Version: "1.31.3", Serving: &yes, InRing: true},
				{Role: "matching", Unit: "active", Version: "1.31.3", InRing: true},
			}},
		},
	}
}

func statusDoc(s status.Status) *statusDocument {
	return &statusDocument{Kind: "Status", TopsVersion: "0.3.0", Env: "lab", Cluster: "tops-e2e", Status: s}
}

// TestStatusPage: healthy; history down on vps-02 while vps-01 took its shards over; vps-02
// unreachable; and no frontend serving, where only the units are known.
func TestStatusPage(t *testing.T) {
	down := labStatus()
	down.Healthy = false
	down.Nodes[1].Roles[1] = status.Role{Role: "history", Unit: "inactive", Version: "1.31.3"}
	*down.Nodes[0].Roles[1].Shards = 463
	t2 := *down.Temporal
	t2.Shards.Owned = 463
	t2.Rings = map[string]status.Ring{}
	for role, r := range down.Temporal.Rings {
		t2.Rings[role] = r
	}
	t2.Rings["history"] = status.Ring{Expected: 2, Members: []string{"10.80.0.11:7234"}}
	down.Temporal = &t2
	down.Problems = []status.Problem{
		{What: "history on vps-02 is inactive", Next: "journalctl -u temporal@history on vps-02"},
		{What: "history owns 463 of 512 shards", Next: "wait a minute and run tops status again: shards move after a history host starts or stops"},
	}

	dark := labStatus()
	dark.Healthy, dark.Temporal = false, nil
	for i := range dark.Nodes {
		for j := range dark.Nodes[i].Roles {
			r := &dark.Nodes[i].Roles[j]
			r.InRing, r.Shards = false, nil
			if r.Serving != nil {
				no := false
				r.Serving = &no
			}
		}
	}
	dark.Datastore = status.Store{Kind: "postgres", Host: "10.80.0.20:5432", Via: "vps-01", Schemas: map[string]string{}, Error: "connection refused"}
	dark.Problems = []status.Problem{
		{What: "no frontend is serving: the rings and shards cannot be read", Next: "journalctl -u temporal@frontend on the frontend nodes"},
		{What: "the store on 10.80.0.20:5432 cannot be read: connection refused", Next: "check that 10.80.0.20:5432 accepts connections from vps-01"},
	}

	env := labEnv(t)
	for name, s := range map[string]status.Status{"healthy.txt": labStatus(), "history-down.txt": down, "no-frontend.txt": dark, "node-down.txt": nodeDown()} {
		checkGolden(t, "testdata/status", name, statusPage(env, statusDoc(s), term.Style{Unicode: true}, statusAt))
	}
}

// TestStatusExit: healthy exits 0; unhealthy is unhealthy.cluster, exit 5, already reported by
// the page.
func TestStatusExit(t *testing.T) {
	if err := statusDoc(labStatus()).exit(); err != nil {
		t.Errorf("healthy: %v", err)
	}
	s := labStatus()
	s.Healthy, s.Problems = false, []status.Problem{{What: "history on vps-02 is inactive"}}
	err := statusDoc(s).exit()
	var r *term.Reported
	var ue *term.UserError
	if !errors.As(err, &r) || !errors.As(err, &ue) || ue.Code != "unhealthy.cluster" || ue.What != "history on vps-02 is inactive" || term.ExitCode(err) != 5 {
		t.Errorf("unhealthy: %#v, exit %d", err, term.ExitCode(err))
	}
}

// TestStatusJSON: one Status document, the status fields at its top level.
func TestStatusJSON(t *testing.T) {
	var b bytes.Buffer
	if err := term.WriteJSON(&b, statusDoc(labStatus())); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Kind     string `json:"kind"`
		Env      string `json:"env"`
		Healthy  bool   `json:"healthy"`
		Temporal struct {
			Shards struct{ Owned int } `json:"shards"`
			Rings  map[string]struct {
				Members []string `json:"members"`
			} `json:"rings"`
		} `json:"temporal"`
	}
	if err := json.Unmarshal(b.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Kind != "Status" || doc.Env != "lab" || !doc.Healthy || doc.Temporal.Shards.Owned != 512 || len(doc.Temporal.Rings["history"].Members) != 2 {
		t.Errorf("document %+v", doc)
	}
}

// nodeDown is the lab with vps-02 stopped: unreachable, out of every ring, vps-01 owning all
// the shards.
func nodeDown() status.Status {
	s := labStatus()
	s.Healthy = false
	s.Nodes[1] = status.Node{Name: "vps-02", Address: "10.80.0.12", Error: "dial tcp 10.80.0.12:22: connect: no route to host", Roles: []status.Role{
		{Role: "frontend", Unit: "unreachable"}, {Role: "history", Unit: "unreachable"},
		{Role: "matching", Unit: "unreachable"}, {Role: "worker", Unit: "unreachable"},
	}}
	*s.Nodes[0].Roles[1].Shards = 512
	t := *s.Temporal
	t.Shards.Owned = 512
	t.Rings = map[string]status.Ring{
		"frontend": {Expected: 3, Members: []string{"10.80.0.11:7233", "10.80.0.13:7233"}},
		"history":  {Expected: 2, Members: []string{"10.80.0.11:7234"}},
		"matching": {Expected: 3, Members: []string{"10.80.0.11:7235", "10.80.0.13:7235"}},
		"worker":   {Expected: 2, Members: []string{"10.80.0.11:7239"}},
	}
	s.Temporal = &t
	s.Problems = []status.Problem{{What: "vps-02 is unreachable: dial tcp 10.80.0.12:22: connect: no route to host", Next: "check that vps-02 (10.80.0.12) is up and its SSH port open"}}
	return s
}

package status

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/2SSK/tops/internal/cluster"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/wire"
)

// lab is the e2e fleet's shape: two full nodes and vps-03 with a frontend and matching.
func lab() *spec.Cluster {
	return &spec.Cluster{Cluster: "tops-e2e", Shards: 512, Nodes: []spec.Node{
		{Name: "vps-01", Address: "10.80.0.11", Roles: []string{"frontend", "history", "matching", "worker"}},
		{Name: "vps-02", Address: "10.80.0.12", Roles: []string{"frontend", "history", "matching", "worker"}},
		{Name: "vps-03", Address: "10.80.0.13", Roles: []string{"frontend", "matching"}},
	}}
}

// fake is Temporal as the frontends see it: which serve, the rings each sees, the shards
// each history host owns.
type fake struct {
	serving map[string]bool
	rings   map[string][]string
	shards  map[string]int
}

// healthy is the lab's cluster with every role up and the shards split between the two
// history hosts.
func healthy() *fake {
	return &fake{
		serving: map[string]bool{"vps-01": true, "vps-02": true, "vps-03": true},
		rings: map[string][]string{
			"frontend": {"10.80.0.11:7233", "10.80.0.12:7233", "10.80.0.13:7233"},
			"history":  {"10.80.0.11:7234", "10.80.0.12:7234"},
			"matching": {"10.80.0.11:7235", "10.80.0.12:7235", "10.80.0.13:7235"},
			"worker":   {"10.80.0.11:7239", "10.80.0.12:7239"},
		},
		shards: map[string]int{"10.80.0.11:7234": 263, "10.80.0.12:7234": 249},
	}
}

func (f *fake) Serving(_ context.Context, node string) (bool, error) {
	if node == "unreadable" {
		return false, errors.New("refused")
	}
	return f.serving[node], nil
}

func (f *fake) Describe(_ context.Context, node string) (cluster.View, error) {
	return cluster.View{Frontend: node, Rings: f.rings, Identity: cluster.Identity{
		ClusterName: "tops-e2e", ClusterID: "6b0e", Shards: 512, PersistenceStore: "postgres12", VisibilityStore: "postgres12", ServerVersion: "1.31.3",
	}}, nil
}

func (f *fake) Shards(_ context.Context, _, addr string) (int, error) {
	n, ok := f.shards[addr]
	if !ok {
		return 0, errors.New("no such host")
	}
	return n, nil
}

// reached is the lab's nodes with every role's unit active and 1.31.3 current.
func reached() []Reached {
	nodes := make([]Reached, 3)
	for i, n := range lab().Nodes {
		nodes[i] = Reached{Hello: wire.Hello{ClockSynced: true}, Facts: wire.Facts{Current: "/opt/temporal/releases/1.31.3", Units: map[string]wire.UnitState{}}}
		for _, role := range n.Roles {
			nodes[i].Facts.Units["temporal@"+role+".service"] = wire.UnitState{Active: "active"}
		}
	}
	return nodes
}

var store = Store{Kind: "postgres", Host: "10.80.0.20:5432", Reachable: true, Via: "vps-01"}

// TestReadHealthy: every role active, serving and in its ring, every shard owned: healthy,
// with the cluster as the first frontend sees it.
func TestReadHealthy(t *testing.T) {
	s := Read(t.Context(), lab(), reached(), healthy(), store)
	if !s.Healthy || len(s.Problems) != 0 {
		t.Fatalf("healthy %v, problems %+v", s.Healthy, s.Problems)
	}
	want := &Temporal{
		ClusterName: "tops-e2e", ClusterID: "6b0e", ServerVersion: "1.31.3", PersistenceStore: "postgres12", VisibilityStore: "postgres12",
		Shards: Shards{Spec: 512, Live: 512, Owned: 512},
		Rings: map[string]Ring{
			"frontend": {Expected: 3, Members: []string{"10.80.0.11:7233", "10.80.0.12:7233", "10.80.0.13:7233"}},
			"history":  {Expected: 2, Members: []string{"10.80.0.11:7234", "10.80.0.12:7234"}},
			"matching": {Expected: 3, Members: []string{"10.80.0.11:7235", "10.80.0.12:7235", "10.80.0.13:7235"}},
			"worker":   {Expected: 2, Members: []string{"10.80.0.11:7239", "10.80.0.12:7239"}},
		},
		UnknownMembers: []string{},
	}
	if !reflect.DeepEqual(s.Temporal, want) {
		t.Errorf("temporal =\n%+v\nwant\n%+v", s.Temporal, want)
	}
	serving, owns := true, 249
	if got := s.Nodes[1]; got.Name != "vps-02" || !got.ClockSynced ||
		!reflect.DeepEqual(got.Roles[0], Role{Role: "frontend", Unit: "active", Version: "1.31.3", Serving: &serving, InRing: true}) ||
		!reflect.DeepEqual(got.Roles[1], Role{Role: "history", Unit: "active", Version: "1.31.3", InRing: true, Shards: &owns}) {
		t.Errorf("vps-02 = %+v", got)
	}
}

// TestReadVersion: a role runs the release of its process's binary when root can see it, else
// the node's current one; a unit systemd does not have is missing.
func TestReadVersion(t *testing.T) {
	nodes := reached()
	nodes[0].Facts.Units["temporal@history.service"] = wire.UnitState{Active: "active", Exe: "/opt/temporal/releases/1.31.2/temporal-server"}
	delete(nodes[2].Facts.Units, "temporal@matching.service")
	nodes[2].Facts.Current = ""
	s := Read(t.Context(), lab(), nodes, healthy(), store)
	if r := s.Nodes[0].Roles[1]; r.Version != "1.31.2" {
		t.Errorf("vps-01 history runs %q, want 1.31.2 from its binary", r.Version)
	}
	if r := s.Nodes[2].Roles[1]; r.Unit != "missing" || r.Version != "" {
		t.Errorf("vps-03 matching: unit %q, version %q; want missing, none", r.Unit, r.Version)
	}
}

// TestReadUnhealthy: every failed check is a problem, in the page's order: roles node by
// node, then members, shards and the store. A role whose unit is down is one problem, not
// also one for its ring.
func TestReadUnhealthy(t *testing.T) {
	nodes := reached()
	nodes[1].Facts.Units["temporal@history.service"] = wire.UnitState{Active: "failed"}
	f := healthy()
	f.serving["vps-03"] = false
	f.rings = map[string][]string{
		"frontend": {"10.80.0.11:7233", "10.80.0.12:7233", "10.80.0.13:7233"},
		"history":  {"10.80.0.11:7234", "10.80.0.14:7234"},
		"matching": {"10.80.0.11:7235", "10.80.0.13:7235"},
		"worker":   {"10.80.0.11:7239", "10.80.0.12:7239"},
	}
	f.shards = map[string]int{"10.80.0.11:7234": 300}
	down := Store{Kind: "postgres", Host: "10.80.0.20:5432", Via: "vps-01", Error: "connection refused"}
	s := Read(t.Context(), lab(), nodes, f, down)
	want := []Problem{
		{"history on vps-02 is failed", "journalctl -u temporal@history on vps-02"},
		{"matching on vps-02 is not in the matching ring", "journalctl -u temporal@matching on vps-02"},
		{"the frontend on vps-03 is not serving", "journalctl -u temporal@frontend on vps-03"},
		{"10.80.0.14:7234 is in a ring, but the spec runs no role there", "stop Temporal on 10.80.0.14:7234, or add it to the spec"},
		{"history owns 300 of 512 shards", "wait a minute and run tops status again: shards move after a history host starts or stops"},
		{"the store on 10.80.0.20:5432 cannot be read: connection refused", "check that 10.80.0.20:5432 accepts connections from vps-01"},
	}
	if s.Healthy || !reflect.DeepEqual(s.Problems, want) {
		t.Errorf("healthy %v, problems:\n%+v\nwant\n%+v", s.Healthy, s.Problems, want)
	}
}

// TestReadNoFrontend: with no frontend serving, the units are still judged, nothing of
// Temporal is known, and that is one problem.
func TestReadNoFrontend(t *testing.T) {
	f := healthy()
	f.serving = map[string]bool{}
	s := Read(t.Context(), lab(), reached(), f, store)
	if s.Temporal != nil || s.Nodes[0].Roles[1].InRing || *s.Nodes[0].Roles[0].Serving {
		t.Errorf("temporal %+v, vps-01 %+v; want nothing read", s.Temporal, s.Nodes[0].Roles)
	}
	want := []Problem{{"no frontend is serving: the rings and shards cannot be read", "journalctl -u temporal@frontend on the frontend nodes"}}
	if !reflect.DeepEqual(s.Problems, want) {
		t.Errorf("problems %+v, want %+v", s.Problems, want)
	}
}

// TestReadCreatedWith: a cluster created with another shard count than the spec's is a
// problem the spec fixes.
func TestReadCreatedWith(t *testing.T) {
	c := lab()
	c.Shards = 1024
	s := Read(t.Context(), c, reached(), healthy(), store)
	want := []Problem{{"the cluster was created with 512 shards, the spec says 1024", "set shards: 512"}}
	if !reflect.DeepEqual(s.Problems, want) {
		t.Errorf("problems %+v, want %+v", s.Problems, want)
	}
}

// TestReadUnreachable: a node that cannot be reached is one problem, its roles unreachable
// and not judged one by one; the rest of the cluster is read as it is without it.
func TestReadUnreachable(t *testing.T) {
	nodes := reached()
	nodes[1] = Reached{Error: "dial tcp 10.80.0.12:22: connect: no route to host"}
	f := healthy()
	f.serving["vps-02"] = false
	f.rings = map[string][]string{
		"frontend": {"10.80.0.11:7233", "10.80.0.13:7233"},
		"history":  {"10.80.0.11:7234"},
		"matching": {"10.80.0.11:7235", "10.80.0.13:7235"},
		"worker":   {"10.80.0.11:7239"},
	}
	f.shards = map[string]int{"10.80.0.11:7234": 512}
	s := Read(t.Context(), lab(), nodes, f, store)
	want := []Problem{{"vps-02 is unreachable: dial tcp 10.80.0.12:22: connect: no route to host", "check that vps-02 (10.80.0.12) is up and its SSH port open"}}
	if s.Healthy || !reflect.DeepEqual(s.Problems, want) {
		t.Errorf("healthy %v, problems %+v; want %+v", s.Healthy, s.Problems, want)
	}
	n := s.Nodes[1]
	if n.Reachable || n.Error == "" || n.Roles[1].Unit != "unreachable" || n.Roles[1].Version != "" || n.Roles[1].Fine() {
		t.Errorf("vps-02 = %+v", n)
	}
	if !s.Nodes[0].Reachable || s.Temporal.Shards.Owned != 512 {
		t.Errorf("vps-01 reachable %v, owned %d", s.Nodes[0].Reachable, s.Temporal.Shards.Owned)
	}
}

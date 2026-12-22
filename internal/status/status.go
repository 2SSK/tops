// Package status reads a cluster whole and judges it (app-flow "status"): each node's units
// and the release they run, the cluster as every serving frontend sees it, the shards history
// owns, and the store.
package status

import (
	"context"
	"fmt"
	"path"
	"slices"

	"github.com/2SSK/tops/internal/cluster"
	"github.com/2SSK/tops/internal/gate"
	"github.com/2SSK/tops/internal/render"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/wire"
)

// Status is the cluster as status read it (backend schema "Status"). It is healthy when it
// has no problem.
type Status struct {
	Healthy   bool      `json:"healthy"`
	Problems  []Problem `json:"problems"`  // in the order the page lists them; the first is the headline
	Temporal  *Temporal `json:"temporal"`  // nil when no frontend serves
	Datastore Store     `json:"datastore"` // as the caller read it
	Nodes     []Node    `json:"nodes"`     // in spec order
}

// Problem is one check that failed, and the command that looks into it.
type Problem struct {
	What string `json:"what"`
	Next string `json:"next"`
}

// Temporal is the cluster as the first serving frontend sees it.
type Temporal struct {
	ClusterName      string          `json:"clusterName"`
	ClusterID        string          `json:"clusterId"`
	ServerVersion    string          `json:"serverVersion"`
	PersistenceStore string          `json:"persistenceStore"`
	VisibilityStore  string          `json:"visibilityStore"`
	Shards           Shards          `json:"shards"`
	Rings            map[string]Ring `json:"rings"`          // by role
	UnknownMembers   []string        `json:"unknownMembers"` // in any view, run by no node of the spec
}

// Shards is the shard count the spec wants, the one the cluster was created with, and how
// many the history hosts own between them.
type Shards struct {
	Spec  int `json:"spec"`
	Live  int `json:"live"`
	Owned int `json:"owned"`
}

// Ring is one role's membership ring: how many nodes run the role, and who is in it.
type Ring struct {
	Expected int      `json:"expected"`
	Members  []string `json:"members"`
}

// Store is the datastore as the caller reached it.
type Store struct {
	Kind      string            `json:"kind"`
	Host      string            `json:"host"` // host:port
	Reachable bool              `json:"reachable"`
	Via       string            `json:"via"`             // the node whose tunnel reached it, or would have
	Schemas   map[string]string `json:"schemas"`         // each database's schema version, those versioned
	Error     string            `json:"error,omitempty"` // why it is not reachable
}

// Node is one node of the spec and its roles.
type Node struct {
	Name        string `json:"name"`
	Address     string `json:"address"`
	Reachable   bool   `json:"reachable"`
	Error       string `json:"error,omitempty"` // why it is not reachable
	ClockSynced bool   `json:"clockSynced"`
	Roles       []Role `json:"roles"`
}

// Role is one role on a node: its unit's state, the release it runs, and how the cluster
// sees it.
type Role struct {
	Role    string `json:"role"`
	Unit    string `json:"unit"`              // systemd ActiveState; "missing" when systemd has no such unit, "unreachable" with then node.
	Version string `json:"version"`           // "" when unknown
	Serving *bool  `json:"serving,omitempty"` // frontends only
	InRing  bool   `json:"inRing"`            // in its ring in every view; false without one
	Shards  *int   `json:"shards,omitempty"`  // history only, when read
}

// Fine says r is all it should be: its unit active, serving if it is a frontend, and in its
// ring in every view.
func (r Role) Fine() bool {
	return r.Unit == "active" && (r.Serving == nil || *r.Serving) && r.InRing
}

// Reached is a node of the spec as the workstation reached it: what it said on connecting,
// and its facts; or, when Error is set, why it could not connect or read them.
type Reached struct {
	Hello wire.Hello
	Facts wire.Facts
	Error string
}

// Read reads the cluster c describes: nodes, in spec order, as reached; Temporal through
// each frontend node, by name; store as the caller read it. Every check is made, so the
// page shows all that is wrong, not only the first.
func Read(ctx context.Context, c *spec.Cluster, nodes []Reached, through gate.Cluster, store Store) Status {
	s := Status{Problems: []Problem{}, Datastore: store, Nodes: make([]Node, len(c.Nodes))}
	views, serving := Views(ctx, c, through)
	for i, n := range c.Nodes {
		s.Nodes[i] = node(n, nodes[i], views, serving)
	}
	if len(views) > 0 {
		s.Temporal = temporal(c, views)
		s.ownedShards(ctx, c, through, views[0])
	}
	s.judge(c, views)
	s.Healthy = len(s.Problems) == 0
	return s
}

// Views is the cluster as each frontend node of c that serves sees it, in spec order, and
// which of them serve. One that cannot be read gives no view.
func Views(ctx context.Context, c *spec.Cluster, through gate.Cluster) ([]cluster.View, map[string]bool) {
	var views []cluster.View
	serving := map[string]bool{}
	for _, n := range c.Nodes {
		if !slices.Contains(n.Roles, "frontend") {
			continue
		}
		if ok, err := through.Serving(ctx, n.Name); err != nil || !ok {
			continue
		}
		serving[n.Name] = true
		if v, err := through.Describe(ctx, n.Name); err == nil {
			views = append(views, v)
		}
	}
	return views, serving
}

// node is n's roles: each unit as systemd has it, the release it runs, and whether every
// view has it in its ring.
func node(n spec.Node, r Reached, views []cluster.View, serving map[string]bool) Node {
	out := Node{
		Name:        n.Name,
		Address:     n.Address,
		Reachable:   r.Error == "",
		Error:       r.Error,
		ClockSynced: r.Hello.ClockSynced,
		Roles:       make([]Role, len(n.Roles)),
	}
	for i, role := range n.Roles {
		unit, ok := r.Facts.Units["temporal@"+role+".service"]
		state := "missing"
		switch {
		case !out.Reachable:
			state = "unreachable"
		case ok:
			state = unit.Active
		}
		out.Roles[i] = Role{Role: role, Unit: state, Version: version(unit.Exe, r.Facts.Current), InRing: inRing(views, role, member(n, role))}
		if role == "frontend" {
			s := serving[n.Name]
			out.Roles[i].Serving = &s
		}
	}
	return out
}

// version is the release a role runs: that of the binary its process runs or, when the
// process cannot be seen (not running, or hidden from root), the node's current one.
func version(exe, current string) string {
	if exe != "" {
		return path.Base(path.Dir(exe))
	}
	if current != "" {
		return path.Base(current)
	}
	return ""
}

// inRing says every view has addr in role's ring; with no view, nothing is known.
func inRing(views []cluster.View, role, addr string) bool {
	for _, v := range views {
		if !slices.Contains(v.Rings[role], addr) {
			return false
		}
	}
	return len(views) > 0
}

// temporal is the cluster as views[0] sees it, with every member of any view that no node of
// c runs.
func temporal(c *spec.Cluster, views []cluster.View) *Temporal {
	id := views[0].Identity
	t := &Temporal{
		ClusterName: id.ClusterName, ClusterID: id.ClusterID, ServerVersion: id.ServerVersion, PersistenceStore: id.PersistenceStore, VisibilityStore: id.VisibilityStore, Shards: Shards{Spec: c.Shards, Live: id.Shards}, Rings: map[string]Ring{}, UnknownMembers: []string{},
	}
	for _, role := range spec.Roles {
		members := views[0].Rings[role]
		if members == nil {
			members = []string{}
		}
		t.Rings[role] = Ring{Expected: len(runs(c, role)), Members: members}
	}
	t.UnknownMembers = UnknownMembers(c, views)
	return t
}

// UnknownMembers is every member of any of views' rings that no node of c runs, sorted.
func UnknownMembers(c *spec.Cluster, views []cluster.View) []string {
	unknown := []string{}
	for _, v := range views {
		for role, members := range v.Rings {
			for _, m := range members {
				known := slices.ContainsFunc(runs(c, role), func(n spec.Node) bool {
					return member(n, role) == m
				})
				if !known && !slices.Contains(unknown, m) {
					unknown = append(unknown, m)
				}
			}
		}
	}
	slices.Sort(unknown)
	return unknown
}

// ownedShards reads, through v's frontend, the shards each history host of v's ring owns.
// One that cannot be read counts none.
func (s *Status) ownedShards(ctx context.Context, c *spec.Cluster, through gate.Cluster, v cluster.View) {
	for i, n := range c.Nodes {
		for j, r := range s.Nodes[i].Roles {
			if r.Role != "history" || !slices.Contains(v.Rings["history"], member(n, "history")) {
				continue
			}
			if owns, err := through.Shards(ctx, v.Frontend, member(n, "history")); err == nil {
				s.Nodes[i].Roles[j].Shards = &owns
				s.Temporal.Shards.Owned += owns
			}
		}
	}
}

// judge lists what is wrong: per node, that it cannot be reached, or each role that is not
// active, serving and in its ring; then the cluster's shards and members; then the store.
func (s *Status) judge(c *spec.Cluster, views []cluster.View) {
	for _, n := range s.Nodes {
		if !n.Reachable {
			s.add(n.Name+" is unreachable: "+n.Error, "check that "+n.Name+" ("+n.Address+") is up and its SSH port open")
			continue
		}
		for _, r := range n.Roles {
			s.role(n.Name, r, len(views) > 0)
		}
	}
	if len(views) == 0 {
		s.add("no frontend is serving: the rings and shards cannot be read", "journalctl -u temporal@frontend on the frontend nodes")
	} else {
		t := s.Temporal
		for _, m := range t.UnknownMembers {
			s.add(m+" is in a ring, but the spec runs no role there", "stop Temporal on "+m+", or add it to the spec")
		}
		if t.Shards.Live != c.Shards {
			s.add(fmt.Sprintf("the cluster was created with %d shards, the spec says %d", t.Shards.Live, c.Shards), fmt.Sprintf("set shards: %d", t.Shards.Live))
		}
		if t.Shards.Owned != t.Shards.Live {
			s.add(fmt.Sprintf("history owns %d of %d shards", t.Shards.Owned, t.Shards.Live), "wait a minute and run tops status again: shards move after a history host starts or stops")
		}
	}
	if !s.Datastore.Reachable {
		s.add("the store on "+s.Datastore.Host+" cannot be read: "+s.Datastore.Error, "check that "+s.Datastore.Host+" accepts connections from "+s.Datastore.Via)
	}
}

// role adds the first thing wrong with r on node: its unit, then, when the rings were read,
// whether it serves and is in its ring.
func (s *Status) role(node string, r Role, read bool) {
	journal := "journalctl -u temporal@" + r.Role + " on " + node
	switch {
	case r.Unit != "active":
		s.add(fmt.Sprintf("%s on %s is %s", r.Role, node, r.Unit), journal)
	case !read:
	case r.Serving != nil && !*r.Serving:
		s.add(fmt.Sprintf("the frontend on %s is not serving", node), journal)
	case !r.InRing:
		s.add(fmt.Sprintf("%s on %s is not in the %s ring", r.Role, node, r.Role), journal)
	}
}

func (s *Status) add(what, next string) {
	s.Problems = append(s.Problems, Problem{What: what, Next: next})
}

// runs is every node of c that runs role, in spec order.
func runs(c *spec.Cluster, role string) []spec.Node {
	var nodes []spec.Node
	for _, n := range c.Nodes {
		if slices.Contains(n.Roles, role) {
			nodes = append(nodes, n)
		}
	}
	return nodes
}

// member is n's address in role's ring: its spec address and the role's gRPC port.
func member(n spec.Node, role string) string {
	return fmt.Sprintf("%s:%d", n.Address, render.PortsOf(role).GRPC)
}

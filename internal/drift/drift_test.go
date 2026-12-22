package drift

import (
	"reflect"
	"testing"

	"github.com/2SSK/tops/internal/cluster"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/status"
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

const (
	current = "/opt/temporal/releases/1.31.3"
	applyID = "20261023T140155Z-3b7d"
)

// left is a node as tops left it: its roles' configs written, each role enabled and running
// current's binary.
func left(roles ...string) status.Reached {
	f := wire.Facts{
		Files:   map[string]wire.FileState{},
		Current: current,
		Units:   map[string]wire.UnitState{},
		Applied: &wire.Applied{ApplyID: applyID, Files: map[string]wire.AppliedFile{}, Roles: roles},
	}
	for _, role := range roles {
		p := "/etc/temporal/" + role + ".yaml"
		f.Files[p] = wire.FileState{Exists: true, SHA256: "sha-" + role}
		f.Applied.Files[p] = wire.AppliedFile{SHA256: "sha-" + role}
		f.Units["temporal@"+role+".service"] = wire.UnitState{Active: "active", Enabled: true, MainPID: 100, Exe: current + "/temporal-server"}
	}
	return status.Reached{Facts: f}
}

// views is the lab's rings as each of its three frontends sees them, with extra members.
func views(extra ...string) []cluster.View {
	rings := map[string][]string{
		"frontend": {"10.80.0.11:7233", "10.80.0.12:7233", "10.80.0.13:7233"},
		"history":  append([]string{"10.80.0.11:7234", "10.80.0.12:7234"}, extra...),
		"matching": {"10.80.0.11:7235", "10.80.0.12:7235", "10.80.0.13:7235"},
		"worker":   {"10.80.0.11:7239", "10.80.0.12:7239"},
	}
	return []cluster.View{{Frontend: "vps-01", Rings: rings}, {Frontend: "vps-02", Rings: rings}, {Frontend: "vps-03", Rings: rings}}
}

func reached() []status.Reached {
	full := []string{"frontend", "history", "matching", "worker"}
	return []status.Reached{left(full...), left(full...), left("frontend", "matching")}
}

// TestFindClean: the lab as tops left it has no drift, and each node says which run left it
// and on which release.
func TestFindClean(t *testing.T) {
	d := Find(lab(), reached(), views())
	if d.Drift || !d.RingsRead || len(d.UnknownMembers) != 0 {
		t.Fatalf("drift %+v", d)
	}
	for _, n := range d.Nodes {
		if !n.Reachable || n.ApplyID != applyID || n.Release != "1.31.3" || len(n.Files) != 0 || len(n.Units) != 0 {
			t.Errorf("%s: %+v", n.Name, n)
		}
	}
}

// TestFindNode: each finding a node can have, alone on vps-02, and what is not drift.
func TestFindNode(t *testing.T) {
	unit := "temporal@history.service"
	tests := []struct {
		name  string
		edit  func(f *wire.Facts)
		files []File
		units []Unit
	}{
		{"edited by hand", func(f *wire.Facts) {
			f.Files["/etc/temporal/history.yaml"] = wire.FileState{Exists: true, SHA256: "by hand"}
		}, []File{{Path: "/etc/temporal/history.yaml", Finding: Edited}}, nil},
		{"deleted", func(f *wire.Facts) {
			f.Files["/etc/temporal/history.yaml"] = wire.FileState{}
		}, []File{{Path: "/etc/temporal/history.yaml", Finding: Missing}}, nil},
		{"mode changed: plan shows it, drift does not", func(f *wire.Facts) {
			f.Files["/etc/temporal/history.yaml"] = wire.FileState{Exists: true, SHA256: "sha-history", Mode: "0777"}
		}, nil, nil},
		{"stopped", func(f *wire.Facts) {
			f.Units[unit] = wire.UnitState{Active: "inactive", Enabled: true}
		}, nil, []Unit{{Unit: unit, Finding: Stopped, Active: "inactive"}}},
		{"failed", func(f *wire.Facts) {
			f.Units[unit] = wire.UnitState{Active: "failed", Enabled: true}
		}, nil, []Unit{{Unit: unit, Finding: Stopped, Active: "failed"}}},
		{"unloaded: stopped and disabled", func(f *wire.Facts) {
			delete(f.Units, unit)
		}, nil, []Unit{{Unit: unit, Finding: Stopped, Active: "inactive"}}},
		{"disabled", func(f *wire.Facts) {
			u := f.Units[unit]
			u.Enabled = false
			f.Units[unit] = u
		}, nil, []Unit{{Unit: unit, Finding: Disabled, Active: "active"}}},
		{"running, never enabled by tops", func(f *wire.Facts) {
			f.Applied.Roles = []string{"frontend", "matching", "worker"}
		}, nil, []Unit{{Unit: unit, Finding: Unmanaged, Active: "active"}}},
		{"enabled only, never by tops", func(f *wire.Facts) {
			f.Applied.Roles = []string{"frontend", "matching", "worker"}
			f.Units[unit] = wire.UnitState{Active: "inactive", Enabled: true}
		}, nil, []Unit{{Unit: unit, Finding: Unmanaged, Active: "inactive"}}},
		{"disabled by tops, as node remove does", func(f *wire.Facts) {
			f.Applied.Roles = []string{"frontend", "matching", "worker"}
			f.Units[unit] = wire.UnitState{Active: "inactive"}
		}, nil, nil},
		{"a binary of another release", func(f *wire.Facts) {
			u := f.Units[unit]
			u.Exe = "/opt/temporal/releases/1.30.2/temporal-server"
			f.Units[unit] = u
		}, nil, []Unit{{Unit: unit, Finding: Binary, Active: "active", Release: "1.30.2"}}},
		{"current moved under a running role", func(f *wire.Facts) {
			f.Current = "/opt/temporal/releases/1.32.0"
		}, nil, []Unit{
			{Unit: "temporal@frontend.service", Finding: Binary, Active: "active", Release: "1.31.3"},
			{Unit: unit, Finding: Binary, Active: "active", Release: "1.31.3"},
			{Unit: "temporal@matching.service", Finding: Binary, Active: "active", Release: "1.31.3"},
			{Unit: "temporal@worker.service", Finding: Binary, Active: "active", Release: "1.31.3"},
		}},
		{"its binary replaced in place", func(f *wire.Facts) {
			u := f.Units[unit]
			u.Exe = current + "/temporal-server (deleted)"
			f.Units[unit] = u
		}, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nodes := reached()
			tt.edit(&nodes[1].Facts)
			d := Find(lab(), nodes, views())
			if tt.files == nil {
				tt.files = []File{}
			}
			if tt.units == nil {
				tt.units = []Unit{}
			}
			drifted := len(tt.files)+len(tt.units) > 0
			got := d.Nodes[1]
			if d.Drift != drifted || !reflect.DeepEqual(got.Files, tt.files) || !reflect.DeepEqual(got.Units, tt.units) {
				t.Errorf("drift %v, files %+v, units %+v\nwant drift %v, files %+v, units %+v", d.Drift, got.Files, got.Units, drifted, tt.files, tt.units)
			}
		})
	}
}

// TestFindNeverManaged: a node tops never wrote to has nothing to drift from, unless a role
// runs or is enabled there.
func TestFindNeverManaged(t *testing.T) {
	nodes := reached()
	nodes[2] = status.Reached{Facts: wire.Facts{Files: map[string]wire.FileState{}, Units: map[string]wire.UnitState{}}}
	if d := Find(lab(), nodes, views()); d.Drift || d.Nodes[2].ApplyID != "" || d.Nodes[2].Release != "" {
		t.Errorf("bare node: %+v", d.Nodes[2])
	}
	nodes[2].Facts.Units["temporal@matching.service"] = wire.UnitState{Active: "active", Enabled: true}
	d := Find(lab(), nodes, views())
	want := []Unit{{Unit: "temporal@matching.service", Finding: Unmanaged, Active: "active"}}
	if !d.Drift || !reflect.DeepEqual(d.Nodes[2].Units, want) {
		t.Errorf("matching run by hand: %+v", d.Nodes[2])
	}
}

// TestFindUnreachable: a node that could not be read has no findings, and says why.
func TestFindUnreachable(t *testing.T) {
	nodes := reached()
	nodes[2] = status.Reached{Error: "dial tcp 10.80.0.13:22: connect: no route to host"}
	d := Find(lab(), nodes, views())
	n := d.Nodes[2]
	if d.Drift || n.Reachable || n.Error == "" || len(n.Files) != 0 || len(n.Units) != 0 {
		t.Errorf("%+v", n)
	}
}

// TestFindRings: a member no node of the spec runs is drift, seen in any view; with no
// frontend serving, the rings are not read.
func TestFindRings(t *testing.T) {
	v := views()
	v[2].Rings = map[string][]string{"history": {"10.80.0.11:7234", "10.80.0.12:7234", "10.80.0.13:7234"}}
	d := Find(lab(), reached(), v)
	if !d.Drift || !reflect.DeepEqual(d.UnknownMembers, []string{"10.80.0.13:7234"}) {
		t.Errorf("unknown: %+v", d)
	}
	d = Find(lab(), reached(), nil)
	if d.Drift || d.RingsRead || d.UnknownMembers == nil || len(d.UnknownMembers) != 0 {
		t.Errorf("no view: %+v", d)
	}
}

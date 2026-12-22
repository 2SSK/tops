// Package drift finds what changed on a cluster behind tops' back: each onde as
// its facts have it against applied.json, what tops last left there, and the rings against
// the spec. It renders nothing.
package drift

import (
	"maps"
	"path"
	"slices"

	"github.com/2SSK/tops/internal/cluster"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/status"
	"github.com/2SSK/tops/internal/wire"
)

// The findings.
const (
	Edited    = "edited"    // a file's sha256 is not the one tops wrote
	Missing   = "missing"   // a file tops wrote is gone
	Stopped   = "stopped"   // a role tops enabled is not active
	Disabled  = "disabled"  // a role tops enabled is active, but no longer enabled
	Unmanaged = "unmanaged" // a role tops never enabled is active or enabled
	Binary    = "binary"    // a role runs a release other than current
)

// Report is what drift found.
type Report struct {
	Drift          bool     `json:"drift"`
	Nodes          []Node   `json:"nodes"`          // in spec order
	RingsRead      bool     `json:"ringsRead"`      // a frontend served, so the rings were read
	UnknownMembers []string `json:"unknownMembers"` // in any ring, run by no node of the spec
}

// Node is one node's findings.
type Node struct {
	Name      string `json:"name"`
	Reachable bool   `json:"reachable"`
	Error     string `json:"error,omitempty"` // why it could not be read
	ApplyID   string `json:"applyId"`         // the run that last changed applied.json; "" if tops never did
	Release   string `json:"release"`         // the release current points to; "" without one
	Files     []File `json:"files"`
	Units     []Unit `json:"units"`
}

// File is a file tops wrote that is not as it wrote it.
type File struct {
	Path    string `json:"path"`
	Finding string `json:"finding"` // Edited or Missing
}

// Unit is a role's unit that is not as tops left it.
type Unit struct {
	Unit    string `json:"unit"`              // temporal@history.service
	Finding string `json:"finding"`           // Stopped, Disabled, Unmanaged or Binary
	Active  string `json:"active"`            // systemd's ActiveState now
	Release string `json:"release,omitempty"` // Binary: the release it runs
}

// Find judges c's nodes as reached, node i's at i, and its rings as views have them. With no
// view, the rings are not judged.
func Find(c *spec.Cluster, nodes []status.Reached, views []cluster.View) Report {
	d := Report{Nodes: make([]Node, len(c.Nodes)), RingsRead: len(views) > 0, UnknownMembers: []string{}}
	for i, n := range c.Nodes {
		d.Nodes[i] = node(n.Name, nodes[i])
		d.Drift = d.Drift || len(d.Nodes[i].Files)+len(d.Nodes[i].Units) > 0
	}
	if d.RingsRead {
		d.UnknownMembers = status.UnknownMembers(c, views)
	}
	d.Drift = d.Drift || len(d.UnknownMembers) > 0
	return d
}

// node is one node's findings, none when it could not be read.
func node(name string, r status.Reached) Node {
	n := Node{Name: name, Reachable: r.Error == "", Error: r.Error, Files: []File{}, Units: []Unit{}}
	if !n.Reachable {
		return n
	}
	if a := r.Facts.Applied; a != nil {
		n.ApplyID = a.ApplyID
	}
	if r.Facts.Current != "" {
		n.Release = path.Base(r.Facts.Current)
	}
	n.Files, n.Units = files(r.Facts), units(r.Facts)
	return n
}

// files is each file applied.json holds that is not on the node as tops wrote it, by path.
func files(f wire.Facts) []File {
	out := []File{}
	if f.Applied == nil {
		return out
	}
	for _, p := range slices.Sorted(maps.Keys(f.Applied.Files)) {
		switch live := f.Files[p]; {
		case !live.Exists:
			out = append(out, File{Path: p, Finding: Missing})
		case live.SHA256 != f.Applied.Files[p].SHA256:
			out = append(out, File{Path: p, Finding: Edited})
		}
	}
	return out
}

// units is each role's unit not as tops left it, in spec.Roles order. A role tops disabled,
// as node remove does, is no longer in applied.json: stopped is how tops left it.
func units(f wire.Facts) []Unit {
	var enabled []string
	if f.Applied != nil {
		enabled = f.Applied.Roles
	}
	out := []Unit{}
	for _, role := range spec.Roles {
		name := "temporal@" + role + ".service"
		u, loaded := f.Units[name]
		if !loaded {
			u.Active = "inactive"
		}
		if finding, release := judge(u, slices.Contains(enabled, role), f.Current); finding != "" {
			out = append(out, Unit{Unit: name, Finding: finding, Active: u.Active, Release: release})
		}
	}
	return out
}

// judge is what is wrong with a role's unit u, ours when tops enabled it: stopped or
// disabled; running or enabled though tops never enabled it; or running a binary that is not
// current's, then with the release it is from.
func judge(u wire.UnitState, ours bool, current string) (finding, release string) {
	switch {
	case ours && u.Active != "active":
		return Stopped, ""
	case ours && !u.Enabled:
		return Disabled, ""
	case !ours && (u.Active == "active" || u.Enabled):
		return Unmanaged, ""
	case u.Exe != "" && path.Dir(u.Exe) != current:
		return Binary, path.Base(path.Dir(u.Exe))
	}
	return "", ""
}

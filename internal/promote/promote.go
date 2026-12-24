// Package promote writes one environment's proven values into another's files
// : what tops diff lists as promotable, never the target's identity, and never
// temporal.version, which upgrade changes. It edits the target's files at the lines it
// changes, so the the rest of each file, comments, blank lines and order, stays as it was.
package promote

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/2SSK/tops/internal/catalog"
	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/term"
	"go.yaml.in/yaml/v3"
)

// Groups are what --only selects: versions (temporal.cli, and temporal.version shown),
// namespaces, and settings (temporal.logLevel and the overrides).
var Groups = []string{"versions", "namespaces", "settings"}

// group is the group of a promotable path.
func group(path string) string {
	switch {
	case path == "temporal.version" || path == "temporal.cli":
		return "versions"
	case strings.HasPrefix(path, "namespaces."):
		return "namespaces"
	}
	return "settings"
}

// The actions of an edit
const (
	Add    = "add"
	Change = "change"
	Remove = "remove"
)

// Edit is one value promote changes in a file of the target.
type Edit struct {
	Path   string `json:"path"`          // temporal.logLevel, namespaces.drills, frontend.namespaceRPS
	Action string `json:"action"`        // Add, Change or Remove
	Was    string `json:"was,omitempty"` // a scalar's value in the target before
	Now    string `json:"now,omitempty"` // a scalar's value after
}

// File is one file of the target that promote changes.
type File struct {
	File  string `json:"file"` // relative to the fleet root
	Edits []Edit `json:"edits"`
	doc   *doc
	after []byte
}

// Promotion is what promoting one environment into another writes.
type Promotion struct {
	Files   []File   `json:"files"`             // cluster.yaml first
	Version *Version `json:"version,omitempty"` // temporal.version differs: shown, not written
	Skipped []string `json:"skipped"`           // --partial: keys the target's minor does not know
}

// Version is temporal.version in each environment, when they differ.
type Version struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// Plan is the promotion of from's promotable values into to, of groups only when it names
// any. A setting the catalog of to's minor does not know refuses it, unless partial leaves
// that setting out.
func Plan(from, to *fleet.Env, groups []string, partial bool) (*Promotion, error) {
	d, err := fleet.Diff(from, to)
	if err != nil {
		return nil, err
	}
	pl, err := newPlanner(from, to)
	if err != nil {
		return nil, err
	}
	pl.groups = groups
	return pl.plan(d.Promotable, partial)
}

// plan plans diffs, then refuses settings to's minor does not know unless partial.
func (pl *planner) plan(diffs []fleet.Difference, partial bool) (*Promotion, error) {
	for _, diff := range diffs {
		if err := pl.edit(diff); err != nil {
			return nil, err
		}
	}
	if err := pl.finish(); err != nil {
		return nil, err
	}
	if len(pl.unknown) > 0 && !partial {
		return nil, &term.UserError{
			Code: "refused.unknown_setting",
			What: strings.Join(pl.unknown, ", ") + ": not a setting of Temporal " + pl.toCat.Temporal,
			Why:  pl.to.Name + " runs " + pl.to.Cluster.Temporal.Version + "; " + pl.fromEnv.Name + " runs " + pl.fromEnv.Cluster.Temporal.Version,
			Fix:  "upgrade " + pl.to.Name + " first, or add --partial to promote the rest",
		}
	}
	return pl.promotion(), nil
}

// promotion is what pl planned: each file it edits, with its content after.
func (pl *planner) promotion() *Promotion {
	p := &Promotion{Files: []File{}, Version: pl.version, Skipped: append([]string{}, pl.unknown...)}
	for _, d := range []*doc{pl.cluster, pl.overrides} {
		if len(d.edits) > 0 {
			p.Files = append(p.Files, File{File: d.file, Edits: d.edits, doc: d, after: d.apply()})
		}
	}
	return p
}

func (p *Promotion) Write(root string) error {
	for i, f := range p.Files {
		if err := os.WriteFile(filepath.Join(root, f.File), f.after, f.doc.mode); err != nil {
			return errors.Join(fmt.Errorf("write %s: %w", f.File, err), (&Promotion{Files: p.Files[:i]}).Restore(root))
		}
	}
	return nil
}

// Restore puts promotion's files back as they were: its content, or no file.
func (p *Promotion) Restore(root string) error {
	var errs []error
	for _, f := range p.Files {
		path := filepath.Join(root, f.File)
		if f.doc.existed {
			errs = append(errs, os.WriteFile(path, f.doc.before, f.doc.mode))
		} else if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// planner plans the edits of to's cluster.yaml and overrides.yaml from from's.
type planner struct {
	fromEnv, to              *fleet.Env
	from, cluster            *doc // from's cluster.yaml, and to's
	fromOverrides, overrides *doc
	fromCat, toCat           *catalog.Catalog
	added                    []*yaml.Node // namespace items to add, from from's cluster.yaml
	addedSettings            [][]string   // override entires to add, as from's lines
	groups                   []string     // the groups to promote; nil is all
	version                  *Version
	unknown                  []string // settings to's minor does not know
}

func newPlanner(from, to *fleet.Env) (*planner, error) {
	pl := &planner{fromEnv: from, to: to}
	var err error
	for _, r := range []struct {
		d   **doc
		env *fleet.Env
		f   string
	}{
		{&pl.from, from, "cluster.yaml"}, {&pl.cluster, to, "cluster.yaml"},
		{&pl.fromOverrides, from, "overrides.yaml"}, {&pl.overrides, to, "overrides.yaml"},
	} {
		if *r.d, err = readDoc(r.env.Root, filepath.Join("environments", r.env.Name, r.f)); err != nil {
			return nil, err
		}
	}
	if pl.fromCat, err = from.Catalog(); err != nil {
		return nil, err
	}
	if pl.toCat, err = to.Catalog(); err != nil {
		return nil, err
	}
	return pl, nil
}

// edit plans one promotable difference of the groups pl promotes: temporal.version is only
// noted, and a setting the catalog of to's minor does not know is noted and left out.
func (pl *planner) edit(diff fleet.Difference) error {
	key, setting := strings.CutPrefix(diff.Path, "overrides.")
	switch {
	case len(pl.groups) > 0 && !slices.Contains(pl.groups, group(diff.Path)):
	case diff.Path == "temporal.version":
		pl.version = &Version{From: fmt.Sprint(diff.From), To: fmt.Sprint(diff.To)}
	case strings.HasPrefix(diff.Path, "temporal."):
		return pl.scalar(diff)
	case strings.HasPrefix(diff.Path, "namespaces."):
		pl.namespace(strings.TrimPrefix(diff.Path, "namespaces."))
	case setting && diff.From != nil && !pl.knows(key):
		pl.unknown = append(pl.unknown, key)
	case setting:
		pl.override(key)
	}
	return nil
}

// knows reports whether the catalog of to's minor has key.
func (pl *planner) knows(key string) bool {
	_, ok := pl.toCat.Lookup(key)
	return ok
}

// scalar plans temporal.<key> set to from's value: in place, or added to temporal:.
func (pl *planner) scalar(diff fleet.Difference) error {
	d := pl.cluster
	key := strings.TrimPrefix(diff.Path, "temporal.")
	value := fmt.Sprint(diff.From)
	_, t := get(d.root, "temporal") // validate has it a mapping with a version
	switch _, v := get(t, key); {
	case v != nil:
		d.setScalar(v, value)
	case t.Style&yaml.FlowStyle != 0:
		return blockOnly(d.file, "temporal")
	default:
		d.insertAfter(last(t), []string{strings.Repeat(" ", t.Content[0].Column-1) + key + ": " + value})
	}
	d.edits = append(d.edits, Edit{Path: diff.Path, Action: Change, Was: fmt.Sprint(diff.To), Now: value})
	return nil
}

// namespace plans namespace name as from has it: its retention changed, its item removed, or
// its item added (by finish, with the others added).
func (pl *planner) namespace(name string) {
	d := pl.cluster
	fi, ti := item(pl.from.root, name), item(d.root, name)
	path := "namespaces." + name
	switch {
	case fi == nil:
		d.replace(ti.Line, last(ti), nil)
		d.edits = append(d.edits, Edit{Path: path, Action: Remove, Was: retention(ti)})
	case ti == nil:
		pl.added = append(pl.added, fi)
		d.edits = append(d.edits, Edit{Path: path, Action: Add, Now: retention(fi)})
	default:
		_, tv := get(ti, "retention")
		_, fv := get(fi, "retention")
		if tv != nil && fv != nil {
			d.setScalar(tv, pl.from.token(fv))
		} else {
			d.replace(ti.Line, last(ti), reindent(pl.from.span(fi.Line, last(fi)), d.indent(ti.Line)))
		}
		d.edits = append(d.edits, Edit{Path: path, Action: Change, Was: retention(ti), Now: retention(fi)})
	}
}

// override plans key's entry in to's overrides.yaml as from's  file has it: replaced, removed,
// or added (by finish, with the others added).
func (pl *planner) override(key string) {
	fk, fv := entry(pl.fromOverrides, pl.fromCat, key)
	tk, tv := entry(pl.overrides, pl.toCat, key)
	d := pl.overrides
	switch {
	case fk == nil:
		d.replace(tk.Line, last(tv), nil)
		d.edits = append(d.edits, Edit{Path: key, Action: Remove})
	case tk == nil:
		pl.addedSettings = append(pl.addedSettings, pl.fromOverrides.span(fk.Line, last(fv)))
		d.edits = append(d.edits, Edit{Path: key, Action: Add})
	default:
		d.replace(tk.Line, last(tv), pl.fromOverrides.span(fk.Line, last(fv)))
		d.edits = append(d.edits, Edit{Path: key, Action: Change})
	}
}

// finish plans the namespaces and override entries to add, after what each file has.
func (pl *planner) finish() error {
	if len(pl.added) > 0 {
		var lines []string
		for _, n := range pl.added {
			lines = append(lines, pl.from.span(n.Line, last(n))...)
		}
		if err := appendItems(pl.cluster, "namespaces", lines); err != nil {
			return err
		}
	}
	if len(pl.addedSettings) > 0 {
		var lines []string
		for _, e := range pl.addedSettings {
			lines = append(lines, e...)
		}
		return appendEntries(pl.overrides, lines)
	}
	return nil
}

// appendItems plans items, from's lines, at the end of key's block list in d: after its last
// item, under a key with no list yet, or under a new key at the end of the file.
func appendItems(d *doc, key string, lines []string) error {
	k, seq := get(d.root, key)
	switch {
	case k == nil:
		d.insertAfter(len(d.lines), append([]string{key + ":"}, reindent(lines, 2)...))
	case seq.Kind == yaml.SequenceNode && seq.Style&yaml.FlowStyle == 0 && len(seq.Content) > 0:
		d.insertAfter(last(seq), reindent(lines, d.indent(seq.Content[0].Line)))
	case seq.Kind == yaml.SequenceNode && len(seq.Content) > 0:
		return blockOnly(d.file, key)
	default: // key: or key: []
		line := d.lines[k.Line-1]
		d.replace(k.Line, k.Line, append([]string{line[:k.Column-1] + key + ":"}, reindent(lines, k.Column+1)...))
	}
	return nil
}

// appendEntries plans entries, whole lines, after the last entry of d's top mapping; in place
// of an empty {} one; or as the whole of a file that sets nothing.
func appendEntries(d *doc, lines []string) error {
	switch {
	case d.root == nil:
		d.insertAfter(len(d.lines), lines)
	case len(d.root.Content) == 0:
		d.replace(d.root.Line, d.root.Line, lines)
	case d.root.Style&yaml.FlowStyle != 0:
		return blockOnly(d.file, "the top mapping")
	default:
		d.insertAfter(last(d.root), lines)
	}
	return nil
}

// blockOnly is the error for a part of file promote cannot eidt in place.
func blockOnly(file, what string) error {
	return &term.UserError{
		Code: "spec.unsupported",
		What: "promote cannot edit " + what + " in " + file,
		Why:  "it edits block mappings and lists in place, one line per entry",
		Fix:  "write " + what + " in " + file + " as a block, then promote again",
	}
}

// item is the item of root's namespaces whose name is name, nil if none.
func item(root *yaml.Node, name string) *yaml.Node {
	_, seq := get(root, "namespaces")
	if seq == nil {
		return nil
	}
	for _, n := range seq.Content {
		if _, v := get(n, "name"); v != nil && v.Value == name {
			return n
		}
	}
	return nil
}

// retention is a namespace item's retention, "" when it sets none
func retention(n *yaml.Node) string {
	if _, v := get(n, "retention"); v != nil {
		return v.Value
	}
	return ""
}

// entry is key's key and value nodes in d's top mapping, the file's spelling of it
// matched through c.
func entry(d *doc, c *catalog.Catalog, key string) (*yaml.Node, *yaml.Node) {
	if d.root == nil {
		return nil, nil
	}
	for i := 0; i+1 < len(d.root.Content); i += 2 {
		if s, ok := c.Lookup(d.root.Content[i].Value); ok && s.Key == key {
			return d.root.Content[i], d.root.Content[i+1]
		}
	}
	return nil, nil
}

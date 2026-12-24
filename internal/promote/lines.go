package promote

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// doc is one YAML file of an environment as lines, its top mapping, and the line edits
// planned on it. Edits name lines as the file has them now; apply makes them bottom first,
// so none moves another.
type doc struct {
	file    string // relative to the fleet root
	existed bool
	mode    os.FileMode
	before  []byte
	lines   []string
	root    *yaml.Node // the top mapping; nil when the file sets nothing
	ops     []op
	edits   []Edit
}

// op replaces lines first to last (1-based, inclusive) with lines. An insertion before line
// n is first n, last n-1.
type op struct {
	first, last int
	lines       []string
}

// readDoc reads file under root. A file that does not exist is an empty one, created by
// apply if anything is added to it.
func readDoc(root, file string) (*doc, error) {
	d := &doc{file: file, mode: 0o644}
	data, err := os.ReadFile(filepath.Clean(filepath.Join(root, file)))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return d, nil
	case err != nil:
		return nil, err
	}
	info, err := os.Stat(filepath.Join(root, file))
	if err != nil {
		return nil, err
	}
	d.existed, d.mode, d.before = true, info.Mode().Perm(), data
	d.lines = strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(data) == 0 {
		d.lines = nil
	}
	var n yaml.Node
	if err := yaml.Unmarshal(data, &n); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if len(n.Content) > 0 && n.Content[0].Kind == yaml.MappingNode {
		d.root = n.Content[0]
	}
	return d, nil
}

// replace plans lines in place of lines first to last.
func (d *doc) replace(first, last int, lines []string) {
	d.ops = append(d.ops, op{first: first, last: last, lines: lines})
}

// insertAfter plans lines after line n; 0 is before the first.
func (d *doc) insertAfter(n int, lines []string) {
	d.replace(n+1, n, lines)
}

// span is lines first to last, a copy.
func (d *doc) span(first, last int) []string {
	return slices.Clone(d.lines[first-1 : last])
}

// apply is the file with its edit made, ending in a newline; nil when nothing is left. It
// makes the ops bottom first, so the lines each names have not moved. Of ops at the same
// place, the later one goes in first, so the earlier ends up above it.
func (d *doc) apply() []byte {
	order := make([]int, len(d.ops))
	for i := range order {
		order[i] = len(order) - 1 - i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return d.ops[b].first - d.ops[a].first
	})
	lines := slices.Clone(d.lines)
	for _, i := range order {
		o := d.ops[i]
		lines = slices.Replace(lines, o.first-1, o.last, o.lines...)
	}
	if len(lines) == 0 {
		return nil
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

// get is key's and value nodes in mapping m; nil, nil when m has no such key.
func get(m *yaml.Node, key string) (*yaml.Node, *yaml.Node) {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil, nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i], m.Content[i+1]
		}
	}
	return nil, nil
}

// last is the last line n and what it hods are on.
func last(n *yaml.Node) int {
	line := n.Line
	for _, c := range n.Content {
		line = max(line, last(c))
	}
	return line
}

// token is scalar n as the file spells it, quotes included.
func (d *doc) token(n *yaml.Node) string {
	line := d.lines[n.Line-1]
	width := len(n.Value)
	if n.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) != 0 {
		width += 2
	}
	return line[n.Column-1 : n.Column-1+width]
}

// setScalar plans scalar n's token replaced with token.
func (d *doc) setScalar(n *yaml.Node, token string) {
	line := d.lines[n.Line-1]
	start := n.Column - 1
	d.replace(n.Line, n.Line, []string{line[:start] + token + line[start+len(d.token(n)):]})
}

// indent is how many spaces line n starts with.
func (d *doc) indent(n int) int {
	line := d.lines[n-1]
	return len(line) - len(strings.TrimLeft(line, " "))
}

// reindent is lines moved from the indentation of the first to by spaces.
func reindent(lines []string, by int) []string {
	from := len(lines[0]) - len(strings.TrimLeft(lines[0], " "))
	out := make([]string, len(lines))
	for i, l := range lines {
		cut := min(from, len(l)-len(strings.TrimLeft(l, " ")))
		out[i] = strings.Repeat(" ", by) + l[cut:]
	}
	return out
}

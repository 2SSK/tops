package cli

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/2SSK/tops/internal/drift"
	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/status"
	"github.com/2SSK/tops/internal/term"
	"github.com/spf13/cobra"
)

// driftDocument is drinft --json.
type driftDocument struct {
	Kind        string `json:"kind"`
	TopsVersion string `json:"topsVersion"`
	Env         string `json:"env"`
	Cluster     string `json:"cluster"`
	drift.Report
}

func newDriftCommand(opts *Options) *cobra.Command {
	return &cobra.Command{
		Use:   "drift",
		Short: "Find what changed behind tops' back: files, role units, binaries, ring members",
		Long: `Compares each node with what tops last left
  there (applied.json), and the rings with the
  spec. It renders nothing, locks nothing and changes nothing. Exits
  2 on drift, 5 when a node
  or the rings could not be read.`,
		GroupID: "look",
		Args:    usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			env, err := loadEnv(cmd, opts)
			if err != nil {
				return err
			}
			doc, err := readDrift(cmd, opts, env)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if opts.JSON {
				err = term.WriteJSON(out, doc)
			} else {
				_, err = io.WriteString(out, driftPage(doc, StyleFor(out, *opts)))
			}
			if err != nil {
				return err
			}
			return doc.exit()
		},
	}
}

// readDrift is app-flow "drift": every node's facts it can reach, and the rings as each
// serving frontend has them. No lock: it changes nothing.
func readDrift(cmd *cobra.Command, opts *Options, env *fleet.Env) (*driftDocument, error) {
	c, errs, err := connectEach(cmd, opts, env)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(cmd.Context(), readLimit)
	defer cancel()
	nodes := reachNodes(ctx, c, errs)
	reader := frontendReader(env, c)
	defer func() { _ = reader.Close() }()
	views, _ := status.Views(ctx, env.Cluster, reader)
	return &driftDocument{
		Kind:        "Drift",
		TopsVersion: Version,
		Env:         env.Name,
		Cluster:     env.Cluster.Cluster,
		Report:      drift.Find(env.Cluster, nodes, views),
	}, nil
}

// exit is unhealthy.unreachable (5) when a node or the rings could not be read, else
// pending.drift (2) on drift: the page already shows it.
func (d *driftDocument) exit() error {
	for _, n := range d.Nodes {
		if !n.Reachable {
			return &term.Reported{Err: &term.UserError{Code: "unhealthy.unreachable", What: n.Name + " is unreachable"}}
		}
	}
	switch {
	case !d.RingsRead:
		return &term.Reported{Err: &term.UserError{Code: "unhealthy.unreachable", What: "no frontend serves: the rings were not read"}}
	case d.Drift:
		return &term.Reported{Err: &term.UserError{Code: "pending.drift", What: "drift on " + d.Env}}
	}
	return nil
}

// driftPage is the human output (app-flow "drift"): a row per node, its findings under it,
// the rings, then what restores it.
func driftPage(d *driftDocument, st term.Style) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%s)  %d nodes\n\n", d.Env, d.Cluster, len(d.Nodes))
	width := len("rings")
	for _, n := range d.Nodes {
		width = max(width, len(n.Name))
	}
	row := func(mark term.Symbol, name string, lines []string) {
		m := st.Mark(mark)
		fmt.Fprintf(&b, "%s %-*s  %s\n", m, width, name, lines[0])
		for _, l := range lines[1:] {
			fmt.Fprintf(&b, "%*s  %s\n", utf8.RuneCountInString(m)+1+width, "", l)
		}
	}
	drifted := 0
	for _, n := range d.Nodes {
		lines := findings(d.Env, n, st)
		switch {
		case !n.Reachable:
			row(term.Fail, n.Name, []string{"unreachable: " + n.Error})
		case len(lines) == 0:
			row(term.OK, n.Name, []string{"no drift"})
		default:
			drifted++
			row(term.Fail, n.Name, lines)
		}
	}
	switch {
	case !d.RingsRead:
		row(term.Fail, "rings", []string{"not read: no frontend serves"})
	case len(d.UnknownMembers) > 0:
		row(term.Fail, "rings", []string{"unknown " + strings.Join(d.UnknownMembers, ", ") + ": the spec runs no role there"})
	default:
		row(term.OK, "rings", []string{"no unknown members"})
	}
	b.WriteString("\n" + driftFooter(d, drifted))
	return b.String()
}

// driftFooter says how many nodes drifted and what restores their files, or that there is
// no drift when everything was read. Each unit's line says its own fix: apply writes files,
// it does not start, enable or stop a role it already enable.
func driftFooter(d *driftDocument, drifted int) string {
	var b strings.Builder
	switch files := slices.ContainsFunc(d.Nodes, func(n drift.Node) bool { return len(n.Files) > 0 }); {
	case files:
		fmt.Fprintf(&b, "drift on %d node(s). restore the files with: tops -e %s apply\n", drifted, d.Env)
	case drifted > 0:
		fmt.Fprintf(&b, "drift on %d node(s).\n", drifted)
	}
	if len(d.UnknownMembers) > 0 {
		b.WriteString("unknown ring members: stop Temporal there, or add them to the spec\n")
	}
	if !d.Drift && d.exit() == nil {
		b.WriteString("no drift\n")
	}
	return b.String()
}

// findings is a line per finding on n, its files, then its units with their fixes.
func findings(env string, n drift.Node, st term.Style) []string {
	var lines []string
	for _, f := range n.Files {
		if f.Finding == drift.Missing {
			lines = append(lines, st.Mark(term.Remove)+" "+f.Path+"  deleted since "+n.ApplyID)
		} else {
			lines = append(lines, st.Mark(term.Change)+" "+f.Path+"  edited since "+n.ApplyID)
		}
	}
	for _, u := range n.Units {
		unit := strings.TrimSuffix(u.Unit, ".service")
		restart := "tops -e " + env + " restart " + strings.TrimPrefix(unit, "temporal@") + " --node " + n.Name
		switch u.Finding {
		case drift.Stopped:
			lines = append(lines, st.Mark(term.Remove)+" "+unit+"  stopped outside tops (now "+u.Active+"): "+restart)
		case drift.Disabled:
			lines = append(lines, st.Mark(term.Remove)+" "+unit+"  disabled outside tops: systemctl enable "+unit+" on "+n.Name)
		case drift.Unmanaged:
			lines = append(lines, st.Mark(term.Add)+" "+unit+"  enabled or started outside tops (now "+u.Active+"): systemctl disable --now "+unit+" on "+n.Name)
		case drift.Binary:
			lines = append(lines, st.Mark(term.Change)+" "+unit+"  runs "+u.Release+", not current "+n.Release+": "+restart)
		}
	}
	return lines
}

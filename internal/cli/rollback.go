package cli

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"

	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
)

// listed is how many runs rollback list shows. Each node's newest that many hold them all:
// a run newer than one of them on its ndoe is newer still.
const listed = 20

// historyDocument is rollback list --json
type historyDocument struct {
	Kind        string     `json:"kind"`
	TopsVersion string     `json:"topsVersion"`
	Env         string     `json:"env"`
	Cluster     string     `json:"cluster"`
	Applies     []applyRow `json:"applies"`
}

// applyRow is one run, as the records the nodes kept of it tell it.
type applyRow struct {
	ApplyID      string    `json:"applyId"`
	Command      string    `json:"command"`
	By           string    `json:"by"`
	StartedAt    time.Time `json:"startedAt"`
	Nodes        []string  `json:"nodes"`  // the nodes with its record, in spec order
	Result       string    `json:"result"` // the worst of theirs
	Rollbackable bool      `json:"rollbackable"`
	Why          string    `json:"why,omitempty"` // why it cannot be rolled back
}

func newRollbackCommand(opts *Options) *cobra.Command {
	list := &cobra.Command{
		Use:   "list",
		Short: "List the runs the nodes recorded, newest first, and which can be  rolled back",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return rollbackList(cmd, opts)
		},
	}
	rollback := &cobra.Command{
		Use:     "rollback [list]",
		Short:   "List the runs that can be rolled back (rollback list)",
		GroupID: "change",
		Args:    usageArgs(cobra.NoArgs),
		RunE:    list.RunE,
	}
	rollback.AddCommand(list)
	return rollback
}

// rollbackList is app-flow "rollback list": no lock, every node's records merged by run.
func rollbackList(cmd *cobra.Command, opts *Options) error {
	env, err := loadEnv(cmd, opts)
	if err != nil {
		return err
	}
	c, err := connect(cmd, opts, env)
	if err != nil {
		return err
	}
	defer c.Close()
	records := make([][]wire.History, len(c.nodes))
	g, ctx := errgroup.WithContext(cmd.Context())
	for i, n := range c.nodes {
		g.Go(func() error {
			var err error
			records[i], err = n.ListHistory(ctx, listed)
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	names := make([]string, len(env.Cluster.Nodes))
	for i, n := range env.Cluster.Nodes {
		names[i] = n.Name
	}
	doc := &historyDocument{
		Kind:        "ApplyHistory",
		TopsVersion: Version,
		Env:         env.Name,
		Cluster:     env.Cluster.Cluster,
		Applies:     applyRows(names, records),
	}
	out := cmd.OutOrStdout()
	if opts.JSON {
		return term.WriteJSON(out, doc)
	}
	_, err = io.WriteString(out, historyPage(doc, StyleFor(out, *opts)))
	return err
}

// applyRows merges records, node i's at i, into a row per run, the newest listed first.
func applyRows(names []string, records [][]wire.History) []applyRow {
	byID := map[string]*applyRow{}
	changed := map[string]bool{}
	for i, rs := range records {
		for _, h := range rs {
			r := byID[h.ApplyID]
			if r == nil {
				r = &applyRow{ApplyID: h.ApplyID, Command: h.Command, By: h.By, StartedAt: h.StartedAt, Result: h.Result, Nodes: []string{}}
				byID[h.ApplyID] = r
			}
			r.Nodes = append(r.Nodes, names[i])
			if worse[h.Result] > worse[r.Result] {
				r.Result = h.Result
			}
			if r.Why == "" {
				r.Why = notRollbackable(names[i], h)
			}
			changed[h.ApplyID] = changed[h.ApplyID] || len(h.Changes) > 0
		}
	}
	rows := make([]applyRow, 0, len(byID))
	for id, r := range byID {
		if r.Why == "" && !changed[id] {
			r.Why = "nothing changed"
		}
		r.Rollbackable = r.Why == ""
		rows = append(rows, *r)
	}
	slices.SortFunc(rows, func(a, b applyRow) int { return strings.Compare(b.ApplyID, a.ApplyID) })
	return rows[:min(listed, len(rows))]
}

// worse ranks the results a run ends with.
var worse = map[string]int{
	wire.ResultOK:          0,
	wire.ResultInterrupted: 1,
	wire.ResultFailed:      2,
}

// notRollbackable is why h's run cannot be rolled back, as node's record tells it; "" when
// node is no reason.
func notRollbackable(node string, h wire.History) string {
	switch {
	case len(h.Started)+len(h.Stopped) > 0:
		return "it started or stopped roles"
	case len(h.Changes) > 0 && !h.Snapshot:
		return "snapshot rotated on " + node
	}
	return ""
}

// historyPage is a row per run: ✓ when it can be rolled back, else · and why not.
func historyPage(d *historyDocument, st term.Style) string {
	if len(d.Applies) == 0 {
		return fmt.Sprintf("%s (%s): no run recorded on its nodes yet\n", d.Env, d.Cluster)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%s)  runs, newest first\n\n", d.Env, d.Cluster)
	rows := [][]string{{"  apply id", "command", "by", "started", "nodes", "result", ""}}
	for _, r := range d.Applies {
		mark := term.OK
		if !r.Rollbackable {
			mark = term.Skip
		}
		command, _, _ := strings.Cut(r.Command, " ")
		rows = append(rows, []string{st.Mark(mark) + " " + r.ApplyID, command, r.By, r.StartedAt.Local().Format("01-02 15:04"), strconv.Itoa(len(r.Nodes)), r.Result, r.Why})
	}
	b.WriteString(markTable(rows))
	return b.String()
}

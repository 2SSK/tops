package cli

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"

	"github.com/2SSK/tops/internal/cluster"
	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/gate"
	"github.com/2SSK/tops/internal/plan"
	"github.com/2SSK/tops/internal/rollout"
	"github.com/2SSK/tops/internal/runlog"
	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
)

// listed is how many runs rollback list shows. Each node's newest that many hold them all:
// a run newer than one of them on its node is newer still.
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
		Short: "List the runs the nodes recorded, newest first, and which can be rolled back",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return rollbackList(cmd, opts)
		},
	}
	var yes bool
	rollback := &cobra.Command{
		Use:   "rollback [list | <apply-id>]",
		Short: "Bring back what a run changed, rolling as apply does; with no id, list the runs",
		Long: `Restores each node's files from the run's
  snapshot: what restarted nothing at once, then
  each role it restarted, one node at a time between its gates. A
  unique prefix of the apply id
  will do. The rollback is itself a run that can be rolled back.`,
		Example: `  tops -e lab rollback
    tops -e lab rollback 20261023T1530`,
		GroupID: "change",
		Args:    usageArgs(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return rollbackList(cmd, opts)
			}
			return runChange(cmd, opts, "rollback", func(env *fleet.Env, req wire.Request, doc *rolloutDocument, log *runlog.Run) error {
				return rollback(cmd, opts, env, req, args[0], yes, doc, log)
			})
		},
	}
	rollback.Flags().BoolVarP(&yes, "yes", "y", false, "roll back without asking")
	rollback.AddCommand(list)
	return rollback
}

// rollbackList is app-flow "rollback list": no lock, ever node's records merged by run.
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
	records, err := histories(cmd.Context(), c, listed)
	if err != nil {
		return err
	}
	rows := applyRows(nodeNames(env), records)
	doc := &historyDocument{
		Kind:        "ApplyHistory",
		TopsVersion: Version,
		Env:         env.Name,
		Cluster:     env.Cluster.Cluster,
		Applies:     rows[:min(listed, len(rows))],
	}
	out := cmd.OutOrStdout()
	if opts.JSON {
		return term.WriteJSON(out, doc)
	}
	_, err = io.WriteString(out, historyPage(doc, StyleFor(out, *opts)))
	return err
}

// histories is every node's newest records, up to limit, node i's at i.
func histories(ctx context.Context, c *connected, limit int) ([][]wire.History, error) {
	records := make([][]wire.History, len(c.nodes))
	g, ctx := errgroup.WithContext(ctx)
	for i, n := range c.nodes {
		g.Go(func() error {
			var err error
			records[i], err = n.ListHistory(ctx, limit)
			return err
		})
	}
	return records, g.Wait()
}

// nodeNames is env's nodes' names, in spec order.
func nodeNames(env *fleet.Env) []string {
	names := make([]string, len(env.Cluster.Nodes))
	for i, n := range env.Cluster.Nodes {
		names[i] = n.Name
	}
	return names
}

// applyRows merges records, node i's at i, into a row per run, the newest first.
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
	return rows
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

// kept is how many records a node keeps: rollback <id> looks for the run amog them all.
const kept = 100

// rollback is app-flow "rollback <apply-id>": under the lock, the one run prefix names among
// the nodes' records, each node's record of it undone, the confirmation, then the rollout.
func rollback(cmd *cobra.Command, opts *Options, env *fleet.Env, req wire.Request, prefix string, yes bool, doc *rolloutDocument, log *runlog.Run) error {
	if _, _, err := checkedSpec(cmd.Context(), env); err != nil {
		return err
	}
	return locked(cmd, opts, env, req, "rollback "+prefix, func(ctx context.Context, c *connected, reader *cluster.Reader) error {
		records, err := histories(ctx, c, kept)
		if err != nil {
			return err
		}
		run, err := pick(env, applyRows(nodeNames(env), records), prefix)
		if err != nil {
			return err
		}
		targets := undoTargets(env, records, run.ApplyID)
		for _, t := range targets {
			doc.Plan = append(doc.Plan, t.Plan)
		}
		out, st := pageOut(cmd, opts)
		g := gate.Gate{Cluster: reader, Nodes: env.Cluster.Nodes, Shards: env.Cluster.Shards, Clock: gate.System}
		if _, err := io.WriteString(out, rollbackPage(env, run, doc.Plan, g, st)); err != nil {
			return err
		}
		if err := confirm(ctx, opts, yes, cmd.InOrStdin(), cmd.ErrOrStderr(), rollbackQuestion(env, run.ApplyID, doc.Plan), "not rolling back "+run.ApplyID); err != nil {
			return err
		}
		record, err := newRecord(env, req, "rollback "+run.ApplyID)
		if err != nil {
			return err
		}
		a := &rollout.Apply{Targets: targets, Calls: c, Gate: g, Restore: run.ApplyID, Record: record, Now: time.Now}
		return runApply(ctx, &progress{out: out, live: liveLine(cmd, opts), style: st, now: time.Now}, a, doc, log)
	})
}

// undoTargets is a target per node whose record of the run id changes files there, node i's
// records at i, each undoing that record.
func undoTargets(env *fleet.Env, records [][]wire.History, id string) []rollout.Target {
	var targets []rollout.Target
	for i, rs := range records {
		for _, h := range rs {
			if h.ApplyID == id && len(h.Changes) > 0 {
				targets = append(targets, rollout.Undo(env.Cluster.Nodes[i], i, h))
			}
		}
	}
	return targets
}

// pick is the run of rows whose apply id starts with prefix: the only one, and one that can
// be rolled back.
func pick(env *fleet.Env, rows []applyRow, prefix string) (applyRow, error) {
	var ids []string
	var run applyRow
	for _, r := range rows {
		if strings.HasPrefix(r.ApplyID, prefix) {
			ids, run = append(ids, r.ApplyID), r
		}
	}
	switch {
	case len(ids) == 0:
		return run, &term.UserError{
			Code: "usage.invalid",
			What: "no run " + prefix + " on " + env.Name,
			Why:  "no node of it has a record of one",
			Fix:  "tops -e " + env.Name + " rollback list",
		}
	case len(ids) > 1:
		return run, &term.UserError{
			Code: "usage.invalid",
			What: prefix + " names " + strconv.Itoa(len(ids)) + " runs",
			Why:  strings.Join(ids, ", "),
			Fix:  "give more of the apply id",
		}
	case !run.Rollbackable:
		return run, &term.UserError{
			Code: "refused.not_rollbackable",
			What: "cannot roll back " + run.ApplyID,
			Why:  run.Why,
			Fix:  "apply a fix forward",
		}
	}
	return run, nil
}

// rollbackPage is what rolling back run brings back on each node, the roles it restarts,
// and a warning for each that has no other instance to take over.
func rollbackPage(env *fleet.Env, run applyRow, nodes []plan.NodePlan, g gate.Gate, st term.Style) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%s)  roll back %s: %s by %s, %s\n", env.Name, env.Cluster.Cluster, run.ApplyID, run.Command, run.By, run.Result)
	restarts := 0
	for _, n := range nodes {
		b.WriteString(nodePage(n, st))
		restarts += countOf(n.Roles, func(r plan.RoleChange) bool {
			return r.Restart
		})
	}
	b.WriteString(alone(nodes, g, st))
	fmt.Fprintf(&b, "\n%d nodes change · %d restarts\n", len(nodes), restarts)
	return b.String()
}

// rollbackQuestion is the confirmation rollback of id asks, naming the nodes it changes.
func rollbackQuestion(env *fleet.Env, id string, nodes []plan.NodePlan) string {
	names := make([]string, len(nodes))
	for i, n := range nodes {
		names[i] = n.Name
	}
	return fmt.Sprintf("roll back %s on %s (%s: %s)?", id, env.Name, env.Cluster.Cluster, strings.Join(names, ", "))
}

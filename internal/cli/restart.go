package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/2SSK/tops/internal/cluster"
	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/gate"
	"github.com/2SSK/tops/internal/plan"
	"github.com/2SSK/tops/internal/rollout"
	"github.com/2SSK/tops/internal/runlog"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
	"github.com/spf13/cobra"
)

// restartFlags are restart's flags: apply's, and --all.
type restartFlags struct {
	applyFlags
	all bool
}

func newRestartCommand(opts *Options) *cobra.Command {
	var f restartFlags
	cmd := &cobra.Command{
		Use:   "restart <role> [--node N] | --all",
		Short: "Restart a Temporal role, safely, one node at a time",
		Long: `Refuses unless the role's ring is whole on
  every other node, and for history that all
  shards are owned. Waits until the role is back in its ring
  (SERVING for frontend, owning shards
  for history) before the next node. Stops at the first that does
  not come back.`,
		Example: `  tops -e lab restart history
    tops -e lab restart matching --node vps-03
    tops -e lab restart --all -y`,
		GroupID: "change",
		Args:    usageArgs(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runChange(cmd, opts, "restart", func(env *fleet.Env, req wire.Request, doc *rolloutDocument, log *runlog.Run) error {
				return restart(cmd, opts, env, req, f, args, doc, log)
			})
		},
	}
	cmd.Flags().BoolVar(&f.all, "all", false, "every role on every node, history first, worker last")
	cmd.Flags().StringVar(&f.node, "node", "", "only this node")
	cmd.Flags().BoolVar(&f.force, "force", false, "skip the check before the restart on --node (asks for the ndoe name)")
	cmd.Flags().BoolVarP(&f.yes, "yes", "y", false, "do not ask")
	return cmd
}

// roles is the roles restart restarts: the one in args, or with --all every one.
func (f restartFlags) roles(env *fleet.Env, args []string) ([]string, error) {
	if err := f.check(env); err != nil {
		return nil, err
	}
	switch {
	case f.all && len(args) == 0:
		return spec.Roles, nil
	case f.all || len(args) == 0:
		return nil, &term.UserError{Code: "usage.invalid", What: "restart takes a role or --all", Why: "the roles are " + strings.Join(spec.Roles, ", "), Fix: "tops -e " + env.Name + " restart history"}
	case !slices.Contains(spec.Roles, args[0]):
		return nil, &term.UserError{Code: "usage.invalid", What: args[0] + " is not a role", Why: "the roles are " + strings.Join(spec.Roles, ", ")}
	}
	if err := runs(env, args[0], f.node); err != nil {
		return nil, err
	}
	return []string{args[0]}, nil
}

// runs refuses a role that no node runs, or node does not when it is not "".
func runs(env *fleet.Env, role, node string) error {
	for _, n := range env.Cluster.Nodes {
		if (node == "" || n.Name == node) && slices.Contains(n.Roles, role) {
			return nil
		}
	}
	if node == "" {
		return &term.UserError{Code: "usage.invalid", What: "no node of " + env.Name + " runs " + role}
	}
	i := slices.IndexFunc(env.Cluster.Nodes, func(n spec.Node) bool {
		return n.Name == node
	})
	return &term.UserError{
		Code: "usage.invalid",
		What: node + " does not run " + role,
		Why:  "it runs " + strings.Join(env.Cluster.Nodes[i].Roles, ", "),
	}
}

// restartTargets is every node that runs one of roles, or node only, each restarting those
// it runs and changing nothing else.
func restartTargets(env *fleet.Env, roles []string, node string) []rollout.Target {
	var targets []rollout.Target
	for i, n := range env.Cluster.Nodes {
		if node != "" && n.Name != node {
			continue
		}
		p := plan.NodePlan{Name: n.Name, Reachable: true, Roles: []plan.RoleChange{}, Files: []plan.FileChange{}}
		for _, role := range n.Roles {
			if slices.Contains(roles, role) {
				p.Roles = append(p.Roles, plan.RoleChange{Role: role, Action: plan.Keep, Restart: true})
			}
		}
		if len(p.Roles) > 0 {
			targets = append(targets, rollout.Target{Node: rollout.Node{Node: n}, Index: i, Plan: p})
		}
	}
	return targets
}

// moves is what a restart of each role costs while it is away.
var moves = map[string]string{
	"history":  "shards move for ~30 s each",
	"matching": "task queues move for a few seconds each",
	"frontend": "clients reconnect to another frontend",
	"worker":   "system workflows wait a few seconds each",
}

// restartQuestion is the confirmation restart asks: the steps, and what they cost.
func restartQuestion(roles []string, targets []rollout.Target) string {
	names := make([]string, len(targets))
	for i, t := range targets {
		names[i] = t.Name
	}
	if len(roles) > 1 {
		return fmt.Sprintf("restart every role on %s, one role on one node at a time?", strings.Join(names, ", "))
	}
	return fmt.Sprintf("restart %s on %s, one at a time? %s", roles[0], strings.Join(names, ", "), moves[roles[0]])
}

// restart is app-flow "restart": under the lock, the steps, the confirmation, then the
// rollout: each role on each node between its gates, as apply restarts them.
func restart(cmd *cobra.Command, opts *Options, env *fleet.Env, req wire.Request, f restartFlags, args []string, doc *rolloutDocument, log *runlog.Run) error {
	roles, err := f.roles(env, args)
	if err != nil {
		return err
	}
	if _, _, err := checkedSpec(cmd.Context(), env); err != nil {
		return err
	}
	targets := restartTargets(env, roles, f.node)
	for _, t := range targets {
		doc.Plan = append(doc.Plan, t.Plan)
	}
	return locked(cmd, opts, env, req, "restart", func(ctx context.Context, c *connected, reader *cluster.Reader) error {
		out, st := pageOut(cmd, opts)
		g := gate.Gate{Cluster: reader, Nodes: env.Cluster.Nodes, Shards: env.Cluster.Shards, Clock: gate.System}
		for _, role := range roles {
			if w := g.Alone(role); w != "" {
				_, _ = fmt.Fprintf(out, "%s %s\n", st.Mark(term.Warn), w)
			}
		}
		if err := f.confirm(ctx, cmd, opts, restartQuestion(roles, targets), "not restarting "+strings.Join(roles, ", ")+" on "+env.Name); err != nil {
			return err
		}
		record, err := newRecord(env, req, "restart")
		if err != nil {
			return err
		}
		a := &rollout.Apply{Targets: targets, Calls: c, Gate: g, Force: f.force, Record: record, Now: time.Now}
		return runApply(ctx, &progress{out: out, live: liveLine(cmd, opts), style: st, now: time.Now}, a, doc, log)
	})
}

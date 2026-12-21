package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/2SSK/tops/internal/cluster"
	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/gate"
	"github.com/2SSK/tops/internal/plan"
	"github.com/2SSK/tops/internal/remote"
	"github.com/2SSK/tops/internal/rollout"
	"github.com/2SSK/tops/internal/runlog"
	"github.com/2SSK/tops/internal/safety"
	"github.com/2SSK/tops/internal/sizing"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
	"github.com/spf13/cobra"
)

// applyFlags are apply's own flags.
type applyFlags struct {
	node  string
	force bool
	yes   bool
}

func newApplyCommand(opts *Options) *cobra.Command {
	var f applyFlags
	cmd := &cobra.Command{
		Use:     "apply",
		Short:   "Change every node to what the spec says, one role on one node at a time",
		GroupID: "change",
		Args:    usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runChange(cmd, opts, "apply", func(env *fleet.Env, req wire.Request, doc *rolloutDocument, log *runlog.Run) error {
				return apply(cmd, opts, env, req, f, doc, log)
			})
		},
	}
	cmd.Flags().StringVar(&f.node, "node", "", "change this node only")
	cmd.Flags().BoolVar(&f.force, "force", false, "skip the check before each restart on --node (asks for the node name)")
	cmd.Flags().BoolVarP(&f.yes, "yes", "y", false, "apply without asking")
	return cmd
}

// check refuses flags that cannot go together, before any node is dialled.
func (f applyFlags) check(env *fleet.Env) error {
	if err := safety.ForceWithYes(f.force, f.yes); err != nil {
		return err
	}
	names := make([]string, len(env.Cluster.Nodes))
	for i, n := range env.Cluster.Nodes {
		names[i] = n.Name
	}
	switch {
	case f.node != "" && !slices.Contains(names, f.node):
		return &term.UserError{
			Code: "usage.invalid",
			What: env.Name + " has no node " + f.node,
			Why:  "its nodes are " + strings.Join(names, ", "),
		}
	case f.force && f.node == "":
		return &term.UserError{
			Code: "usage.invalid",
			What: "--force needs --node",
			Why:  "it skips the safety check of one node, named by whoever runs it",
			Fix:  "add --node with one of " + strings.Join(names, ", "),
		}
	}
	return nil
}

// apply is app-flow "apply": under the lock, the plan as plan makes it, the confirmation,
// then the run. Nothing to do ends it there, without asking. doc gets the plan and the steps
// as they are known.
func apply(cmd *cobra.Command, opts *Options, env *fleet.Env, req wire.Request, f applyFlags, doc *rolloutDocument, log *runlog.Run) error {
	if err := f.check(env); err != nil {
		return err
	}
	secrets, consts, err := checkedSpec(cmd.Context(), env)
	if err != nil {
		return err
	}
	return locked(cmd, opts, env, req, "apply", func(ctx context.Context, c *connected, reader *cluster.Reader) error {
		p, err := planUnderLock(ctx, env, consts, secrets, c, liveReader{env: env, secrets: secrets, c: c, reader: reader}, f.node)
		if err != nil {
			return err
		}
		doc.Plan = append(doc.Plan, p.Nodes...)
		doc.Refusals = append(doc.Refusals, p.Refusals...)
		out, st := pageOut(cmd, opts)
		g := gate.Gate{Cluster: reader, Nodes: env.Cluster.Nodes, Shards: env.Cluster.Shards, Clock: gate.System}
		if err := p.show(out, applyPage(p, g, st)); err != nil || !p.Changes {
			return err
		}
		if err := f.confirm(ctx, cmd, opts, applyQuestion(env, p), "not applying to "+env.Name); err != nil {
			return err
		}
		record, err := newRecord(env, req, "apply")
		if err != nil {
			return err
		}
		a := &rollout.Apply{Targets: p.changing(), Calls: c, Gate: g, Force: f.force, Record: record, Now: time.Now}
		return runApply(ctx, &progress{out: out, live: liveLine(cmd, opts), style: st, now: time.Now}, a, doc, log)
	})
}

// locked connects to every node of env as the run req, takes the lock for command, and runs
// do under it with the frontends' reader. The lcok is released however do ends.
func locked(cmd *cobra.Command, opts *Options, env *fleet.Env, req wire.Request, command string, do func(context.Context, *connected, *cluster.Reader) error) (err error) {
	c, err := connectAs(cmd, opts, env, req)
	if err != nil {
		return err
	}
	defer c.Close()
	held, ctx, err := remote.Hold(cmd.Context(), c.nodes, lease(env, req, command))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, held.Release(context.WithoutCancel(ctx))) }()
	reader := frontendReader(env, c)
	defer func() { _ = reader.Close() }()
	return do(ctx, c, reader)
}

// planUnderLock is plan's plan, made again under the lock: what apply confirms and runs is
// never older than the lock. node, unless "", is the only node it keeps.
func planUnderLock(ctx context.Context, env *fleet.Env, consts sizing.Constants, secrets fleet.Secrets, c *connected, live liveCalls, node string) (*planDocument, error) {
	sized, err := sizeNodes(ctx, env, consts, secrets, c)
	if err != nil {
		return nil, err
	}
	p, err := planEnv(ctx, env, sized, secrets, c, live)
	if err != nil {
		return nil, err
	}
	p.only(node)
	if err := sameRoles(p.Nodes); err != nil {
		p.Refusals = append(p.Refusals, toRefusal(err))
	}
	return p, nil
}

// show writes page, d's, on out, then is why apply would not start, or nil.
func (d *planDocument) show(out io.Writer, page string) error {
	if _, err := io.WriteString(out, page); err != nil {
		return err
	}
	return d.refused()
}

// only keeps node in the plan, or every node when it is "". Refusals stay: they are the
// cluster's.
func (d *planDocument) only(node string) {
	if node == "" {
		return
	}
	d.targets = slices.DeleteFunc(d.targets, func(t rollout.Target) bool {
		return t.Name != node
	})
	d.Nodes = slices.DeleteFunc(d.Nodes, func(n plan.NodePlan) bool {
		return n.Name != node
	})
	d.pending()
}

// changing is the nodes the plan changes, in spec order.
func (d *planDocument) changing() []rollout.Target {
	return slices.DeleteFunc(slices.Clone(d.targets), func(t rollout.Target) bool {
		return !t.Plan.Changes()
	})
}

// sameRoles refuses a plan that starts or stops a role: bootstrap starts a cluster's roles,
// and apply changes only the ones that run.
func sameRoles(nodes []plan.NodePlan) error {
	var moves []string
	for _, n := range nodes {
		for _, r := range n.Roles {
			if r.Action != plan.Keep {
				moves = append(moves, fmt.Sprintf("%s %ss %s", n.Name, r.Action, r.Role))
			}
		}
	}
	if len(moves) == 0 {
		return nil
	}
	return &term.UserError{
		Code: "refused.role_change",
		What: "not applying",
		Why:  "apply changes only roles that run already: " + strings.Join(moves, ", "),
		Fix:  "run bootstrap if the cluster is new; else put each node's `roles` back",
	}
}

// applyPage is the plan apply asks about, with a warning for each role it restarts that has
// no other instance to take over.
func applyPage(d *planDocument, g gate.Gate, st term.Style) string {
	return changesPage(d, st) + alone(d.Nodes, g, st)
}

// alone warns of each role nodes restart that has no other instance to take over.
func alone(nodes []plan.NodePlan, g gate.Gate, st term.Style) string {
	var b strings.Builder
	for _, role := range spec.Roles {
		restarts := slices.ContainsFunc(nodes, func(n plan.NodePlan) bool {
			return slices.ContainsFunc(n.Roles, func(r plan.RoleChange) bool {
				return r.Role == role && r.Restart
			})
		})
		if w := g.Alone(role); restarts && w != "" {
			b.WriteString(st.Mark(term.Warn) + " " + w + "\n")
		}
	}
	return b.String()
}

// confirm asks question before anything changes, or with --force the node's name; not is
// the refusal's what.
func (f applyFlags) confirm(ctx context.Context, cmd *cobra.Command, opts *Options, question, not string) error {
	if f.force {
		return confirmForce(ctx, opts, cmd.InOrStdin(), cmd.ErrOrStderr(), f.node, not)
	}
	return confirm(ctx, opts, f.yes, cmd.InOrStdin(), cmd.ErrOrStderr(), question, not)
}

// applyQuestion is the confirmation apply asks (design brief "Confirmations and typed
// input"), naming the nodes it changes.
func applyQuestion(env *fleet.Env, p *planDocument) string {
	var names []string
	for _, t := range p.changing() {
		names = append(names, t.Name)
	}
	return fmt.Sprintf("apply to %s (%s: %s)?", env.Name, env.Cluster.Cluster, strings.Join(names, ", "))
}

// runApply runs a as p follows it, then says what it did and, unless it only restarted, how
// to undo it.
func runApply(ctx context.Context, p *progress, a *rollout.Apply, doc *rolloutDocument, log *runlog.Run) error {
	a.Began, a.Report = p.began, p.logged(log)
	if err := p.follow(ctx, a.Run, doc); err != nil {
		return err
	}
	done := fmt.Sprintf("%d restarts", countOf(doc.Steps, func(s rollout.Step) bool {
		return s.Action == "restart"
	}))
	if doc.Command != "restart" {
		done = fmt.Sprintf("%d nodes changed · %s", len(a.Targets), done)
	}
	_, _ = fmt.Fprintf(p.out, "\n%s %s %s done in %s · %s\n", p.style.Mark(term.OK), doc.Command, doc.ApplyID, p.now().Sub(p.start).Round(time.Second), done)
	if doc.Command == "restart" {
		return nil
	}
	if a.Restore != "" {
		_, _ = fmt.Fprintf(p.out, "  rolled back %s; environments/%s still describes it, so plan shows it as pending: fix the spec too\n", a.Restore, doc.Env)
	}
	_, _ = fmt.Fprintf(p.out, "undo with: tops -e %s rollback %s\n", doc.Env, doc.ApplyID)
	return nil
}

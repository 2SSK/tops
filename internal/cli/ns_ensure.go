package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/gate"
	"github.com/2SSK/tops/internal/remote"
	"github.com/2SSK/tops/internal/rollout"
	"github.com/2SSK/tops/internal/runlog"
	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
	"github.com/spf13/cobra"
)

func newNsEnsureCommand(opts *Options) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "ensure",
		Short: "Create the spec's missing namespaces and set their retention, then wait until every frontend lists them",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runChange(cmd, opts, "ns ensure", func(env *fleet.Env, req wire.Request, doc *rolloutDocument, log *runlog.Run) error {
				return nsEnsure(cmd, opts, env, req, yes, doc, log)
			})
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "change without asking")
	return cmd
}

// nsEnsure is app-flow "ns ensure" from the run log on: under the lock, the namespaces as ns
// list shows them. With nothing to do it ends there, without asking; else it asks, then
// puts the spc's namespaces in place thorugh the first frontend.
func nsEnsure(cmd *cobra.Command, opts *Options, env *fleet.Env, req wire.Request, yes bool, doc *rolloutDocument, log *runlog.Run) (err error) {
	c, err := connectAs(cmd, opts, env, req)
	if err != nil {
		return err
	}
	defer c.Close()
	held, ctx, err := remote.Hold(cmd.Context(), c.nodes, lease(env, req, "ns ensure"))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, held.Release(context.WithoutCancel(ctx))) }()
	reader := frontendReader(env, c)
	defer func() { _ = reader.Close() }()
	d, err := readNamespaces(ctx, env, reader)
	if err != nil {
		return err
	}
	out, st := pageOut(cmd, opts)
	creates, updates := d.pending()
	if creates+updates == 0 {
		_, err = io.WriteString(out, namespacesPage(d, st))
		return err
	}
	if _, err := io.WriteString(out, namespacesTable(d, st)); err != nil {
		return err
	}
	question := fmt.Sprintf("change the namespaces of %s (%s): %d to create, %d to update?", env.Name, env.Cluster.Cluster, creates, updates)
	if err := confirm(ctx, opts, yes, cmd.InOrStdin(), cmd.ErrOrStderr(), question, "not changing the namespaces of "+env.Name); err != nil {
		return err
	}
	frontends := frontendNames(env)
	ns := rollout.Namespaces{
		Calls:     reader,
		Frontends: frontends,
		Want:      env.Cluster.Namespaces,
		Clock:     gate.System,
	}
	view := &progress{
		out:   out,
		live:  liveLine(cmd, opts),
		style: st,
		now:   time.Now,
	}
	return runEnsure(ctx, view, frontends[0], ns, doc, log)
}

// runEnsure runs e as ns ensure's one step, through node: on p's live line while it runs,
// then on p's out and in the run log as it ended, then what it changed. As for bootstrap,
// out is only a view of the run: what cannot be written is dropped.
func runEnsure(ctx context.Context, p *progress, node string, e rollout.Ensurer, doc *rolloutDocument, log *runlog.Run) error {
	p.start = p.now()
	_, _ = fmt.Fprintf(p.out, "ns ensure %s\n", doc.ApplyID)
	s := rollout.Step{Node: node, Action: "namespace", StartedAt: p.start}
	p.began(s)
	tick := time.NewTicker(time.Second)
	stop := p.redraw(tick.C)
	changes, err := e.Ensure(ctx)
	tick.Stop()
	stop()
	s.DurationMs, s.Result = p.now().Sub(s.StartedAt).Milliseconds(), "ok"
	if err != nil {
		s.Result, s.Error = "failed", err.Error()
	}
	doc.Steps = append(doc.Steps, s)
	logStep(log, s)
	p.ended(s)
	if err != nil {
		return WhyStopped(ctx, err)
	}
	created := 0
	for _, c := range changes {
		if c.Action == "create" {
			created++
		}
	}
	_, _ = fmt.Fprintf(p.out, "\n%s ns ensure %s done in %s · %d created, %d updated · every frontend lists them\n", p.style.Mark(term.OK), doc.ApplyID, p.now().Sub(p.start).Round(time.Second), created, len(changes)-created)
	return nil
}

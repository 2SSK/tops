package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/2SSK/tops/internal/cluster"
	"github.com/2SSK/tops/internal/datastore/postgres"
	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/gate"
	"github.com/2SSK/tops/internal/release"
	"github.com/2SSK/tops/internal/remote"
	"github.com/2SSK/tops/internal/rollout"
	"github.com/2SSK/tops/internal/runlog"
	"github.com/2SSK/tops/internal/sizing"
	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
	"github.com/spf13/cobra"
)

func newBootstrapCommand(opts *Options) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:     "bootstrap",
		Short:   "Install Temporal on fresh nodes and start every role, stage by stage",
		GroupID: "change",
		Args:    usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			env, err := loadEnv(cmd, opts)
			if err != nil {
				return err
			}
			req := newRequest(opts, time.Now())
			req.ApplyID = applyID(req.RunID)
			log, err := openRunLog(cmd, opts, env, req, "bootstrap")
			if err != nil {
				return err
			}
			defer func() { _ = log.Close() }()
			doc := newRollout(env, "bootstrap", req.ApplyID)
			err = bootstrap(cmd, opts, env, req, yes, doc, log)
			logEnd(log, err)
			if !opts.JSON {
				return err
			}
			doc.end(err)
			if werr := term.WriteJSON(cmd.OutOrStdout(), doc); werr != nil {
				return errors.Join(err, werr)
			}
			if err != nil {
				return &term.Reported{Err: err} // the Rollout says why
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "start without asking")
	return cmd
}

// bootstrap is app-flow "bootstrap" from the lock on: preflight and plan under the lock, the
// confirmation, then the run. doc gets the plan and the steps as they are known.
func bootstrap(cmd *cobra.Command, opts *Options, env *fleet.Env, req wire.Request, yes bool, doc *rolloutDocument, log *runlog.Run) (err error) {
	secrets, consts, err := checkedSpec(cmd.Context(), env)
	if err != nil {
		return err
	}
	c, err := connectAs(cmd, opts, env, req)
	if err != nil {
		return err
	}
	defer c.Close()
	held, ctx, err := remote.Hold(cmd.Context(), c.nodes, wire.Lease{
		Env:     env.Name,
		Cluster: env.Cluster.Cluster,
		RunID:   req.RunID,
		ApplyID: req.ApplyID,
		Command: "bootstrap",
		By:      req.By,
		PID:     os.Getpid(),
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, held.Release(context.WithoutCancel(ctx))) }()
	p, err := preflight(ctx, env, consts, secrets, c)
	if err != nil {
		return err
	}
	doc.Plan = append(doc.Plan, p.nodes...)
	doc.Refusals = append(doc.Refusals, p.refusals...)
	out, st := pageOut(cmd, opts)
	if _, err := io.WriteString(out, bootstrapPage(p, st)); err != nil {
		return err
	}
	if err := p.refused(); err != nil {
		return err
	}
	if err := confirm(ctx, opts, yes, cmd.InOrStdin(), cmd.ErrOrStderr(), p.question(), "not bootstrapping "+env.Name); err != nil {
		return err
	}
	b, reader, err := newBootstrap(ctx, env, req, secrets, p, c)
	if err != nil {
		return err
	}
	defer func() { _ = reader.Close() }()
	view := &progress{out: out, live: liveLine(cmd, opts), style: st, now: time.Now}
	return runBootstrap(ctx, env, view, b, reader, doc, log)
}

// pageOut is where a command's human output goes, and its style: stdout, or nowhere with
// --json, whose one document is written at the end.
func pageOut(cmd *cobra.Command, opts *Options) (io.Writer, term.Style) {
	out := cmd.OutOrStdout()
	st := StyleFor(out, *opts)
	if opts.JSON {
		return io.Discard, st
	}
	return out, st
}

// preflight reads, under the lock, what bootstrap decides on: the sizes, the store through
// the first node, then each node's facts.
func preflight(ctx context.Context, env *fleet.Env, consts sizing.Constants, secrets fleet.Secrets, c *connected) (*bootstrapPlan, error) {
	sized, err := sizeNodes(ctx, env, consts, secrets, c)
	if err != nil {
		return nil, err
	}
	store, err := postgres.Read(ctx, storeConfig(env, secrets, c.nodes[0]))
	if err != nil {
		return nil, &term.UserError{
			Code: "unhealthy.unreachable",
			What: "cannot read the store on " + env.Cluster.Persistence.Postgres.Host,
			Why:  err.Error(),
		}
	}
	hellos := make([]wire.Hello, len(c.nodes))
	for i, n := range c.nodes {
		hellos[i] = n.Hello
	}
	return planBootstrap(ctx, env, sized, hellos, store, secrets, c)
}

// newBootstrap is the run of the confirmed plan p: the stage request of each arch, the schema
// request, the gae and the namespaces read through every frontend's tunnel, and the record
// each node keeps.Close the reader when the run is done.
func newBootstrap(ctx context.Context, env *fleet.Env, req wire.Request, secrets fleet.Secrets, p *bootstrapPlan, c *connected) (*rollout.Bootstrap, *cluster.Reader, error) {
	arches := make([]string, len(p.run))
	for i, n := range p.run {
		arches[i] = n.Arch
	}
	fetch := release.Fetcher{HTTP: &http.Client{Timeout: time.Minute}, Base: release.GitHub, Mirror: env.Cluster.Temporal.Mirror}
	stages, err := rollout.Stages(ctx, fetch, env.Cluster.Temporal, arches)
	if err != nil {
		return nil, nil, err
	}
	sum, err := env.SpecSHA256()
	if err != nil {
		return nil, nil, err
	}
	reader := frontendReader(env, c)
	version := env.Cluster.Temporal.Version
	return &rollout.Bootstrap{
		Nodes:      p.run,
		Calls:      c,
		Gate:       gate.Gate{Cluster: reader, Nodes: env.Cluster.Nodes, Shards: env.Cluster.Shards, Clock: gate.System},
		Namespaces: rollout.Namespaces{Calls: reader, Frontends: frontendNames(env), Want: env.Cluster.Namespaces, Clock: gate.System},
		Version:    version,
		Stages:     stages,
		Schema:     rollout.Schema(version, *env.Cluster.Persistence.Postgres, secrets["TOPS_PG_PASSWORD"], p.store),
		Record:     wire.History{Command: "bootstrap", By: req.By, TopsVersion: Version, Env: env.Name, Cluster: env.Cluster.Cluster, SpecSHA256: sum},
		Now:        time.Now,
	}, reader, nil
}

// runBootstrap runs b: each step on p's out and in the run log as it ends, the steps running
// on p's live line, then the summary with the shards owned as the first frontend reads them.
// Once the run started, out is only a view of it: the run log is its record, so a reader
// that went away (tops ... | head) does not stop it, and output that c annot be written is
// dropped.
func runBootstrap(ctx context.Context, env *fleet.Env, p *progress, b *rollout.Bootstrap, reader *cluster.Reader, doc *rolloutDocument, log *runlog.Run) error {
	p.start = p.now()
	_, _ = fmt.Fprintf(p.out, "\nbootstrap %s\n", doc.ApplyID)
	b.Began = p.began
	b.Report = func(s rollout.Step) {
		logStep(log, s)
		p.ended(s)
	}
	tick := time.NewTicker(time.Second)
	stop := p.redraw(tick.C)
	steps, err := b.Run(ctx)
	tick.Stop()
	stop() // the line is cleared before anything else is written: the summary, or the error
	doc.Steps = append(doc.Steps, steps...)
	if err != nil {
		if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
			return cause // lock.lost: the run stopped because another run took the lock
		}
		return err
	}
	owned, err := ownedShards(ctx, reader, frontendNames(env)[0])
	if err != nil {
		return err
	}
	_, _ = io.WriteString(p.out, bootstrapDone(env, doc.ApplyID, p.now().Sub(p.start), owned, p.style))
	return nil
}

// frontendReader reads Temporal through the tunnel of each of env's frontend nodes that is followed by // connected.
func frontendReader(env *fleet.Env, c *connected) *cluster.Reader {
	dial := map[string]cluster.DialFunc{}
	for i, n := range env.Cluster.Nodes {
		if slices.Contains(n.Roles, "frontend") && c.nodes[i] != nil {
			dial[n.Name] = c.nodes[i].DialContext
		}
	}
	return cluster.New(dial)
}

// frontendNames is env's frontend nodes, in spec order.
func frontendNames(env *fleet.Env) []string {
	var names []string
	for _, n := range env.Cluster.Nodes {
		if slices.Contains(n.Roles, "frontend") {
			names = append(names, n.Name)
		}
	}
	return names
}

// ownedShards is how many shards the history hosts in frontend's ring own between them.
func ownedShards(ctx context.Context, r gate.Cluster, frontend string) (int, error) {
	v, err := r.Describe(ctx, frontend)
	if err != nil {
		return 0, err
	}
	sum := 0
	for _, addr := range v.Rings["history"] {
		n, err := r.Shards(ctx, frontend, addr)
		if err != nil {
			return 0, err
		}
		sum += n
	}
	return sum, nil
}

// Stage installs the temporal user and the release on node i.
func (c *connected) Stage(ctx context.Context, i int, s wire.Stage) (wire.StageResult, error) {
	return c.nodes[i].Stage(ctx, s)
}

// Schema stts up the store's databases with node i's staged temporal-sql-tool.
func (c *connected) Schema(ctx context.Context, i int, s wire.Schema) error {
	return c.nodes[i].Schema(ctx, s)
}

// Write puts node i's files in place.
func (c *connected) Write(ctx context.Context, i int, w wire.Write) (wire.WriteResult, error) {
	return c.nodes[i].Write(ctx, w)
}

// Service runs one systemd job on node i.
func (c *connected) Service(ctx context.Context, i int, s wire.Service) (wire.UnitState, error) {
	return c.nodes[i].Service(ctx, s)
}

// AppendHistory keeps the run's record on node i.
func (c *connected) AppendHistory(ctx context.Context, i int, h wire.History) error {
	return c.nodes[i].AppendHistory(ctx, h)
}

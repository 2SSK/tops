package rollout

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/2SSK/tops/internal/plan"
	"github.com/2SSK/tops/internal/render"
	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
)

// ApplyCalls is what apply asks of node i, the i-th of the spec.
type ApplyCalls interface {
	Write(ctx context.Context, i int, w wire.Write) (wire.WriteResult, error)
	Service(ctx context.Context, i int, s wire.Service) (wire.UnitState, error)
	AppendHistory(ctx context.Context, i int, h wire.History) error
}

// Gates checks a role on a node before it is touched, and waits until it is back after:
// gate.Gate.
type Gates interface {
	Before(ctx context.Context, role, node string) ([]string, error)
	After(ctx context.Context, role, node string) error
}

// Target is one node apply changes: the i-th of the spec, its files, its facts when the plan
// read them, and its plan.
type Target struct {
	Node
	Index int
	Plan  plan.NodePlan
}

// Apply is what apply does once the plan made under the lock was confirmed, under the lock
// its caller holds.
type Apply struct {
	Targets []Target // the nodes the plan changes, in spec order
	Calls   ApplyCalls
	Gate    Gates
	Force   bool             // --force: no gate before a restart
	Record  wire.History     // command, by tops version, env, cluster, spec shas; Run adds the rest
	Now     func() time.Time // the workstation's clock
	Began   func(Step)       // each step as it begins; nil tells nothing
	Report  func(Step)       // each step as it ends; nil reports nothing
}

// order is the roles as a rollout restarts them (TRD "Orders"): one ring at a time, the
// riskiest first, the worker, a client of the frontends, last. Bootstrap's is spec.Roles.
var order = []string{"history", "matching", "frontend", "worker"}

// applyRun is one Run's state: the steps so far, and per target what changed and restarted.
type applyRun struct {
	*steps
	a         *Apply
	touched   bool       // a step changed a node: a gate that fails now stop the rollout midway
	written   [][]string // per target, the paths write changed
	removed   [][]string
	restarted [][]string
}

// Run writes every hot-reload is parallel, then restarts the roles one at a time, role-major
// (history, matching, frontend, worker), each node in spec order: the gate before, the
// role's files, the restart, the gate after. It stops at the first step that fails. Every
// target gets its history record, also when a step failed.
func (a *Apply) Run(ctx context.Context) ([]Step, error) {
	n := len(a.Targets)
	r := &applyRun{
		steps: &steps{
			now:    a.Now,
			began:  a.Began,
			report: a.Report,
		},
		a:         a,
		written:   make([][]string, n),
		removed:   make([][]string, n),
		restarted: make([][]string, n),
	}
	start := a.Now()
	err := r.all(ctx)
	return r.done, errors.Join(err, r.records(context.WithoutCancel(ctx), start, err))
}

func (r *applyRun) all(ctx context.Context) error {
	var hot []int
	names := []string{}
	for j, t := range r.a.Targets {
		if files, remove := r.hotFiles(t); len(files) > 0 || len(remove) > 0 {
			hot, names = append(hot, j), append(names, t.Name)
		}
	}
	if err := r.each(ctx, names, "hot", func(ctx context.Context, k int) error {
		j := hot[k]
		files, remove := r.hotFiles(r.a.Targets[j])
		return r.write(ctx, j, files, remove)
	}); err != nil {
		return err
	}
	r.touched = len(hot) > 0
	for _, role := range order {
		for j, t := range r.a.Targets {
			if !restarts(t.Plan, role) {
				continue
			}
			if err := r.restart(ctx, j, role); err != nil {
				return err
			}
		}
	}
	return nil
}

// hotFiles is what t gets before any restart: each dynamic config that reaches its role
// without one, and every file tops did not render, removed.
func (r *applyRun) hotFiles(t Target) (render.FileSet, []string) {
	var files render.FileSet
	var remove []string
	for _, c := range t.Plan.Files {
		switch {
		case c.Action == plan.Remove:
			remove = append(remove, c.Path)
		case c.Effect == render.HotReload && !restarts(t.Plan, c.Role):
			files = append(files, file(t, c.Path))
		}
	}
	return files, remove
}

// restartFiles is what role on t gets as it restarts: its own changed files, and the shared
// ones its node did not get yet.
func (r *applyRun) restartFiles(j int, role string) render.FileSet {
	t := r.a.Targets[j]
	var files render.FileSet
	for _, c := range t.Plan.Files {
		if c.Action != plan.Remove && (c.Role == role || c.Role == "" && !slices.Contains(r.written[j], c.Path)) {
			files = append(files, file(t, c.Path))
		}
	}
	return files
}

// restart is one role on one target: the gate before, the write, the restart, the gate after.
func (r *applyRun) restart(ctx context.Context, j int, role string) error {
	t := r.a.Targets[j]
	if err := r.before(ctx, t.Name, role); err != nil {
		return err
	}
	if files := r.restartFiles(j, role); len(files) > 0 {
		if err := r.step(t.Name, role, "write", func() error {
			return r.write(ctx, j, files, nil)
		}); err != nil {
			return err
		}
	}
	r.touched = true
	if err := r.step(t.Name, role, "restart", func() error {
		_, err := r.a.Calls.Service(ctx, t.Index, wire.Service{
			Unit:   "temporal@" + role + ".service",
			Action: wire.ServiceRestart,
		})
		return err
	}); err != nil {
		return err
	}
	r.restarted[j] = append(r.restarted[j], role)
	return r.step(t.Name, role, "gate", func() error {
		return r.a.Gate.After(ctx, role, t.Name)
	})
}

// before is the gate before role on node is touched, skipped with --force. Once a step
// changed a node, a gate that fails stops the rollout midway: rollout.gate_failed.
func (r *applyRun) before(ctx context.Context, node, role string) error {
	if r.a.Force {
		r.skip(node, role, "gate")
		return nil
	}
	err := r.step(node, role, "gate", func() error {
		_, err := r.a.Gate.Before(ctx, role, node)
		return err
	})
	var refused *term.UserError
	if err == nil || !r.touched || !errors.As(err, &refused) {
		return err
	}
	return &term.UserError{
		Code: "rollout.gate_failed",
		What: "stopped before " + role + " on " + node + ": " + refused.What,
		Why:  refused.Why,
		Fix:  "nothing further was touched; " + refused.Fix,
	}
}

// write puts files in place on target j and removes remove, the old state saved in the
// apply's snapshot.
func (r *applyRun) write(ctx context.Context, j int, files render.FileSet, remove []string) error {
	res, err := r.a.Calls.Write(ctx, r.a.Targets[j].Index, writeOf(files, remove))
	r.mu.Lock() // the hot writes run in parallel
	defer r.mu.Unlock()
	r.written[j] = append(r.written[j], res.Written...)
	r.removed[j] = append(r.removed[j], res.Removed...)
	return err
}

// records appends every target's history record: what was written, removed and restarted
// there, and how the run ended. It runs after a failure too, so its context is not the run's.
func (r *applyRun) records(ctx context.Context, start time.Time, failed error) error {
	var errs []error
	for j, t := range r.a.Targets {
		h := r.a.Record
		h.Node, h.StartedAt, h.FinishedAt, h.Result = t.Name, start, r.a.Now(), result(failed)
		if failed != nil {
			h.Error = failed.Error()
		}
		h.Changes, h.Restarted, h.Started, h.Stopped = changes(t.Node, r.written[j], r.removed[j]), r.restarted[j], []string{}, []string{}
		if h.Restarted == nil {
			h.Restarted = []string{}
		}
		if err := r.a.Calls.AppendHistory(ctx, t.Index, h); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// restarts reports whether p restarts role.
func restarts(p plan.NodePlan, role string) bool {
	return slices.ContainsFunc(p.Roles, func(c plan.RoleChange) bool {
		return c.Role == role && c.Restart
	})
}

// file is t's rendered file at path.
func file(t Target, path string) render.File {
	i := slices.IndexFunc(t.Files, func(f render.File) bool {
		return f.Path == path
	})
	return t.Files[i]
}

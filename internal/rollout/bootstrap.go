package rollout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/2SSK/tops/internal/plan"
	"github.com/2SSK/tops/internal/render"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/wire"
	"golang.org/x/sync/errgroup"
)

// Calls is what bootstrap asks of node i, the i-th of the spec: its *remote.Node's ops.
type Calls interface {
	Stage(ctx context.Context, i int, s wire.Stage) (wire.StageResult, error)
	Schema(ctx context.Context, i int, s wire.Schema) error
	Validate(ctx context.Context, i int, v wire.Validate) (wire.ValidateResult, error)
	Write(ctx context.Context, i int, w wire.Write) (wire.WriteResult, error)
	Service(ctx context.Context, i int, s wire.Service) (wire.UnitState, error)
	AppendHistory(ctx context.Context, i int, h wire.History) error
}

// Gate waits until a role on a node is back: gate.Gate.
type Gate interface {
	After(ctx context.Context, role, node string) error
}

// Ensurer puts the spec's namespaces in place once the roles run: Namespaces.
type Ensurer interface {
	Ensure(ctx context.Context) ([]NamespaceChange, error)
}

// Node is one node as bootstrap works on it: its spec entry, its arch, the files it gets
// and the units it had when the plan read its facts.
type Node struct {
	spec.Node
	Arch  string
	Files render.FileSet
	Facts wire.Facts
}

// Step is one thing bootstrap did (backend schema "Step").
type Step struct {
	Node       string    `json:"node,omitempty"`
	Role       string    `json:"role,omitempty"`
	Action     string    `json:"action"` // stage, schema, validate, write, start, gate, namespace.
	StartedAt  time.Time `json:"startedAt"`
	DurationMs int64     `json:"durationMs"`
	Result     string    `json:"result"` // ok, failed, skipped
	Error      string    `json:"error,omitempty"`
}

// Bootstrap is what bootstrap does once preflight passed and the plan was confirmed, under
// the lock its caller holds.
type Bootstrap struct {
	Nodes      []Node // in spec order
	Calls      Calls
	Gate       Gate
	Namespaces Ensurer
	Version    string                // the spec's Temporal: validated with its staged binary
	Stages     map[string]wire.Stage // by arch
	Schema     wire.Schema
	Record     wire.History     // command, by, tops version, env, cluster, spec hash; Run adds the rest
	Now        func() time.Time // the workstation's clock
	Began      func(Step)       // each step as it begins, for the live line; nil tells nothing
	Report     func(Step)       // each step as it ends, for the progress line; nil reports nothing
}

// run is one Run's state: the steps so far, and per node what changed and started.
type run struct {
	b       *Bootstrap
	mu      sync.Mutex
	steps   []Step
	written [][]string // per node, the paths write changed
	started [][]string // per node, the roles it started
}

// Run stages every node, sets up the schema from the first, validates and writes every
// node's files, then starts the roles in stages (frontend, history, matching, worker), one
// node at a time in spec order, each waited for until it is back, and last puts the spec's
// namespaces in place. A role already active is not started again: an earlier run did. Every
// node gets its history record, also when a step failed.
func (b *Bootstrap) Run(ctx context.Context) ([]Step, error) {
	r := &run{b: b, written: make([][]string, len(b.Nodes)), started: make([][]string, len(b.Nodes))}
	start := b.Now()
	err := r.all(ctx)
	return r.steps, errors.Join(err, r.records(context.WithoutCancel(ctx), start, err))
}

func (r *run) all(ctx context.Context) error {
	b := r.b
	if err := r.each(ctx, "stage", func(ctx context.Context, i int) error {
		_, err := b.Calls.Stage(ctx, i, b.Stages[b.Nodes[i].Arch])
		return err
	}); err != nil {
		return err
	}
	if err := r.step(b.Nodes[0].Name, "", "schema", func() error { return b.Calls.Schema(ctx, 0, b.Schema) }); err != nil {
		return err
	}
	if err := r.each(ctx, "validate", r.validate); err != nil {
		return err
	}
	if err := r.each(ctx, "write", r.write); err != nil {
		return err
	}
	for _, role := range spec.Roles {
		for i, n := range b.Nodes {
			if !slices.Contains(n.Roles, role) {
				continue
			}
			if err := r.start(ctx, i, role); err != nil {
				return err
			}
		}
	}
	return r.step("", "", "namespace", func() error {
		_, err := b.Namespaces.Ensure(ctx)
		return err
	})
}

// each runs action on every node in parallel, at most 8 at a time, as one step per node.
func (r *run) each(ctx context.Context, action string, do func(ctx context.Context, i int) error) error {
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for i, n := range r.b.Nodes {
		g.Go(func() error { return r.step(n.Name, "", action, func() error { return do(ctx, i) }) })
	}
	return g.Wait()
}

// step runs do as one step: tells it began, then reports it.
func (r *run) step(node, role, action string, do func() error) error {
	start := r.b.Now()
	r.began(Step{Node: node, Role: role, Action: action, StartedAt: start})
	err := do()
	s := Step{Node: node, Role: role, Action: action, StartedAt: start, DurationMs: r.b.Now().Sub(start).Milliseconds(), Result: "ok"}
	if err != nil {
		s.Result, s.Error = "failed", err.Error()
	}
	r.report(s)
	return err
}

// began tells Began that s began. Began and Report are called one at a time, also when
// steps run in parallel.
func (r *run) began(s Step) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.b.Began != nil {
		r.b.Began(s)
	}
}

func (r *run) report(s Step) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.steps = append(r.steps, s)
	if r.b.Report != nil {
		r.b.Report(s)
	}
}

// validate checks node i's files with the release just staged there: the first file it
// rejects refuses the bootstrap before anything is written.
func (r *run) validate(ctx context.Context, i int) error {
	n := r.b.Nodes[i]
	res, err := r.b.Calls.Validate(ctx, i, plan.Validate(r.b.Version, n.Files))
	if err != nil {
		return err
	}
	if len(res.Rejected) > 0 {
		return plan.Rejected(n.Name, r.b.Version, res.Rejected[0])
	}
	return nil
}

// write puts node i's files in place. Nothing starts yet: no role's unit is enabled.
func (r *run) write(ctx context.Context, i int) error {
	w := wire.Write{Files: make([]wire.File, len(r.b.Nodes[i].Files)), Remove: []string{}}
	for j, f := range r.b.Nodes[i].Files {
		w.Files[j] = wire.File{Path: f.Path, Content: f.Content, Mode: fmt.Sprintf("%04o", f.Mode.Perm()), Owner: f.Owner, Group: f.Group}
	}
	res, err := r.b.Calls.Write(ctx, i, w)
	r.written[i] = res.Written // only this goroutine touches index i
	return err
}

// start enables and starts role on node i, unless an earlier run left it active, then waits
// until the role is back.
func (r *run) start(ctx context.Context, i int, role string) error {
	n := r.b.Nodes[i]
	unit := "temporal@" + role + ".service"
	if n.Facts.Units[unit].Active == "active" {
		r.report(Step{Node: n.Name, Role: role, Action: "start", StartedAt: r.b.Now(), Result: "skipped"})
	} else {
		if err := r.step(n.Name, role, "start", func() error {
			_, err := r.b.Calls.Service(ctx, i, wire.Service{Unit: unit, Action: wire.ServiceEnableNow})
			return err
		}); err != nil {
			return err
		}
		r.started[i] = append(r.started[i], role)
	}
	return r.step(n.Name, role, "gate", func() error {
		return r.b.Gate.After(ctx, role, n.Name)
	})
}

// records appends every node's history record: what was written and started there, and how
// the run ended. It runs after a failure too, so its context is not the run's.
func (r *run) records(ctx context.Context, start time.Time, failed error) error {
	result := wire.ResultOK
	switch {
	case errors.Is(failed, context.Canceled):
		result = wire.ResultInterrupted
	case failed != nil:
		result = wire.ResultFailed
	}
	var errs []error
	for i, n := range r.b.Nodes {
		h := r.b.Record
		h.Node, h.StartedAt, h.FinishedAt, h.Result = n.Name, start, r.b.Now(), result
		if failed != nil {
			h.Error = failed.Error()
		}
		h.Changes, h.Started, h.Restarted, h.Stopped = changes(n, r.written[i]), r.started[i], []string{}, []string{}
		if h.Started == nil {
			h.Started = []string{}
		}
		if err := r.b.Calls.AppendHistory(ctx, i, h); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// changes is each of n's files that write changed, by its hashes before and after.
func changes(n Node, written []string) []wire.Change {
	out := []wire.Change{}
	for _, f := range n.Files {
		if !slices.Contains(written, f.Path) {
			continue
		}
		c := wire.Change{Path: f.Path, Role: f.Role, Action: wire.ChangeCreate, Effect: string(f.Effect), AfterSHA256: sha(f.Content)}
		if before := n.Facts.Files[f.Path]; before.Exists {
			c.Action, c.BeforeSHA256 = wire.ChangeUpdate, before.SHA256
		}
		out = append(out, c)
	}
	return out
}

func sha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

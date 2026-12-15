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

	"github.com/2SSK/tops/internal/render"
	"github.com/2SSK/tops/internal/wire"
	"golang.org/x/sync/errgroup"
)

// Step is one thing a run did.
type Step struct {
	Node       string    `json:"node,omitempty"`
	Role       string    `json:"role,omitempty"`
	Action     string    `json:"action"` // stage, schema, validate, write, hot, gate, start, restart, namespace
	StartedAt  time.Time `json:"startedAt"`
	DurationMs int64     `json:"durationMs"`
	Result     string    `json:"result"` // ok, failed, skipped
	Error      string    `json:"error,omitempty"`
}

// steps runs a run's steps and keeps them: each tells began as it begins and report as it
// ends, one at a time, also when steps run in parallel.
type steps struct {
	now    func() time.Time
	began  func(Step) // nil tells nothing
	report func(Step) // nil reports nothing
	mu     sync.Mutex
	done   []Step
}

// step runs do as one step: tells it began, then reports it.
func (s *steps) step(node, role, action string, do func() error) error {
	start := s.now()
	s.tell(s.began, Step{
		Node:      node,
		Role:      role,
		Action:    action,
		StartedAt: start,
	}, false)
	err := do()
	st := Step{
		Node:       node,
		Role:       role,
		Action:     action,
		StartedAt:  start,
		DurationMs: s.now().Sub(start).Milliseconds(),
		Result:     "ok",
	}
	if err != nil {
		st.Result, st.Error = "failed", err.Error()
	}
	s.tell(s.report, st, true)
	return err
}

func (s *steps) skip(node, role, action string) {
	s.tell(s.report, Step{
		Node:      node,
		Role:      role,
		Action:    action,
		StartedAt: s.now(),
		Result:    "skipped",
	}, true)
}

// tell passes st to to, and keeps it when it ended.
func (s *steps) tell(to func(Step), st Step, ended bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ended {
		s.done = append(s.done, st)
	}
	if to != nil {
		to(st)
	}
}

// each runs action on every named node in parallel, at most 8 at a time, as one step per
// node; do gets the node's index in names.
func (s *steps) each(ctx context.Context, names []string, action string, do func(ctx context.Context, i int) error) error {
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for i, name := range names {
		g.Go(func() error {
			return s.step(name, "", action, func() error {
				return do(ctx, i)
			})
		})
	}
	return g.Wait()
}

// result is how a run that ended with failed went, as its history record say.
func result(failed error) string {
	switch {
	case errors.Is(failed, context.Canceled):
		return wire.ResultInterrupted
	case failed != nil:
		return wire.ResultFailed
	}
	return wire.ResultOK
}

// writeOf is the write of files.
func writeOf(files render.FileSet, remove []string) wire.Write {
	w := wire.Write{Files: make([]wire.File, len(files)), Remove: remove}
	if w.Remove == nil {
		w.Remove = []string{}
	}
	for j, f := range files {
		w.Files[j] = wire.File{
			Path:    f.Path,
			Content: f.Content,
			Mode:    fmt.Sprintf("%04o", f.Mode.Perm()),
			Owner:   f.Owner,
			Group:   f.Group,
		}
	}
	return w
}

// changes is each path a run wrote or removed on n, by its hashes before and after.
func changes(n Node, written, removed []string) []wire.Change {
	out := []wire.Change{}
	for _, f := range n.Files {
		if !slices.Contains(written, f.Path) {
			continue
		}
		c := wire.Change{
			Path:        f.Path,
			Role:        f.Role,
			Action:      wire.ChangeCreate,
			Effect:      string(f.Effect),
			AfterSHA256: sha(f.Content),
		}
		if before := n.Facts.Files[f.Path]; before.Exists {
			c.Action, c.BeforeSHA256 = wire.ChangeUpdate, before.SHA256
		}
		out = append(out, c)
	}
	for _, path := range removed {
		out = append(out, wire.Change{
			Path:   path,
			Action: wire.ChangeRemove, // a file tops did not render: the snapshot has it
		})
	}
	return out
}

func sha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

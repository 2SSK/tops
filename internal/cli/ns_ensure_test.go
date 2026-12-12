package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/2SSK/tops/internal/rollout"
	"github.com/2SSK/tops/internal/runlog"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/term"
)

// ensurer is a rollout.Ensurer that returns changes and err, taking took on clock.
type ensurer struct {
	changes []rollout.NamespaceChange
	err     error
	clock   *ticking
	took    time.Duration
}

func (e ensurer) Ensure(ctx context.Context) ([]rollout.NamespaceChange, error) {
	e.clock.now = e.clock.now.Add(e.took)
	if e.err == nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return e.changes, e.err
}

// ticking is a clock that moves only when the fake ensurer works.
type ticking struct{ now time.Time }

func (c *ticking) Now() time.Time { return c.now }

// ensureRun is runEnsure of e on the lab's Rollout, with its output and run log.
func ensureRun(ctx context.Context, t *testing.T, e ensurer) (out string, doc *rolloutDocument, log string, err error) {
	t.Helper()
	dir := t.TempDir()
	run, err := runlog.Open(dir, "r-20261211T101500Z-9c1e", "lab", "tops-e2e", "ns ensure", nil)
	if err != nil {
		t.Fatal(err)
	}
	doc = newRollout(labEnv(t), "ns ensure", "20261211T101500Z-9c1e")
	var b bytes.Buffer
	err = runEnsure(ctx, &progress{out: &b, style: term.Style{Unicode: true}, now: e.clock.Now}, "vps-01", e, doc, run)
	if cerr := run.Close(); cerr != nil {
		t.Fatal(cerr)
	}
	data, rerr := os.ReadFile(run.Path())
	if rerr != nil {
		t.Fatal(rerr)
	}
	return b.String(), doc, string(data), err
}

// TestRunEnsure: one namespace step through the first frontend, ok, as long as Ensure took; on the page, in the run log
// and in the Rollout; then how many it created and updated.
func TestRunEnsure(t *testing.T) {
	start := time.Date(2026, 12, 11, 10, 15, 0, 0, time.UTC)
	e := ensurer{
		changes: []rollout.NamespaceChange{{Name: "default", Action: "update", Retention: 48 * time.Hour, Was: 72 * time.Hour}, {Name: "perf", Action: "create", Retention: 12 * time.Hour}},
		clock:   &ticking{now: start},
		took:    4 * time.Second,
	}
	out, doc, log, err := ensureRun(t.Context(), t, e)
	if err != nil {
		t.Fatal(err)
	}
	want := "ns ensure 20261211T101500Z-9c1e\n" +
		" 0:04  ✓ vps-01               namespace  4s\n" +
		"\n✓ ns ensure 20261211T101500Z-9c1e done in 4s · 1 created, 1 updated · every frontend lists them\n"
	if out != want {
		t.Errorf("page:\n%q\nwant\n%q", out, want)
	}
	step := rollout.Step{Node: "vps-01", Action: "namespace", StartedAt: start, DurationMs: 4000, Result: "ok"}
	if !slices.Equal(doc.Steps, []rollout.Step{step}) {
		t.Errorf("steps %+v, want %+v", doc.Steps, step)
	}
	if !strings.Contains(log, `"msg":"step"`) || !strings.Contains(log, `"action":"namespace"`) || !strings.Contains(log, `"duration_ms":4000`) {
		t.Errorf("run log has no namespace step:\n%s", log)
	}
}

// TestRunEnsureFails: a frontend that does not list them in time fails the step with why,
// and the run with rollout.namespace_unseen; nothing is said to be done.
func TestRunEnsureFails(t *testing.T) {
	unseen := &term.UserError{Code: "rollout.namespace_unseen", What: "the namespaces are not as the spec says on vps-02 after 30s", Why: "it does not list perf"}
	e := ensurer{
		changes: []rollout.NamespaceChange{{Name: "perf", Action: "create", Retention: 12 * time.Hour}},
		err:     unseen,
		clock:   &ticking{now: time.Date(2026, 12, 11, 10, 15, 0, 0, time.UTC)},
		took:    31 * time.Second,
	}
	out, doc, log, err := ensureRun(t.Context(), t, e)
	if !errors.Is(err, unseen) {
		t.Fatalf("err = %v, want the unseen one", err)
	}
	if len(doc.Steps) != 1 || doc.Steps[0].Result != "failed" || doc.Steps[0].Error != unseen.Error() {
		t.Errorf("steps %+v, want one failed with the error", doc.Steps)
	}
	if !strings.Contains(out, "✗") || strings.Contains(out, "done in") {
		t.Errorf("page:\n%s\nwant a failed step and no done line", out)
	}
	if !strings.Contains(log, `"level":"ERROR","msg":"step"`) {
		t.Errorf("run log has no failed step:\n%s", log)
	}
}

// TestRunEnsureLockLost: when another run took the lock, the run stopped for that reason,
// lock.lost, not for the cancel Ensure saw.
func TestRunEnsureLockLost(t *testing.T) {
	lost := &term.UserError{Code: "lock.lost", What: "another run took the lock"}
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(lost)
	_, _, _, err := ensureRun(ctx, t, ensurer{clock: &ticking{now: time.Now()}})
	if !errors.Is(err, lost) {
		t.Errorf("err = %v, want lock.lost", err)
	}
}

// TestNamespacesPending: what ns ensure would do is counted from the rows' changes; a row
// without one, the spec's or not, is not.
func TestNamespacesPending(t *testing.T) {
	rows := namespaceRows([]spec.Namespace{{Name: "default", Retention: "48h"}, {Name: "perf", Retention: "12h"}, {Name: "drills", Retention: "24h"}}, listedLab)
	if c, u := nsDoc(rows).pending(); c != 1 || u != 1 {
		t.Errorf("pending %d, %d; want 1 to create, 1 to update", c, u)
	}
	if c, u := nsDoc(namespaceRows(nil, listedLab)).pending(); c != 0 || u != 0 {
		t.Errorf("none in the spec: pending %d, %d", c, u)
	}
}

// TestNsEnsureNeedsEnv: like every command that changes a cluster, ns ensure has no default.
func TestNsEnsureNeedsEnv(t *testing.T) {
	_, err := run(t, fixtureFleet(t), "ns", "ensure", "-y")
	var ue *term.UserError
	if !errors.As(err, &ue) || ue.Code != "usage.invalid" {
		t.Fatalf("err = %#v, want usage.invalid", err)
	}
}

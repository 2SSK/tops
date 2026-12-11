package rollout

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/2SSK/tops/internal/cluster"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/term"
)

// frontends is the frontends' side of keeping namespaces: the namespaces the store holds,
// and every call made, as "<op> <node> [<name> <retention>]". A frontend with a lag lists
// what it was given in stale for that many reads, then what the store holds; fail makes a
// call fail.
type frontends struct {
	mu    sync.Mutex
	store []cluster.Namespace
	lag   map[string]int
	stale map[string][]cluster.Namespace
	calls []string
	fail  map[string]error
}

func newFrontends(have ...cluster.Namespace) *frontends {
	return &frontends{store: have, lag: map[string]int{}, stale: map[string][]cluster.Namespace{}, fail: map[string]error{}}
}

var lab = []string{"vps-01", "vps-02", "vps-03"}

func (f *frontends) Namespaces(_ context.Context, node string) ([]cluster.Namespace, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := "list " + node
	f.calls = append(f.calls, call)
	if f.lag[node] > 0 {
		f.lag[node]--
		return slices.Clone(f.stale[node]), f.fail[call]
	}
	return slices.Clone(f.store), f.fail[call]
}

func (f *frontends) Register(_ context.Context, node, name string, retention time.Duration) error {
	return f.write("register "+node+" "+name+" "+retention.String(), cluster.Namespace{Name: name, State: "registered", Retention: retention})
}

func (f *frontends) SetRetention(_ context.Context, node, name string, retention time.Duration) error {
	return f.write("update "+node+" "+name+" "+retention.String(), cluster.Namespace{Name: name, State: "registered", Retention: retention})
}

// write records call and, unless it fails, puts ns in the store.
func (f *frontends) write(call string, ns cluster.Namespace) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
	if err := f.fail[call]; err != nil {
		return err
	}
	f.store = append(slices.DeleteFunc(f.store, func(n cluster.Namespace) bool { return n.Name == ns.Name }), ns)
	return nil
}

// fakeClock starts at a fixed time and moves only when slept on, recording each sleep.
type fakeClock struct {
	now    time.Time
	slept  []time.Duration
	cancel context.CancelFunc // called on the first sleep, when set
}

func (c *fakeClock) Now() time.Time { return c.now }

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if c.cancel != nil {
		c.cancel()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.slept = append(c.slept, d)
	c.now = c.now.Add(d)
	return nil
}

var system = cluster.Namespace{Name: "temporal-system", State: "registered", Retention: 7 * 24 * time.Hour}

// want is the spec's namespaces in the tests: default (72h) and drills (24h).
var want = []spec.Namespace{{Name: "default", Retention: "72h"}, {Name: "drills", Retention: "1d"}}

func ensureOn(f *frontends) (Namespaces, *fakeClock) {
	c := &fakeClock{now: time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)}
	return Namespaces{Calls: f, Frontends: lab, Want: want, Clock: c}, c
}

// TestNamespaceChanges: a namespace of the spec that is missing is created, one with another
// retention updated, from the one it has, in the spec's order; retentions compare as
// durations; a namespace the spec does not name is never a change.
func TestNamespaceChanges(t *testing.T) {
	for _, tc := range []struct {
		name string
		have []cluster.Namespace
		want []NamespaceChange
	}{
		{"fresh", []cluster.Namespace{system},
			[]NamespaceChange{{Name: "default", Action: "create", Retention: 72 * time.Hour}, {Name: "drills", Action: "create", Retention: 24 * time.Hour}}},
		{"one missing, one other", []cluster.Namespace{{Name: "drills", Retention: 48 * time.Hour}},
			[]NamespaceChange{{Name: "default", Action: "create", Retention: 72 * time.Hour}, {Name: "drills", Action: "update", Retention: 24 * time.Hour, Was: 48 * time.Hour}}},
		{"in place, 1d as 24h", []cluster.Namespace{{Name: "drills", Retention: 24 * time.Hour}, {Name: "default", Retention: 72 * time.Hour}, {Name: "perf", Retention: time.Hour}},
			[]NamespaceChange{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := NamespaceChanges(want, tc.have); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("%+v\nwant\n%+v", got, tc.want)
			}
		})
	}
}

// TestEnsureCreates: each missing namespace is registered through the first frontend only,
// with its retention; then every frontend is read once, and none is waited for.
func TestEnsureCreates(t *testing.T) {
	f := newFrontends(system)
	n, c := ensureOn(f)
	changes, err := n.Ensure(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 2 || changes[0].Action != "create" || changes[1].Name != "drills" {
		t.Errorf("changes %+v", changes)
	}
	wantCalls := []string{"list vps-01", "register vps-01 default 72h0m0s", "register vps-01 drills 24h0m0s", "list vps-01", "list vps-02", "list vps-03"}
	if !slices.Equal(f.calls, wantCalls) || len(c.slept) != 0 {
		t.Errorf("calls %q, slept %v", f.calls, c.slept)
	}
}

// TestEnsureUpdates: a retention that differs is set through the first frontend; the change
// says what it was.
func TestEnsureUpdates(t *testing.T) {
	f := newFrontends(cluster.Namespace{Name: "default", Retention: 48 * time.Hour}, cluster.Namespace{Name: "drills", Retention: 24 * time.Hour})
	n, _ := ensureOn(f)
	changes, err := n.Ensure(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(changes, []NamespaceChange{{Name: "default", Action: "update", Retention: 72 * time.Hour, Was: 48 * time.Hour}}) {
		t.Errorf("changes %+v", changes)
	}
	if f.calls[1] != "update vps-01 default 72h0m0s" || len(f.calls) != 5 {
		t.Errorf("calls %q", f.calls)
	}
}

// TestEnsureNothing: namespaces already in place change nothing; every frontend is still
// read, which a resume relies on.
func TestEnsureNothing(t *testing.T) {
	f := newFrontends(cluster.Namespace{Name: "default", Retention: 72 * time.Hour}, cluster.Namespace{Name: "drills", Retention: 24 * time.Hour})
	n, _ := ensureOn(f)
	changes, err := n.Ensure(t.Context())
	if err != nil || changes == nil || len(changes) != 0 {
		t.Fatalf("changes %#v, %v", changes, err)
	}
	if !slices.Equal(f.calls, []string{"list vps-01", "list vps-01", "list vps-02", "list vps-03"}) {
		t.Errorf("calls %q", f.calls)
	}
}

// TestEnsureWaits: a frontend that lists the change only later is read again every second
// until it does.
func TestEnsureWaits(t *testing.T) {
	f := newFrontends(system)
	f.lag["vps-02"], f.stale["vps-02"] = 2, []cluster.Namespace{system}
	n, c := ensureOn(f)
	if _, err := n.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.slept, []time.Duration{time.Second, time.Second}) {
		t.Errorf("slept %v, want two seconds, one at a time", c.slept)
	}
}

// TestEnsureUnseen: after 30 seconds Ensure gives up with the first frontend that does not
// list the namespaces as the spec says, and why.
func TestEnsureUnseen(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(f *frontends)
		node string
		why  string
	}{
		{"missing", func(f *frontends) { f.lag["vps-03"], f.stale["vps-03"] = 1000, []cluster.Namespace{system} }, "vps-03", "it does not list default"},
		{"another retention", func(f *frontends) {
			f.lag["vps-02"], f.stale["vps-02"] = 1000, []cluster.Namespace{{Name: "default", Retention: 48 * time.Hour}, {Name: "drills", Retention: 24 * time.Hour}}
		}, "vps-02", "it lists default with retention 48h, not 72h"},
		{"unreadable", func(f *frontends) {
			f.fail["list vps-02"] = errors.New("list the namespaces through vps-02: unavailable")
		}, "vps-02", "list the namespaces through vps-02: unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFrontends(system)
			tc.set(f)
			n, c := ensureOn(f)
			_, err := n.Ensure(t.Context())
			if code, what := refusal(t, err); code != "rollout.namespace_unseen" || what != "the namespaces are not as the spec says on "+tc.node+" after 30s" {
				t.Errorf("%s: %s", code, what)
			}
			if why := userError(t, err).Why; why != tc.why {
				t.Errorf("why %q, want %q", why, tc.why)
			}
			if len(c.slept) != 30 {
				t.Errorf("slept %d times, want 30", len(c.slept))
			}
		})
	}
}

// TestEnsureFails: a first frontend that cannot list changes nothing; a write that fails
// stops the others, and Ensure returns the changes made before it; a run canceled while
// waiting stops waiting.
func TestEnsureFails(t *testing.T) {
	down := errors.New("unavailable")
	f := newFrontends(system)
	f.fail["list vps-01"] = down
	n, _ := ensureOn(f)
	if changes, err := n.Ensure(t.Context()); !errors.Is(err, down) || changes != nil || len(f.calls) != 1 {
		t.Errorf("list fails: %v, %v, calls %q", changes, err, f.calls)
	}

	f = newFrontends(system)
	f.fail["register vps-01 drills 24h0m0s"] = down
	n, _ = ensureOn(f)
	changes, err := n.Ensure(t.Context())
	if !errors.Is(err, down) || len(changes) != 1 || changes[0].Name != "default" || len(f.calls) != 3 {
		t.Errorf("register fails: %+v, %v, calls %q", changes, err, f.calls)
	}

	f = newFrontends(system)
	f.lag["vps-03"] = 1000
	n, c := ensureOn(f)
	ctx, cancel := context.WithCancel(t.Context())
	c.cancel = cancel
	if _, err := n.Ensure(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: %v", err)
	}
}

// TestHours: a retention reads in hours when it is whole hours, as Go writes it otherwise.
func TestHours(t *testing.T) {
	for d, want := range map[time.Duration]string{72 * time.Hour: "72h", time.Hour: "1h", 90 * time.Minute: "1h30m0s"} {
		if got := Hours(d); got != want {
			t.Errorf("Hours(%v) = %q, want %q", d, got, want)
		}
	}
}

// userError is err as the *term.UserError it must be.
func userError(t *testing.T, err error) *term.UserError {
	t.Helper()
	var ue *term.UserError
	if !errors.As(err, &ue) {
		t.Fatalf("err = %v, want a *term.UserError", err)
	}
	return ue
}

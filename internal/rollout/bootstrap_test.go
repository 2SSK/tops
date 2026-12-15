package rollout

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/2SSK/tops/internal/render"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
)

// fake is the cluster's side of a bootstrap: every helper op, every gate wait and the
// namespaces, in the order they happened. fail makes "<op> <node>", "gate <role> <node>" or
// "namespaces" fail.
type fake struct {
	names    []string
	mu       sync.Mutex
	calls    []string
	stages   map[string]wire.Stage
	writes   map[string]wire.Write
	wrote    []string // "<node>: <path> ... -<removed path>", each write in order
	records  map[string]wire.History
	rejected map[string]wire.Rejection
	fail     map[string]error
	same     map[string]bool // paths write finds as wanted already
}

func newCluster(names ...string) *fake {
	return &fake{names: names, stages: map[string]wire.Stage{}, writes: map[string]wire.Write{}, records: map[string]wire.History{},
		rejected: map[string]wire.Rejection{}, fail: map[string]error{}, same: map[string]bool{}}
}

// called records call and returns the error set for it.
func (c *fake) called(call string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, call)
	return c.fail[call]
}

func (c *fake) Stage(_ context.Context, i int, s wire.Stage) (wire.StageResult, error) {
	c.mu.Lock()
	c.stages[c.names[i]] = s
	c.mu.Unlock()
	return wire.StageResult{}, c.called("stage " + c.names[i])
}

func (c *fake) Schema(_ context.Context, i int, _ wire.Schema) error {
	return c.called("schema " + c.names[i])
}

func (c *fake) Validate(_ context.Context, i int, _ wire.Validate) (wire.ValidateResult, error) {
	res := wire.ValidateResult{}
	if r, ok := c.rejected[c.names[i]]; ok {
		res.Rejected = []wire.Rejection{r}
	}
	return res, c.called("validate " + c.names[i])
}

func (c *fake) Write(_ context.Context, i int, w wire.Write) (wire.WriteResult, error) {
	res := wire.WriteResult{Written: []string{}, Removed: w.Remove}
	c.mu.Lock()
	c.writes[c.names[i]] = w
	wrote := c.names[i] + ":"
	for _, f := range w.Files {
		wrote += " " + f.Path
		if !c.same[f.Path] {
			res.Written = append(res.Written, f.Path)
		}
	}
	for _, path := range w.Remove {
		wrote += " -" + path
	}
	c.wrote = append(c.wrote, wrote)
	c.mu.Unlock()
	return res, c.called("write " + c.names[i])
}

func (c *fake) Service(_ context.Context, i int, s wire.Service) (wire.UnitState, error) {
	return wire.UnitState{Active: "active"}, c.called(s.Action + " " + s.Unit + " " + c.names[i])
}

func (c *fake) AppendHistory(_ context.Context, i int, h wire.History) error {
	c.mu.Lock()
	c.records[c.names[i]] = h
	c.mu.Unlock()
	return c.called("history " + c.names[i])
}

func (c *fake) After(_ context.Context, role, node string) error {
	return c.called("gate " + role + " " + node)
}

func (c *fake) Ensure(context.Context) ([]NamespaceChange, error) {
	return nil, c.called("namespaces")
}

// labNodes is the lab: vps-01 and vps-02 run every role, vps-03 (arm64) frontend and
// matching; each gets the unit and one config per role.
func labNodes() []Node {
	nodes := []Node{
		{Node: spec.Node{Name: "vps-01", Roles: []string{"frontend", "history", "matching", "worker"}}, Arch: "amd64"},
		{Node: spec.Node{Name: "vps-02", Roles: []string{"frontend", "history", "matching", "worker"}}, Arch: "amd64"},
		{Node: spec.Node{Name: "vps-03", Roles: []string{"frontend", "matching"}}, Arch: "arm64"},
	}
	for i := range nodes {
		nodes[i].Files = render.FileSet{{Path: render.UnitPath, Content: []byte("[Unit]\n"), Mode: 0o644, Owner: "root", Group: "root", Effect: render.RestartAll}}
		for _, role := range nodes[i].Roles {
			nodes[i].Files = append(nodes[i].Files, render.File{Path: render.ConfigPath(role), Content: []byte(role + ": " + nodes[i].Name), Mode: 0o640, Owner: "root", Group: "temporal", Role: role, Effect: render.RestartRole})
		}
	}
	return nodes
}

// clock advances one second every time it is read.
func clock() func() time.Time {
	var mu sync.Mutex
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(time.Second)
		return now
	}
}

func bootstrapOn(c *fake, nodes []Node, report func(Step)) *Bootstrap {
	return &Bootstrap{
		Nodes: nodes, Calls: c, Gate: c, Namespaces: c, Version: "1.31.3",
		Stages: map[string]wire.Stage{"amd64": {User: true, Releases: []wire.Download{{Kind: "server", URL: "amd64"}}},
			"arm64": {User: true, Releases: []wire.Download{{Kind: "server", URL: "arm64"}}}},
		Record: wire.History{Command: "bootstrap", By: "ssk@thinkpad", TopsVersion: "0.3.0", Env: "lab", Cluster: "tops-e2e"},
		Now:    clock(), Report: report,
	}
}

// starts is the role stages as bootstrap runs them on the lab: frontends, history,
// matching, worker; one node at a time in spec order, each waited for.
var starts = []string{
	"enable-now temporal@frontend.service vps-01", "gate frontend vps-01",
	"enable-now temporal@frontend.service vps-02", "gate frontend vps-02",
	"enable-now temporal@frontend.service vps-03", "gate frontend vps-03",
	"enable-now temporal@history.service vps-01", "gate history vps-01",
	"enable-now temporal@history.service vps-02", "gate history vps-02",
	"enable-now temporal@matching.service vps-01", "gate matching vps-01",
	"enable-now temporal@matching.service vps-02", "gate matching vps-02",
	"enable-now temporal@matching.service vps-03", "gate matching vps-03",
	"enable-now temporal@worker.service vps-01", "gate worker vps-01",
	"enable-now temporal@worker.service vps-02", "gate worker vps-02",
}

// phases checks that calls, which ran in parallel within each of the first four phases,
// came phase after phase, each on every node.
func phases(t *testing.T, calls []string, ops ...string) {
	t.Helper()
	for i, op := range ops {
		n := 3
		if op == "schema" {
			n = 1
		}
		got := slices.Sorted(slices.Values(calls[:n]))
		want := []string{op + " vps-01", op + " vps-02", op + " vps-03"}[:n]
		if !slices.Equal(got, want) {
			t.Fatalf("phase %d: %q, want %q", i, got, want)
		}
		calls = calls[n:]
	}
}

// freshLab bootstraps the lab on fresh nodes: its calls, the steps Run returned and those it
// reported as they ended.
func freshLab(t *testing.T) (c *fake, steps, reported []Step) {
	t.Helper()
	c = newCluster("vps-01", "vps-02", "vps-03")
	steps, err := bootstrapOn(c, labNodes(), func(s Step) { reported = append(reported, s) }).Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return c, steps, reported
}

// TestBootstrapOrder: every phase in order, each role started and waited for in stage
// order, the namespaces once every role is back, then a record per node.
func TestBootstrapOrder(t *testing.T) {
	c, _, _ := freshLab(t)
	phases(t, c.calls, "stage", "schema", "validate", "write")
	if got := c.calls[10:30]; !slices.Equal(got, starts) {
		t.Errorf("role stages:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(starts, "\n"))
	}
	if c.calls[30] != "namespaces" {
		t.Errorf("after the last worker: %s, want the namespaces", c.calls[30])
	}
	if got := slices.Sorted(slices.Values(c.calls[31:])); !slices.Equal(got, []string{"history vps-01", "history vps-02", "history vps-03"}) {
		t.Errorf("after the roles: %q", got)
	}
}

// TestBootstrapRequests: each node is staged for its arch and gets its files as rendered.
func TestBootstrapRequests(t *testing.T) {
	c, _, _ := freshLab(t)
	if c.stages["vps-03"].Releases[0].URL != "arm64" || c.stages["vps-01"].Releases[0].URL != "amd64" {
		t.Errorf("each node gets its arch's stage: %+v", c.stages)
	}
	want := wire.File{Path: "/etc/temporal/frontend.yaml", Content: []byte("frontend: vps-03"), Mode: "0640", Owner: "root", Group: "temporal"}
	if f := c.writes["vps-03"].Files[1]; !reflect.DeepEqual(f, want) {
		t.Errorf("vps-03's frontend.yaml as written: %+v, want %+v", f, want)
	}
}

// passed says s is a step that passed, on a node unless it is the namespaces' and, when it
// ran alone, took the second between two reads of the clock; parallel steps interleave
// their reads.
func passed(s Step) bool {
	alone := s.Action == "schema" || s.Action == "namespace" || s.Role != ""
	return s.Result == "ok" && (s.Node != "") != (s.Action == "namespace") && (!alone || s.DurationMs == 1000)
}

// TestBootstrapSteps: one step per node and phase, per role start and wait, and one for
// the namespaces; each reported as it ended.
func TestBootstrapSteps(t *testing.T) {
	_, steps, reported := freshLab(t)
	if len(steps) != 31 || !reflect.DeepEqual(steps, reported) {
		t.Fatalf("%d steps, %d reported; want 31, the same", len(steps), len(reported))
	}
	for _, s := range steps {
		if !passed(s) {
			t.Errorf("step %+v", s)
		}
	}
	if s := steps[10]; s.Node != "vps-01" || s.Role != "frontend" || s.Action != "start" {
		t.Errorf("the first start: %+v", s)
	}
	if s := steps[30]; s.Action != "namespace" || s.Role != "" {
		t.Errorf("the last step: %+v", s)
	}
}

// TestBootstrapBegan: each step that runs is told as it begins, with where, what and when,
// before it is reported as ended; a start that is skipped is only reported. Began and
// Report are called one at a time: the race detector sees events kept without a lock.
func TestBootstrapBegan(t *testing.T) {
	nodes := labNodes()
	nodes[0].Facts.Units = map[string]wire.UnitState{"temporal@frontend.service": {Active: "active"}}
	running := map[string]time.Time{}
	var events int
	b := bootstrapOn(newCluster("vps-01", "vps-02", "vps-03"), nodes, func(s Step) {
		events++
		began, ok := running[key(s)]
		if ok == (s.Result == "skipped") || ok && !began.Equal(s.StartedAt) {
			t.Errorf("%+v ended; it began: %v at %v", s, ok, began)
		}
		delete(running, key(s))
	})
	b.Began = func(s Step) {
		events++
		if s.Result != "" || s.DurationMs != 0 || s.StartedAt.IsZero() {
			t.Errorf("began %+v, want where, what and when only", s)
		}
		running[key(s)] = s.StartedAt
	}
	if _, err := b.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if events != 31+30 || len(running) != 0 {
		t.Errorf("%d events, %d still running; want 31 ends, 30 begins, none", events, len(running))
	}
}

// key is where and what s is.
func key(s Step) string { return s.Node + "/" + s.Role + "/" + s.Action }

// TestBootstrapRecords: each node's record says what it got and started, from the run's
// template.
func TestBootstrapRecords(t *testing.T) {
	c, _, _ := freshLab(t)
	h := c.records["vps-03"]
	if !h.FinishedAt.After(h.StartedAt) {
		t.Errorf("vps-03's record from %v to %v", h.StartedAt, h.FinishedAt)
	}
	h.StartedAt, h.FinishedAt = time.Time{}, time.Time{}
	want := wire.History{Command: "bootstrap", By: "ssk@thinkpad", TopsVersion: "0.3.0", Env: "lab", Cluster: "tops-e2e", Node: "vps-03",
		Changes: []wire.Change{
			{Path: render.UnitPath, Action: wire.ChangeCreate, Effect: "restart all roles", AfterSHA256: sha([]byte("[Unit]\n"))},
			{Path: "/etc/temporal/frontend.yaml", Role: "frontend", Action: wire.ChangeCreate, Effect: "restart role", AfterSHA256: sha([]byte("frontend: vps-03"))},
			{Path: "/etc/temporal/matching.yaml", Role: "matching", Action: wire.ChangeCreate, Effect: "restart role", AfterSHA256: sha([]byte("matching: vps-03"))},
		},
		Started: []string{"frontend", "matching"}, Restarted: []string{}, Stopped: []string{}, Result: wire.ResultOK}
	if !reflect.DeepEqual(h, want) {
		t.Errorf("vps-03's record:\n%+v\nwant\n%+v", h, want)
	}
	if got := c.records["vps-01"].Started; !slices.Equal(got, spec.Roles) {
		t.Errorf("vps-01 started %q, want every role in stage order", got)
	}
}

// TestBootstrapResume: a role an earlier run left active is not started again, but still
// waited for; a file already as wanted is not a change; one that was there is an update.
func TestBootstrapResume(t *testing.T) {
	c := newCluster("vps-01", "vps-02", "vps-03")
	nodes := labNodes()
	nodes[0].Facts = wire.Facts{
		Units: map[string]wire.UnitState{"temporal@frontend.service": {Active: "active"}, "temporal@history.service": {Active: "failed"}},
		Files: map[string]wire.FileState{render.UnitPath: {Exists: true, SHA256: "old"}, "/etc/temporal/frontend.yaml": {Exists: true, SHA256: sha([]byte("frontend: vps-01"))}},
	}
	c.same["/etc/temporal/frontend.yaml"] = true
	steps, err := bootstrapOn(c, nodes, nil).Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for call, want := range map[string]bool{
		"enable-now temporal@frontend.service vps-01": false, // active: an earlier run started it
		"gate frontend vps-01":                        true,  // but it is still waited for
		"enable-now temporal@history.service vps-01":  true,  // failed: started again
	} {
		if slices.Contains(c.calls, call) != want {
			t.Errorf("%s: called %v, want %v", call, !want, want)
		}
	}
	if s := steps[10]; s != (Step{Node: "vps-01", Role: "frontend", Action: "start", StartedAt: s.StartedAt, Result: "skipped"}) {
		t.Errorf("the skipped start: %+v", s)
	}
	h := c.records["vps-01"]
	if !slices.Equal(h.Started, []string{"history", "matching", "worker"}) {
		t.Errorf("vps-01 started %q", h.Started)
	}
	if len(h.Changes) != 4 || h.Changes[0].Action != wire.ChangeUpdate || h.Changes[0].BeforeSHA256 != "old" || h.Changes[1].Path != "/etc/temporal/history.yaml" {
		t.Errorf("vps-01's changes: %+v", h.Changes)
	}
}

// refusal is err's code and what.
func refusal(t *testing.T, err error) (string, string) {
	t.Helper()
	var ue *term.UserError
	if !errors.As(err, &ue) {
		t.Fatalf("err = %v, want a *term.UserError", err)
	}
	return ue.Code, ue.What
}

// TestBootstrapRejected: a file the staged release rejects stops the run before any node is
// written; every node still gets a record, failed, with nothing changed.
func TestBootstrapRejected(t *testing.T) {
	c := newCluster("vps-01", "vps-02", "vps-03")
	c.rejected["vps-02"] = wire.Rejection{Role: "history", File: "config", Message: "Unable to load configuration"}
	_, err := bootstrapOn(c, labNodes(), nil).Run(t.Context())
	if code, what := refusal(t, err); code != "refused.render_rejected" || what != "history.yaml rejected by temporal-server 1.31.3 on vps-02" {
		t.Errorf("%s: %s", code, what)
	}
	if slices.ContainsFunc(c.calls, func(s string) bool { return strings.HasPrefix(s, "write") }) {
		t.Error("a node was written after a rejection")
	}
	for _, name := range c.names {
		if h := c.records[name]; h.Result != wire.ResultFailed || len(h.Changes) != 0 || len(h.Started) != 0 || !strings.Contains(h.Error, "rejected") {
			t.Errorf("%s's record: %+v", name, h)
		}
	}
}

// TestBootstrapStops: the first step that fails is the last: nothing after it runs, and the
// records say what got done before it.
func TestBootstrapStops(t *testing.T) {
	unhealthy := &term.UserError{Code: "rollout.role_unhealthy", What: "history on vps-02 is not back after 3m0s"}
	for _, tc := range []struct {
		fail   string
		err    error
		none   string // a call that must not happen, if any
		result string
	}{
		{fail: "stage vps-02", err: errors.New("checksum mismatch"), none: "schema vps-01", result: wire.ResultFailed},
		{fail: "schema vps-01", err: errors.New("schema.failed"), none: "validate vps-01", result: wire.ResultFailed},
		{fail: "gate history vps-02", err: unhealthy, none: "enable-now temporal@matching.service vps-01", result: wire.ResultFailed},
		{fail: "enable-now temporal@history.service vps-01", err: context.Canceled, none: "gate history vps-01", result: wire.ResultInterrupted},
		{fail: "gate worker vps-01", err: unhealthy, none: "namespaces", result: wire.ResultFailed},
		{fail: "namespaces", err: errors.New("rollout.namespace_unseen"), result: wire.ResultFailed},
	} {
		t.Run(tc.fail, func(t *testing.T) {
			c := newCluster("vps-01", "vps-02", "vps-03")
			c.fail[tc.fail] = tc.err
			steps, err := bootstrapOn(c, labNodes(), nil).Run(t.Context())
			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if tc.none != "" && slices.Contains(c.calls, tc.none) {
				t.Errorf("%s ran after %s failed", tc.none, tc.fail)
			}
			if !slices.ContainsFunc(steps, func(s Step) bool { return s.Result == "failed" && s.Error == tc.err.Error() }) {
				t.Errorf("no failed step with %v in %+v", tc.err, steps)
			}
			for _, name := range c.names {
				if c.records[name].Result != tc.result {
					t.Errorf("%s's record: %s, want %s", name, c.records[name].Result, tc.result)
				}
			}
		})
	}
}

// TestBootstrapGateRecords: a role not back stops the run; each node's record has the roles
// it started before that, the one not back among them.
func TestBootstrapGateRecords(t *testing.T) {
	c := newCluster("vps-01", "vps-02", "vps-03")
	c.fail["gate history vps-02"] = errors.New("not back")
	_, _ = bootstrapOn(c, labNodes(), nil).Run(t.Context())
	for name, want := range map[string][]string{"vps-01": {"frontend", "history"}, "vps-02": {"frontend", "history"}, "vps-03": {"frontend"}} {
		if got := c.records[name].Started; !slices.Equal(got, want) {
			t.Errorf("%s started %q, want %q", name, got, want)
		}
	}
}

// TestBootstrapRecordFails: a record that cannot be appended is an error, after a run that
// did everything else.
func TestBootstrapRecordFails(t *testing.T) {
	c := newCluster("vps-01", "vps-02", "vps-03")
	lost := fmt.Errorf("lock.lost")
	c.fail["history vps-03"] = lost
	if _, err := bootstrapOn(c, labNodes(), nil).Run(t.Context()); !errors.Is(err, lost) {
		t.Errorf("err = %v, want the record's", err)
	}
	if c.records["vps-01"].Result != wire.ResultOK {
		t.Error("the other nodes' records were not appended")
	}
}

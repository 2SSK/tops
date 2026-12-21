package rollout

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/2SSK/tops/internal/plan"
	"github.com/2SSK/tops/internal/render"
	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
)

func (c *fake) Before(_ context.Context, role, node string) ([]string, error) {
	return nil, c.called("before " + role + " " + node)
}

// Restore records the paths it brings back as "<node>: <snapshot> <path>...", and changes
// every one.
func (c *fake) Restore(_ context.Context, i int, r wire.Restore) (wire.WriteResult, error) {
	c.mu.Lock()
	c.wrote = append(c.wrote, c.names[i]+": "+r.Snapshot+" "+strings.Join(r.Paths, " "))
	c.mu.Unlock()
	return wire.WriteResult{Written: r.Paths, Removed: []string{}}, c.called("restore " + c.names[i])
}

// Paths on the lab's nodes.
var (
	unit         = render.UnitPath
	frontendDC   = render.DynamicConfigPath("frontend")
	frontendConf = render.ConfigPath("frontend")
	workerConf   = render.ConfigPath("worker")
	historyConf  = render.ConfigPath("history")
	matchingConf = render.ConfigPath("matching")
	stray        = "/etc/temporal/old.yaml"
)

// change is the change of path on a lab node, as plan finds it.
func change(path string) plan.FileChange {
	switch path {
	case unit:
		return plan.FileChange{Path: path, Action: plan.Update, Effect: render.RestartAll}
	case frontendDC:
		return plan.FileChange{Path: path, Role: "frontend", Action: plan.Update, Effect: render.HotReload}
	case stray:
		return plan.FileChange{Path: path, Action: plan.Remove}
	}
	return plan.FileChange{Path: path, Role: strings.TrimSuffix(strings.TrimPrefix(path, "/etc/temporal/"), ".yaml"), Action: plan.Update, Effect: render.RestartRole}
}

// target is lab node name as apply gets it: its files, each on the node with an old
// sha256, a dynamic config for its frontend, and its plan: the roles restarted and
// hot-reloaded, the files changed.
func target(name string, restarted, hot []string, paths ...string) Target {
	i := slices.Index([]string{"vps-01", "vps-02", "vps-03"}, name)
	n := labNodes()[i]
	n.Files = append(n.Files, render.File{Path: frontendDC, Content: []byte("frontend.namespaceRPS: 2400"), Mode: 0o640, Owner: "root", Group: "temporal", Role: "frontend", Effect: render.Dynamic})
	n.Facts = wire.Facts{Files: map[string]wire.FileState{}}
	for _, f := range n.Files {
		n.Facts.Files[f.Path] = wire.FileState{Exists: true, SHA256: "old " + f.Path}
	}
	p := plan.NodePlan{Name: name, Reachable: true, Files: []plan.FileChange{}}
	for _, role := range n.Roles {
		p.Roles = append(p.Roles, plan.RoleChange{Role: role, Action: plan.Keep, Restart: slices.Contains(restarted, role), HotReload: slices.Contains(hot, role)})
	}
	for _, path := range paths {
		p.Files = append(p.Files, change(path))
	}
	return Target{Node: n, Index: i, Plan: p}
}

func applyOn(c *fake, targets ...Target) *Apply {
	return &Apply{
		Targets: targets, Calls: c, Gate: c,
		Record: wire.History{Command: "apply", By: "ssk@thinkpad", TopsVersion: "0.4.0", Env: "lab", Cluster: "tops-e2e"},
		Now:    clock(),
	}
}

// restartOf is the calls of one restart: the gate before, the write, the restart, the gate
// after.
func restartOf(role, node string) []string {
	return []string{"before " + role + " " + node, "write " + node, "restart temporal@" + role + ".service " + node, "gate " + role + " " + node}
}

// TestApplyHot: a hot key changes every frontend's dynamic config: each is written, in
// parallel, and nothing is gated or restarted.
func TestApplyHot(t *testing.T) {
	c := newCluster("vps-01", "vps-02", "vps-03")
	var targets []Target
	for _, name := range c.names {
		targets = append(targets, target(name, nil, []string{"frontend"}, frontendDC))
	}
	steps, err := applyOn(c, targets...).Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(slices.Values(c.wrote)); !slices.Equal(got, []string{"vps-01: " + frontendDC, "vps-02: " + frontendDC, "vps-03: " + frontendDC}) {
		t.Errorf("writes %q", got)
	}
	want := []string{"history vps-01", "history vps-02", "history vps-03", "write vps-01", "write vps-02", "write vps-03"}
	if got := slices.Sorted(slices.Values(c.calls)); !slices.Equal(got, want) {
		t.Errorf("calls %q, want the writes and the records: a hot key touches no role", got)
	}
	if got := summary(steps); !slices.Equal(slices.Sorted(slices.Values(got)), []string{"vps-01 hot ok", "vps-02 hot ok", "vps-03 hot ok"}) {
		t.Errorf("steps %q, want one hot step per node", got)
	}
}

// summary is each step as "<node> [<role>] <action> <result>".
func summary(steps []Step) []string {
	out := make([]string, len(steps))
	for i, s := range steps {
		out[i] = strings.Join(slices.DeleteFunc([]string{s.Node, s.Role, s.Action, s.Result}, func(f string) bool { return f == "" }), " ")
	}
	return out
}

// TestApplyOrder: role-major in a rollout's order, not bootstrap's: history on vps-01 then
// vps-02, then matching, then frontend, then worker; the hot write on vps-03 first of all.
func TestApplyOrder(t *testing.T) {
	c := newCluster("vps-01", "vps-02", "vps-03")
	_, err := applyOn(c,
		target("vps-01", []string{"frontend", "history", "matching", "worker"}, nil, frontendConf, historyConf, matchingConf, workerConf),
		target("vps-02", []string{"history"}, nil, historyConf),
		target("vps-03", nil, []string{"frontend"}, frontendDC),
	).Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := slices.Concat([]string{"write vps-03"}, restartOf("history", "vps-01"), restartOf("history", "vps-02"), restartOf("matching", "vps-01"), restartOf("frontend", "vps-01"), restartOf("worker", "vps-01"))
	if got := c.calls[:len(want)]; !slices.Equal(got, want) {
		t.Errorf("calls:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	wrote := []string{"vps-03: " + frontendDC, "vps-01: " + historyConf, "vps-02: " + historyConf, "vps-01: " + matchingConf, "vps-01: " + frontendConf, "vps-01: " + workerConf}
	if !slices.Equal(c.wrote, wrote) {
		t.Errorf("writes %q, want each role's own file as it restarts", c.wrote)
	}
}

// TestApplySharedFile: the unit changes on vps-03: both its roles restart, and the unit is
// written once, as the first of them restarts. A file tops did not render goes before any
// restart.
func TestApplySharedFile(t *testing.T) {
	c := newCluster("vps-01", "vps-02", "vps-03")
	_, err := applyOn(c, target("vps-03", []string{"frontend", "matching"}, nil, unit, stray)).Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := slices.Concat([]string{"write vps-03"}, restartOf("matching", "vps-03"), []string{"before frontend vps-03", "restart temporal@frontend.service vps-03", "gate frontend vps-03", "history vps-03"})
	if !slices.Equal(c.calls, want) {
		t.Errorf("calls:\n%s\nwant\n%s", strings.Join(c.calls, "\n"), strings.Join(want, "\n"))
	}
	if want := []string{"vps-03: -" + stray, "vps-03: " + unit}; !slices.Equal(c.wrote, want) {
		t.Errorf("writes %q, want %q", c.wrote, want)
	}
}

// TestApplyRestartWritesHotFile: a role that restarts gets its hot-reloaded dynamic config
// with its other files, as it restarts.
func TestApplyRestartWritesHotFile(t *testing.T) {
	c := newCluster("vps-01", "vps-02", "vps-03")
	_, err := applyOn(c, target("vps-03", []string{"frontend"}, nil, frontendDC, render.ConfigPath("frontend"))).Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"vps-03: " + frontendDC + " " + render.ConfigPath("frontend")}; !slices.Equal(c.wrote, want) {
		t.Errorf("writes %q, want %q", c.wrote, want)
	}
}

// TestApplyRecords: each target's record says what changed there, by its hashes, and the
// roles restarted.
func TestApplyRecords(t *testing.T) {
	c := newCluster("vps-01", "vps-02", "vps-03")
	_, err := applyOn(c,
		target("vps-01", []string{"history"}, nil, historyConf),
		target("vps-03", []string{"frontend", "matching"}, nil, unit, stray),
	).Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(c.records)); !slices.Equal(got, []string{"vps-01", "vps-03"}) {
		t.Errorf("records on %q, want only the nodes apply changes", got)
	}
	h := c.records["vps-03"]
	h.StartedAt, h.FinishedAt = time.Time{}, time.Time{}
	want := wire.History{Command: "apply", By: "ssk@thinkpad", TopsVersion: "0.4.0", Env: "lab", Cluster: "tops-e2e", Node: "vps-03", Result: wire.ResultOK,
		Changes: []wire.Change{
			{Path: unit, Action: wire.ChangeUpdate, Effect: string(render.RestartAll), BeforeSHA256: "old " + unit, AfterSHA256: sha([]byte("[Unit]\n"))},
			{Path: stray, Action: wire.ChangeRemove},
		},
		Restarted: []string{"matching", "frontend"}, Started: []string{}, Stopped: []string{}}
	if !reflect.DeepEqual(h, want) {
		t.Errorf("record\n%+v\nwant\n%+v", h, want)
	}
	if got := c.records["vps-01"].Restarted; !slices.Equal(got, []string{"history"}) {
		t.Errorf("vps-01 restarted %q", got)
	}
}

// ringIncomplete is the gate's refusal of history on vps-02 while vps-01's is away.
var ringIncomplete = &term.UserError{Code: "refused.ring_incomplete", What: "history ring has 1 of 2 members: vps-01 is missing", Why: "vps-01 does not answer", Fix: "tops -e lab status"}

// TestApplyGateBefore: a gate that refuses before anything changed is the refusal (exit 3);
// once a step changed a node it stops the rollout midway (rollout.gate_failed, exit 1).
// Either way nothing further is touched, and the records say so.
func TestApplyGateBefore(t *testing.T) {
	for _, tc := range []struct {
		name    string
		targets []Target
		code    string
		what    string
		exit    int
	}{
		{"first step", []Target{target("vps-02", []string{"history"}, nil, historyConf)}, "refused.ring_incomplete", "history ring has 1 of 2 members", 3},
		{"after a restart", []Target{target("vps-01", []string{"history"}, nil, historyConf), target("vps-02", []string{"history"}, nil, historyConf)},
			"rollout.gate_failed", "stopped before history on vps-02: history ring has 1 of 2 members", 1},
		{"after a hot write", []Target{target("vps-01", nil, []string{"frontend"}, frontendDC), target("vps-02", []string{"history"}, nil, historyConf)},
			"rollout.gate_failed", "stopped before history on vps-02", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster("vps-01", "vps-02", "vps-03")
			c.fail["before history vps-02"] = ringIncomplete
			_, err := applyOn(c, tc.targets...).Run(t.Context())
			var ue *term.UserError
			if !errors.As(err, &ue) || ue.Code != tc.code || !strings.HasPrefix(ue.What, tc.what) || ue.Why != ringIncomplete.Why || ue.Fix == "" || term.ExitCode(err) != tc.exit {
				t.Fatalf("err %#v (exit %d), want %s: %s… (exit %d)", ue, term.ExitCode(err), tc.code, tc.what, tc.exit)
			}
			untouched(t, c, "before history vps-02", "vps-02")
		})
	}
}

// untouched checks that after the call that failed nothing was asked of any node but its
// record, and that node's record says it failed with no change.
func untouched(t *testing.T, c *fake, failed, node string) {
	t.Helper()
	i := slices.Index(c.calls, failed)
	if rest := slices.DeleteFunc(slices.Clone(c.calls[i+1:]), func(call string) bool { return strings.HasPrefix(call, "history ") }); len(rest) > 0 {
		t.Errorf("touched after %s: %q", failed, rest)
	}
	if h := c.records[node]; h.Result != wire.ResultFailed || h.Error == "" || len(h.Changes) != 0 || len(h.Restarted) != 0 {
		t.Errorf("%s's record %+v", node, h)
	}
}

// TestApplyForce: --force skips the gate before each restart, never the gate after.
func TestApplyForce(t *testing.T) {
	c := newCluster("vps-01", "vps-02", "vps-03")
	a := applyOn(c, target("vps-01", []string{"history"}, nil, historyConf))
	a.Force = true
	steps, err := a.Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"write vps-01", "restart temporal@history.service vps-01", "gate history vps-01", "history vps-01"}; !slices.Equal(c.calls, want) {
		t.Errorf("calls %q, want %q", c.calls, want)
	}
	var got []string
	for _, s := range steps {
		got = append(got, s.Action+" "+s.Result)
	}
	if want := []string{"gate skipped", "write ok", "restart ok", "gate ok"}; !slices.Equal(got, want) {
		t.Errorf("steps %q, want %q", got, want)
	}
}

// TestApplyStops: history on vps-01 is not back: the rollout stops there, vps-02 untouched,
// and both records say it failed; vps-01's what it changed and restarted.
func TestApplyStops(t *testing.T) {
	for _, failing := range []string{"gate history vps-01", "restart temporal@history.service vps-01", "write vps-01"} {
		t.Run(failing, func(t *testing.T) {
			c := newCluster("vps-01", "vps-02", "vps-03")
			c.fail[failing] = &term.UserError{Code: "rollout.role_unhealthy", What: "history on vps-01 is not back after 3m0s"}
			steps, err := applyOn(c,
				target("vps-01", []string{"history"}, nil, historyConf),
				target("vps-02", []string{"history"}, nil, historyConf),
			).Run(t.Context())
			if term.ExitCode(err) != 1 || !strings.Contains(err.Error(), "not back") || steps[len(steps)-1].Result != "failed" {
				t.Fatalf("err %v (exit %d), last step %+v", err, term.ExitCode(err), steps[len(steps)-1])
			}
			untouched(t, c, failing, "vps-02")
			if h := c.records["vps-01"]; h.Result != wire.ResultFailed || failing == "gate history vps-01" && (len(h.Changes) != 1 || !slices.Equal(h.Restarted, []string{"history"})) {
				t.Errorf("vps-01's record %+v: it was written and restarted", h)
			}
		})
	}
}

// TestApplyInterrupted: a cancelled run records interrupted, on a context that still works.
func TestApplyInterrupted(t *testing.T) {
	c := newCluster("vps-01", "vps-02", "vps-03")
	c.fail["restart temporal@history.service vps-01"] = context.Canceled
	_, err := applyOn(c, target("vps-01", []string{"history"}, nil, historyConf)).Run(t.Context())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	if got := c.records["vps-01"].Result; got != wire.ResultInterrupted {
		t.Errorf("record %s, want interrupted", got)
	}
}

// TestApplyRecordFails: a record that cannot be kept is an error, also when the run went
// well; the other nodes still get theirs.
func TestApplyRecordFails(t *testing.T) {
	c := newCluster("vps-01", "vps-02", "vps-03")
	c.fail["history vps-01"] = errors.New("lock.lost")
	_, err := applyOn(c, target("vps-01", nil, []string{"frontend"}, frontendDC), target("vps-02", nil, []string{"frontend"}, frontendDC)).Run(t.Context())
	if err == nil || !strings.Contains(err.Error(), "lock.lost") {
		t.Fatalf("err %v", err)
	}
	if c.records["vps-02"].Result != wire.ResultOK {
		t.Error("vps-02's record was not appended")
	}
}

// TestApplyReports: every step is told as it begins and reported as it ends, in the order
// Run returns them.
func TestApplyReports(t *testing.T) {
	c := newCluster("vps-01", "vps-02", "vps-03")
	a := applyOn(c, target("vps-01", []string{"history"}, nil, historyConf))
	var began, reported []Step
	a.Began = func(s Step) { began = append(began, s) }
	a.Report = func(s Step) { reported = append(reported, s) }
	steps, err := a.Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(steps, reported) || len(began) != len(steps) {
		t.Errorf("%d began, %d reported, %d steps", len(began), len(reported), len(steps))
	}
}

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/gate"
	"github.com/2SSK/tops/internal/plan"
	"github.com/2SSK/tops/internal/rollout"
	"github.com/2SSK/tops/internal/runlog"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
)

// TestApplyNeedsEnv: like every command that changes a cluster, apply has no default.
func TestApplyNeedsEnv(t *testing.T) {
	_, err := run(t, fixtureFleet(t), "apply", "-y")
	if code := codeOf(err); code != "usage.invalid" {
		t.Fatalf("err = %v (%s), want usage.invalid", err, code)
	}
}

// codeOf is the code of the *term.UserError in err, "" when there is none.
func codeOf(err error) string {
	var ue *term.UserError
	if !errors.As(err, &ue) {
		return ""
	}
	return ue.Code
}

// TestApplyFlags: flags that cannot go together are refused before anything is dialled.
func TestApplyFlags(t *testing.T) {
	for _, tt := range []struct {
		name  string
		flags applyFlags
		code  string
		exit  int
	}{
		{"none", applyFlags{}, "", 0},
		{"-y on one node", applyFlags{node: "vps-02", yes: true}, "", 0},
		{"--force on one node", applyFlags{node: "vps-02", force: true}, "", 0},
		{"--force with -y", applyFlags{node: "vps-02", force: true, yes: true}, "refused.force_with_yes", 3},
		{"--force on every node", applyFlags{force: true}, "usage.invalid", 4},
		{"a node the spec has not", applyFlags{node: "vps-09"}, "usage.invalid", 4},
	} {
		err := tt.flags.check(labEnv(t))
		if codeOf(err) != tt.code || term.ExitCode(err) != tt.exit {
			t.Errorf("%s: %v (exit %d), want %q (exit %d)", tt.name, err, term.ExitCode(err), tt.code, tt.exit)
		}
	}
}

// TestApplyJSONBeforeConnect: an apply that ends before any node is dialled still writes its
// one Rollout, and keeps its exit.
func TestApplyJSONBeforeConnect(t *testing.T) {
	root := versionEnv(t, 22)
	if err := os.Remove(filepath.Join(root, "environments", "qa", "secrets.env")); err != nil {
		t.Fatal(err)
	}
	out, err := run(t, root, "-e", "qa", "apply", "-y", "--json")
	if term.ExitCode(err) != 4 {
		t.Fatalf("err = %v (exit %d), want the missing secrets.env (exit 4)", err, term.ExitCode(err))
	}
	var doc rolloutJSON
	if err := json.Unmarshal([]byte(out), &doc); err != nil || !doc.endedBefore("apply", "secrets.") {
		t.Errorf("Rollout %+v (%v), want failed with the secrets.* that ended it", doc, err)
	}
}

// changedOn is the lab as tops applied it, but path is another file on the named nodes.
func changedOn(env *fleet.Env, path string, names ...string) func(int, wire.FactsArgs) wire.Facts {
	was := applied(env)
	return func(i int, args wire.FactsArgs) wire.Facts {
		f := was(i, args)
		if slices.Contains(names, env.Cluster.Nodes[i].Name) {
			st := f.Files[path]
			st.SHA256 = shaOf("was")
			f.Files[path] = st
			f.Applied.Files[path] = wire.AppliedFile{SHA256: st.SHA256}
		}
		return f
	}
}

const historyYAML = "/etc/temporal/history.yaml"

// historyChanges plans history's config changed on vps-01 and vps-02.
func historyChanges(t *testing.T) (*fleet.Env, *planDocument) {
	t.Helper()
	env := labEnv(t)
	d, err := livePlan(t, changedOn(env, historyYAML, "vps-01", "vps-02"), labLive())
	if err != nil {
		t.Fatal(err)
	}
	return env, d
}

func namesOf(targets []rollout.Target) []string {
	names := []string{}
	for _, t := range targets {
		names = append(names, t.Name)
	}
	return names
}

// TestApplyTargets: apply gets the nodes that change only, each with its index in the spec,
// its rendered files and its facts.
func TestApplyTargets(t *testing.T) {
	_, d := historyChanges(t)
	got := d.changing()
	if names := namesOf(got); !slices.Equal(names, []string{"vps-01", "vps-02"}) {
		t.Fatalf("changing %q, want vps-01 and vps-02", names)
	}
	if len(d.targets) != 3 {
		t.Errorf("%d targets left in the plan, want all 3", len(d.targets))
	}
	v2 := got[1]
	if v2.Index != 1 || len(v2.Files) == 0 || v2.Facts.Files[historyYAML].SHA256 != shaOf("was") || len(v2.Plan.Files) != 1 {
		t.Errorf("vps-02: index %d, %d files, live %+v, plan %+v", v2.Index, len(v2.Files), v2.Facts.Files[historyYAML], v2.Plan.Files)
	}
}

// TestApplyNode: --node keeps one node's plan, its index still the spec's; a node that does
// not change leaves nothing to do, whatever the others need.
func TestApplyNode(t *testing.T) {
	_, d := historyChanges(t)
	d.only("vps-02")
	if got := d.changing(); len(got) != 1 || got[0].Name != "vps-02" || got[0].Index != 1 || len(d.Nodes) != 1 || !d.Changes {
		t.Errorf("--node vps-02: %q, %d nodes, changes %v", namesOf(got), len(d.Nodes), d.Changes)
	}
	_, d = historyChanges(t)
	d.Drift = true // on a node --node leaves out
	d.only("vps-03")
	if len(d.changing()) != 0 || !strings.HasSuffix(applyPage(d, gate.Gate{}, term.Style{}), "\nnothing to do\n") {
		t.Errorf("--node vps-03: %q, changes %v, drift %v; want nothing to do", namesOf(d.changing()), d.Changes, d.Drift)
	}
}

// TestApplyPage: the plan as plan shows it, without the command to run next, which is this
// one; the question names the nodes that change.
func TestApplyPage(t *testing.T) {
	env, d := historyChanges(t)
	page := applyPage(d, gate.Gate{Nodes: env.Cluster.Nodes}, term.Style{Unicode: true})
	contains(t, page, "→ restarts history\n", "vps-03  no changes\n")
	if want := "\n2 nodes change · 2 restarts · 0 drift\n"; !strings.HasSuffix(page, want) {
		t.Errorf("page ends %q, want %q", page[max(0, len(page)-80):], want)
	}
	if !strings.HasSuffix(planPage(d, term.Style{}), " drift\napply with: tops -e lab apply\n") {
		t.Error("plan's page lost its next command")
	}
	if got, want := applyQuestion(env, d), "apply to lab (tops-e2e: vps-01, vps-02)?"; got != want {
		t.Errorf("question %q, want %q", got, want)
	}
}

// TestApplyPageAlone: restarting a role that runs on one node only is allowed, with what it
// costs said before the question.
func TestApplyPageAlone(t *testing.T) {
	_, d := historyChanges(t)
	nodes := []spec.Node{{Name: "vps-01", Roles: []string{"frontend", "history"}}, {Name: "vps-02", Roles: []string{"frontend", "worker"}}}
	page := applyPage(d, gate.Gate{Nodes: nodes}, term.Style{Unicode: true})
	contains(t, page, "! history runs on one node: its shards are unowned while it restarts\n")
	if strings.Contains(page, "worker runs on one node") {
		t.Error("warns about worker, which does not restart")
	}
}

// TestApplySameRoles: a role to start or stop is refused, naming each: apply changes roles
// that run already.
func TestApplySameRoles(t *testing.T) {
	keep := plan.NodePlan{Name: "vps-01", Roles: []plan.RoleChange{{Role: "history", Action: plan.Keep, Restart: true}}}
	if err := sameRoles([]plan.NodePlan{keep}); err != nil {
		t.Errorf("a restart: %v", err)
	}
	move := plan.NodePlan{Name: "vps-02", Roles: []plan.RoleChange{{Role: "matching", Action: plan.Start}, {Role: "worker", Action: plan.Stop}}}
	err := sameRoles([]plan.NodePlan{keep, move})
	if codeOf(err) != "refused.role_change" || term.ExitCode(err) != 3 || !strings.HasSuffix(toRefusal(err).Why, ": vps-02 starts matching, vps-02 stops worker") {
		t.Errorf("err %+v (exit %d)", toRefusal(err), term.ExitCode(err))
	}
}

// TestConfirmForce: only the node's name skips its check; y does not, and neither does a
// run nobody can answer.
func TestConfirmForce(t *testing.T) {
	for _, tt := range []struct {
		answer string
		opts   Options
		code   string
	}{
		{"vps-02\n", Options{Interactive: true}, ""},
		{"y\n", Options{Interactive: true}, "refused.not_confirmed"},
		{"vps-02\n", Options{}, "refused.no_tty"},
		{"vps-02\n", Options{Interactive: true, JSON: true}, "refused.no_tty"},
	} {
		var out bytes.Buffer
		err := confirmForce(t.Context(), &tt.opts, strings.NewReader(tt.answer), &out, "vps-02", "not applying to lab")
		if codeOf(err) != tt.code {
			t.Errorf("%q, %+v: %v, want %q", tt.answer, tt.opts, err, tt.code)
		}
		if tt.code != "refused.no_tty" && out.String() != "--force: type the node name to skip its safety check: " {
			t.Errorf("asked %q", out.String())
		}
		if err != nil && strings.Contains(toRefusal(err).Fix, "-y") {
			t.Errorf("fix %q: -y never answers --force", toRefusal(err).Fix)
		}
	}
}

// rolling is a cluster that takes every op; after is what its gate after a restart answers.
type rolling struct{ after error }

func (rolling) Write(_ context.Context, _ int, w wire.Write) (wire.WriteResult, error) {
	return wire.WriteResult{Written: []string{w.Files[0].Path}}, nil
}
func (rolling) Restore(_ context.Context, _ int, r wire.Restore) (wire.WriteResult, error) {
	return wire.WriteResult{Written: r.Paths}, nil
}
func (rolling) Service(context.Context, int, wire.Service) (wire.UnitState, error) {
	return wire.UnitState{}, nil
}
func (rolling) AppendHistory(context.Context, int, wire.History) error   { return nil }
func (rolling) Before(context.Context, string, string) ([]string, error) { return nil, nil }
func (r rolling) After(context.Context, string, string) error            { return r.after }

// runRolling runs command on targets of c, restoring a snapshot when restore is not "", with
// its output and its run log.
func runRolling(ctx context.Context, t *testing.T, targets []rollout.Target, restore string, c rolling, command string) (out, log string, doc *rolloutDocument, err error) {
	t.Helper()
	run, err := runlog.Open(t.TempDir(), "r-20261215T101500Z-9c1e", "lab", "tops-e2e", command, nil)
	if err != nil {
		t.Fatal(err)
	}
	doc = newRollout(labEnv(t), command, "20261215T101500Z-9c1e")
	now := func() time.Time { return time.Date(2026, 12, 15, 10, 15, 0, 0, time.UTC) }
	var b bytes.Buffer
	err = runApply(ctx, &progress{out: &b, style: term.Style{Unicode: true}, now: now}, &rollout.Apply{Targets: targets, Calls: c, Gate: c, Restore: restore, Now: now}, doc, run)
	if cerr := run.Close(); cerr != nil {
		t.Fatal(cerr)
	}
	data, rerr := os.ReadFile(run.Path())
	if rerr != nil {
		t.Fatal(rerr)
	}
	return b.String(), string(data), doc, err
}

// TestRunApply: each step on the page, in the run log and in the Rollout, then what changed
// and how to undo it.
func TestRunApply(t *testing.T) {
	_, d := historyChanges(t)
	out, log, doc, err := runRolling(t.Context(), t, d.changing(), "", rolling{}, "apply")
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, "\napply 20261215T101500Z-9c1e\n", " 0:00  ✓ vps-01    history    restart\n",
		"\n✓ apply 20261215T101500Z-9c1e done in 0s · 2 nodes changed · 2 restarts\nundo with: tops -e lab rollback 20261215T101500Z-9c1e\n")
	if len(doc.Steps) != 8 || strings.Count(log, `"msg":"step"`) != 8 {
		t.Errorf("%d steps in the Rollout, log:\n%s\nwant 8 in both: gate, write, restart, gate on two nodes", len(doc.Steps), log)
	}
}

// TestRunApplyStops: a role that does not come back ends the run with its error, the steps
// so far kept and no summary; a lost lock is the reason when that is why.
func TestRunApplyStops(t *testing.T) {
	down := &term.UserError{Code: "rollout.role_unhealthy", What: "history on vps-01 is not back after 3m0s"}
	_, d := historyChanges(t)
	out, _, doc, err := runRolling(t.Context(), t, d.changing(), "", rolling{after: down}, "apply")
	if codeOf(err) != down.Code || len(doc.Steps) != 4 || strings.Contains(out, "done in") {
		t.Errorf("err %v, %d steps, page:\n%s", err, len(doc.Steps), out)
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(&term.UserError{Code: "lock.lost", What: "lost the lock"})
	if _, _, _, err := runRolling(ctx, t, d.changing(), "", rolling{after: context.Canceled}, "apply"); codeOf(err) != "lock.lost" {
		t.Errorf("err %v, want lock.lost", err)
	}
}

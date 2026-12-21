package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/2SSK/tops/internal/plan"
	"github.com/2SSK/tops/internal/rollout"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/term"
)

// TestRestartNeedsEnv: like every command that changes a cluster, restart has no default.
func TestRestartNeedsEnv(t *testing.T) {
	_, err := run(t, fixtureFleet(t), "restart", "history", "-y")
	if code := codeOf(err); code != "usage.invalid" {
		t.Fatalf("err = %v (%s), want usage.invalid", err, code)
	}
}

// TestRestartRoles: a role, or --all; never both or neither, never a role the node or the
// cluster does not run. The refusals come before anything is dialled.
func TestRestartRoles(t *testing.T) {
	for _, tt := range []struct {
		name  string
		flags restartFlags
		args  []string
		want  []string
		code  string
		why   string
	}{
		{"a role", restartFlags{}, []string{"history"}, []string{"history"}, "", ""},
		{"a role on a node that runs it", restartFlags{applyFlags: applyFlags{node: "vps-03"}}, []string{"matching"}, []string{"matching"}, "", ""},
		{"--all", restartFlags{all: true}, nil, spec.Roles, "", ""},
		{"neither", restartFlags{}, nil, nil, "usage.invalid", "the roles are frontend, history, matching, worker"},
		{"both", restartFlags{all: true}, []string{"history"}, nil, "usage.invalid", "the roles are frontend, history, matching, worker"},
		{"not a role", restartFlags{}, []string{"histroy"}, nil, "usage.invalid", "the roles are frontend, history, matching, worker"},
		{"a node that does not run it", restartFlags{applyFlags: applyFlags{node: "vps-03"}}, []string{"worker"}, nil, "usage.invalid", "it runs frontend, matching"},
		{"--force with -y", restartFlags{applyFlags: applyFlags{node: "vps-02", force: true, yes: true}}, []string{"history"}, nil, "refused.force_with_yes", "-y cannot answer the node-name question"},
	} {
		got, err := tt.flags.roles(labEnv(t), tt.args)
		if !slices.Equal(got, tt.want) || codeOf(err) != tt.code || err != nil && toRefusal(err).Why != tt.why {
			t.Errorf("%s: %q, %+v; want %q, %s: %s", tt.name, got, toRefusal(err), tt.want, tt.code, tt.why)
		}
	}
}

// TestRestartNoNodeRuns: a role no node runs is a usage error, not an empty run.
func TestRestartNoNodeRuns(t *testing.T) {
	env := labEnv(t)
	for i := range env.Cluster.Nodes {
		env.Cluster.Nodes[i].Roles = slices.DeleteFunc(env.Cluster.Nodes[i].Roles, func(r string) bool { return r == "worker" })
	}
	if _, err := (restartFlags{}).roles(env, []string{"worker"}); codeOf(err) != "usage.invalid" || term.ExitCode(err) != 4 {
		t.Errorf("err %v (exit %d)", err, term.ExitCode(err))
	}
}

// summarize is each target as "<index> <node>: <role> ...", the roles it restarts.
func summarize(targets []rollout.Target) []string {
	var out []string
	for _, tg := range targets {
		line := tg.Name + ":"
		for _, r := range tg.Plan.Roles {
			if r.Action != plan.Keep || !r.Restart || r.HotReload {
				line += " !"
			}
			line += " " + r.Role
		}
		if len(tg.Plan.Files) > 0 || len(tg.Files) > 0 {
			line += " +files"
		}
		out = append(out, strconv.Itoa(tg.Index)+" "+line)
	}
	return out
}

// TestRestartTargets: each node that runs a role restarts it, and writes nothing.
func TestRestartTargets(t *testing.T) {
	env := labEnv(t)
	for _, tt := range []struct {
		name  string
		roles []string
		node  string
		want  []string
	}{
		{"history", []string{"history"}, "", []string{"0 vps-01: history", "1 vps-02: history"}},
		{"matching on vps-03", []string{"matching"}, "vps-03", []string{"2 vps-03: matching"}},
		{"--all", spec.Roles, "", []string{"0 vps-01: frontend history matching worker", "1 vps-02: frontend history matching worker", "2 vps-03: frontend matching"}},
		{"--all on vps-03", spec.Roles, "vps-03", []string{"2 vps-03: frontend matching"}},
	} {
		if got := summarize(restartTargets(env, tt.roles, tt.node)); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

// TestRestartQuestion names the steps and what they cost.
func TestRestartQuestion(t *testing.T) {
	env := labEnv(t)
	if got, want := restartQuestion([]string{"history"}, restartTargets(env, []string{"history"}, "")), "restart history on vps-01, vps-02, one at a time? shards move for ~30 s each"; got != want {
		t.Errorf("%q\nwant %q", got, want)
	}
	if got, want := restartQuestion(spec.Roles, restartTargets(env, spec.Roles, "")), "restart every role on vps-01, vps-02, vps-03, one role on one node at a time?"; got != want {
		t.Errorf("%q\nwant %q", got, want)
	}
}

// TestRestartRun: a restart is gates and restarts only, history on vps-01 then vps-02, and
// says how many it did, with no undo.
func TestRestartRun(t *testing.T) {
	env := labEnv(t)
	d := &planDocument{targets: restartTargets(env, []string{"history"}, "")}
	d.Nodes = []plan.NodePlan{d.targets[0].Plan, d.targets[1].Plan}
	out, _, doc, err := runRolling(t.Context(), t, d.changing(), "", rolling{}, "restart")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range doc.Steps {
		got = append(got, s.Node+" "+s.Action)
	}
	want := []string{"vps-01 gate", "vps-01 restart", "vps-01 gate", "vps-02 gate", "vps-02 restart", "vps-02 gate"}
	if !slices.Equal(got, want) {
		t.Errorf("steps %q, want %q", got, want)
	}
	contains(t, out, "\nrestart 20261215T101500Z-9c1e\n", "\n✓ restart 20261215T101500Z-9c1e done in 0s · 2 restarts\n")
	if strings.Contains(out, "undo with") {
		t.Errorf("a restart changes no file, so nothing to undo:\n%s", out)
	}
}

// TestRestartJSONBeforeConnect: a restart that ends before any node is dialled still writes
// its one Rollout.
func TestRestartJSONBeforeConnect(t *testing.T) {
	root := versionEnv(t, 22)
	if err := os.Remove(filepath.Join(root, "environments", "qa", "secrets.env")); err != nil {
		t.Fatal(err)
	}
	out, err := run(t, root, "-e", "qa", "restart", "history", "-y", "--json")
	var doc rolloutJSON
	if jerr := json.Unmarshal([]byte(out), &doc); jerr != nil || term.ExitCode(err) != 4 || doc.Command != "restart" || doc.Error == nil || !strings.HasPrefix(doc.Error.Code, "secrets.") {
		t.Errorf("exit %d, Rollout %+v (%v)", term.ExitCode(err), doc, jerr)
	}
}

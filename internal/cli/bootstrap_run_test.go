package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/2SSK/tops/internal/cluster"
	"github.com/2SSK/tops/internal/rollout"
	"github.com/2SSK/tops/internal/term"
)

// TestBootstrapNeedsEnv: like every command that changes a cluster, bootstrap has no default.
func TestBootstrapNeedsEnv(t *testing.T) {
	_, err := run(t, fixtureFleet(t), "bootstrap", "-y")
	var ue *term.UserError
	if !errors.As(err, &ue) || ue.Code != "usage.invalid" {
		t.Fatalf("err = %#v, want usage.invalid", err)
	}
}

// applyIDPattern is a run's apply id: its UTC start, then 4 hex digits.
var applyIDPattern = regexp.MustCompile(`^\d{8}T\d{6}Z-[0-9a-f]{4}$`)

// rolloutJSON is the Rollout as a script reads it.
type rolloutJSON struct {
	Kind, Command, ApplyID, Result string
	Plan, Refusals, Steps          []json.RawMessage
	Error                          *refusal
}

// endedBefore says d is a Rollout of command that failed before any plan, with an error
// whose code starts with prefix.
func (d rolloutJSON) endedBefore(command, prefix string) bool {
	return d.Kind == "Rollout" && d.Command == command && applyIDPattern.MatchString(d.ApplyID) && d.Result == "failed" &&
		len(d.Plan) == 0 && len(d.Steps) == 0 && d.Error != nil && strings.HasPrefix(d.Error.Code, prefix)
}

// TestBootstrapJSONBeforeConnect: a run that ends before any node is dialled still writes
// its one Rollout with --json: the apply id, no plan, no step, and the error it ended with,
// whose exit it keeps. Here secrets.env is missing, which is checked before dialling.
func TestBootstrapJSONBeforeConnect(t *testing.T) {
	root := versionEnv(t, 22)
	if err := os.Remove(filepath.Join(root, "environments", "qa", "secrets.env")); err != nil {
		t.Fatal(err)
	}
	out, err := run(t, root, "-e", "qa", "bootstrap", "-y", "--json")
	var reported *term.Reported
	if !errors.As(err, &reported) || term.ExitCode(err) != 4 {
		t.Fatalf("err = %v (exit %d), want the missing secrets.env, reported (exit 4)", err, term.ExitCode(err))
	}
	var doc rolloutJSON
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("not one JSON document: %v\n%s", err, out)
	}
	if !doc.endedBefore("bootstrap", "secrets.") {
		t.Errorf("Rollout %+v, error %+v; want failed with the secrets.* that ended it, no plan, no step", doc, doc.Error)
	}
}

// TestBootstrapRunLog: a bootstrap logs its run from the start, here one that ends before
// dialling: who started it and its apply id, then the end with the result and the error's
// code. Errors name the log.
func TestBootstrapRunLog(t *testing.T) {
	root := versionEnv(t, 22)
	if err := os.Remove(filepath.Join(root, "environments", "qa", "secrets.env")); err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	opts, err := runAs(root, state, "-e", "qa", "bootstrap", "-y")
	if term.ExitCode(err) != 4 {
		t.Fatalf("err = %v, want the missing secrets.env (exit 4)", err)
	}
	logs, err := filepath.Glob(filepath.Join(state, "tops", "runs", "r-*.jsonl"))
	if err != nil || len(logs) != 1 || opts.RunLog != logs[0] {
		t.Fatalf("run logs %v (%v), errors name %q; want one, named", logs, err, opts.RunLog)
	}
	recs := runLog(t, logs[0], 2)
	id, _ := recs[0]["apply_id"].(string)
	if !applyIDPattern.MatchString(id) {
		t.Errorf("apply id %q", id)
	}
	host, _ := os.Hostname()
	for i, want := range []map[string]any{
		{"msg": "start", "level": "INFO", "run_id": "r-" + id, "by": "ssk@" + host, "tops_version": Version},
		{"msg": "end", "level": "ERROR", "result": "failed", "error_code": "secrets.invalid"},
	} {
		for k, v := range want {
			if recs[i][k] != v {
				t.Errorf("%s: %s = %v, want %v", want["msg"], k, recs[i][k], v)
			}
		}
	}
}

// runAs runs tops as user ssk on the fleet at root, with its run logs under state.
func runAs(root, state string, args ...string) (*Options, error) {
	env := map[string]string{"XDG_STATE_HOME": state, "USER": "ssk"}
	opts := &Options{Getenv: func(k string) string { return env[k] }, Getwd: func() (string, error) { return root, nil }}
	cmd := NewRootCommand(opts)
	cmd.SetOut(io.Discard)
	cmd.SetArgs(args)
	return opts, cmd.Execute()
}

// runLog is every record of the run log at path, checked to be n, each naming env qa and
// bootstrap.
func runLog(t *testing.T, path string, n int) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	var recs []map[string]any
	for line := range strings.Lines(string(data)) {
		var r map[string]any
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		if r["env"] != "qa" || r["command"] != "bootstrap" {
			t.Errorf("record %v: want env qa, command bootstrap", r)
		}
		recs = append(recs, r)
	}
	if len(recs) != n {
		t.Fatalf("%d records, want %d:\n%s", len(recs), n, data)
	}
	return recs
}

// TestRolloutNothing: a run that went well without a step had nothing to do.
func TestRolloutNothing(t *testing.T) {
	d := newRollout(labEnv(t), "ns ensure", "20261130T101500Z-9c1e")
	d.end(nil)
	if d.Result != "nothing" || d.Error != nil {
		t.Errorf("result %q, error %+v", d.Result, d.Error)
	}
}

// TestRolloutEnd: the error a run ended with is the Rollout's result and its error; a run
// that went well has none.
func TestRolloutEnd(t *testing.T) {
	d := newRollout(labEnv(t), "bootstrap", "20261130T101500Z-9c1e")
	d.Steps = append(d.Steps, rollout.Step{Action: "stage", Result: "ok"})
	d.end(nil)
	if d.Result != "ok" || d.Error != nil {
		t.Errorf("ok: result %q, error %+v", d.Result, d.Error)
	}
	refused := &term.UserError{Code: "refused.datastore_in_use", What: "10.80.0.20 holds another cluster", Why: "it names other", Fix: "point persistence elsewhere"}
	d.end(&term.Reported{Err: refused})
	if d.Result != "refused" || d.Error == nil || *d.Error != (refusal{Code: refused.Code, What: refused.What, Why: refused.Why, Fix: refused.Fix}) {
		t.Errorf("refused: result %q, error %+v", d.Result, d.Error)
	}
	d.end(context.Canceled)
	if d.Result != "failed" || d.Error == nil || d.Error.Code != "unexpected" {
		t.Errorf("interrupted: result %q, error %+v", d.Result, d.Error)
	}
}

func TestFrontendNames(t *testing.T) {
	env := labEnv(t)
	if got := frontendNames(env); !slices.Equal(got, []string{"vps-01", "vps-02", "vps-03"}) {
		t.Errorf("lab: %v", got)
	}
	env.Cluster.Nodes[0].Roles = []string{"history"}
	if got := frontendNames(env); !slices.Equal(got, []string{"vps-02", "vps-03"}) {
		t.Errorf("without a frontend on vps-01: %v", got)
	}
}

// shardCluster is Temporal as one frontend reads it: its history ring, and what each history
// host owns.
type shardCluster struct {
	ring        []string
	owns        map[string]int
	describeErr error
	asked       []string // the frontends read through
}

func (s *shardCluster) Serving(context.Context, string) (bool, error) { return true, nil }

func (s *shardCluster) Describe(_ context.Context, node string) (cluster.View, error) {
	s.asked = append(s.asked, node)
	return cluster.View{Frontend: node, Rings: map[string][]string{"history": s.ring}}, s.describeErr
}

func (s *shardCluster) Shards(_ context.Context, node, addr string) (int, error) {
	s.asked = append(s.asked, node)
	n, ok := s.owns[addr]
	if !ok {
		return 0, errors.New("no host " + addr)
	}
	return n, nil
}

// TestOwnedShards: the shards the hosts in the ring own between them, every read through the
// one frontend asked.
func TestOwnedShards(t *testing.T) {
	s := &shardCluster{ring: []string{"10.80.0.11:7234", "10.80.0.12:7234"}, owns: map[string]int{"10.80.0.11:7234": 263, "10.80.0.12:7234": 249}}
	got, err := ownedShards(t.Context(), s, "vps-01")
	if err != nil || got != 512 {
		t.Errorf("owned %d, %v; want 512", got, err)
	}
	if !slices.Equal(s.asked, []string{"vps-01", "vps-01", "vps-01"}) {
		t.Errorf("read through %v, want vps-01 only", s.asked)
	}

	s.ring = append(s.ring, "10.80.0.13:7234")
	if _, err := ownedShards(t.Context(), s, "vps-01"); err == nil {
		t.Error("err = nil for a host whose shards cannot be read")
	}
	s.describeErr = errors.New("connection refused")
	if _, err := ownedShards(t.Context(), s, "vps-01"); err == nil {
		t.Error("err = nil when the frontend cannot be read")
	}
}

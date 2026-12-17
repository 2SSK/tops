package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/2SSK/tops/internal/rollout"
	"github.com/2SSK/tops/internal/term"
)

// TestRolloutDocument: a Rollout before anything is planned or done has every field, and
// empty lists as [], never null: a script reads .steps | length without a guard.
func TestRolloutDocument(t *testing.T) {
	d := newRollout(labEnv(t), "bootstrap", "20261130T101500Z-9c1e")
	d.Result = rolloutResult(nil)
	var b bytes.Buffer
	if err := term.WriteJSON(&b, d); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf(`{"kind":"Rollout","topsVersion":%q,"env":"lab","cluster":"tops-e2e","command":"bootstrap",`+
		`"applyId":"20261130T101500Z-9c1e","result":"ok","plan":[],"refusals":[],"steps":[]}`+"\n", Version)
	if b.String() != want {
		t.Errorf("JSON\n%s\nwant\n%s", b.String(), want)
	}
}

func TestRolloutResult(t *testing.T) {
	refused := &term.UserError{Code: "refused.datastore_in_use", What: "the store holds another cluster"}
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"no error", nil, "ok"},
		{"a refusal", refused, "refused"},
		{"a refusal already on the page", &term.Reported{Err: refused}, "refused"},
		{"another run holds the lock", &term.UserError{Code: "lock.held", What: "lab is locked"}, "refused"},
		{"not confirmed", &term.UserError{Code: "refused.not_confirmed", What: "not bootstrapping lab"}, "refused"},
		{"a role not back", &term.UserError{Code: "rollout.role_unhealthy", What: "history on vps-02 is not back"}, "failed"},
		{"the lock lost", &term.UserError{Code: "lock.lost", What: "stopped"}, "failed"},
		{"interrupted", fmt.Errorf("stage on vps-01: %w", context.Canceled), "failed"},
		{"anything else", errors.New("connection reset"), "failed"},
	}
	for _, tt := range tests {
		if got := rolloutResult(tt.err); got != tt.want {
			t.Errorf("%s: result %q, want %q", tt.name, got, tt.want)
		}
	}
}

// TestApplyID: a run's apply id is its run id without "r-": its UTC start and 4 hex digits,
// the name the helper accepts for a snapshot and a history record.
func TestApplyID(t *testing.T) {
	run := newRunID(time.Date(2026, 11, 30, 10, 15, 0, 0, time.UTC))
	id := applyID(run)
	if !regexp.MustCompile(`^20261130T101500Z-[0-9a-f]{4}$`).MatchString(id) || "r-"+id != run {
		t.Errorf("applyID(%q) = %q", run, id)
	}
}

func TestStepLine(t *testing.T) {
	start := time.Date(2026, 11, 30, 10, 15, 0, 0, time.UTC)
	at := func(d time.Duration) time.Time { return start.Add(d) }
	tests := []struct {
		name string
		step rollout.Step
		st   term.Style
		want string
	}{
		{"a node's step, under a second",
			rollout.Step{Node: "vps-01", Action: "write", StartedAt: at(61 * time.Second), DurationMs: 400, Result: "ok"},
			term.Style{Unicode: true},
			" 1:01  ✓ vps-01               write\n"},
		{"a role's step, with how long it took",
			rollout.Step{Node: "vps-02", Role: "history", Action: "gate", StartedAt: at(80 * time.Second), DurationMs: 12_300, Result: "ok"},
			term.Style{Unicode: true},
			" 1:32  ✓ vps-02    history    gate       12s\n"},
		{"a start an earlier run did",
			rollout.Step{Node: "vps-03", Role: "frontend", Action: "start", StartedAt: at(5 * time.Second), Result: "skipped"},
			term.Style{Unicode: true},
			" 0:05  · vps-03    frontend   start      already active\n"},
		{"a gate --force skipped",
			rollout.Step{Node: "vps-02", Role: "history", Action: "gate", StartedAt: at(5 * time.Second), Result: "skipped"},
			term.Style{Unicode: true},
			" 0:05  · vps-02    history    gate       skipped by --force\n"},
		{"a failure, with why",
			rollout.Step{Node: "vps-01", Action: "stage", StartedAt: at(0), DurationMs: 2_000, Result: "failed", Error: "download temporal: 404"},
			term.Style{Unicode: true},
			" 0:02  ✗ vps-01               stage      download temporal: 404\n"},
		{"no node: the namespaces",
			rollout.Step{Action: "namespace", StartedAt: at(10 * time.Minute), DurationMs: 1_500, Result: "ok"},
			term.Style{Unicode: true},
			"10:02  ✓                      namespace  2s\n"},
		{"no UTF-8",
			rollout.Step{Node: "vps-01", Action: "schema", StartedAt: at(30 * time.Second), DurationMs: 3_000, Result: "ok"},
			term.Style{},
			" 0:33  ok   vps-01               schema     3s\n"},
	}
	for _, tt := range tests {
		if got := stepLine(tt.step, start, tt.st); got != tt.want {
			t.Errorf("%s:\n%q\nwant\n%q", tt.name, got, tt.want)
		}
	}
}

// TestBootstrapDone: the lab's 10 roles on 3 nodes, every node a frontend, and the steps
// left to the operator.
func TestBootstrapDone(t *testing.T) {
	got := bootstrapDone(labEnv(t), "20261130T101500Z-9c1e", 79*time.Second+400*time.Millisecond, 512, term.Style{Unicode: true})
	want := "\n✓ bootstrap 20261130T101500Z-9c1e done in 1m19s · 10 roles on 3 nodes · 512 of 512 shards owned\n" +
		"not done by tops:\n" +
		"  · add the frontend nodes (vps-01, vps-02, vps-03) to the load balancer pool\n" +
		"  · tops -e lab targets > <prometheus targets file>\n" +
		"  · take a first datastore backup\n"
	if got != want {
		t.Errorf("\n%s\nwant\n%s", got, want)
	}

	env := labEnv(t)
	env.Cluster.Nodes[2].Roles = []string{"matching"}
	if got := bootstrapDone(env, "x", time.Second, 500, term.Style{}); !strings.Contains(got, "(vps-01, vps-02) to") || !strings.Contains(got, "· 9 roles on 3 nodes · 500 of 512 shards") {
		t.Errorf("without a frontend on vps-03:\n%s", got)
	}
}

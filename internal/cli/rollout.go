package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/plan"
	"github.com/2SSK/tops/internal/rollout"
	"github.com/2SSK/tops/internal/runlog"
	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
	"github.com/spf13/cobra"
)

// rolloutDocument is the --json result of a command that changes the cluster (backend schema
// "--json outputs": Rollout).
type rolloutDocument struct {
	Kind        string          `json:"kind"`
	TopsVersion string          `json:"topsVersion"`
	Env         string          `json:"env"`
	Cluster     string          `json:"cluster"`
	Command     string          `json:"command"`
	ApplyID     string          `json:"applyId"`
	Result      string          `json:"result"` // ok, failed, refused, nothing
	Plan        []plan.NodePlan `json:"plan"`
	Refusals    []refusal       `json:"refusals"`
	Steps       []rollout.Step  `json:"steps"`
	Error       *refusal        `json:"error,omitempty"` // what the run ended with, unless ok
}

// newRollout starts the Rollout of command on env, with nothing planned or done yet.
func newRollout(env *fleet.Env, command, applyID string) *rolloutDocument {
	return &rolloutDocument{
		Kind:        "Rollout",
		TopsVersion: Version,
		Env:         env.Name,
		Cluster:     env.Cluster.Cluster,
		Command:     command,
		ApplyID:     applyID,
		Plan:        []plan.NodePlan{},
		Refusals:    []refusal{},
		Steps:       []rollout.Step{},
	}
}

// rolloutResult is how a run that ended with err went: a refusal is what exits 3, the lock
// another run holds among them; any other error failed it.
func rolloutResult(err error) string {
	switch term.ExitCode(err) {
	case 0:
		return "ok"
	case 3:
		return "refused"
	}
	return "failed"
}

// end records how the run ended with err. A run that went well without a step had nothing
// to do.
func (d *rolloutDocument) end(err error) {
	d.Result = rolloutResult(err)
	if d.Result == "ok" && len(d.Steps) == 0 {
		d.Result = "nothing"
	}
	if err != nil {
		r := toRefusal(err)
		d.Error = &r
	}
}

// runChange runs command, which changes env's cluster, as one run (TRD "Run log"): its
// request and apply id, its run log, and its Rollout, which --json writes however it ended.
func runChange(cmd *cobra.Command, opts *Options, command string, run func(*fleet.Env, wire.Request, *rolloutDocument, *runlog.Run) error) error {
	env, err := loadEnv(cmd, opts)
	if err != nil {
		return err
	}
	req := newRequest(opts, time.Now())
	req.ApplyID = applyID(req.RunID)
	log, err := openRunLog(cmd, opts, env, req, command)
	if err != nil {
		return err
	}
	defer func() { _ = log.Close() }()
	doc := newRollout(env, command, req.ApplyID)
	err = run(env, req, doc, log)
	doc.end(err)
	logEnd(log, doc.Result, err)
	if !opts.JSON {
		return err
	}
	if werr := term.WriteJSON(cmd.OutOrStdout(), doc); werr != nil {
		return errors.Join(err, werr)
	}
	if err != nil {
		return &term.Reported{Err: err} // the Rollout says why
	}
	return nil
}

// lease is what a run of command holds on every node of env while it changes them.
func lease(env *fleet.Env, req wire.Request, command string) wire.Lease {
	return wire.Lease{
		Env:     env.Name,
		Cluster: env.Cluster.Cluster,
		RunID:   req.RunID,
		ApplyID: req.ApplyID,
		Command: command,
		By:      req.By,
		PID:     os.Getpid(),
	}
}

// newRecord is the history record command's run keeps on each node; the run adds the rest.
func newRecord(env *fleet.Env, req wire.Request, command string) (wire.History, error) {
	sum, err := env.SpecSHA256()
	if err != nil {
		return wire.History{}, err
	}
	return wire.History{
		Command:     command,
		By:          req.By,
		TopsVersion: Version,
		Env:         env.Name,
		Cluster:     env.Cluster.Cluster,
		SpecSHA256:  sum,
	}, nil
}

// WhyStopped is why a run under the lock stopped with err: ctx's cause when that is not a
// cancel (lock.lost: another run took the lock), else err.
func WhyStopped(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	return err
}

// applyID names a run's changes on the nodes (snapshots, history, the lease): its run id
// without the "r-".
func applyID(runID string) string {
	return strings.TrimPrefix(runID, "r-")
}

// stepLine is one step as it ended (design brief "Steps"): the time since the run started,
// its mark, where and what, then why it failed, or how long it took when that was a second
// or more.
func stepLine(s rollout.Step, start time.Time, st term.Style) string {
	took := time.Duration(s.DurationMs) * time.Millisecond
	mark, detail := term.OK, ""
	switch s.Result {
	case "failed":
		mark, detail = term.Fail, s.Error
	case "skipped":
		mark, detail = term.Skip, "already active"
		if s.Action == "gate" {
			detail = "skipped by --force"
		}
	default:
		if took >= time.Second {
			detail = took.Round(time.Second).String()
		}
	}
	line := fmt.Sprintf("%5s  %s %-8s  %-9s  %-9s  %s", elapsed(s.StartedAt.Add(took).Sub(start)), st.Mark(mark), s.Node, s.Role, s.Action, detail)
	return strings.TrimRight(line, " ") + "\n"
}

// elapsed is d as a step line shows it: m:ss.
func elapsed(d time.Duration) string {
	s := int(d.Round(time.Second).Seconds())
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

// bootstrapDone is the end of a bootstrap that went well (app-flow "bootstrap"): how long it
// took, how many roles run where, the shards owned, then what tops leaves to the operator.
func bootstrapDone(env *fleet.Env, applyID string, took time.Duration, owned int, st term.Style) string {
	roles, frontends := 0, []string{}
	for _, n := range env.Cluster.Nodes {
		roles += len(n.Roles)
		if slices.Contains(n.Roles, "frontend") {
			frontends = append(frontends, n.Name)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n%s bootstrap %s done in %s · %d roles on %d nodes · %d of %d shards owned\n", st.Mark(term.OK), applyID, took.Round(time.Second), roles, len(env.Cluster.Nodes), owned, env.Cluster.Shards)
	b.WriteString("not done by tops:\n")
	fmt.Fprintf(&b, "  · add the frontend nodes (%s) to the load balancer pool\n", strings.Join(frontends, ", "))
	fmt.Fprintf(&b, "  · tops -e %s targets > <prometheus targets file>\n", env.Name)
	b.WriteString("  · take a first datastore backup\n")
	return b.String()
}

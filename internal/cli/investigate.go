package cli

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/2SSK/tops/internal/cluster"
	"github.com/2SSK/tops/internal/datastore/postgres"
	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/investigate"
	"github.com/2SSK/tops/internal/journal"
	"github.com/2SSK/tops/internal/remote"
	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
	"github.com/spf13/cobra"
	enumspb "go.temporal.io/api/enums/v1"
)

// errUndescribed is what each section that needs the workflow says when no frontend described it.
var errUndescribed = errors.New("no frontend described the workflow")

func newInvestigateCommand(opts *Options) *cobra.Command {
	return &cobra.Command{
		Use:   "investigate '<ui-url>'",
		Short: "Write a report of one workflow, from its URL in the Temporal UI",
		Long: `Reads the workflow the URL names: its execution, shard and history host, history, what it
waits on, its task queue's pollers and backlog, its visibility row, the PostgreSQL sessions of
Temporal's role, and every role's log lines that mention it in its time window. Writes them to
./investigate-<workflow>-<time>.md and prints it. A section whose source cannot be read says so.`,
		Example: `  tops -e lab investigate 'http://10.80.0.11/namespaces/default/workflows/order-42/0193f0c2-7b1e-7c3a-9d4e-5f6a7b8c9d0e/history'`,
		GroupID: "look",
		Args:    usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runInvestigate(cmd, opts, args[0])
		},
	}
}

// runInvestigate is app-flow "investigate": no lock; the report of the workflow raw names,
// written to the working directory and printed. Only a workflow that is not there is an
// error: a source that cannot be read is a line of its section.
func runInvestigate(cmd *cobra.Command, opts *Options, raw string) error {
	if opts.JSON {
		return &term.UserError{Code: "usage.invalid", What: "investigate has no --json", Fix: "the report is the document: read ./investigate-*.md"}
	}
	target, err := investigate.ParseURL(raw)
	if err != nil {
		return &term.UserError{Code: "usage.invalid", What: err.Error(), Fix: "paste the URL of a workflow in the Temporal UI: " + investigate.Shape}
	}
	env, err := loadEnv(cmd, opts)
	if err != nil {
		return err
	}
	secrets, _, err := checkedSpec(cmd.Context(), env)
	if err != nil {
		return err
	}
	cwd, err := opts.Getwd()
	if err != nil {
		return err
	}
	r, err := readReport(cmd, opts, env, secrets, target)
	if err != nil {
		return err
	}
	return writeReport(cmd, opts, filepath.Join(cwd, investigate.FileName(target.WorkflowID, r.At)), investigate.Markdown(r))
}

// readReport reaches every node it can and reads each section of target's report.
func readReport(cmd *cobra.Command, opts *Options, env *fleet.Env, secrets fleet.Secrets, target investigate.Target) (investigate.Report, error) {
	c, errs, err := connectEach(cmd, opts, env)
	if err != nil {
		return investigate.Report{}, err
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(cmd.Context(), readLimit)
	defer cancel()
	reader := frontendReader(env, c)
	defer func() { _ = reader.Close() }()
	r := investigate.Report{Env: env.Name, Cluster: env.Cluster.Cluster, Version: Version, At: time.Now(), Target: target}
	if err := describeWorkflow(ctx, env, reader, &r); err != nil {
		return investigate.Report{}, err
	}
	readWorkflow(ctx, env, reader, &r)
	r.StoreVia, r.Sessions, r.SessionsErr = readSessions(ctx, env, secrets, c)
	readWorkflowLogs(ctx, env, c, errs, &r)
	return r, nil
}

// describeWorkflow describes r's workflow through the first of env's frontends that answers.
// One that does not know it is investigate.not_found; when none answers, the report says why.
func describeWorkflow(ctx context.Context, env *fleet.Env, reader *cluster.Reader, r *investigate.Report) error {
	t := r.Target
	var errs []error
	for _, node := range frontendNames(env) {
		w, err := reader.Workflow(ctx, node, t.Namespace, t.WorkflowID, t.RunID)
		switch {
		case errors.Is(err, cluster.ErrNotFound):
			what := "workflow " + t.WorkflowID + " not found in namespace " + t.Namespace
			if t.RunID != "" {
				what = "run " + t.RunID + " of " + what
			}
			return &term.UserError{Code: "investigate.not_found", What: what, Why: "DescribeWorkflowExecution through " + node + ": NotFound", Fix: "check the URL, and that it is a workflow of " + env.Name}
		case err == nil:
			r.Through, r.Workflow = node, w
			return nil
		}
		errs = append(errs, err)
	}
	r.WorkflowErr = errors.Join(errs...)
	return nil
}

// readWorkflow reads the sections of the run r describes through the frontend that described
// it: its placement, history, task queues and visibility row.
func readWorkflow(ctx context.Context, env *fleet.Env, reader *cluster.Reader, r *investigate.Report) {
	if r.WorkflowErr != nil {
		r.PlacementErr, r.HistoryErr, r.VisibilityErr = errUndescribed, errUndescribed, errUndescribed
		r.QueueErrs = []error{errUndescribed}
		return
	}
	ns, w := r.Target.Namespace, r.Workflow
	r.Placement, r.PlacementErr = reader.Placement(ctx, r.Through, ns, w.WorkflowID, w.RunID)
	r.HostNode = hostNode(env, r.Placement.Host)
	r.History, r.HistoryErr = reader.History(ctx, r.Through, ns, w.WorkflowID, w.RunID)
	for _, kind := range []enumspb.TaskQueueType{enumspb.TASK_QUEUE_TYPE_WORKFLOW, enumspb.TASK_QUEUE_TYPE_ACTIVITY} {
		q, err := reader.TaskQueue(ctx, r.Through, ns, w.TaskQueue, kind)
		if err != nil {
			r.QueueErrs = append(r.QueueErrs, err)
			continue
		}
		r.Queues = append(r.Queues, q)
	}
	v, found, err := reader.Visibility(ctx, r.Through, ns, w.WorkflowID, w.RunID)
	if found {
		r.Visibility = &v
	}
	r.VisibilityErr = err
}

// hostNode is the node of env at addr's host ("10.80.0.11:7234"), or "".
func hostNode(env *fleet.Env, addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	for _, n := range env.Cluster.Nodes {
		if n.Address == host {
			return n.Name
		}
	}
	return ""
}

// readSessions is the PostgreSQL sessions of Temporal's role, through the first node that was
// reached, and which node that was.
func readSessions(ctx context.Context, env *fleet.Env, secrets fleet.Secrets, c *connected) (string, []postgres.Session, error) {
	i := slices.IndexFunc(c.nodes, func(n *remote.Node) bool {
		return n != nil
	})
	if i < 0 {
		return "", nil, errors.New("no node is reachable to reach it through")
	}
	sessions, err := postgres.Sessions(ctx, storeConfig(env, secrets, c.nodes[i]))
	return env.Cluster.Nodes[i].Name, sessions, err
}

// readWorkflowLogs is every role's journal lines on every node that mention the workflow id in
// its time window, merged by time.
func readWorkflowLogs(ctx context.Context, env *fleet.Env, c *connected, errs []error, r *investigate.Report) {
	if r.WorkflowErr != nil {
		r.LogsErr = errUndescribed
		return
	}
	from, to := investigate.Window(r.Workflow, r.At)
	args := wire.JournalArgs{
		Grep:         regexp.QuoteMeta(r.Workflow.WorkflowID),
		SinceSeconds: int(math.Ceil(r.At.Sub(from).Seconds())),
	}
	p := &logPrinter{}
	r.LogsFailed = readLogs(ctx, env, c, errs, logsFlags{}, args, p)
	for _, e := range p.entries {
		if !e.TS.Before(from) && !e.TS.After(to) {
			r.Logs = append(r.Logs, e)
		}
	}
	journal.Merge(r.Logs)
}

// writeReport writes report at path and prints it; where it went goes on stderr, so the report
// alone is on stdout.
func writeReport(cmd *cobra.Command, opts *Options, path, report string) error {
	if err := os.WriteFile(path, []byte(report), 0o600); err != nil {
		return err
	}
	if _, err := io.WriteString(cmd.OutOrStdout(), report); err != nil {
		return err
	}
	errOut := cmd.ErrOrStderr()
	_, err := io.WriteString(errOut, StyleFor(errOut, *opts).Mark(term.OK)+" wrote "+filepath.Base(path)+"\n")
	return err
}

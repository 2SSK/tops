package cli

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	commonpb "go.temporal.io/api/common/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/2SSK/tops/internal/cluster"
	"github.com/2SSK/tops/internal/investigate"
	"github.com/2SSK/tops/internal/remote"
	"github.com/2SSK/tops/internal/term"
)

const runID = "0193f0c2-7b1e-7c3a-9d4e-5f6a7b8c9d0e"

// TestInvestigateUsage: no --json, one argument, and it must name a workflow; all before
// the environment is read.
func TestInvestigateUsage(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"investigate", "http://10.80.0.11/namespaces/default/schedules/nightly"}, "not a workflow URL: http://10.80.0.11/namespaces/default/schedules/nightly"},
		{[]string{"--json", "investigate", "http://10.80.0.11/namespaces/default/workflows/x/" + runID}, "investigate has no --json"},
		{[]string{"investigate"}, "accepts 1 arg"},
	} {
		_, err := run(t, t.TempDir(), append([]string{"-e", "nowhere"}, c.args...)...)
		if !strings.Contains(usageWhat(err), c.want) || term.ExitCode(err) != 4 {
			t.Errorf("%v: %v", c.args, err)
		}
	}
}

// describer is a fake workflow service that knows workflow order/42.
type describer struct {
	workflowservice.UnimplementedWorkflowServiceServer
}

func (describer) DescribeWorkflowExecution(_ context.Context, req *workflowservice.DescribeWorkflowExecutionRequest) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
	if req.GetExecution().GetWorkflowId() != "order/42" {
		return nil, status.Error(codes.NotFound, "workflow not found")
	}
	return &workflowservice.DescribeWorkflowExecutionResponse{WorkflowExecutionInfo: &workflowpb.WorkflowExecutionInfo{
		Execution: &commonpb.WorkflowExecution{WorkflowId: "order/42", RunId: runID},
	}}, nil
}

// frontends reads through vps-01, whose tunnel fails, and vps-02, which describes.
func frontends(t *testing.T) *cluster.Reader {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	s := grpc.NewServer()
	workflowservice.RegisterWorkflowServiceServer(s, describer{})
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)
	r := cluster.New(map[string]cluster.DialFunc{
		"vps-01": func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("tunnel closed") },
		"vps-02": func(ctx context.Context, _, _ string) (net.Conn, error) { return lis.DialContext(ctx) },
	})
	t.Cleanup(func() { _ = r.Close() })
	return r
}

// TestDescribeWorkflow: through the first frontend that answers.
func TestDescribeWorkflow(t *testing.T) {
	r := investigate.Report{Target: investigate.Target{Namespace: "default", WorkflowID: "order/42"}}
	if err := describeWorkflow(t.Context(), labEnv(t), frontends(t), &r); err != nil || r.Through != "vps-02" || r.Workflow.RunID != runID || r.WorkflowErr != nil {
		t.Errorf("%v, %+v", err, r)
	}
}

// TestDescribeWorkflowNotFound: a frontend that does not know the workflow ends the command,
// naming what it looked for.
func TestDescribeWorkflowNotFound(t *testing.T) {
	r := investigate.Report{Target: investigate.Target{Namespace: "default", WorkflowID: "order-43", RunID: runID}}
	err := describeWorkflow(t.Context(), labEnv(t), frontends(t), &r)
	var ue *term.UserError
	if !errors.As(err, &ue) || ue.Code != "investigate.not_found" || term.ExitCode(err) != 1 ||
		ue.What != "run "+runID+" of workflow order-43 not found in namespace default" || !strings.Contains(ue.Why, "through vps-02") {
		t.Errorf("%#v", err)
	}
}

// TestUndescribed: no frontend answers: the report says why, and every section that needs the
// workflow says it was not described.
func TestUndescribed(t *testing.T) {
	env := labEnv(t)
	r := investigate.Report{Target: investigate.Target{Namespace: "default", WorkflowID: "order/42"}}
	if err := describeWorkflow(t.Context(), env, cluster.New(nil), &r); err != nil || r.WorkflowErr == nil || !strings.Contains(r.WorkflowErr.Error(), "vps-03 is not a frontend node") {
		t.Errorf("%v, %v", err, r.WorkflowErr)
	}
	readWorkflow(t.Context(), env, cluster.New(nil), &r)
	readWorkflowLogs(t.Context(), env, nil, nil, &r)
	for _, err := range []error{r.PlacementErr, r.HistoryErr, r.VisibilityErr, r.QueueErrs[0], r.LogsErr} {
		if !errors.Is(err, errUndescribed) {
			t.Errorf("a section without the workflow: %v", err)
		}
	}
}

// TestHostNode: the node whose address the history host has, else none.
func TestHostNode(t *testing.T) {
	env := labEnv(t)
	addr := env.Cluster.Nodes[1].Address + ":7234"
	for in, want := range map[string]string{addr: "vps-02", "10.99.0.1:7234": "", "": ""} {
		if got := hostNode(env, in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// TestReadSessionsNoNode: with no node reached, nothing to reach PostgreSQL through.
func TestReadSessionsNoNode(t *testing.T) {
	via, _, err := readSessions(t.Context(), labEnv(t), nil, &connected{nodes: make([]*remote.Node, 3)})
	if via != "" || err == nil || !strings.Contains(err.Error(), "no node is reachable") {
		t.Errorf("%q, %v", via, err)
	}
}

// TestWriteReport: the file, private; the report alone on stdout; where it went on stderr.
func TestWriteReport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "investigate-x-20261229T100000Z.md")
	var out, errOut bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	opts := &Options{Getenv: func(k string) string { return map[string]string{"LANG": "C.UTF-8"}[k] }}
	if err := writeReport(cmd, opts, path, "# Workflow\n"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Clean(path))
	info, _ := os.Stat(path)
	if err != nil || string(b) != "# Workflow\n" || info.Mode().Perm() != 0o600 {
		t.Errorf("file: %q, %v, %v", b, info.Mode(), err)
	}
	if out.String() != "# Workflow\n" || errOut.String() != "✓ wrote investigate-x-20261229T100000Z.md\n" {
		t.Errorf("stdout %q, stderr %q", out.String(), errOut.String())
	}
	if err := writeReport(cmd, opts, filepath.Join(path, "x"), ""); err == nil {
		t.Error("no error writing under a file")
	}
}

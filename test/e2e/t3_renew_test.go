//go:build e2e

package e2e

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	commandpb "go.temporal.io/api/command/v1"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// TestRenewedNodes is "Resume onto recreated nodes" and "Bootstrap refuses a used datastore".
// A workflow is started, then make lab-renew gives new nodes and keeps PostgreSQL. A spec
// that names another cluster is refused: the store holds tops-e2e. The lab's own spec
// resumes onto the new nodes: healthy, every shard owned, the namespaces as they were, and
// the workflow, which waited in the store, completes.
func TestRenewedNodes(t *testing.T) {
	needCluster(t)
	root := fleetRoot(t)
	before := namespaces(t, root)
	id := start(t)

	renew := exec.CommandContext(t.Context(), "make", "-C", *repoDir, "lab-renew") //nolint:gosec // the suite's own lab target
	if out, err := renew.CombinedOutput(); err != nil {
		t.Fatalf("make lab-renew: %v\n%s", err, out)
	}

	refusedOther(t)
	resumed(t, root)
	if after := namespaces(t, root); !reflect.DeepEqual(after, before) {
		t.Errorf("namespaces %v, were %v", after, before)
	}
	complete(t, id)
}

// refusedOther wants a bootstrap of a spec that names another cluster refused: the store
// holds tops-e2e. Exit 3, refused.datastore_in_use.
func refusedOther(t *testing.T) {
	t.Helper()
	other := fleetRoot(t)
	edit(t, filepath.Join(other, "environments", "lab", "cluster.yaml"), "cluster: tops-e2e\n", "cluster: other\n")
	r := tops(t, other, "-e", "lab", "bootstrap", "-y", "--json")
	doc := decode[rolloutJSON](t, r)
	if r.exit != 3 || doc.Result != "refused" || doc.Error == nil || doc.Error.Code != "refused.datastore_in_use" {
		t.Errorf("cluster other: exit %d, result %q, error %+v; want 3, refused, refused.datastore_in_use", r.exit, doc.Result, doc.Error)
	}
}

// resumed wants bootstrap -y to resume the cluster onto the fleet's nodes, then status
// healthy with every shard owned.
func resumed(t *testing.T, root string) {
	t.Helper()
	r := tops(t, root, "-e", "lab", "bootstrap", "-y", "--json")
	doc := decode[rolloutJSON](t, r)
	if r.exit != 0 || doc.Result != "ok" {
		t.Fatalf("bootstrap onto new nodes: exit %d, result %q, error %+v\nsteps:\n%s", r.exit, doc.Result, doc.Error, doc.steps())
	}
	r = tops(t, root, "-e", "lab", "status", "--json")
	if status := decode[statusJSON](t, r); !status.Healthy || status.Temporal == nil || status.Temporal.Shards.Owned != 512 {
		t.Errorf("status: exit %d, healthy %v, problems %+v; want healthy, 512 shards owned", r.exit, status.Healthy, status.Problems)
	}
}

// e2eQueue is the task queue of the suite's workflow: no worker polls it but the test.
const e2eQueue = "tops-e2e"

// namespaces is each namespace ns list names, with its state and retention.
func namespaces(t *testing.T, root string) map[string]string {
	t.Helper()
	r := tops(t, root, "-e", "lab", "ns", "list", "--json")
	got := map[string]string{}
	for _, ns := range decode[nsJSON](t, r).Namespaces {
		got[ns.Name] = ns.State + " " + time.Duration(ns.RetentionMs*int64(time.Millisecond)).String()
	}
	return got
}

// frontend is the workflow service of node's frontend, from the workstation.
func frontend(t *testing.T, node string) workflowservice.WorkflowServiceClient {
	t.Helper()
	conn, err := grpc.NewClient(nodes[node]+":7233", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return workflowservice.NewWorkflowServiceClient(conn)
}

// start starts a workflow in default whose first task nobody takes yet; it is its id.
func start(t *testing.T) string {
	t.Helper()
	var b [4]byte
	_, _ = rand.Read(b[:])
	id := "e2e-" + hex.EncodeToString(b[:])
	_, err := frontend(t, "vps-01").StartWorkflowExecution(t.Context(), &workflowservice.StartWorkflowExecutionRequest{
		Namespace:    "default",
		WorkflowId:   id,
		WorkflowType: &commonpb.WorkflowType{Name: "e2e"},
		TaskQueue:    &taskqueuepb.TaskQueue{Name: e2eQueue, Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
		Identity:     "tops-e2e",
		RequestId:    id,
	})
	if err != nil {
		t.Fatalf("start a workflow: %v", err)
	}
	return id
}

// complete takes the workflow's task as a worker would, completes the workflow, and wants
// it closed as completed.
func complete(t *testing.T, id string) {
	t.Helper()
	c := frontend(t, "vps-01")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	var task *workflowservice.PollWorkflowTaskQueueResponse
	for len(task.GetTaskToken()) == 0 {
		var err error
		task, err = c.PollWorkflowTaskQueue(ctx, &workflowservice.PollWorkflowTaskQueueRequest{
			Namespace: "default",
			TaskQueue: &taskqueuepb.TaskQueue{Name: e2eQueue, Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
			Identity:  "tops-e2e",
		})
		if err != nil && ctx.Err() != nil {
			t.Fatalf("no task of workflow %s: %v", id, err)
		}
	}
	if got := task.GetWorkflowExecution().GetWorkflowId(); got != id {
		t.Fatalf("task of workflow %s, want %s", got, id)
	}
	_, err := c.RespondWorkflowTaskCompleted(ctx, &workflowservice.RespondWorkflowTaskCompletedRequest{
		Namespace: "default",
		TaskToken: task.GetTaskToken(),
		Identity:  "tops-e2e",
		Commands: []*commandpb.Command{{
			CommandType: enumspb.COMMAND_TYPE_COMPLETE_WORKFLOW_EXECUTION,
			Attributes:  &commandpb.Command_CompleteWorkflowExecutionCommandAttributes{CompleteWorkflowExecutionCommandAttributes: &commandpb.CompleteWorkflowExecutionCommandAttributes{}},
		}},
	})
	if err != nil {
		t.Fatalf("complete workflow %s: %v", id, err)
	}
	d, err := c.DescribeWorkflowExecution(ctx, &workflowservice.DescribeWorkflowExecutionRequest{
		Namespace: "default",
		Execution: &commonpb.WorkflowExecution{WorkflowId: id},
	})
	if err != nil {
		t.Fatal(err)
	}
	if s := d.GetWorkflowExecutionInfo().GetStatus(); s != enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED {
		t.Errorf("workflow %s is %s, want completed", id, s)
	}
}

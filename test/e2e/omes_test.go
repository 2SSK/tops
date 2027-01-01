//go:build e2e

package e2e

import (
	"context"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/operatorservice/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// omesAttribute is the search attribute every workflow omes starts carries.
const omesAttribute = "OmesExecutionID"

// omesReady registers omes's search attribute in default, as omes does, and waits until
// vps-01's frontend starts a workflow that carries it. On a fresh cluster omes starts its
// first workflow right after registering, before the frontend's namespace cache maps the
// attribute, and fails: "Namespace default has no mapping defined for search attribute".
func omesReady(t *testing.T) {
	t.Helper()
	conn, err := grpc.NewClient(nodes["vps-01"]+":7233", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	_, err = operatorservice.NewOperatorServiceClient(conn).AddSearchAttributes(ctx, &operatorservice.AddSearchAttributesRequest{
		Namespace:        "default",
		SearchAttributes: map[string]enumspb.IndexedValueType{omesAttribute: enumspb.INDEXED_VALUE_TYPE_KEYWORD},
	})
	if err != nil && status.Code(err) != codes.AlreadyExists {
		t.Fatalf("add %s: %v", omesAttribute, err)
	}
	client := workflowservice.NewWorkflowServiceClient(conn)
	for {
		_, err = client.StartWorkflowExecution(ctx, &workflowservice.StartWorkflowExecutionRequest{
			Namespace:        "default",
			WorkflowId:       "e2e-omes-ready",
			WorkflowType:     &commonpb.WorkflowType{Name: "e2e"},
			TaskQueue:        &taskqueuepb.TaskQueue{Name: "tops-e2e-omes-ready", Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
			SearchAttributes: &commonpb.SearchAttributes{IndexedFields: map[string]*commonpb.Payload{omesAttribute: {Metadata: map[string][]byte{"encoding": []byte("json/plain")}, Data: []byte(`"e2e"`)}}},
			Identity:         "tops-e2e",
			RequestId:        "e2e-omes-ready-" + time.Now().Format(time.RFC3339Nano),
		})
		if err == nil || status.Code(err) == codes.AlreadyExists {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("a workflow with %s never started: %v", omesAttribute, err)
		}
		time.Sleep(time.Second)
	}
	_, _ = client.TerminateWorkflowExecution(ctx, &workflowservice.TerminateWorkflowExecutionRequest{
		Namespace:         "default",
		WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: "e2e-omes-ready"},
		Reason:            "omes is ready",
		Identity:          "tops-e2e",
	})
}

package cluster

import (
	"context"
	"errors"
	"net"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/server/api/adminservice/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const run = "0193f0c2-7b1e-7c3a-9d4e-5f6a7b8c9d0e"

var started = time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

// workflows is a fake frontend that knows one workflow, order/42, and records what it was asked.
type workflows struct {
	workflowservice.UnimplementedWorkflowServiceServer

	mu      sync.Mutex
	asked   []string // each request, in short
	visible bool     // ListWorkflowExecutions finds the run
	fail    error
}

func (w *workflows) ask(what string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.asked = append(w.asked, what)
	return w.fail
}

func info() *workflowpb.WorkflowExecutionInfo {
	return &workflowpb.WorkflowExecutionInfo{
		Execution:        &commonpb.WorkflowExecution{WorkflowId: "order/42", RunId: run},
		Type:             &commonpb.WorkflowType{Name: "Order"},
		TaskQueue:        "orders",
		Status:           enumspb.WORKFLOW_EXECUTION_STATUS_TIMED_OUT,
		StartTime:        timestamppb.New(started),
		CloseTime:        timestamppb.New(started.Add(time.Hour)),
		HistoryLength:    7,
		HistorySizeBytes: 2048,
	}
}

func (w *workflows) DescribeWorkflowExecution(_ context.Context, req *workflowservice.DescribeWorkflowExecutionRequest) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
	if err := w.ask("describe " + req.GetExecution().GetWorkflowId() + " " + req.GetExecution().GetRunId()); err != nil {
		return nil, err
	}
	if req.GetExecution().GetWorkflowId() != "order/42" {
		return nil, status.Error(codes.NotFound, "workflow not found")
	}
	return &workflowservice.DescribeWorkflowExecutionResponse{
		WorkflowExecutionInfo: info(),
		PendingWorkflowTask: &workflowpb.PendingWorkflowTaskInfo{
			State: enumspb.PENDING_WORKFLOW_TASK_STATE_STARTED, ScheduledTime: timestamppb.New(started), StartedTime: timestamppb.New(started.Add(time.Second)), Attempt: 2,
		},
		PendingActivities: []*workflowpb.PendingActivityInfo{{
			ActivityId: "5", ActivityType: &commonpb.ActivityType{Name: "Charge"}, State: enumspb.PENDING_ACTIVITY_STATE_CANCEL_REQUESTED,
			Attempt: 3, MaximumAttempts: 10, ScheduledTime: timestamppb.New(started), LastWorkerIdentity: "w1",
			LastFailure: &failurepb.Failure{Message: "card declined"},
		}},
		PendingChildren: []*workflowpb.PendingChildExecutionInfo{{}, {}},
	}, nil
}

// mutableState is the admin service of the fake: both services have calls of the same name.
type mutableState struct {
	adminservice.UnimplementedAdminServiceServer
	w *workflows
}

func (m mutableState) DescribeMutableState(_ context.Context, req *adminservice.DescribeMutableStateRequest) (*adminservice.DescribeMutableStateResponse, error) {
	reload := "reload"
	if req.GetSkipForceReload() {
		reload = "cached"
	}
	if err := m.w.ask("mutable " + req.GetExecution().GetRunId() + " " + reload); err != nil {
		return nil, err
	}
	return &adminservice.DescribeMutableStateResponse{ShardId: "212", HistoryAddr: "10.80.0.12:7234"}, nil
}

// GetWorkflowExecutionHistory answers two pages: the start, then a failure and a termination.
func (w *workflows) GetWorkflowExecutionHistory(_ context.Context, req *workflowservice.GetWorkflowExecutionHistoryRequest) (*workflowservice.GetWorkflowExecutionHistoryResponse, error) {
	if err := w.ask("history " + string(req.GetNextPageToken()) + " " + strconv.Itoa(int(req.GetMaximumPageSize()))); err != nil {
		return nil, err
	}
	if len(req.GetNextPageToken()) == 0 {
		return &workflowservice.GetWorkflowExecutionHistoryResponse{
			History: &historypb.History{Events: []*historypb.HistoryEvent{{
				EventId: 1, EventTime: timestamppb.New(started), EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
				Attributes: &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{WorkflowExecutionStartedEventAttributes: &historypb.WorkflowExecutionStartedEventAttributes{}},
			}}},
			NextPageToken: []byte("2"),
		}, nil
	}
	return &workflowservice.GetWorkflowExecutionHistoryResponse{History: &historypb.History{Events: []*historypb.HistoryEvent{
		{
			EventId: 2, EventTime: timestamppb.New(started.Add(time.Second)), EventType: enumspb.EVENT_TYPE_ACTIVITY_TASK_FAILED,
			Attributes: &historypb.HistoryEvent_ActivityTaskFailedEventAttributes{ActivityTaskFailedEventAttributes: &historypb.ActivityTaskFailedEventAttributes{Failure: &failurepb.Failure{Message: "card declined"}}},
		},
		{
			EventId: 3, EventTime: timestamppb.New(started.Add(2 * time.Second)), EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_TIMED_OUT,
			Attributes: &historypb.HistoryEvent_WorkflowTaskTimedOutEventAttributes{WorkflowTaskTimedOutEventAttributes: &historypb.WorkflowTaskTimedOutEventAttributes{}},
		},
		{
			EventId: 4, EventTime: timestamppb.New(started.Add(3 * time.Second)), EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_TERMINATED,
			Attributes: &historypb.HistoryEvent_WorkflowExecutionTerminatedEventAttributes{WorkflowExecutionTerminatedEventAttributes: &historypb.WorkflowExecutionTerminatedEventAttributes{Reason: "stuck"}},
		},
		{EventId: 5, EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED},
	}}}, nil
}

func (w *workflows) DescribeTaskQueue(_ context.Context, req *workflowservice.DescribeTaskQueueRequest) (*workflowservice.DescribeTaskQueueResponse, error) {
	if err := w.ask("queue " + req.GetTaskQueue().GetName() + " " + req.GetTaskQueueType().String() + " " + map[bool]string{true: "stats"}[req.GetReportStats()]); err != nil {
		return nil, err
	}
	return &workflowservice.DescribeTaskQueueResponse{
		Pollers: []*taskqueuepb.PollerInfo{{Identity: "w1", LastAccessTime: timestamppb.New(started)}},
		Stats: &taskqueuepb.TaskQueueStats{
			ApproximateBacklogCount: 3, ApproximateBacklogAge: durationpb.New(75 * time.Second), TasksAddRate: 1.5, TasksDispatchRate: 0.5,
		},
	}, nil
}

func (w *workflows) ListWorkflowExecutions(_ context.Context, req *workflowservice.ListWorkflowExecutionsRequest) (*workflowservice.ListWorkflowExecutionsResponse, error) {
	if err := w.ask("list " + req.GetQuery()); err != nil {
		return nil, err
	}
	if !w.visible {
		return &workflowservice.ListWorkflowExecutionsResponse{}, nil
	}
	return &workflowservice.ListWorkflowExecutionsResponse{Executions: []*workflowpb.WorkflowExecutionInfo{info()}}, nil
}

// wfReader reads through one fake frontend on vps-01.
func wfReader(t *testing.T, w *workflows) *Reader {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	s := grpc.NewServer()
	workflowservice.RegisterWorkflowServiceServer(s, w)
	adminservice.RegisterAdminServiceServer(s, mutableState{w: w})
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)
	r := New(map[string]DialFunc{"vps-01": func(ctx context.Context, _, _ string) (net.Conn, error) { return lis.DialContext(ctx) }})
	t.Cleanup(func() { _ = r.Close() })
	return r
}

// TestWorkflow: the execution with its enums as the UI names them, the pending workflow task,
// activities and children; an id the frontend does not know is ErrNotFound.
func TestWorkflow(t *testing.T) {
	w := &workflows{}
	r := wfReader(t, w)
	got, err := r.Workflow(t.Context(), "vps-01", "default", "order/42", "")
	want := Workflow{
		Execution: Execution{
			WorkflowID: "order/42", RunID: run, Type: "Order", TaskQueue: "orders", Status: "TimedOut",
			Start: started, Close: started.Add(time.Hour), HistoryLength: 7, HistoryBytes: 2048,
		},
		WorkflowTask: &WorkflowTask{State: "Started", Scheduled: started, Started: started.Add(time.Second), Attempt: 2},
		Activities: []Activity{{
			ID: "5", Type: "Charge", State: "CancelRequested", Attempt: 3, MaxAttempts: 10, Scheduled: started,
			LastWorker: "w1", LastFailure: "card declined",
		}},
		Children: 2,
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("workflow:\n%+v, %v\nwant\n%+v", got, err, want)
	}
	if _, err := r.Workflow(t.Context(), "vps-01", "default", "order-43", run); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown: %v", err)
	}
	if !reflect.DeepEqual(w.asked, []string{"describe order/42 ", "describe order-43 " + run}) {
		t.Errorf("asked %q", w.asked)
	}
}

// TestPlacement: the shard and host of the run, read without forcing a reload.
func TestPlacement(t *testing.T) {
	w := &workflows{}
	got, err := wfReader(t, w).Placement(t.Context(), "vps-01", "default", "order/42", run)
	if err != nil || got != (Placement{Shard: "212", Host: "10.80.0.12:7234"}) || w.asked[0] != "mutable "+run+" cached" {
		t.Errorf("%+v, %v; asked %q", got, err, w.asked)
	}
}

// TestHistory: every page, in order, of the frontend's size; a failure's message, a termination's reason, none for a
// timeout without one or an event without attributes.
func TestHistory(t *testing.T) {
	w := &workflows{}
	got, err := wfReader(t, w).History(t.Context(), "vps-01", "default", "order/42", run)
	want := []Event{
		{ID: 1, Time: started, Type: "WorkflowExecutionStarted"},
		{ID: 2, Time: started.Add(time.Second), Type: "ActivityTaskFailed", Failure: "card declined"},
		{ID: 3, Time: started.Add(2 * time.Second), Type: "WorkflowTaskTimedOut"},
		{ID: 4, Time: started.Add(3 * time.Second), Type: "WorkflowExecutionTerminated", Failure: "stuck"},
		{ID: 5, Type: "WorkflowTaskScheduled"},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("history:\n%+v, %v\nwant\n%+v", got, err, want)
	}
	if !reflect.DeepEqual(w.asked, []string{"history  0", "history 2 0"}) {
		t.Errorf("asked %q", w.asked)
	}
}

// TestTaskQueue: pollers and backlog of one type, its stats asked for.
func TestTaskQueue(t *testing.T) {
	w := &workflows{}
	got, err := wfReader(t, w).TaskQueue(t.Context(), "vps-01", "default", "orders", enumspb.TASK_QUEUE_TYPE_ACTIVITY)
	want := TaskQueue{Name: "orders", Type: "Activity", Pollers: []Poller{{Identity: "w1", LastAccess: started}}, Backlog: 3, BacklogAge: 75 * time.Second, AddRate: 1.5, DispatchRate: 0.5}
	if err != nil || !reflect.DeepEqual(got, want) || w.asked[0] != "queue orders Activity stats" {
		t.Errorf("%+v, %v; asked %q", got, err, w.asked)
	}
}

// TestVisibility: the run's row, found by a query with the id quoted; none is not an error.
func TestVisibility(t *testing.T) {
	w := &workflows{}
	r := wfReader(t, w)
	if _, found, err := r.Visibility(t.Context(), "vps-01", "default", `a"b\c`, run); found || err != nil {
		t.Errorf("no row: %v, %v", found, err)
	}
	w.visible = true
	got, found, err := r.Visibility(t.Context(), "vps-01", "default", "order/42", run)
	if err != nil || !found || got.Status != "TimedOut" || got.RunID != run {
		t.Errorf("row: %+v, %v, %v", got, found, err)
	}
	if want := `list WorkflowId = "a\"b\\c" AND RunId = "` + run + `"`; w.asked[0] != want {
		t.Errorf("asked %s, want %s", w.asked[0], want)
	}
}

// TestWorkflowCallsFail: each read says what it read and through which node.
func TestWorkflowCallsFail(t *testing.T) {
	w := &workflows{fail: status.Error(codes.Unavailable, "shutting down")}
	r := wfReader(t, w)
	ctx := t.Context()
	_, err1 := r.Workflow(ctx, "vps-01", "default", "order/42", "")
	_, err2 := r.Placement(ctx, "vps-01", "default", "order/42", run)
	_, err3 := r.History(ctx, "vps-01", "default", "order/42", run)
	_, err4 := r.TaskQueue(ctx, "vps-01", "default", "orders", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
	_, _, err5 := r.Visibility(ctx, "vps-01", "default", "order/42", run)
	for i, c := range []struct {
		err  error
		want string
	}{
		{err1, "describe workflow order/42 through vps-01"},
		{err2, "the shard of workflow order/42 through vps-01"},
		{err3, "the history of workflow order/42 through vps-01"},
		{err4, "task queue orders through vps-01"},
		{err5, "the visibility row of workflow order/42 through vps-01"},
	} {
		if c.err == nil || !strings.Contains(c.err.Error(), c.want) || !strings.Contains(c.err.Error(), "shutting down") || errors.Is(c.err, ErrNotFound) {
			t.Errorf("%d: %v", i, c.err)
		}
	}
	for _, read := range []func() error{
		func() error { _, err := r.Workflow(ctx, "vps-09", "", "", ""); return err },
		func() error { _, err := r.Placement(ctx, "vps-09", "", "", ""); return err },
		func() error { _, err := r.History(ctx, "vps-09", "", "", ""); return err },
		func() error { _, err := r.TaskQueue(ctx, "vps-09", "", "", 0); return err },
		func() error { _, _, err := r.Visibility(ctx, "vps-09", "", "", ""); return err },
	} {
		if err := read(); err == nil || !strings.Contains(err.Error(), "vps-09 is not a frontend node") {
			t.Errorf("unknown node: %v", err)
		}
	}
}

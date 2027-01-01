package cluster

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/server/api/adminservice/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ErrNotFound is a workflow the frontend does not know: no such id, or no such run of it.
var ErrNotFound = errors.New("workflow not found")

// Execution is a workflow run as the frontend or visibility describes it. Close is zero while
// it runs.
type Execution struct {
	WorkflowID    string
	RunID         string
	Type          string
	TaskQueue     string
	Status        string // Running, Completed, Failed, TimedOut...
	Start, Close  time.Time
	HistoryLength int64
	HistoryBytes  int64
}

// Workflow is a run as DescribeWorkflowExecution sees it: its execution and what it waits on.
type Workflow struct {
	Execution
	WorkflowTask *WorkflowTask // nil when none is pending
	Activities   []Activity
	Children     int
}

// WorkflowTask is the workflow task a run waits on.
type WorkflowTask struct {
	State     string // Scheduled, Started
	Scheduled time.Time
	Started   time.Time
	Attempt   int32
}

// Activity is a pending activity of a run.
type Activity struct {
	ID, Type    string
	State       string // Scheduled, Started, CancelRequested, Paused...
	Attempt     int32
	MaxAttempts int32 // 0: no limit
	Scheduled   time.Time
	LastStarted time.Time
	LastWorker  string
	LastFailure string
}

// Placement is where a run lives: its shard, and the history host that owns it.
type Placement struct {
	Shard string
	Host  string // 10.80.0.11:7234
}

// Event is one event of a run's history, its failure message when it has one.
type Event struct {
	ID      int64
	Time    time.Time
	Type    string // WorkflowExecutionStarted, ActivityTaskFailed...
	Failure string
}

// TaskQueue is a task queue of one type as matching describes it.
type TaskQueue struct {
	Name         string
	Type         string // Workflow, Activity
	Pollers      []Poller
	Backlog      int64
	BacklogAge   time.Duration
	AddRate      float32 // tasks/s, over the last 30 s
	DispatchRate float32
}

// Poller is a worker that polled the queue lately.
type Poller struct {
	Identity   string
	LastAccess time.Time
}

// Workflow describes run of workflow id in namespace (the latest run when run is empty), as
// node's frontend sees it.
func (r *Reader) Workflow(ctx context.Context, node, namespace, id, run string) (Workflow, error) {
	conn, err := r.conn(node)
	if err != nil {
		return Workflow{}, err
	}
	resp, err := workflowservice.NewWorkflowServiceClient(conn).DescribeWorkflowExecution(ctx, &workflowservice.DescribeWorkflowExecutionRequest{
		Namespace: namespace,
		Execution: &commonpb.WorkflowExecution{WorkflowId: id, RunId: run},
	})
	if status.Code(err) == codes.NotFound {
		return Workflow{}, ErrNotFound
	}
	if err != nil {
		return Workflow{}, fmt.Errorf("describe workflow %s through %s: %w", id, node, err)
	}
	w := Workflow{Execution: execution(resp.GetWorkflowExecutionInfo()), Children: len(resp.GetPendingChildren())}
	if t := resp.GetPendingWorkflowTask(); t != nil {
		w.WorkflowTask = &WorkflowTask{
			State:     t.GetState().String(),
			Scheduled: at(t.GetScheduledTime()),
			Started:   at(t.GetStartedTime()),
			Attempt:   t.GetAttempt(),
		}
	}
	for _, a := range resp.GetPendingActivities() {
		w.Activities = append(w.Activities, Activity{
			ID:          a.GetActivityId(),
			Type:        a.GetActivityType().GetName(),
			State:       a.GetState().String(),
			Attempt:     a.GetAttempt(),
			MaxAttempts: a.GetMaximumAttempts(),
			Scheduled:   at(a.GetScheduledTime()),
			LastStarted: at(a.GetLastStartedTime()),
			LastWorker:  a.GetLastWorkerIdentity(),
			LastFailure: a.GetLastFailure().GetMessage(),
		})
	}
	return w, nil
}

// Placement is the shard and history host of run of workflow id, as node's frontend reads
// them. It reads the run's state from the history host's cache, or the database when it is
// not cached: it never forces a reload.
func (r *Reader) Placement(ctx context.Context, node, namespace, id, run string) (Placement, error) {
	conn, err := r.conn(node)
	if err != nil {
		return Placement{}, err
	}
	resp, err := adminservice.NewAdminServiceClient(conn).DescribeMutableState(ctx, &adminservice.DescribeMutableStateRequest{
		Namespace:       namespace,
		Execution:       &commonpb.WorkflowExecution{WorkflowId: id, RunId: run},
		SkipForceReload: true,
	})
	if err != nil {
		return Placement{}, fmt.Errorf("the shard of workflow %s through %s: %w", id, node, err)
	}
	return Placement{Shard: resp.GetShardId(), Host: resp.GetHistoryAddr()}, nil
}

// History is every event of run of workflow id, oldest first, as node's frontend reads it, in
// pages of the frontend's own size: one asked larger than 256 is cut to it, with a warning in
// its log.
func (r *Reader) History(ctx context.Context, node, namespace, id, run string) ([]Event, error) {
	conn, err := r.conn(node)
	if err != nil {
		return nil, err
	}
	client := workflowservice.NewWorkflowServiceClient(conn)
	var events []Event
	var token []byte
	for {
		resp, err := client.GetWorkflowExecutionHistory(ctx, &workflowservice.GetWorkflowExecutionHistoryRequest{
			Namespace:     namespace,
			Execution:     &commonpb.WorkflowExecution{WorkflowId: id, RunId: run},
			NextPageToken: token,
		})
		if err != nil {
			return nil, fmt.Errorf("the history of workflow %s through %s: %w", id, node, err)
		}
		for _, e := range resp.GetHistory().GetEvents() {
			events = append(events, Event{
				ID:      e.GetEventId(),
				Time:    at(e.GetEventTime()),
				Type:    e.GetEventType().String(),
				Failure: failure(e),
			})
		}
		if token = resp.GetNextPageToken(); len(token) == 0 {
			return events, nil
		}
	}
}

// TaskQueue is task queue queue of type kind in namespace, its pollers and backlog, as node's
// frontend reads them from matching.
func (r *Reader) TaskQueue(ctx context.Context, node, namespace, queue string, kind enumspb.TaskQueueType) (TaskQueue, error) {
	conn, err := r.conn(node)
	if err != nil {
		return TaskQueue{}, err
	}
	resp, err := workflowservice.NewWorkflowServiceClient(conn).DescribeTaskQueue(ctx, &workflowservice.DescribeTaskQueueRequest{
		Namespace:     namespace,
		TaskQueue:     &taskqueuepb.TaskQueue{Name: queue, Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
		TaskQueueType: kind,
		ReportStats:   true,
	})
	if err != nil {
		return TaskQueue{}, fmt.Errorf("task queue %s through %s: %w", queue, node, err)
	}
	stats := resp.GetStats()
	q := TaskQueue{
		Name:         queue,
		Type:         kind.String(),
		Backlog:      stats.GetApproximateBacklogCount(),
		BacklogAge:   stats.GetApproximateBacklogAge().AsDuration(),
		AddRate:      stats.GetTasksAddRate(),
		DispatchRate: stats.GetTasksDispatchRate(),
	}
	for _, p := range resp.GetPollers() {
		q.Pollers = append(q.Pollers, Poller{Identity: p.GetIdentity(), LastAccess: at(p.GetLastAccessTime())})
	}
	return q, nil
}

// Visibility is run of workflow id as node's frontend finds it in visibility; false when
// visibility has no row of it (yet).
func (r *Reader) Visibility(ctx context.Context, node, namespace, id, run string) (Execution, bool, error) {
	conn, err := r.conn(node)
	if err != nil {
		return Execution{}, false, err
	}
	resp, err := workflowservice.NewWorkflowServiceClient(conn).ListWorkflowExecutions(ctx, &workflowservice.ListWorkflowExecutionsRequest{
		Namespace: namespace,
		PageSize:  1,
		Query:     "WorkflowId = " + quoted(id) + " AND RunId = " + quoted(run),
	})
	if err != nil {
		return Execution{}, false, fmt.Errorf("the visibility row of workflow %s through %s: %w", id, node, err)
	}
	if len(resp.GetExecutions()) == 0 {
		return Execution{}, false, nil
	}
	return execution(resp.GetExecutions()[0]), true, nil
}

// execution is info as an Execution.
func execution(info *workflowpb.WorkflowExecutionInfo) Execution {
	return Execution{
		WorkflowID:    info.GetExecution().GetWorkflowId(),
		RunID:         info.GetExecution().GetRunId(),
		Type:          info.GetType().GetName(),
		TaskQueue:     info.GetTaskQueue(),
		Status:        info.GetStatus().String(),
		Start:         at(info.GetStartTime()),
		Close:         at(info.GetCloseTime()),
		HistoryLength: info.GetHistoryLength(),
		HistoryBytes:  info.GetHistorySizeBytes(),
	}
}

// failure is the failure message of e, or the reason it was terminated: none for most events.
// Every failed or timed-out event's attributes carry their failure in a field named failure.
func failure(e *historypb.HistoryEvent) string {
	m := e.ProtoReflect()
	set := m.WhichOneof(m.Descriptor().Oneofs().ByName("attributes"))
	if set == nil {
		return ""
	}
	attrs := m.Get(set).Message()
	if f := attrs.Descriptor().Fields().ByName("failure"); f != nil && attrs.Has(f) {
		if fp, ok := attrs.Get(f).Message().Interface().(*failurepb.Failure); ok {
			return fp.GetMessage()
		}
	}
	if t, ok := attrs.Interface().(*historypb.WorkflowExecutionTerminatedEventAttributes); ok {
		return t.GetReason()
	}
	return ""
}

// quoted is s as a string of a visibility query: in double quotes, its quotes and backslashes
// escaped.
func quoted(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// at is t as a time, zero when it is not set.
func at(t *timestamppb.Timestamp) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.AsTime()
}

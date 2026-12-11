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

	enumspb "go.temporal.io/api/enums/v1"
	namespacepb "go.temporal.io/api/namespace/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

// namespaces is a fake frontend's workflow service: the namespaces it lists, one per page,
// and every register and update request it got.
type namespaces struct {
	workflowservice.UnimplementedWorkflowServiceServer
	mu        sync.Mutex
	list      []*workflowservice.DescribeNamespaceResponse
	pages     int
	registers []*workflowservice.RegisterNamespaceRequest
	updates   []*workflowservice.UpdateNamespaceRequest
	counts    []*workflowservice.CountWorkflowExecutionsRequest
	fail      error
}

func listed(name string, state enumspb.NamespaceState, retention time.Duration) *workflowservice.DescribeNamespaceResponse {
	return &workflowservice.DescribeNamespaceResponse{
		NamespaceInfo: &namespacepb.NamespaceInfo{Name: name, State: state},
		Config:        &namespacepb.NamespaceConfig{WorkflowExecutionRetentionTtl: durationpb.New(retention)},
	}
}

// ListNamespaces answers one namespace per page, the token being the next one's index.
func (n *namespaces) ListNamespaces(_ context.Context, req *workflowservice.ListNamespacesRequest) (*workflowservice.ListNamespacesResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.fail != nil {
		return nil, n.fail
	}
	n.pages++
	i := 0
	if len(req.GetNextPageToken()) > 0 {
		i, _ = strconv.Atoi(string(req.GetNextPageToken()))
	}
	resp := &workflowservice.ListNamespacesResponse{}
	if i < len(n.list) {
		resp.Namespaces = n.list[i : i+1]
	}
	if i+1 < len(n.list) {
		resp.NextPageToken = []byte(strconv.Itoa(i + 1))
	}
	return resp, nil
}

func (n *namespaces) RegisterNamespace(_ context.Context, req *workflowservice.RegisterNamespaceRequest) (*workflowservice.RegisterNamespaceResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.registers = append(n.registers, req)
	return &workflowservice.RegisterNamespaceResponse{}, n.fail
}

func (n *namespaces) UpdateNamespace(_ context.Context, req *workflowservice.UpdateNamespaceRequest) (*workflowservice.UpdateNamespaceResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.updates = append(n.updates, req)
	return &workflowservice.UpdateNamespaceResponse{}, n.fail
}

// CountWorkflowExecutions answers 12 for any namespace and query.
func (n *namespaces) CountWorkflowExecutions(_ context.Context, req *workflowservice.CountWorkflowExecutionsRequest) (*workflowservice.CountWorkflowExecutionsResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.counts = append(n.counts, req)
	return &workflowservice.CountWorkflowExecutionsResponse{Count: 12}, n.fail
}

// nsReader reads through one fake frontend on vps-01 that serves only the workflow service.
func nsReader(t *testing.T, n *namespaces) *Reader {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	s := grpc.NewServer()
	workflowservice.RegisterWorkflowServiceServer(s, n)
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)
	r := New(map[string]DialFunc{"vps-01": func(ctx context.Context, _, _ string) (net.Conn, error) { return lis.DialContext(ctx) }})
	t.Cleanup(func() { _ = r.Close() })
	return r
}

// TestNamespaces: every page is read; each namespace has its state as a word and its
// retention as a duration, sorted by name; one without a config has no retention.
func TestNamespaces(t *testing.T) {
	n := &namespaces{list: []*workflowservice.DescribeNamespaceResponse{
		listed("temporal-system", enumspb.NAMESPACE_STATE_REGISTERED, 7*24*time.Hour),
		listed("default", enumspb.NAMESPACE_STATE_REGISTERED, 72*time.Hour),
		listed("old", enumspb.NAMESPACE_STATE_DEPRECATED, 24*time.Hour),
		{NamespaceInfo: &namespacepb.NamespaceInfo{Name: "bare", State: enumspb.NAMESPACE_STATE_DELETED}},
	}}
	got, err := nsReader(t, n).Namespaces(t.Context(), "vps-01")
	if err != nil {
		t.Fatal(err)
	}
	want := []Namespace{
		{Name: "bare", State: "deleted"},
		{Name: "default", State: "registered", Retention: 72 * time.Hour},
		{Name: "old", State: "deprecated", Retention: 24 * time.Hour},
		{Name: "temporal-system", State: "registered", Retention: 7 * 24 * time.Hour},
	}
	if !reflect.DeepEqual(got, want) || n.pages != 4 {
		t.Errorf("%d pages read:\n%+v\nwant\n%+v", n.pages, got, want)
	}
}

// TestNamespacesEmpty: a frontend with no namespace lists none, not nil.
func TestNamespacesEmpty(t *testing.T) {
	got, err := nsReader(t, &namespaces{}).Namespaces(t.Context(), "vps-01")
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("namespaces = %#v, %v", got, err)
	}
}

// TestRegister: a register names the namespace and its retention, and nothing else: no
// global namespace, no other cluster.
func TestRegister(t *testing.T) {
	n := &namespaces{}
	if err := nsReader(t, n).Register(t.Context(), "vps-01", "drills", 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	want := &workflowservice.RegisterNamespaceRequest{Namespace: "drills", WorkflowExecutionRetentionPeriod: durationpb.New(24 * time.Hour)}
	if len(n.registers) != 1 || !proto.Equal(n.registers[0], want) {
		t.Errorf("registered %v, want %v", n.registers, want)
	}
}

// TestSetRetention: an update sets the retention and no other field of the namespace.
func TestSetRetention(t *testing.T) {
	n := &namespaces{}
	if err := nsReader(t, n).SetRetention(t.Context(), "vps-01", "default", 48*time.Hour); err != nil {
		t.Fatal(err)
	}
	want := &workflowservice.UpdateNamespaceRequest{Namespace: "default", Config: &namespacepb.NamespaceConfig{WorkflowExecutionRetentionTtl: durationpb.New(48 * time.Hour)}}
	if len(n.updates) != 1 || !proto.Equal(n.updates[0], want) {
		t.Errorf("updated %v, want %v", n.updates, want)
	}
}

// TestNamespaceCallsFail: each call's error names what it did and the node, and keeps
// Temporal's status; an unknown node is an error before any call.
func TestNamespaceCallsFail(t *testing.T) {
	n := &namespaces{fail: status.Error(codes.AlreadyExists, "Namespace already exists.")}
	r := nsReader(t, n)
	for what, err := range map[string]error{
		"list the namespaces through vps-01":          func() error { _, err := r.Namespaces(t.Context(), "vps-01"); return err }(),
		"register drills through vps-01":              r.Register(t.Context(), "vps-01", "drills", time.Hour),
		"set the retention of default through vps-01": r.SetRetention(t.Context(), "vps-01", "default", time.Hour),
	} {
		if !strings.HasPrefix(err.Error(), what+": ") || status.Code(errors.Unwrap(err)) != codes.AlreadyExists {
			t.Errorf("%s: %v", what, err)
		}
	}
	for _, err := range []error{
		func() error { _, err := r.Namespaces(t.Context(), "vps-09"); return err }(),
		r.Register(t.Context(), "vps-09", "drills", time.Hour),
		r.SetRetention(t.Context(), "vps-09", "default", time.Hour),
	} {
		if err == nil || !strings.Contains(err.Error(), "vps-09 is not a frontend node") {
			t.Errorf("unknown node: %v", err)
		}
	}
}

// TestRunning: one count of the namespace's workflows whose status is Running; a failure
// names the namespace and the frontend.
func TestRunning(t *testing.T) {
	n := &namespaces{}
	r := nsReader(t, n)
	got, err := r.Running(t.Context(), "vps-01", "default")
	if err != nil || got != 12 {
		t.Fatalf("Running = %d, %v; want 12", got, err)
	}
	if len(n.counts) != 1 || n.counts[0].GetNamespace() != "default" || n.counts[0].GetQuery() != `ExecutionStatus="Running"` {
		t.Errorf("requests %v", n.counts)
	}
	n.fail = status.Error(codes.Unavailable, "down")
	if _, err := r.Running(t.Context(), "vps-01", "drills"); err == nil || !strings.Contains(err.Error(), "running workflows of drills through vps-01") {
		t.Errorf("err = %v", err)
	}
}

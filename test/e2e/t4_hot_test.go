//go:build e2e

package e2e

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/grpc/status"
)

// reload outlasts the lab's dynamicConfigClient pollInterval (10 s): by then every server has
// read the file apply wrote.
const reload = 15 * time.Second

// drain is long enough that no stop takes it by chance, and well under TimeoutStopSec.
const drain = 20 * time.Second

// hotOn applies the lab with key set to value in its overrides, which must restart nothing,
// and waits for the servers to read it. Put the lab back with labBack.
func hotOn(t *testing.T, key, value string) {
	t.Helper()
	root := fleetRoot(t)
	edit(t, filepath.Join(root, "environments", "lab", "overrides.yaml"), "frontend.namespaceRPS:", key+":\n  - value: "+value+"\nfrontend.namespaceRPS:")
	if got := stepsOf(applied(t, root), "restart"); len(got) != 0 {
		t.Fatalf("restarted %q, want none: %s is hot", got, key)
	}
	time.Sleep(reload)
}

// TestHotKeys is the lab check of each hot class entry (TRD "Classification"): apply changes
// the key with no restart, and the running servers do what the new value says. The shutdown
// keys are read when a role stops, so the old process's stop must take the new value.
func TestHotKeys(t *testing.T) {
	needCluster(t)
	for _, k := range []struct {
		key, role, node string
		poll            bool // a call in flight, which only the drain timer ends
	}{
		{"frontend.shutdownFailHealthCheckDuration", "frontend", "vps-03", false},
		{"frontend.shutdownDrainDuration", "frontend", "vps-03", true},
		{"history.shutdownDrainDuration", "history", "vps-01", false},
		{"matching.shutdownDrainDuration", "matching", "vps-03", false},
	} {
		t.Run(k.key, func(t *testing.T) {
			defer labBack(t)
			before := stopTook(t, k.role, k.node, k.poll)
			if before >= drain {
				t.Fatalf("before: %s on %s took %s to stop, want under %s", k.role, k.node, before, drain)
			}
			t.Logf("before: %s on %s stopped in %s", k.role, k.node, before)
			hotOn(t, k.key, drain.String())
			took := stopTook(t, k.role, k.node, k.poll)
			if took < drain {
				t.Errorf("%s = %s: %s on %s took %s to stop, want %s or more", k.key, drain, k.role, k.node, took, drain)
			}
			t.Logf("%s on %s stopped in %s with %s = %s", k.role, k.node, took, k.key, drain)
		})
	}
	t.Run("limit.maxIDLength", func(t *testing.T) {
		defer labBack(t)
		id := strings.Repeat("x", 150)
		for name := range nodes {
			if got := startError(t, name, id); !strings.HasPrefix(got, "WorkflowType is not set") {
				t.Fatalf("before, %s: %q, want the 150-character id let through", name, got)
			}
		}
		hotOn(t, "limit.maxIDLength", "100")
		for name := range nodes {
			if got := startError(t, name, id); !strings.HasPrefix(got, "WorkflowId length exceeds limit") {
				t.Errorf("limit.maxIDLength = 100, %s: %q, want the id refused", name, got)
			}
		}
	})
}

// stopTook restarts role on node with tops, which must go well, and returns how long its
// stop took, by systemd. With poll, a long poll is in flight through node's frontend.
func stopTook(t *testing.T, role, node string, poll bool) time.Duration {
	t.Helper()
	if poll {
		defer longPoll(t, node)()
	}
	r := tops(t, fleetRoot(t), "-e", "lab", "restart", role, "--node", node, "-y", "--json")
	if doc := decode[rolloutJSON](t, r); r.exit != 0 {
		t.Fatalf("restart: exit %d, error %+v\nsteps:\n%s", r.exit, doc.Error, doc.steps())
	}
	props := map[string]int64{}
	for line := range strings.Lines(onNode(t, node, "systemctl show temporal@"+role+" -p ActiveExitTimestampMonotonic -p InactiveEnterTimestampMonotonic")) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			t.Fatalf("systemctl show: %q", line)
		}
		props[k] = n
	}
	return time.Duration(props["InactiveEnterTimestampMonotonic"]-props["ActiveExitTimestampMonotonic"]) * time.Microsecond
}

// longPoll starts a workflow-task poll on drills through node's frontend, which waits up to a
// minute for a task nobody sends, and returns what ends it.
func longPoll(t *testing.T, node string) func() {
	t.Helper()
	client := frontend(t, node)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = client.PollWorkflowTaskQueue(ctx, &workflowservice.PollWorkflowTaskQueueRequest{
			Namespace: "drills", TaskQueue: &taskqueuepb.TaskQueue{Name: "tops-e2e-drain"}, Identity: "tops-e2e",
		})
	}()
	time.Sleep(2 * time.Second) // the poll reached the frontend
	return func() { cancel(); <-done }
}

// startError is the message node's frontend refuses a start of workflow id with. The request
// has no workflow type: whatever the id, nothing starts.
func startError(t *testing.T, node, id string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err := frontend(t, node).StartWorkflowExecution(ctx, &workflowservice.StartWorkflowExecutionRequest{
		Namespace: "drills", WorkflowId: id, TaskQueue: &taskqueuepb.TaskQueue{Name: "tops-e2e"},
	})
	var invalid *serviceerror.InvalidArgument
	if !errors.As(serviceerror.FromStatus(status.Convert(err)), &invalid) {
		t.Fatalf("start through %s: %v, want an invalid argument", node, err)
	}
	return invalid.Message
}

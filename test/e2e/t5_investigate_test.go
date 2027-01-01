//go:build e2e

package e2e

import (
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
)

// investigateQueue is the task queue of this test's workflows: no worker polls it.
const investigateQueue = "tops-e2e-investigate"

// sections are the headings every report has, in order.
var sections = []string{"## Execution", "## Pending", "## History", "## Task queues", "## Visibility", "## PostgreSQL sessions", "## Logs"}

// uiURL is the URL the lab's Temporal UI shows run of workflow id at: the id encoded, as the
// UI encodes it.
func uiURL(id, run string) string {
	return "http://10.80.0.11/namespaces/default/workflows/" + url.PathEscape(id) + "/" + run + "/history"
}

// report is the report investigate wrote in dir for u: one file, the same as it printed, with
// every section in order.
func report(t *testing.T, dir, u string) string {
	t.Helper()
	r := topsIn(t, dir, fleetRoot(t), "-e", "lab", "investigate", u)
	if r.exit != 0 {
		t.Fatalf("investigate exit %d:\n%s", r.exit, r.stderr)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "investigate-e2e_inv-") || !strings.Contains(r.stderr, "wrote "+entries[0].Name()) {
		t.Fatalf("wrote %v (%v); stderr %s", entries, err, r.stderr)
	}
	b, err := os.ReadFile(filepath.Join(dir, entries[0].Name())) //nolint:gosec // the file investigate wrote
	if err != nil || string(b) != r.stdout {
		t.Fatalf("the file is not what was printed: %v", err)
	}
	every(t, r.stdout)
	return r.stdout
}

// every wants each section in md, in order, each read.
func every(t *testing.T, md string) {
	t.Helper()
	at := 0
	for _, s := range sections {
		i := strings.Index(md[at:], "\n"+s+"\n")
		if i < 0 {
			t.Fatalf("no %s after byte %d:\n%s", s, at, md)
		}
		at += i + 1
	}
	if strings.Contains(md, "could not read") {
		t.Errorf("a source of the lab was not read:\n%s", md)
	}
}

// TestInvestigate is the T5 acceptance row "Investigate report": a workflow whose id has a /,
// its first task untaken, then terminated; the report of each from its UI URL.
func TestInvestigate(t *testing.T) {
	needCluster(t)
	var b [4]byte
	_, _ = rand.Read(b[:])
	id := "e2e/inv-" + hex.EncodeToString(b[:])
	c := frontend(t, "vps-01")
	started, err := c.StartWorkflowExecution(t.Context(), &workflowservice.StartWorkflowExecutionRequest{
		Namespace:    "default",
		WorkflowId:   id,
		WorkflowType: &commonpb.WorkflowType{Name: "e2e"},
		TaskQueue:    &taskqueuepb.TaskQueue{Name: investigateQueue, Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
		Identity:     "tops-e2e",
		RequestId:    id,
	})
	if err != nil {
		t.Fatalf("start %s: %v", id, err)
	}
	u := uiURL(id, started.GetRunId())

	running := report(t, t.TempDir(), u)
	for _, want := range []string{
		"# Workflow `" + id + "` in `default`",
		"| Run | `" + started.GetRunId() + "` |",
		"| Status | **Running** |",
		"| Shard | ",
		"Workflow task Scheduled, attempt 1",
		"### " + investigateQueue + " (Workflow)",
		"No worker polled it lately.",
		"through vps-01.",
		"lines of every role mention the workflow id",
	} {
		if !strings.Contains(running, want) {
			t.Errorf("running: no %q in\n%s", want, running)
		}
	}

	_, err = c.TerminateWorkflowExecution(t.Context(), &workflowservice.TerminateWorkflowExecutionRequest{
		Namespace:         "default",
		WorkflowExecution: &commonpb.WorkflowExecution{WorkflowId: id, RunId: started.GetRunId()},
		Reason:            "investigated",
		Identity:          "tops-e2e",
	})
	if err != nil {
		t.Fatalf("terminate %s: %v", id, err)
	}
	closed := report(t, t.TempDir(), u)
	for _, want := range []string{"| Status | **Terminated** |", "Nothing pending: the workflow is closed.", "| WorkflowExecutionTerminated | investigated |"} {
		if !strings.Contains(closed, want) {
			t.Errorf("terminated: no %q in\n%s", want, closed)
		}
	}
}

// TestInvestigateNotFound: a workflow the cluster does not have is investigate.not_found, exit
// 1, naming what was parsed; nothing is written.
func TestInvestigateNotFound(t *testing.T) {
	needCluster(t)
	dir := t.TempDir()
	r := topsIn(t, dir, fleetRoot(t), "-e", "lab", "investigate", uiURL("e2e/none", "0193f0c2-7b1e-7c3a-9d4e-5f6a7b8c9d0e"))
	if r.exit != 1 || !strings.Contains(r.stderr, "run 0193f0c2-7b1e-7c3a-9d4e-5f6a7b8c9d0e of workflow e2e/none not found in namespace default") {
		t.Errorf("exit %d:\n%s", r.exit, r.stderr)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("wrote %v", entries)
	}
}

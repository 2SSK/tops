package audit

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/2SSK/tops/internal/metrics"
)

// marks is each layer's level, by name.
func marks(r Report) map[string]string {
	out := map[string]string{}
	for _, l := range r.Layers {
		out[l.Name] = l.Level
	}
	return out
}

func expect(t *testing.T, r Report, want map[string]string, attention int) {
	t.Helper()
	got := marks(r)
	for name, mark := range want {
		if got[name] != mark {
			t.Errorf("%s is %s, want %s", name, got[name], mark)
		}
	}
	if r.Attention != attention {
		t.Errorf("attention %d, want %d", r.Attention, attention)
	}
	if t.Failed() {
		for _, l := range r.Layers {
			t.Logf("%-12s %-7s %s · %s", l.Name, l.Level, l.Summary, l.Advice)
		}
	}
}

// TestHealthy: the run at the reference rate, 5 workflows/s, is healthy in every layer.
func TestHealthy(t *testing.T) {
	r := Run(fixture(t, "healthy"), Measured)
	expect(t, r, map[string]string{
		"frontend": OK, "history": OK, "matching": OK, "persistence": OK, "pools": OK,
	}, 0)
	if r.Verdict != OK || r.Closest != "" {
		t.Errorf("verdict %s, closest %q", r.Verdict, r.Closest)
	}
}

// TestSaturated: the run at double the rate fails every layer it slowed: the frontend's
// requests, history's queues, matching's sync matches and the database; its pools held.
func TestSaturated(t *testing.T) {
	r := Run(fixture(t, "saturated"), Measured)
	expect(t, r, map[string]string{
		"frontend": Fail, "history": Fail, "matching": Fail, "persistence": Fail, "pools": OK,
	}, 4)
	if r.Verdict != Fail || r.Closest != "frontend" {
		t.Errorf("verdict %s, closest %s; want fail, and the frontend: where a request enters", r.Verdict, r.Closest)
	}
}

// TestIdle: the same scrape twice: nothing crossed a layer, so none is judged; the pools still
// are.
func TestIdle(t *testing.T) {
	var roles []Role
	for _, r := range fixture(t, "healthy") {
		r.Window.B = r.Window.A
		roles = append(roles, r)
	}
	expect(t, Run(roles, Measured), map[string]string{
		"frontend": Idle, "history": Idle, "matching": Idle, "persistence": Idle, "pools": OK,
	}, 0)
}

// TestMissing: without a role that exports a layer's metrics, the layer is missing, never
// healthy, and needs attention.
func TestMissing(t *testing.T) {
	expect(t, Run(nil, Measured), map[string]string{
		"frontend": Missing, "history": Missing, "matching": Missing, "persistence": Missing, "pools": Missing,
	}, 5)
	var withoutHistory []Role
	for _, r := range fixture(t, "healthy") {
		if r.Role != "history" {
			withoutHistory = append(withoutHistory, r)
		}
	}
	r := Run(withoutHistory, Measured)
	expect(t, r, map[string]string{"history": Missing, "frontend": OK}, 1)
	if r.Verdict != Warn || r.Closest != "history" || r.Layers[1].Missing[0] != "task_requests" {
		t.Errorf("verdict %s, closest %s, missing %q", r.Verdict, r.Closest, r.Layers[1].Missing)
	}
}

// role is one role whose scrapes are before and after, 10 s apart.
func role(t *testing.T, node, name, before, after string) Role {
	t.Helper()
	parse := func(text string) metrics.Scrape {
		s, err := metrics.Parse(strings.NewReader(text))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	return Role{Node: node, Role: name, Window: metrics.Window{A: parse(before), B: parse(after), Seconds: 10}}
}

// obs is n observations of an operation, all in the bucket up to le.
type obs struct {
	operation string
	n         int
	le        float64
}

// latency is histogram family name with each of series.
func latency(name string, series ...obs) string {
	var b strings.Builder
	b.WriteString("# TYPE " + name + " histogram\n")
	for _, o := range series {
		for _, bound := range []float64{0.01, 0.1, 1, 10, 100, math.Inf(1)} {
			count := 0
			if bound >= o.le {
				count = o.n
			}
			fmt.Fprintf(&b, "%s_bucket{operation=%q,le=%q} %d\n", name, o.operation, strconv.FormatFloat(bound, 'g', -1, 64), count)
		}
		fmt.Fprintf(&b, "%s_count{operation=%q} %d\n%s_sum{operation=%q} 0\n", name, o.operation, o.n, name, o.operation)
	}
	return b.String()
}

// TestHistoryBehind: tasks that wait seconds in history's queues fail its layer.
func TestHistoryBehind(t *testing.T) {
	before := "# TYPE task_requests counter\ntask_requests{operation=\"t\"} 0\n" + latency("task_latency_queue", obs{"t", 0, 10})
	after := "# TYPE task_requests counter\ntask_requests{operation=\"t\"} 500\n" + latency("task_latency_queue", obs{"t", 500, 10})
	r := Run([]Role{role(t, "vps-01", "history", before, after)}, Measured)
	if l := r.Layers[1]; l.Level != Fail || l.Figures["tasksPerSecond"] != 50 || l.Figures["queueP99Seconds"] < 1 {
		t.Errorf("%+v", l)
	}
}

// TestPools: a pool full at both scrapes fails, at 80% warns; full at one scrape only is a
// moment, not a wait.
func TestPools(t *testing.T) {
	pool := func(inUse string) string {
		return "# TYPE persistence_sql_in_use gauge\npersistence_sql_in_use{db_kind=\"main\"} " + inUse +
			"\npersistence_sql_in_use{db_kind=\"visibility\"} 0\n# TYPE persistence_sql_max_open_conn gauge\n" +
			"persistence_sql_max_open_conn{db_kind=\"main\"} 30\npersistence_sql_max_open_conn{db_kind=\"visibility\"} 3\n"
	}
	for _, tt := range []struct{ a, b, want, summary string }{
		{"30", "30", Fail, "busiest 30 of 30 in use throughout (vps-01 history main)"},
		{"24", "26", Warn, "busiest 24 of 30 in use throughout (vps-01 history main)"},
		{"30", "1", OK, "busiest 1 of 30 in use throughout (vps-01 history main)"},
	} {
		l := Run([]Role{role(t, "vps-01", "history", pool(tt.a), pool(tt.b))}, Measured).Layers[4]
		if l.Level != tt.want || l.Summary != tt.summary {
			t.Errorf("%s then %s: %s, %q", tt.a, tt.b, l.Level, l.Summary)
		}
	}
}

// TestFrontendPitfalls: a long poll's minute is waiting, not a slow request; a client's errors
// are not the server's; a counter that went down restarted, it is not a negative rate.
func TestFrontendPitfalls(t *testing.T) {
	requests := func(start, poll int) string {
		return "# TYPE service_requests counter\nservice_requests{operation=\"StartWorkflowExecution\"} " + strconv.Itoa(start) +
			"\nservice_requests{operation=\"PollWorkflowTaskQueue\"} " + strconv.Itoa(poll) + "\n"
	}
	errs := func(notFound, unavailable int) string {
		return "# TYPE service_error_with_type counter\nservice_error_with_type{operation=\"StartWorkflowExecution\",error_type=\"serviceerror_NotFound\"} " + strconv.Itoa(notFound) +
			"\nservice_error_with_type{operation=\"StartWorkflowExecution\",error_type=\"serviceerror_Unavailable\"} " + strconv.Itoa(unavailable) + "\n"
	}
	before := requests(1000, 10) + latency("service_latency", obs{"StartWorkflowExecution", 0, 0.01}) + errs(0, 0)
	after := requests(200, 70) + latency("service_latency", obs{"StartWorkflowExecution", 200, 0.01}, obs{"PollWorkflowTaskQueue", 60, 100}) + errs(50, 0)
	l := Run([]Role{role(t, "vps-01", "frontend", before, after)}, Measured).Layers[0]
	if l.Level != OK || l.Figures["rps"] != 20 || l.Figures["p99Seconds"] > 0.01 || l.Figures["errorRatio"] != 0 {
		t.Errorf("%+v", l)
	}
	after = requests(200, 70) + latency("service_latency", obs{"StartWorkflowExecution", 200, 0.01}) + errs(0, 10)
	if l := Run([]Role{role(t, "vps-01", "frontend", before, after)}, Measured).Layers[0]; l.Level != Fail || l.Figures["errorRatio"] != 0.05 {
		t.Errorf("server errors: %+v", l)
	}
}

// TestPersistenceErrors: Temporal's expected misses are not errors; any other is.
func TestPersistenceErrors(t *testing.T) {
	calls := "# TYPE persistence_requests counter\npersistence_requests{operation=\"UpdateWorkflowExecution\"} "
	errs := func(kind string, n int) string {
		return "# TYPE persistence_error_with_type counter\npersistence_error_with_type{operation=\"UpdateWorkflowExecution\",error_type=\"" + kind + "\"} " + strconv.Itoa(n) + "\n"
	}
	for kind, want := range map[string]string{"persistence_ConditionFailedError": OK, "serviceerror_Unavailable": Fail} {
		before := calls + "0\n" + latency("persistence_latency", obs{"UpdateWorkflowExecution", 0, 0.01}) + errs(kind, 0)
		after := calls + "1000\n" + latency("persistence_latency", obs{"UpdateWorkflowExecution", 1000, 0.01}) + errs(kind, 100)
		if l := Run([]Role{role(t, "vps-01", "history", before, after)}, Measured).Layers[3]; l.Level != want {
			t.Errorf("%s: %s, %+v", kind, l.Level, l.Figures)
		}
	}
}

// TestMatchingBacklog: a task waiting longer than the window warns even with every poll
// matched at once; polls matched from a backlog fail.
func TestMatchingBacklog(t *testing.T) {
	polls := func(n, sync int, age string) string {
		return "# TYPE poll_success counter\npoll_success{taskqueue=\"q\"} " + strconv.Itoa(n) + "\n# TYPE poll_success_sync counter\npoll_success_sync{taskqueue=\"q\"} " + strconv.Itoa(sync) +
			"\n# TYPE approximate_backlog_count gauge\napproximate_backlog_count{taskqueue=\"q\"} 4\n# TYPE approximate_backlog_age_seconds gauge\napproximate_backlog_age_seconds{taskqueue=\"q\"} " + age + "\n"
	}
	if l := Run([]Role{role(t, "vps-01", "matching", polls(0, 0, "0"), polls(100, 100, "12"))}, Measured).Layers[2]; l.Level != Warn || l.Figures["oldestSeconds"] != 12 {
		t.Errorf("old task: %+v", l)
	}
	if l := Run([]Role{role(t, "vps-01", "matching", polls(0, 0, "0"), polls(100, 50, "1"))}, Measured).Layers[2]; l.Level != Fail || l.Figures["syncRatio"] != 0.5 {
		t.Errorf("half from the backlog: %+v", l)
	}
}

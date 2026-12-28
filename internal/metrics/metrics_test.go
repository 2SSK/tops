package metrics

import (
	"math"
	"strings"
	"testing"
)

func parse(t *testing.T, text string) Scrape {
	t.Helper()
	s, err := Parse(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// before and after are one role's metrics 10 s apart: matching's requests, a series that
// restarted, one that started in the window, a latency histogram and a pool gauge.
const before = `# TYPE service_requests counter
service_requests{operation="AddWorkflowTask"} 100
service_requests{operation="PollWorkflowTaskQueue"} 40
service_requests{operation="Restarted"} 900
# TYPE service_latency histogram
service_latency_bucket{operation="AddWorkflowTask",le="0.01"} 50
service_latency_bucket{operation="AddWorkflowTask",le="0.1"} 90
service_latency_bucket{operation="AddWorkflowTask",le="1"} 100
service_latency_bucket{operation="AddWorkflowTask",le="+Inf"} 100
service_latency_sum{operation="AddWorkflowTask"} 4
service_latency_count{operation="AddWorkflowTask"} 100
# TYPE persistence_sql_in_use gauge
persistence_sql_in_use{db_kind="main"} 3
`

const after = `# TYPE service_requests counter
service_requests{operation="AddWorkflowTask"} 150
service_requests{operation="PollWorkflowTaskQueue"} 60
service_requests{operation="Restarted"} 7
service_requests{operation="New"} 5
# TYPE service_latency histogram
service_latency_bucket{operation="AddWorkflowTask",le="0.01"} 50
service_latency_bucket{operation="AddWorkflowTask",le="0.1"} 130
service_latency_bucket{operation="AddWorkflowTask",le="1"} 150
service_latency_bucket{operation="AddWorkflowTask",le="+Inf"} 150
service_latency_sum{operation="AddWorkflowTask"} 9
service_latency_count{operation="AddWorkflowTask"} 150
# TYPE persistence_sql_in_use gauge
persistence_sql_in_use{db_kind="main"} 8
persistence_sql_in_use{db_kind="visibility"} 1
`

func window(t *testing.T) Window {
	t.Helper()
	return Window{A: parse(t, before), B: parse(t, after), Seconds: 10}
}

// TestCounter: what each series added; one that went down restarted and added what it has
// now; one that is new added all it has; a match selects series.
func TestCounter(t *testing.T) {
	w := window(t)
	if got := w.Counter("service_requests", All); got != 50+20+7+5 {
		t.Errorf("all = %v, want 82", got)
	}
	notPoll := func(l map[string]string) bool { return !strings.HasPrefix(l["operation"], "Poll") }
	if got := w.Rate("service_requests", notPoll); got != 6.2 {
		t.Errorf("rate without polls = %v, want 6.2", got)
	}
	if got := w.Counter("missing_family", All); got != 0 {
		t.Errorf("missing = %v", got)
	}
	if !w.Has("service_requests") || w.Has("missing_family") {
		t.Error("Has")
	}
	if got := (Window{A: w.A, B: w.B}).Rate("service_requests", All); got != 0 {
		t.Errorf("no window: rate %v", got)
	}
}

// TestGauges: a gauge is its highest and lowest in the two scrapes, with its labels.
func TestGauges(t *testing.T) {
	g := window(t).Gauges("persistence_sql_in_use", func(l map[string]string) bool { return l["db_kind"] == "main" })
	if len(g) != 1 || g[0].Value != 8 || g[0].Low != 3 || g[0].Labels["db_kind"] != "main" {
		t.Errorf("%+v", g)
	}
	if v := window(t).Gauges("persistence_sql_in_use", func(l map[string]string) bool { return l["db_kind"] == "visibility" }); v[0].Value != 1 || v[0].Low != 1 {
		t.Errorf("only in B: %+v", v)
	}
}

// TestHistogram: the buckets' deltas over the window, and quantiles from them: 50 more
// observations, 40 of them between 10 and 100 ms and 10 between 100 ms and 1 s.
func TestHistogram(t *testing.T) {
	h := window(t).Histogram("service_latency", All)
	if h.Count != 50 || len(h.Bounds) != 4 || h.Counts[1] != 40 {
		t.Fatalf("%+v", h)
	}
	for q, want := range map[float64]float64{0.5: 0.01 + 0.09*25.0/40, 0.8: 0.1, 0.9: 0.1 + 0.9*5.0/10, 0.99: 0.1 + 0.9*9.5/10} {
		if got := h.Quantile(q); math.Abs(got-want) > 1e-9 {
			t.Errorf("q%v = %v, want %v", q, got, want)
		}
	}
	if !math.IsNaN((Hist{}).Quantile(0.99)) {
		t.Error("no observation is NaN")
	}
}

// TestHistogramRestart: a histogram whose count went down restarted: its delta is what it has
// now; series of a family add up; one in +Inf is the highest finite bound.
func TestHistogramRestart(t *testing.T) {
	a := parse(t, "# TYPE l histogram\nl_bucket{s=\"x\",le=\"1\"} 90\nl_bucket{s=\"x\",le=\"+Inf\"} 100\nl_sum{s=\"x\"} 1\nl_count{s=\"x\"} 100\n")
	b := parse(t, "# TYPE l histogram\nl_bucket{s=\"x\",le=\"1\"} 1\nl_bucket{s=\"x\",le=\"+Inf\"} 4\nl_sum{s=\"x\"} 1\nl_count{s=\"x\"} 4\n"+
		"l_bucket{s=\"y\",le=\"1\"} 2\nl_bucket{s=\"y\",le=\"+Inf\"} 2\nl_sum{s=\"y\"} 1\nl_count{s=\"y\"} 2\n")
	h := Window{A: a, B: b, Seconds: 10}.Histogram("l", All)
	if h.Count != 6 || h.Counts[0] != 3 || h.Counts[1] != 6 {
		t.Errorf("%+v", h)
	}
	if got := h.Quantile(0.99); got != 1 {
		t.Errorf("in +Inf: %v, want the highest finite bound", got)
	}
}

// TestHistAdd: histograms of other buckets are not added: the first stays.
func TestHistAdd(t *testing.T) {
	h := Hist{Bounds: []float64{1, math.Inf(1)}, Counts: []float64{1, 2}, Count: 2}
	if got := h.Add(Hist{Bounds: []float64{2, math.Inf(1)}, Counts: []float64{5, 5}, Count: 5}); got.Count != 2 {
		t.Errorf("%+v", got)
	}
}

// TestParseFails: text that is not the exposition format is an error.
func TestParseFails(t *testing.T) {
	if _, err := Parse(strings.NewReader("service_requests{ 1\n")); err == nil {
		t.Error("no error")
	}
}

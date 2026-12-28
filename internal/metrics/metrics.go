// Package metrics reads a role's Prometheus metrics, scraped twice a window apart:
// what each counter added and each histogram's buckets added in between, a
// counter that went down being a restart, and quantiles from those bucket deltas. It does no
// I/O but parsing what it is given.
package metrics

import (
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
)

// Scrape is one role's metrics at one moment, by family name.
type Scrape map[string]*dto.MetricFamily

// Parse reads one scrape in the text exposition format.
func Parse(r io.Reader) (Scrape, error) {
	var p expfmt.TextParser
	families, err := p.TextToMetricFamilies(r)
	if err != nil {
		return nil, fmt.Errorf("parse metrics: %w", err)
	}
	return families, nil
}

// Match selects a series by its labels.
type Match func(labels map[string]string) bool

// All selects every series.
func All(map[string]string) bool { return true }

// Window is one role's two scrapes, Seconds apart.
type Window struct {
	A, B    Scrape
	Seconds float64
}

// Has reports whether the second scrape has the family: one the role does not export is
// missing, never zero.
func (w Window) Has(name string) bool {
	_, ok := w.B[name]
	return ok
}

// Counter is what the counters of family name that match added over the window. A series
// lower in B than in A restarted between them: it added what B says, A series only B has
// started in the window.
func (w Window) Counter(name string, match Match) float64 {
	total := 0.0
	for key, b := range series(w.B[name], match) {
		total += delta(counterValue(series(w.A[name], match)[key]), counterValue(b))
	}
	return total
}

// Rate is Counter per second.
func (w Window) Rate(name string, match Match) float64 {
	if w.Seconds <= 0 {
		return 0
	}
	return w.Counter(name, match) / w.Seconds
}

// Gauges is every gauge of family name that matches, at its highest and its lowest in the two
// scrapes: a gauge is a moment, so the highest is the window's worst mement, and the lowest
// what lasted through it. A series only B has is its value in B.
func (w Window) Gauges(name string, match Match) []Gauge {
	a := series(w.A[name], match)
	var out []Gauge
	for key, m := range series(w.B[name], match) {
		g := Gauge{Labels: labels(m), Value: gaugeValue(m), Low: gaugeValue(m)}
		if was, ok := a[key]; ok {
			g.Value, g.Low = max(g.Value, gaugeValue(was)), min(g.Low, gaugeValue(was))
		}
		out = append(out, g)
	}
	slices.SortFunc(out, func(x, y Gauge) int {
		return strings.Compare(fmt.Sprint(x.Labels), fmt.Sprint(y.Labels))
	})
	return out
}

// gaugeValue is a gauge's value, or an untyped on's; 0 for no series.
func gaugeValue(m *dto.Metric) float64 {
	if m == nil {
		return 0
	}
	return m.GetGauge().GetValue() + m.GetUntyped().GetValue()
}

// Gauge is one gauge series' labels, and its highest and lowest value in the window.
type Gauge struct {
	Labels map[string]string
	Value  float64 // the highest
	Low    float64 // the lowest
}

// Histogram is what the histograms of family name that match added over the window, their
// buckets summed. A series whose count went down restarted: it added what B says.
func (w Window) Histogram(name string, match Match) Hist {
	var h Hist
	for key, b := range series(w.B[name], match) {
		h = h.Add(histDelta(series(w.A[name], match)[key].GetHistogram(), b.GetHistogram()))
	}
	return h
}

// Hist is a histogram's observations over a window: how many fell at or below each upper
// bound, cumulative as Prometheus has them, and how many in all.
type Hist struct {
	Bounds []float64 // ascending; the last is +Inf
	Counts []float64 // cumulative, one per bound
	Count  float64
}

// Add is h and o together. Histograms of one family share their bounds; o's are kept when h
// has none yet.
func (h Hist) Add(o Hist) Hist {
	if len(h.Bounds) == 0 {
		return o
	}
	if !slices.Equal(h.Bounds, o.Bounds) {
		return h // a family whose series disagree on buckets: keep the first
	}
	out := Hist{Bounds: h.Bounds, Counts: make([]float64, len(h.Counts)), Count: h.Count + o.Count}
	for i := range h.Counts {
		out.Counts[i] = h.Counts[i] + o.Counts[i]
	}
	return out
}

// Quantile is the q-quantile of h's observations, interpolated linearly within its bucket as
// Prometheus' histogram_quantile does; NaN without observations. One in the +Inf bucket is the
// highest finite bound.
func (h Hist) Quantile(q float64) float64 {
	if h.Count == 0 || len(h.Bounds) == 0 {
		return math.NaN()
	}
	rank := q * h.Count
	lower, below := 0.0, 0.0
	for i, upper := range h.Bounds {
		if h.Counts[i] >= rank {
			if math.IsInf(upper, 1) {
				return lower
			}
			in := h.Counts[i] - below
			if in == 0 {
				return upper
			}
			return lower + (upper-lower)*(rank-below)/in
		}
		lower, below = upper, h.Counts[i]
	}
	return lower
}

// series is f's metrics that match, by their label set.
func series(f *dto.MetricFamily, match Match) map[string]*dto.Metric {
	out := map[string]*dto.Metric{}
	if f == nil {
		return out
	}
	for _, m := range f.GetMetric() {
		if l := labels(m); match(l) {
			out[key(m)] = m
		}
	}
	return out
}

// labels is m's labels as a map.
func labels(m *dto.Metric) map[string]string {
	out := map[string]string{}
	for _, l := range m.GetLabel() {
		out[l.GetName()] = l.GetValue()
	}
	return out
}

// key is m's label set as text: one series' identity within its family.
func key(m *dto.Metric) string {
	var k []byte
	for _, l := range m.GetLabel() {
		k = strconv.AppendQuote(append(k, l.GetName()...), l.GetValue())
		k = append(k, ',')
	}
	return string(k)
}

// counterValue is a counter's value, or an untyped one's; 0 for no series.
func counterValue(m *dto.Metric) float64 {
	if m == nil {
		return 0
	}
	return m.GetCounter().GetValue() + m.GetUntyped().GetValue()
}

// delta is what a counter added from a to b: b itself after a restart.
func delta(a, b float64) float64 {
	if b < a {
		return b
	}
	return b - a
}

// histDelta is what histogram b added since a: all of b after a restart, or when a has no
// such series.
func histDelta(a, b *dto.Histogram) Hist {
	h := Hist{Count: float64(b.GetSampleCount())}
	restarted := a == nil || b.GetSampleCount() < a.GetSampleCount()
	if !restarted {
		h.Count -= float64(a.GetSampleCount())
	}
	for i, bucket := range b.GetBucket() {
		count := float64(bucket.GetCumulativeCount())
		if !restarted && i < len(a.GetBucket()) {
			count -= float64(a.GetBucket()[i].GetCumulativeCount())
		}
		h.Bounds = append(h.Bounds, bucket.GetUpperBound())
		h.Counts = append(h.Counts, count)
	}
	if n := len(h.Bounds); n == 0 || !math.IsInf(h.Bounds[n-1], 1) {
		h.Bounds, h.Counts = append(h.Bounds, math.Inf(1)), append(h.Counts, h.Count)
	}
	return h
}

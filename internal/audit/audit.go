// Package audit judges a cluster from every role's metrics over one window,
// one layer at a time, in the order a request crosses them: frontend,
// history, matching, persistence, the database pools. Each layer gets its figures, a mark and
// advice in plain words; the first layer marked is where to look. It does no I/O.
package audit

import (
	"fmt"
	"math"
	"strings"

	"github.com/2SSK/tops/internal/metrics"
)

// The levels of a layer, best first; Missing is never healthy.
const (
	OK      = "ok"
	Idle    = "idle"    // nothing crossed it in the window: nothing to judge
	Warn    = "warn"    // worse than the healthy run, short of the saturated one
	Fail    = "fail"    // as bad as the saturated run, or worse
	Missing = "missing" // no role exported what it is judged on
)

// Role is one role on one node, as audit read it: its two scrapes.
type Role struct {
	Node   string
	Role   string
	Window metrics.Window
}

// Report is the audit (backend schema "Audit"): the worst level, the first layer that needs
// attention, and each layer.
type Report struct {
	Verdict   string  `json:"verdict"`           // OK, Warn or Fail: the worst layer's, missing counting as Warn
	Closest   string  `json:"closest,omitempty"` // the first layer that needs attention: where to look
	Attention int     `json:"-"`                 // how many layers need attention
	Layers    []Layer `json:"layers"`            // in the order a request crosses them
}

// Layer is one layer's figures and advice.
type Layer struct {
	Name    string             `json:"name"`
	Level   string             `json:"level"`   // OK, Idle, Warn, Fail or Missing
	Figures map[string]float64 `json:"figures"` // by name: "rps", "p99Seconds", ...
	Summary string             `json:"summary"` // the figures as the page prints them
	Advice  string             `json:"advice"`
	Missing []string           `json:"missing"` // the metrics no role exported
	Details []string           `json:"details"` // -v: per node and role
}

// Run judges roles over their windows against t.
func Run(roles []Role, t Thresholds) Report {
	r := Report{Layers: []Layer{
		frontend(by(roles, "frontend"), t),
		history(by(roles, "history"), t),
		matching(by(roles, "matching"), t),
		persistence(roles, t),
		pools(roles, t),
	}}
	r.Verdict = OK
	for _, l := range r.Layers {
		if l.Level != Warn && l.Level != Fail && l.Level != Missing {
			continue
		}
		r.Attention++
		if r.Closest == "" {
			r.Closest = l.Name
		}
		if l.Level == Fail {
			r.Verdict = Fail
		} else if r.Verdict == OK {
			r.Verdict = Warn
		}
	}
	return r
}

// by is the roles of one role.
func by(roles []Role, role string) []Role {
	var out []Role
	for _, r := range roles {
		if r.Role == role {
			out = append(out, r)
		}
	}
	return out
}

// has reports whether any of roles exports family name.
func has(roles []Role, name string) bool {
	for _, r := range roles {
		if r.Window.Has(name) {
			return true
		}
	}
	return false
}

// missing is the layer name when none of its roles export what it reads.
func missing(name, what string) Layer {
	return Layer{Name: name, Level: Missing, Figures: map[string]float64{}, Summary: "no data", Advice: "no role exported " + what + ": it cannot be judged, which is not healthy", Missing: []string{what}, Details: []string{}}
}

// longPoll is an operation that waits on purpose: a worker's poll, or a client waiting for a
// workflow's history to grow. Its time is waiting, not work.
func longPoll(l map[string]string) bool {
	op := l["operation"]
	return strings.HasPrefix(op, "Poll") || op == "GetWorkflowExecutionHistory"
}

// notLongPoll selects every request but a long poll.
func notLongPoll(l map[string]string) bool { return !longPoll(l) }

// serverError selects the errors of the server's own making: unavailable, internal, out of
// time or of resources. A client's mistakes (not found, already started) are not the cluster's.
func serverError(l map[string]string) bool {
	switch l["error_type"] {
	case "serviceerror_Unavailable", "serviceerror_Internal", "serviceerror_DeadlineExeceeded", "serviceerror_ResourceExhausted", "context_DeadlineExceeded":
		return !longPoll(l)
	}
	return false
}

// sum is f over roles, added.
func sum(roles []Role, f func(metrics.Window) float64) float64 {
	total := 0.0
	for _, r := range roles {
		total += f(r.Window)
	}
	return total
}

// hist is the histogram of family name that match, over roles, added.
func hist(roles []Role, name string, match metrics.Match) metrics.Hist {
	var h metrics.Hist
	for _, r := range roles {
		h = h.Add(r.Window.Histogram(name, match))
	}
	return h
}

// frontend is the requests clients make, long polls left out: how many, how fast, how many
// fail on the server's side.
func frontend(roles []Role, t Thresholds) Layer {
	if !has(roles, "service_requests") {
		return missing("frontend", "service_requests")
	}
	rps := sum(roles, func(w metrics.Window) float64 { return w.Rate("service_requests", notLongPoll) })
	p99 := hist(roles, "service_latency", notLongPoll).Quantile(0.99)
	errors := sum(roles, func(w metrics.Window) float64 { return w.Rate("service_error_with_type", serverError) })
	l := layer("frontend", map[string]float64{"rps": rps, "p99Seconds": orZero(p99), "errorRatio": ratio(errors, rps)})
	l.Summary = fmt.Sprintf("%s req/s · p99 %s · %s errors", num(rps), seconds(p99), percent(ratio(errors, rps)))
	for _, r := range roles {
		w := r.Window
		l.Details = append(l.Details, fmt.Sprintf("%s  %s req/s · p99 %s", r.Node, num(w.Rate("service_requests", notLongPoll)), seconds(w.Histogram("service_latency", notLongPoll).Quantile(0.99))))
	}
	switch {
	case rps == 0:
		l.Level, l.Advice = Idle, "no request in the window"
	case ratio(errors, rps) >= t.FrontendErrors.Fail || p99 >= t.FrontendP99.Fail:
		l.Level, l.Advice = Fail, "clients wait or fail: look at the layers under it"
	case ratio(errors, rps) >= t.FrontendErrors.Warn || p99 >= t.FrontendP99.Warn:
		l.Level, l.Advice = Warn, "slower than when healthy"
	default:
		l.Advice = "answers promptly"
	}
	return l
}

// history is the tasks history runs for workflows: how many, and how long the slowest wait
// in its queues before they are done.
func history(roles []Role, t Thresholds) Layer {
	if !has(roles, "task_requests") {
		return missing("history", "task_requests")
	}
	tps := sum(roles, func(w metrics.Window) float64 { return w.Rate("task_requests", metrics.All) })
	p99 := hist(roles, "task_latency_queue", metrics.All).Quantile(0.99)
	l := layer("history", map[string]float64{"tasksPerSecond": tps, "queueP99Seconds": orZero(p99)})
	l.Summary = fmt.Sprintf("%s tasks/s · p99 in queue %s", num(tps), seconds(p99))
	for _, r := range roles {
		w := r.Window
		l.Details = append(l.Details, fmt.Sprintf("%s  %s tasks/s · p99 in queue %s", r.Node, num(w.Rate("task_requests", metrics.All)), seconds(w.Histogram("task_latency_queue", metrics.All).Quantile(0.99))))
	}
	switch {
	case tps == 0:
		l.Level, l.Advice = Idle, "no task in the window"
	case p99 >= t.HistoryQueueP99.Fail:
		l.Level, l.Advice = Fail, "behind: tasks wait in its queues"
	case p99 >= t.HistoryQueueP99.Warn:
		l.Level, l.Advice = Warn, "falling behind"
	default:
		l.Advice = "keeping up"
	}
	return l
}

// matching is how tasks meet the workers that poll for them: at once (a sync match), or
// after waiting in a backlog.
func matching(roles []Role, t Thresholds) Layer {
	if !has(roles, "poll_success") {
		return missing("matching", "poll_success")
	}
	polled := sum(roles, func(w metrics.Window) float64 { return w.Counter("poll_success", metrics.All) })
	sync := sum(roles, func(w metrics.Window) float64 { return w.Counter("poll_success_sync", metrics.All) })
	backlog, oldest := backlogOf(roles)
	l := layer("matching", map[string]float64{"syncRatio": ratio(sync, polled), "backlog": backlog, "oldestSeconds": oldest})
	l.Summary = fmt.Sprintf("%s matched at once · backlog %s, oldest %s", percent(ratio(sync, polled)), num(backlog), seconds(oldest))
	for _, r := range roles {
		w := r.Window
		l.Details = append(l.Details, fmt.Sprintf("%s  %s polls matched, %s at once", r.Node, num(w.Counter("poll_success", metrics.All)), num(w.Counter("poll_success_sync", metrics.All))))
	}
	sr := ratio(sync, polled)
	switch {
	case polled == 0 && backlog == 0:
		l.Level, l.Advice = Idle, "no task matched in the window"
	case sr <= t.SyncRatio.Fail:
		l.Level, l.Advice = Fail, "tasks wait for workers: the workers do not keep up"
	case sr <= t.SyncRatio.Warn || oldest >= window(roles):
		l.Level, l.Advice = Warn, "a backlog is building"
	default:
		l.Advice = "workers take tasks as they come"
	}
	return l
}

// backlogOf is how many tasks wait in roles' task queues, and the oldest one's age.
func backlogOf(roles []Role) (count, oldest float64) {
	for _, r := range roles {
		for _, g := range r.Window.Gauges("approximate_backlog_count", metrics.All) {
			count += g.Value
		}
		for _, g := range r.Window.Gauges("approximate_backlog_age_seconds", metrics.All) {
			oldest = math.Max(oldest, g.Value)
		}
	}
	return count, oldest
}

// window is the longest of role's windows: a task older than it waited the whole window.
func window(roles []Role) float64 {
	longest := 0.0
	for _, r := range roles {
		longest = math.Max(longest, r.Window.Seconds)
	}
	return longest
}

// persistence is every role's calls to the database: how many, how fast, how many fail.
func persistence(roles []Role, t Thresholds) Layer {
	if !has(roles, "persistence_requests") {
		return missing("persistence", "persistence_requests")
	}
	rps := sum(roles, func(w metrics.Window) float64 { return w.Rate("persistence_requests", metrics.All) })
	p99 := hist(roles, "persistence_latency", metrics.All).Quantile(0.99)
	errors := sum(roles, func(w metrics.Window) float64 { return w.Rate("persistence_error_with_type", unexpected) })
	l := layer("persistence", map[string]float64{"rps": rps, "p99Seconds": orZero(p99), "errorRatio": ratio(errors, rps)})
	l.Summary = fmt.Sprintf("%s req/s · p99 %s · %s errors", num(rps), seconds(p99), percent(ratio(errors, rps)))
	for _, r := range roles {
		w := r.Window
		l.Details = append(l.Details, fmt.Sprintf("%s %s  %s req/s · p99 %s", r.Node, r.Role, num(w.Rate("persistence_requests", metrics.All)), seconds(w.Histogram("persistence_latency", metrics.All).Quantile(0.99))))
	}
	switch {
	case rps == 0:
		l.Level, l.Advice = Idle, "no call in the window"
	case ratio(errors, rps) >= t.PersistenceErrors.Fail || p99 >= t.PersistenceP99.Fail:
		l.Level, l.Advice = Fail, "the database is slow or failing: look at vps-pg"
	case ratio(errors, rps) >= t.PersistenceErrors.Warn || p99 >= t.PersistenceP99.Warn:
		l.Level, l.Advice = Warn, "the database is slower than when healthy"
	default:
		l.Advice = "the database answers promptly"
	}
	return l
}

// unexpected selects the persistence errors that are not part of normal work: a condition
// that failed, or a row not found, is how Temproal finds out, not a failure.
func unexpected(l map[string]string) bool {
	switch l["error_type"] {
	case "", "serviceerror_NotFound", "persistence_ConditionFailedError", "persistence_CurrentWorkflowConditionFailedError", "persistence_WorkflowConditionFailedError":
		return false
	}
	return true
}

// pools is each role's SQL connection pool: the busiest, by its share in use through the
// window. A pool of three with all three in use at one scrape is a moment; at both, calls wait.
func pools(roles []Role, t Thresholds) Layer {
	if !has(roles, "persistence_sql_in_use") {
		return missing("pools", "persistence_sql_in_use")
	}
	l := layer("pools", nil)
	busiest, name, used, limit := busiestPool(roles, &l)
	l.Figures = map[string]float64{"busiestShare": busiest}
	l.Summary = fmt.Sprintf("busiest %.0f of %.0f in use throughout (%s)", used, limit, name)
	switch {
	case busiest >= t.PoolShare.Fail:
		l.Level, l.Advice = Fail, "calls wait for a connection: raise the role's pool, or the database's limit"
	case busiest >= t.PoolShare.Warn:
		l.Level, l.Advice = Warn, "a pool is nearly full"
	default:
		l.Advice = "connections to spare"
	}
	return l
}

// busiestPool is the pool of roles with the largest share in use throughout the window, its
// name, its connections in use and its limit; each pool is a line of l's details.
func busiestPool(roles []Role, l *Layer) (busiest float64, name string, used, limit float64) {
	busiest = -1
	for _, r := range roles {
		limits := map[string]float64{}
		for _, g := range r.Window.Gauges("persistence_sql_max_open_conn", metrics.All) {
			limits[g.Labels["db_kind"]] = g.Value
		}
		for _, g := range r.Window.Gauges("persistence_sql_in_use", metrics.All) {
			kind := g.Labels["db_kind"]
			l.Details = append(l.Details, fmt.Sprintf("%s %s %s  %.0f of %.0f in use at most, %.0f throughout", r.Node, r.Role, kind, g.Value, limits[kind], g.Low))
			if share := ratio(g.Low, limits[kind]); share > busiest {
				busiest, name, used, limit = share, r.Node+" "+r.Role+" "+kind, g.Low, limits[kind]
			}
		}
	}
	return busiest, name, used, limit
}

// layer is a layer named name with figures, ok unitl judged.
func layer(name string, figures map[string]float64) Layer {
	if figures == nil {
		figures = map[string]float64{}
	}
	return Layer{Name: name, Level: OK, Figures: figures, Missing: []string{}, Details: []string{}}
}

// ratio is a over b, 0 when b is.
func ratio(a, b float64) float64 {
	if b == 0 {
		return 0
	}
	return a / b
}

// orZero is v, 0 when it is NaN: JSON has no NaN.
func orZero(v float64) float64 {
	if math.IsNaN(v) {
		return 0
	}
	return v
}

// num is a figure to three significant digits: 4.2, 37, 1250.
func num(v float64) string {
	switch {
	case v == 0:
		return "0"
	case math.Abs(v) < 10:
		return fmt.Sprintf("%.1f", v)
	}
	return fmt.Sprintf("%.0f", v)
}

// percent is a ratio as a percentage: 99%, 0.4%.
func percent(r float64) string {
	if r != 0 && r < 0.01 {
		return fmt.Sprintf("%.1f%%", r*100)
	}
	return fmt.Sprintf("%.0f%%", r*100)
}

// seconds is a duration in seconds sa the page prints it: 14ms, 2.5s, - for none.
func seconds(s float64) string {
	switch {
	case math.IsNaN(s):
		return "-"
	case s < 1:
		return fmt.Sprintf("%.0fms", s*1000)
	}
	return fmt.Sprintf("%.1fs", s)
}

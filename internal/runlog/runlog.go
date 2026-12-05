// Package runlog writes each run's log (TRD "RUN log"); slog JSON records in
// ${XDG_STATE_HOME:-~/.local/state}/tops/runs/<run-id>.jsonl, the newest 100 kept. Every
// record carries the run, the environment, the cluster and the command; with --debug, stderr
// gets each one as text too.
package runlog

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// keep is how many run logs stay: the newest, and the run's own always.
const keep = 100

// Dir is where the run logs are, from the environment getenv reads.
func Dir(getenv func(string) string) string {
	base := getenv("XDG_STATE_HOME")
	if base == "" {
		base = filepath.Join(getenv("HOME"), ".local", "state")
	}
	return filepath.Join(base, "tops", "runs")
}

// Run is one run's log.
type Run struct {
	*slog.Logger
	f *os.File
}

// Path is the log's file.
func (r *Run) Path() string { return r.f.Name() }

// Open starts the log of run runID, of command in env's cluster, in dir and removes the
// oldest beyond the newest 100. debug, when not nil, gets every record as text as well.
func Open(dir, runID, env, cluster, command string, debug io.Writer) (*Run, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("run log: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, runID+".jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // the run's own file
	if err != nil {
		return nil, fmt.Errorf("run log: %w", err)
	}
	if err := prune(dir, runID+".jsonl"); err != nil {
		_ = f.Close()
		return nil, err
	}
	all := &slog.HandlerOptions{Level: slog.LevelDebug, ReplaceAttr: utc}
	var h slog.Handler = slog.NewJSONHandler(f, all)
	if debug != nil {
		h = slog.NewMultiHandler(h, slog.NewTextHandler(debug, all))
	}
	return &Run{Logger: slog.New(h).With("run_id", runID, "env", env, "cluster", cluster, "command", command), f: f}, nil
}

// utc writes a record's time in UTC, as the nodes' logs are compared with it.
func utc(groups []string, a slog.Attr) slog.Attr {
	if a.Key == slog.TimeKey && len(groups) == 0 {
		a.Value = slog.TimeValue(a.Value.Time().UTC())
	}
	return a
}

// Step logs the end of one step: on which node and role, its action, how long it took, and
// its result (ok, failed or skipped), with the error when it failed.
func (r *Run) Step(node, role, action, result, failure string, took time.Duration) {
	attrs := []any{"node", node, "role", role, "action", action, "duration_ms", took.Milliseconds(), "result", result}
	if result == "failed" {
		r.Error("step", append(attrs, "error", failure)...)
		return
	}
	r.Info("step", attrs...)
}

// Close closes the log's file.
func (r *Run) Close() error {
	if err := r.f.Close(); err != nil {
		return fmt.Errorf("run log: %w", err)
	}
	return nil
}

// prune removes the oldest run logs beyond the newest keep, but never own. A run id starts
// with the run's UTC start, so the names sort by age.
func prune(dir, own string) error {
	entries, err := os.ReadDir(dir) // sorted by name
	if err != nil {
		return fmt.Errorf("run log: %w", err)
	}
	var logs []string
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".jsonl") {
			logs = append(logs, e.Name())
		}
	}
	for _, name := range logs[:max(0, len(logs)-keep)] {
		if name == own {
			continue
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return fmt.Errorf("run log: %w", err)
		}
	}
	return nil
}

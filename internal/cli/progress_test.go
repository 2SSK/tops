package cli

import (
	"bytes"
	"io"
	"os"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/2SSK/tops/internal/rollout"
	"github.com/2SSK/tops/internal/term"
)

var runStart = time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

// onTerminal is a progress whose stdout and stderr are one terminal, 80 columns wide, at
// the clock's time.
func onTerminal(tty *bytes.Buffer, now *time.Time) *progress {
	return &progress{out: tty, live: term.NewLive(tty, func() int { return 80 }), style: term.Style{Unicode: true}, start: runStart, now: func() time.Time { return *now }}
}

// TestProgress: a step line is written with the live line out of its way, which then shows
// the steps still running, and nothing once none is.
func TestProgress(t *testing.T) {
	var tty bytes.Buffer
	now := runStart
	p := onTerminal(&tty, &now)
	p.began(rollout.Step{Node: "vps-02", Action: "stage", StartedAt: runStart})
	p.began(rollout.Step{Node: "vps-01", Action: "stage", StartedAt: runStart})
	now = runStart.Add(40 * time.Second)
	p.ended(rollout.Step{Node: "vps-02", Action: "stage", StartedAt: runStart, DurationMs: 40_000, Result: "ok"})
	now = runStart.Add(42 * time.Second)
	p.ended(rollout.Step{Node: "vps-01", Action: "stage", StartedAt: runStart, DurationMs: 42_000, Result: "ok"})
	want := "\r\x1b[K 0:00    vps-02               stage      running" +
		"\r\x1b[K 0:00    vps-01, vps-02             stage      running" +
		"\r\x1b[K 0:40  ✓ vps-02               stage      40s\n" +
		"\r\x1b[K 0:40    vps-01               stage      running 40s" +
		"\r\x1b[K 0:42  ✓ vps-01               stage      42s\n"
	if got := tty.String(); got != want {
		t.Errorf("on the terminal:\n%q\nwant\n%q", got, want)
	}
}

// TestProgressRedraw: each tick shows the live line again with the times gone on; stop
// clears it.
func TestProgressRedraw(t *testing.T) {
	var tty bytes.Buffer
	now := runStart
	p := onTerminal(&tty, &now)
	tick := make(chan time.Time)
	stop := p.redraw(tick)
	p.began(rollout.Step{Node: "vps-01", Role: "history", Action: "gate", StartedAt: runStart})
	now = runStart.Add(time.Second)
	tick <- now
	stop() // waits for the tick's line
	want := "\r\x1b[K 0:00    vps-01    history    gate       running" +
		"\r\x1b[K 0:01    vps-01    history    gate       running 1s" +
		"\r\x1b[K"
	if got := tty.String(); got != want {
		t.Errorf("on the terminal:\n%q\nwant\n%q", got, want)
	}
}

func TestLiveText(t *testing.T) {
	gate := rollout.Step{Node: "vps-02", Role: "history", Action: "gate", StartedAt: runStart.Add(44 * time.Second)}
	for _, c := range []struct {
		name    string
		running []rollout.Step
		now     time.Duration
		want    string
	}{
		{"none", nil, time.Minute, ""},
		{"a gate", []rollout.Step{gate}, 67*time.Second + 900*time.Millisecond, " 1:08    vps-02    history    gate       running 23s"},
		{"the namespaces just began", []rollout.Step{{Action: "namespace", StartedAt: runStart.Add(2 * time.Minute)}}, 2*time.Minute + 400*time.Millisecond, " 2:00                         namespace  running"},
	} {
		if got := liveText(c.running, runStart, runStart.Add(c.now)); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// TestLiveLineNone: no live line on a stderr that is not a terminal: a buffer, a pipe.
func TestLiveLineNone(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = r.Close(), w.Close() }()
	for _, stderr := range []io.Writer{&bytes.Buffer{}, w} {
		cmd := &cobra.Command{}
		cmd.SetErr(stderr)
		if l := liveLine(cmd, &Options{Getenv: func(string) string { return "" }}); l != nil {
			t.Errorf("a live line on %T", stderr)
		}
	}
}

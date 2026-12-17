package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/2SSK/tops/internal/rollout"
	"github.com/2SSK/tops/internal/runlog"
	"github.com/2SSK/tops/internal/term"
	"github.com/spf13/cobra"
	xterm "golang.org/x/term"
)

// liveLine is the live line on stderr, or nil where there is none(design brief "Streams,
// TTY and colour"): with --json, with --debug, whose records go to stderr too, on a stderr
// that is not a terminal, or on TERM=dumb, which cannot erase a line.
func liveLine(cmd *cobra.Command, opts *Options) *term.Live {
	f, ok := cmd.ErrOrStderr().(*os.File)
	if opts.JSON || opts.Debug || !ok || !xterm.IsTerminal(int(f.Fd())) || opts.Getenv("TERM") == "dumb" {
		return nil
	}
	return term.NewLive(f, func() int {
		w, _, err := xterm.GetSize(int(f.Fd()))
		if err != nil || w <= 0 {
			return 80
		}
		return w
	})
}

// progress is a run's output while it runs: each step on out as it ends, and the live line
// with the steps running now.
type progress struct {
	out     io.Writer
	live    *term.Live
	style   term.Style
	start   time.Time        // the run's
	now     func() time.Time // the workstation's clock
	mu      sync.Mutex
	running []rollout.Step
}

// began show s, which began, on the live line.
func (p *progress) began(s rollout.Step) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.running = append(p.running, s)
	p.show()
}

// ended writes s, which ended, as a step line, with the live line out of its way, then shows
// the steps still running.
func (p *progress) ended(s rollout.Step) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.running = slices.DeleteFunc(p.running, func(r rollout.Step) bool {
		return r.Node == s.Node && r.Role == s.Role && r.Action == s.Action
	})
	p.live.Clear()
	_, _ = io.WriteString(p.out, stepLine(s, p.start, p.style))
	p.show()
}

// logged is ended for a run whose steps also go to its run log.
func (p *progress) logged(log *runlog.Run) func(rollout.Step) {
	return func(s rollout.Step) {
		logStep(log, s)
		p.ended(s)
	}
}

// follow runs run, whose steps p shows, and keeps them in doc: the running ones on the live
// line, cleared before anything else is written. Once the run started, out is only a view
// of it: the run log is its record, so a reader that went away (tops ... | head) does not
// stop it, and output that cannot be written is dropped.
func (p *progress) follow(ctx context.Context, run func(context.Context) ([]rollout.Step, error), doc *rolloutDocument) error {
	p.start = p.now()
	_, _ = fmt.Fprintf(p.out, "\n%s %s\n", doc.Command, doc.ApplyID)
	tick := time.NewTicker(time.Second)
	stop := p.redraw(tick.C)
	steps, err := run(ctx)
	tick.Stop()
	stop()
	doc.Steps = append(doc.Steps, steps...)
	if err != nil {
		return WhyStopped(ctx, err)
	}
	return nil
}

// redraw shows the live line again on every tick, so its times go on while a step runs.
// stop ends it and clears the line.
func (p *progress) redraw(tick <-chan time.Time) (stop func()) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-done:
				return
			case <-tick:
				p.mu.Lock()
				p.show()
				p.mu.Unlock()
			}
		}
	})
	return func() {
		close(done)
		wg.Wait()
		p.mu.Lock()
		defer p.mu.Unlock()
		p.live.Clear()
	}
}

// show writes the live line of the steps running now. Call it with mu held.
func (p *progress) show() {
	p.live.Show(liveText(p.running, p.start, p.now()))
}

// liveText is the live line of the steps running at now, "" when none is: the time since the
// run started, then where and what as in a step line, and how long the oldest has run. Steps
// that run at once are one action on several nodes: the line names them all.
func liveText(running []rollout.Step, start, now time.Time) string {
	if len(running) == 0 {
		return ""
	}
	nodes := make([]string, len(running))
	for i, s := range running {
		nodes[i] = s.Node
	}
	slices.Sort(nodes)
	s := running[0]
	detail := "running"
	if took := now.Sub(s.StartedAt).Truncate(time.Second); took >= time.Second {
		detail += " " + took.String()
	}
	return fmt.Sprintf("%5s    %-8s  %-9s  %-9s  %s", elapsed(now.Sub(start)), strings.Join(nodes, ", "), s.Role, s.Action, detail)
}

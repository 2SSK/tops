package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/journal"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
	"github.com/spf13/cobra"
)

// stopGrace is how long a followed journal may take to answer once Ctrl-C closed its stdin.
const stopGrace = 10 * time.Second

// summaryTop is how many messages logs -s lists.
const summaryTop = 10

// logsFlags are logs' flags.
type logsFlags struct {
	node, role, grep, since string
	follow, summary, raw    bool
	lines                   int
	filter                  journal.Filter
}

func newLogsCommand(opts *Options) *cobra.Command {
	var f logsFlags
	cmd := &cobra.Command{
		Use:   "logs [--node N] [--role R] [-f] [-E|--warn] [-q] [-g text] [-t since] [-s] [-n N] [--raw]",
		Short: "Show the roles' journals, every node's merged by time",
		Long: `Reads each selected role's journal on every
  selected node and prints them merged by time,
  each node's by its own clock, in UTC. -n is the newest lines of
  each node; -E, --warn and -q
  filter after them. -f follows until Ctrl-C.`,
		Example: `  tops -e lab logs --role history -E -t
  30m
    tops -e lab logs -f -q`,
		GroupID: "look",
		Args:    usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runLogs(cmd, opts, f)
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&f.node, "node", "", "only this node")
	fl.StringVar(&f.role, "role", "", "only this role")
	fl.BoolVarP(&f.follow, "follow", "f", false, "print new lines as they come, unitl Ctrl-C")
	fl.BoolVarP(&f.filter.Errors, "errors", "E", false, "only errors and worse")
	fl.BoolVar(&f.filter.Warn, "warn", false, "only warnings and worse")
	fl.BoolVarP(&f.filter.Quiet, "quiet", "q", false, "hide shard, queue and task-queue lifecycle chatter")
	fl.StringVarP(&f.grep, "grep", "g", "", "only lines that match this pattern (case-insensitive unless it has a capital)")
	fl.StringVarP(&f.since, "since", "t", "", "only the lines of the last 30m, 2h, 1d...")
	fl.BoolVarP(&f.summary, "summary", "s", false, "count lines per level and list the most frequent messages")
	fl.IntVarP(&f.lines, "lines", "n", 0, "the newest N lines of each node (default 200, all of -t's)")
	fl.BoolVar(&f.raw, "raw", false, "one JSON entry per line")
	return cmd
}

// runLogs is app-flow "logs": no lock; every selected node's journal of the selected roles,
// merged by time, or followed. A node that could not be read is unhealthy.unreachable, exit 5,
// once the rest is out.
func runLogs(cmd *cobra.Command, opts *Options, f logsFlags) error {
	env, err := loadEnv(cmd, opts)
	if err != nil {
		return err
	}
	args, err := checkLogsFlags(opts, env, f)
	if err != nil {
		return err
	}
	c, errs, err := connectEach(cmd, opts, env)
	if err != nil {
		return err
	}
	defer c.Close()
	out := cmd.OutOrStdout() // the header goes out before any node is read; then only p writes
	if !f.raw {
		if _, err := io.WriteString(out, logsHeader(env, f)); err != nil {
			return err
		}
	}
	p := &logPrinter{out: out, f: f, width: nodeWidth(env)}
	failed := readLogs(cmd.Context(), env, c, errs, f, args, p)
	if !f.follow && p.err == nil {
		p.err = p.flush()
	}
	return logsEnd(cmd, opts, failed, p.err)
}

// logsEnd is how logs ends once every node is read: silently when the reader went away;
// else each node it could not read, unhealthy.unreachable; else the write that failed.
func logsEnd(cmd *cobra.Command, opts *Options, failed []string, err error) error {
	if closed(err) {
		return nil
	}
	errOut := cmd.ErrOrStderr()
	for _, line := range failed {
		_, _ = fmt.Fprintln(errOut, StyleFor(errOut, *opts).Mark(term.Fail)+" "+line)
	}
	if len(failed) > 0 {
		return &term.UserError{
			Code: "unhealthy.unreachable",
			What: failed[0],
		}
	}
	return err
}

// closed reports a write to a reader that went away, as head does after its lines: logs then
// ends without a word.
func closed(err error) bool {
	return errors.Is(err, syscall.EPIPE)
}

// checkLogsFlags refuses what logs cannot do, and is the journal request of f.
func checkLogsFlags(opts *Options, env *fleet.Env, f logsFlags) (wire.JournalArgs, error) {
	usage := func(what, fix string) (wire.JournalArgs, error) {
		return wire.JournalArgs{}, &term.UserError{Code: "usage.invalid", What: what, Fix: fix}
	}
	if err := checkSelection(env, f.node, f.role); err != nil {
		return wire.JournalArgs{}, err
	}
	switch {
	case opts.JSON:
		return usage("logs has no --json", "use --raw: one JSON entry per line")
	case f.filter.Errors && f.filter.Warn:
		return usage("-E and --warn together", "use one: -E is errors, --warn warnings and errors")
	case f.summary && (f.follow || f.raw):
		return usage("-s with -f or --raw", "-s summarises lines already written: drop -f and --raw")
	case f.lines < 0:
		return usage("-n "+strconv.Itoa(f.lines)+" is not a number of lines", "use -n 50")
	}
	since, err := sinceSeconds(f.since)
	return wire.JournalArgs{Lines: f.lines, SinceSeconds: since, Grep: f.grep, Follow: f.follow}, err
}

func sinceSeconds(since string) (int, error) {
	if since == "" {
		return 0, nil
	}
	d, err := spec.ParseDuration(since)
	if err != nil || d <= 0 {
		return 0, &term.UserError{Code: "usage.invalid", What: "-t " + since + " is not a duration", Fix: "use -t 30m, 2h or 1d"}
	}
	return int(d.Seconds()), nil
}

// checkSelection refuses a node or a role env does not have.
func checkSelection(env *fleet.Env, node, role string) error {
	switch {
	case node != "" && !slices.Contains(nodeNames(env), node):
		return &term.UserError{Code: "usage.invalid", What: "--node " + node + " is not a node of " + env.Name, Fix: "use one of " + strings.Join(nodeNames(env), ", ")}
	case role != "" && !slices.Contains(spec.Roles, role):
		return &term.UserError{Code: "usage.invalid", What: "--role " + role + " is not a role", Fix: "use one of " + strings.Join(spec.Roles, ", ")}
	}
	return nil
}

// logsHeader names what logs reads, and the clock each line's time is from.
func logsHeader(env *fleet.Env, f logsFlags) string {
	roles, read := "every role", 0
	if f.role != "" {
		roles = f.role
	}
	for _, n := range env.Cluster.Nodes {
		if len(logUnits(n, f)) > 0 {
			read++
		}
	}
	nodes := count(read, "node")
	if f.node != "" {
		nodes = f.node
	}
	return fmt.Sprintf("%s (%s)  logs  %s on %s · each node's own clock, UTC\n\n", env.Name, env.Cluster.Cluster, roles, nodes)
}

// readLogs reads the journal of every selected node in parallel into p, and is a line per node
// that could not be read. With -f, Ctrl-C closes each node's stdin: each then answers, or
// stopGrace after, is ended.
func readLogs(ctx context.Context, env *fleet.Env, c *connected, errs []error, f logsFlags, args wire.JournalArgs, p *logPrinter) []string {
	stop := ctx.Done()
	if f.follow {
		parent := ctx
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(context.WithoutCancel(parent))
		defer cancel()
		defer context.AfterFunc(parent, func() {
			time.AfterFunc(stopGrace, cancel)
		})()
	}
	var mu sync.Mutex
	var failed []string
	fail := func(line string) {
		mu.Lock()
		defer mu.Unlock()
		failed = append(failed, line)
	}
	var wg sync.WaitGroup
	for i, n := range env.Cluster.Nodes {
		units := logUnits(n, f)
		switch {
		case len(units) == 0:
			continue
		case c.nodes[i] == nil:
			fail(n.Name + " is unreachable: " + errs[i].Error())
			continue
		}
		a := args
		a.Units = units
		wg.Go(func() {
			_, err := c.nodes[i].Journal(ctx, a, stop, func(e wire.JournalEntry) error {
				e.Node = n.Name
				return p.add(journal.Parse(e))
			})
			if err != nil {
				fail(n.Name + ": " + err.Error())
			}
		})
	}
	wg.Wait()
	slices.Sort(failed)
	return failed
}

// logUnits is the units of n's roles logs reads: f's role only when it is set.
func logUnits(n spec.Node, f logsFlags) []string {
	if f.node != "" && n.Name != f.node {
		return nil
	}
	var units []string
	for _, r := range n.Roles {
		if f.role == "" || r == f.role {
			units = append(units, "temporal@"+r+".service")
		}
	}
	return units
}

// nodeWidth is the longest ndoe name of env, to align the lines.
func nodeWidth(env *fleet.Env) int {
	width := 0
	for _, n := range env.Cluster.Nodes {
		width = max(width, len(n.Name))
	}
	return width
}

// logPrinter writes what logs keeps of the entries: each as it comes with -f, else all of
// them merged by time by flush; or their summary.
type logPrinter struct {
	out     io.Writer
	f       logsFlags
	width   int
	mu      sync.Mutex
	entries []wire.JournalEntry
	err     error // the first write that failed
}

// add keeps e when the filter does, and with -f writes it at once.
func (p *logPrinter) add(e wire.JournalEntry) error {
	if !p.f.filter.Keep(e) {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.f.follow {
		p.entries = append(p.entries, e)
		return nil
	}
	if p.err == nil {
		p.err = p.write(e)
	}
	return p.err
}

// flush writes the entries kept, merged by time, or their summary.
func (p *logPrinter) flush() error {
	journal.Merge(p.entries)
	if p.f.summary {
		_, err := io.WriteString(p.out, summaryPage(journal.Summarize(p.entries, summaryTop), p.entries))
		return err
	}
	for _, e := range p.entries {
		if err := p.write(e); err != nil {
			return err
		}
	}
	return nil
}

// write writes one entry: its line, or its JSON with --raw.
func (p *logPrinter) write(e wire.JournalEntry) error {
	if p.f.raw {
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		_, err = p.out.Write(append(b, '\n'))
		return err
	}
	_, err := io.WriteString(p.out, journal.Line(e, p.width)+"\n")
	return err
}

// summaryPage is -s: how many lines and when, per level, and the most frequent messages.
func summaryPage(s journal.Summary, entries []wire.JournalEntry) string {
	if s.Total == 0 {
		return "no lines\n"
	}
	var b strings.Builder
	var levels []string
	for _, l := range []string{"fatal", "panic", "dpanic", "error", "warn", "info", "debug"} {
		if n := s.Levels[l]; n > 0 {
			levels = append(levels, l+" "+strconv.Itoa(n))
		}
	}
	first, last := entries[0].TS.UTC(), entries[len(entries)-1].TS.UTC()
	fmt.Fprintf(&b, "%s from %s to %s  (%s)\n\n", count(s.Total, "line"), first.Format("01-02 15:04:05"), last.Format("01-02 15:04:05"), strings.Join(levels, " · "))
	rows := [][]string{{"count", "level", "message"}}
	for _, m := range s.Top {
		rows = append(rows, []string{strconv.Itoa(m.Count), m.Level, m.Msg})
	}
	b.WriteString(table(rows))
	return b.String()
}

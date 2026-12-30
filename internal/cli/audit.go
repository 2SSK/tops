package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/2SSK/tops/internal/audit"
	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/metrics"
	"github.com/2SSK/tops/internal/render"
	"github.com/2SSK/tops/internal/term"
	"github.com/spf13/cobra"
)

// The windows audit accepts: long enough for a rate, short enough to wait for.
const (
	minWindow = 5 * time.Second
	maxWindow = 5 * time.Minute
)

// auditDocument is audit --json.
type auditDocument struct {
	Kind        string   `json:"kind"`
	TopsVersion string   `json:"topsVersion"`
	Env         string   `json:"env"`
	Cluster     string   `json:"cluster"`
	Nodes       int      `json:"nodes"`
	WindowMs    int64    `json:"windowMs"`
	Unread      []string `json:"unread"` // each role whose metrics could not be read, and why
	audit.Report
}

func newAuditCommand(opts *Options) *cobra.Command {
	var verbose bool
	window := 15 * time.Second
	cmd := &cobra.Command{
		Use:   "audit [-v] [--window 15s]",
		Short: "Judge each layer from every role's metrics: where to look first",
		Long: `Scrapes every role's metrics port twice,
  --window apart, and judges each layer a request
  crosses (frontend, history, matching, persistence, the database
  pools) against thresholds measured
  on the lab. The first marked line is where to look. It is a
  report: it exits 0 whatever it finds,
  5 when a role's metrics could not be read.`,
		Example: `  tops -e lab audit
    tops -e lab audit -v --window 60s`,
		GroupID: "look",
		Args:    usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runAudit(cmd, opts, window, verbose)
		},
	}
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "each layer's figures per node and role")
	cmd.Flags().DurationVar(&window, "window", window, "time between the two scrapes")
	return cmd
}

// runAudit is app-flow "audit": no lock; every role scraped twice, window apart, in parallel,
// the judged. A role it could not read is unhealthy.unreachable, exit 5, after the report.
func runAudit(cmd *cobra.Command, opts *Options, window time.Duration, verbose bool) error {
	if window < minWindow || window > maxWindow {
		return &term.UserError{
			Code: "usage.invalid",
			What: "--window " + window.String() + " is not within " + minWindow.String() + " and " + maxWindow.String(),
			Fix:  "use --window 15s, or 60s for a steadier rate",
		}
	}
	env, err := loadEnv(cmd, opts)
	if err != nil {
		return err
	}
	c, errs, err := connectEach(cmd, opts, env)
	if err != nil {
		return err
	}
	defer c.Close()
	roles, unread := scrapeTwice(cmd.Context(), env, c, errs, window)
	doc := &auditDocument{
		Kind:        "Audit",
		TopsVersion: Version,
		Env:         env.Name,
		Cluster:     env.Cluster.Cluster,
		Nodes:       len(env.Cluster.Nodes),
		WindowMs:    window.Milliseconds(),
		Unread:      unread,
		Report:      audit.Run(roles, audit.Measured),
	}
	out := cmd.OutOrStdout()
	if opts.JSON {
		err = term.WriteJSON(out, doc)
	} else {
		_, err = io.WriteString(out, auditPage(doc, verbose, StyleFor(out, *opts)))
	}
	if err != nil {
		return err
	}
	return doc.exit()
}

// exit is unhealthy.unreachable (5) when a role's metrics could not be read, already in the
// report; else 0, whatever the layers say: audit is a report.
func (d *auditDocument) exit() error {
	if len(d.Unread) > 0 {
		return &term.Reported{Err: &term.UserError{Code: "unhealthy.unreachable", What: d.Unread[0]}}
	}
	return nil
}

// scrapeTwice scrapes every role of every node it reached, all at once, then again window
// after: each role's window runs from its first scrape's start to its second's. A role it could
// not reach either time is in unread, with why; so is a node errs says it did not reach.
func scrapeTwice(ctx context.Context, env *fleet.Env, c *connected, errs []error, window time.Duration) ([]audit.Role, []string) {
	targets, unread := scrapeTargets(env, c, errs)
	ctx, cancel := context.WithTimeout(ctx, window+2*readLimit)
	defer cancel()
	start := time.Now()
	for k := range 2 {
		if k == 1 {
			select {
			case <-ctx.Done():
			case <-time.After(time.Until(start.Add(window))):
			}
		}
		var wg sync.WaitGroup
		for _, t := range targets {
			wg.Go(func() { t.scrape(ctx, k) })
		}
		wg.Wait()
	}
	var roles []audit.Role
	for _, t := range targets {
		if t.err != nil {
			unread = append(unread, t.node+" "+t.role+": "+t.err.Error())
			continue
		}
		roles = append(roles, audit.Role{Node: t.node, Role: t.role, Window: metrics.Window{A: t.scrapes[0], B: t.scrapes[1], Seconds: t.at[1].Sub(t.at[0]).Seconds()}})
	}
	return roles, unread
}

// scrapeTarget is one role on one node that audit scrapes, and what it read.
type scrapeTarget struct {
	node, role string
	dial       dialFunc
	at         [2]time.Time
	scrapes    [2]metrics.Scrape
	err        error // the first scrape that failed: the role is not read
}

// scrape is t's k-th scrape, unless an earlier one failed.
func (t *scrapeTarget) scrape(ctx context.Context, k int) {
	if t.err != nil {
		return
	}
	t.at[k] = time.Now()
	t.scrapes[k], t.err = scrapeMetrics(ctx, t.dial, render.PortsOf(t.role).Metrics)
}

// scrapeTargets is every role of every node c reached; each node it did not is in unread.
func scrapeTargets(env *fleet.Env, c *connected, errs []error) ([]*scrapeTarget, []string) {
	var targets []*scrapeTarget
	var unread []string
	for i, n := range env.Cluster.Nodes {
		if c.nodes[i] == nil {
			unread = append(unread, n.Name+" is unreachable: "+errs[i].Error())
			continue
		}
		for _, r := range n.Roles {
			targets = append(targets, &scrapeTarget{node: n.Name, role: r, dial: c.nodes[i].DialContext})
		}
	}
	return targets, unread
}

// auditMarks are each level's symbol: missing is never healthy.
var auditMarks = map[string]term.Symbol{audit.OK: term.OK, audit.Idle: term.Skip, audit.Warn: term.Warn, audit.Fail: term.Fail, audit.Missing: term.Warn}

// auditPage is the human output (app-flow "audit"): how many layers need attention, a line per
// layer, with -v each layer's figures per node and role, then the roles not read.
func auditPage(d *auditDocument, verbose bool, st term.Style) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%s) audit  %d nodes  %s window\n\n", d.Env, d.Cluster, d.Nodes, time.Duration(d.WindowMs)*time.Millisecond)
	if d.Attention == 0 {
		fmt.Fprintf(&b, "  %s every layer healthy\n\n", st.Mark(term.OK))
	} else {
		fmt.Fprintf(&b, "  %s %s need attention  start with the first marked line\n\n", st.Mark(term.Warn), count(d.Attention, "layer"))
	}
	rows := make([][]string, len(d.Layers))
	for i, l := range d.Layers {
		rows[i] = []string{st.Mark(auditMarks[l.Level]) + " " + l.Name, l.Summary, l.Advice}
	}
	for i, line := range strings.Split(strings.TrimSuffix(table(rows), "\n"), "\n") {
		b.WriteString(strings.TrimRight(line, " ") + "\n")
		if verbose {
			for _, detail := range d.Layers[i].Details {
				b.WriteString("        " + detail + "\n")
			}
		}
	}
	for _, u := range d.Unread {
		fmt.Fprintf(&b, "\n  %s not read: %s\n", st.Mark(term.Fail), u)
	}
	fmt.Fprintf(&b, "\n  details: tops -e %s audit -v    longer window: --window 60s\n", d.Env)
	return b.String()
}

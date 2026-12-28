package cli

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/metrics"
	"github.com/2SSK/tops/internal/remote"
	"github.com/2SSK/tops/internal/render"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
	dto "github.com/prometheus/client_model/go"
	"github.com/spf13/cobra"
	xterm "golang.org/x/term"
)

// topDocument is top --json.
type topDocument struct {
	Kind        string    `json:"kind"`
	TopsVersion string    `json:"topsVersion"`
	Env         string    `json:"env"`
	Cluster     string    `json:"cluster"`
	Nodes       []topNode `json:"nodes"` // in spec order
}

// topNode is on node's roles as top read them, or why it could not.
type topNode struct {
	Name      string    `json:"name"`
	Reachable bool      `json:"reachable"`
	Error     string    `json:"error,omitempty"`
	Roles     []topRole `json:"roles"`
}

// topRole is one role's unit from its cgroup, and its Go runtime from its metrics port.
type topRole struct {
	Role         string   `json:"role"`
	Top          wire.Top `json:"top"`
	GoHeapBytes  int64    `json:"goHeapBytes"` // memory_heap
	GoMaxProcs   int      `json:"goMaxProcs"`  // gomaxprocs
	MetricsError string   `json:"metricsError,omitempty"`
}

// topFlags are top's flags.
type topFlags struct {
	node, role string
	every      int // -w: seconds between reads; 0 reads once
}

func newTopCommand(opts *Options) *cobra.Command {
	var f topFlags
	cmd := &cobra.Command{
		Use:   "top [--node N] [--role R] [-w N]",
		Short: "Show each role's CPU, memory and Go heap against their limits",
		Long: `Reads each role's cgroup (CPU over one second, memory
  against memory.high and
  memory.max, pressure, OOM kills) and its metrics port (Go heap, GOMAXPROCS). With
  -w it reads
  again every N seconds, in place on a terminal, until Ctrl-C.`,
		Example: `  tops -e lab top
		tops -e lab top --role history -w 5`,
		GroupID: "look",
		Args:    usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runTop(cmd, opts, f)
		},
	}
	cmd.Flags().StringVar(&f.node, "node", "", "only this node")
	cmd.Flags().StringVar(&f.role, "role", "", "only this role")
	cmd.Flags().IntVarP(&f.every, "watch", "w", 0, "read again every N seconds")
	return cmd
}

func runTop(cmd *cobra.Command, opts *Options, f topFlags) error {
	env, err := loadEnv(cmd, opts)
	if err != nil {
		return err
	}
	if err := checkTopFlags(env, f); err != nil {
		return err
	}
	c, errs, err := connectEach(cmd, opts, env)
	if err != nil {
		return err
	}
	defer c.Close()
	return watchTop(cmd, opts, env, c, errs, f)
}

// watchTop reads and writes the page once, or every f.every seconds unitl the command's
// context ends: Ctrl-C ends -w with exit 0.
func watchTop(cmd *cobra.Command, opts *Options, env *fleet.Env, c *connected, errs []error, f topFlags) error {
	out := cmd.OutOrStdout()
	st, redraw := StyleFor(out, *opts), isTerminal(out) && !opts.JSON && f.every > 0
	for {
		doc := readTop(cmd.Context(), env, c, errs, f)
		if err := writeTop(out, opts, doc, st, redraw); err != nil {
			return err
		}
		if f.every == 0 {
			return doc.exit()
		}
		select {
		case <-cmd.Context().Done():
			return nil
		case <-time.After(time.Duration(f.every) * time.Second):
		}
	}
}

// checkTopFlags refuses a node or role env does not have, and a negative -w.
func checkTopFlags(env *fleet.Env, f topFlags) error {
	switch {
	case f.node != "" && !slices.ContainsFunc(env.Cluster.Nodes, func(n spec.Node) bool { return n.Name == f.node }):
		return &term.UserError{
			Code: "usage.invalid",
			What: "--node " + f.node + " is not a node of " + env.Name,
			Fix:  "use one of " + strings.Join(nodeNames(env), ", "),
		}
	case f.role != "" && !slices.Contains(spec.Roles, f.role):
		return &term.UserError{
			Code: "usage.invalid",
			What: "--role " + f.role + " is not a role",
			Fix:  "use one of " + strings.Join(spec.Roles, ", "),
		}
	case f.every < 0:
		return &term.UserError{
			Code: "usage.invalid",
			What: "-w" + strconv.Itoa(f.every) + " is not a number of seconds",
			Fix:  "use -w 2, or leave it out to read once",
		}
	}
	return nil
}

// writeTop writes doc: JSON, one line per read with -w; or the page, over the last one when
// redraw is set.
func writeTop(out io.Writer, opts *Options, doc *topDocument, st term.Style, redraw bool) error {
	if opts.JSON {
		return term.WriteJSON(out, doc)
	}
	page := topPage(doc, st, time.Now())
	if redraw {
		page = "\x1b[H\x1b[2J" + page // home, clear: the page stays where it is
	}
	_, err := io.WriteString(out, page)
	return err
}

// isTerminal reports whether w is a terminal.
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && xterm.IsTerminal(int(f.Fd()))
}

// readTop reads the selected roles of every selected node in parallel: errs[i] says why node
// i was not connected.
func readTop(ctx context.Context, env *fleet.Env, c *connected, errs []error, f topFlags) *topDocument {
	ctx, cancel := context.WithTimeout(ctx, readLimit)
	defer cancel()
	doc := &topDocument{Kind: "Top", TopsVersion: Version, Env: env.Name, Cluster: env.Cluster.Cluster, Nodes: []topNode{}}
	var wg sync.WaitGroup
	for i, n := range env.Cluster.Nodes {
		if f.node != "" && n.Name != f.node {
			continue
		}
		doc.Nodes = append(doc.Nodes, topNode{Name: n.Name, Roles: []topRole{}})

		j := len(doc.Nodes) - 1
		if c.nodes[i] == nil {
			doc.Nodes[j].Error = errs[i].Error()
			continue
		}
		wg.Go(func() { doc.Nodes[j] = readNodeTop(ctx, c.nodes[i], n, f.role) })
	}
	wg.Wait()
	return doc
}

// readNodeTop is one node's roles, role only when it is set: their units from the helper,
// each running one's Go runtime from its metrics port.
func readNodeTop(ctx context.Context, node *remote.Node, n spec.Node, role string) topNode {
	out := topNode{Name: n.Name, Roles: []topRole{}}
	var units []string
	for _, r := range n.Roles {
		if role == "" || r == role {
			units = append(units, "temporal@"+r+".service")
		}
	}
	if len(units) == 0 {
		out.Reachable = true
		return out
	}
	res, err := node.Top(ctx, wire.TopArgs{Units: units})
	if err != nil {
		out.Error = err.Error()
		return out
	}
	out.Reachable = true
	for _, u := range units {
		r := topRole{Role: strings.TrimSuffix(strings.TrimPrefix(u, "temporal@"), ".service"), Top: res.Units[u]}
		if r.Top.Active == "active" {
			heap, procs, err := scrapeRuntime(ctx, node.DialContext, render.PortsOf(r.Role).Metrics)
			r.GoHeapBytes, r.GoMaxProcs = heap, procs
			if err != nil {
				r.MetricsError = err.Error()
			}
		}
		out.Roles = append(out.Roles, r)
	}
	return out
}

// scrapeRuntime reads memory_heap and gomaxprocs from the metrics port of a role, on the node
// dial reaches.
func scrapeRuntime(ctx context.Context, dial dialFunc, port int) (int64, int, error) {
	families, err := scrapeMetrics(ctx, dial, port)
	if err != nil {
		return 0, 0, err
	}
	return int64(gauge(families["memory_heap"])), int(gauge(families["gomaxprocs"])), nil
}

// dialFunc reaches an address from a node: remote.Node's DialContext.
type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// scrapeMetrics reads every of the metrics port of a role, on the node dial reaches.
func scrapeMetrics(ctx context.Context, dial dialFunc, port int) (metrics.Scrape, error) {
	addr := "127.0.0.1:" + strconv.Itoa(port)
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) { return dial(ctx, network, addr) }}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/metrics", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("scrape %s: %w", addr, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("scrape %s: %s", addr, resp.Status)
	}
	families, err := metrics.Parse(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("scrape %s: %w", addr, err)
	}
	return families, nil
}

// gauge is the value of a family's first metric, 0 when it has none.
func gauge(f *dto.MetricFamily) float64 {
	if f == nil || len(f.GetMetric()) == 0 {
		return 0
	}
	m := f.GetMetric()[0]
	if g := m.GetGauge(); g != nil {
		return g.GetValue()
	}
	return m.GetUntyped().GetValue()
}

// exit is unhealthy.unreachable (5) when a node could not be read: the page shows which.
func (d *topDocument) exit() error {
	for _, n := range d.Nodes {
		if !n.Reachable {
			return &term.Reported{Err: &term.UserError{Code: "unhealthy.unreachable", What: n.Name + " is unreachable"}}
		}
	}
	return nil
}

// topPage is the human output (app-flow "top"): a row per node and role.
func topPage(d *topDocument, st term.Style, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%s)  top  %d nodes · cpu over 1s    %s UTC\n\n", d.Env, d.Cluster, len(d.Nodes), now.UTC().Format("15:04:05"))
	rows := [][]string{{"node", "role", "cpu", "weight", "memory", "high", "max", "heap / GOMEMLIMIT", "procs", "psi mem", "oom", "restarts"}}
	var down []string
	for _, n := range d.Nodes {
		if !n.Reachable {
			down = append(down, st.Mark(term.Fail)+" "+n.Name+"  unreachable: "+n.Error)
			continue
		}
		for _, r := range n.Roles {
			rows = append(rows, topRow(n.Name, r))
		}
	}
	b.WriteString(table(rows))
	for _, l := range down {
		b.WriteString("\n" + l + "\n")
	}
	return b.String()
}

// topRow is one role's row; one that does not run has its state for its CPU.
func topRow(node string, r topRole) []string {
	t := r.Top
	if t.Active != "active" {
		return []string{node, r.Role, dash(t.Active), "-", "-", "-", "-", "-", "-", "-", "-", strconv.Itoa(t.NRestarts)}
	}
	memory := inMiB(t.MemCurrent)
	if t.MemHigh > 0 {
		memory += fmt.Sprintf(" (%d%% high)", t.MemCurrent*100/t.MemHigh)
	}
	heap, procs := "-", "-"
	if r.MetricsError == "" {
		heap, procs = inMiB(r.GoHeapBytes)+" / "+dash(t.GoMemLimit), strconv.Itoa(r.GoMaxProcs)
	}
	return []string{
		node, r.Role, fmt.Sprintf("%.0f%%", t.CPUPercentOfCore), strconv.Itoa(t.CPUWeight), memory,
		limitMiB(t.MemHigh), limitMiB(t.MemMax), heap, procs,
		fmt.Sprintf("%.2f", t.MemPressure10),
		strconv.FormatInt(t.Events["oom_kill"], 10),
		strconv.Itoa(t.NRestarts),
	}
}

// inMiB is bytes in whole MiB: 412M.
func inMiB(bytes int64) string {
	return strconv.FormatInt(bytes>>20, 10) + "M"
}

// limitMiB is a memory limit in MiB, - when it is unset.
func limitMiB(bytes int64) string {
	if bytes == 0 {
		return "-"
	}
	return inMiB(bytes)
}

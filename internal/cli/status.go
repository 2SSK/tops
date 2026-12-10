package cli

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/2SSK/tops/internal/datastore/postgres"
	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/remote"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/status"
	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
	"github.com/spf13/cobra"
)

// readLimit bounds status's reads of Temporal and the store: a tunnel that hangs make a
// frontend not serving, not a status that never ends.
const readLimit = 30 * time.Second

// statusDocument is status --json (backend schema "Status").
type statusDocument struct {
	Kind        string `json:"kind"`
	TopsVersion string `json:"topsVersion"`
	Env         string `json:"env"`
	Cluster     string `json:"cluster"`
	status.Status
}

func newStatusCommand(opts *Options) *cobra.Command {
	return &cobra.Command{
		Use:     "status",
		Short:   "Show every node and role, the rings, the shards and the store: healthy or not",
		GroupID: "observe",
		Args:    usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			env, err := loadEnv(cmd, opts)
			if err != nil {
				return err
			}
			doc, err := readStatus(cmd, opts, env)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if opts.JSON {
				err = term.WriteJSON(out, doc)
			} else {
				_, err = io.WriteString(out, statusPage(env, doc, StyleFor(out, *opts), time.Now()))
			}
			if err != nil {
				return err
			}
			return doc.exit()
		},
	}
}

// readStatus reaches every node it can and reads the cluster (app-flow "status"): no lock, it
// changes nothing, and a node that cannot be reached is a row of the page, not an error.
func readStatus(cmd *cobra.Command, opts *Options, env *fleet.Env) (*statusDocument, error) {
	secrets, _, err := checkedSpec(cmd.Context(), env)
	if err != nil {
		return nil, err
	}
	c, errs, err := connectEach(cmd, opts, env)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(cmd.Context(), readLimit)
	defer cancel()
	nodes := reachNodes(ctx, c, errs)
	reader := frontendReader(env, c)
	defer func() { _ = reader.Close() }()
	s := status.Read(ctx, env.Cluster, nodes, reader, readStore(ctx, env, secrets, c))
	return &statusDocument{
		Kind:        "Status",
		TopsVersion: Version,
		Env:         env.Name,
		Cluster:     env.Cluster.Cluster,
		Status:      s,
	}, nil
}

// reachNodes is each node's hello and facts, read in parallel, or why it could not be
// connected to, errs[i], or its facts not read.
func reachNodes(ctx context.Context, c *connected, errs []error) []status.Reached {
	nodes := make([]status.Reached, len(c.nodes))
	var wg sync.WaitGroup
	for i, n := range c.nodes {
		if n == nil {
			nodes[i].Error = errs[i].Error()
			continue
		}
		wg.Go(func() {
			f, err := n.Facts(ctx, wire.FactsArgs{
				Want: map[string]string{},
				Dirs: []string{},
			})
			nodes[i] = status.Reached{
				Hello: n.Hello,
				Facts: f,
			}
			if err != nil {
				nodes[i].Error = err.Error()
			}
		})
	}
	wg.Wait()
	return nodes
}

// readStore is the store, and the schema version of each database, as the first node that
// was reached reaches it.
func readStore(ctx context.Context, env *fleet.Env, secrets fleet.Secrets, c *connected) status.Store {
	pg := env.Cluster.Persistence.Postgres
	s := status.Store{
		Kind:    "postgres",
		Host:    pg.Host + ":" + strconv.Itoa(pg.Port),
		Schemas: map[string]string{},
	}
	i := slices.IndexFunc(c.nodes, func(n *remote.Node) bool { return n != nil })
	if i < 0 {
		s.Error = "no node is reachable to reach it through"
		return s
	}
	s.Via = env.Cluster.Nodes[i].Name
	schemas, err := postgres.Schemas(ctx, storeConfig(env, secrets, c.nodes[i]))
	if err != nil {
		s.Error = err.Error()
		return s
	}
	s.Reachable, s.Schemas = true, schemas
	return s
}

// exit is unhealthy.cluster (exit 5) when a check failed: the page already shows which.
func (d *statusDocument) exit() error {
	if d.Healthy {
		return nil
	}
	return &term.Reported{Err: &term.UserError{Code: "unhealthy.cluster", What: d.Problems[0].What}}
}

// statusPage is the human output (design brief "tops status"): the header, a row per node and
// role, the cluster's checks, then healthy or the first problem and what to run next.
func statusPage(env *fleet.Env, d *statusDocument, st term.Style, now time.Time) string {
	var b strings.Builder
	version, store := "-", "postgres"
	if t := d.Temporal; t != nil {
		version, store = t.ServerVersion, t.PersistenceStore
	}
	fmt.Fprintf(&b, "%s (%s)  Temporal %s · %d nodes · %d shards · %s    %s UTC\n\n", d.Env, d.Cluster, version, len(d.Nodes), env.Cluster.Shards, store, now.UTC().Format("15:04:05"))
	rows := [][]string{{"  node", "role", "unit", "version", "ring", "shards", ""}}
	for _, n := range d.Nodes {
		for _, r := range n.Roles {
			rows = append(rows, roleRow(n.Name, r, d.Temporal, st))
		}
	}
	b.WriteString(markTable(rows))
	b.WriteString("\ncluster\n" + clusterChecks(d, st) + "\n")
	if d.Healthy {
		b.WriteString("healthy\n")
		return b.String()
	}
	p := d.Problems[0]
	more := ""
	if len(d.Problems) > 1 {
		more = fmt.Sprintf(" (and %d more)", len(d.Problems)-1)
	}
	fmt.Fprintf(&b, "unhealthy: %s%s. next: %s\n", p.What, more, p.Next)
	return b.String()
}

// roleRow is one role on node: its mark, unit, release, its ring as the first frontend sees it,
// the shards it owns, and SERVING for a frontend that serves.
func roleRow(node string, r status.Role, t *status.Temporal, st term.Style) []string {
	mark := term.OK
	if !r.Fine() {
		mark = term.Fail
	}
	ring, shards, serving := "-", "-", ""
	if t != nil {
		ring = fmt.Sprintf("%d/%d", len(t.Rings[r.Role].Members), t.Rings[r.Role].Expected)
	}
	if r.Shards != nil {
		shards = strconv.Itoa(*r.Shards)
	}
	if r.Serving != nil && *r.Serving {
		serving = "SERVING"
	}
	return []string{st.Mark(mark) + " " + node, r.Role, r.Unit, dash(r.Version), ring, shards, serving}
}

// clusterChecks is the cluster block: the shards, the rings, the store.
func clusterChecks(d *statusDocument, st term.Style) string {
	check := func(ok bool, name, text string) []string {
		mark := term.OK
		if !ok {
			mark = term.Fail
		}
		return []string{st.Mark(mark) + " " + name, text}
	}
	rows := [][]string{}
	if t := d.Temporal; t == nil {
		rows = append(rows, check(false, "shards", "-"), check(false, "rings", "-"))
	} else {
		sh := t.Shards
		rows = append(rows, check(sh.Owned == sh.Spec && sh.Live == sh.Spec, "shards", fmt.Sprintf("%d of %d owned · created with %d", sh.Owned, sh.Spec, sh.Live)), ringCheck(t, check))
	}
	db := d.Datastore.Host + " via " + dash(d.Datastore.Via)
	if !d.Datastore.Reachable {
		db += ": " + d.Datastore.Error
	}
	for _, name := range []string{postgres.Persistence, postgres.Visibility} {
		if v, ok := d.Datastore.Schemas[name]; ok {
			db += " \u00b7 " + name + " " + v
		}
	}
	rows = append(rows, check(d.Datastore.Reachable, "database", db))
	return markTable(rows)
}

// ringsCheck is each role's ring, members of expected, and the members no node runs.
func ringCheck(t *status.Temporal, check func(bool, string, string) []string) []string {
	ok := len(t.UnknownMembers) == 0
	var parts []string
	for _, role := range spec.Roles {
		ring := t.Rings[role]
		ok = ok && len(ring.Members) == ring.Expected
		parts = append(parts, fmt.Sprintf("%s %d/%d", role, len(ring.Members), ring.Expected))
	}
	unknown := "no unknown members"
	if len(t.UnknownMembers) > 0 {
		unknown = "unknown " + strings.Join(t.UnknownMembers, ", ")
	}
	return check(ok, "rings", strings.Join(parts, " · ")+" · "+unknown)
}

// markTable is table without its indent: each row starts with its mark.
func markTable(rows [][]string) string {
	lines := strings.Split(strings.TrimSuffix(table(rows), "\n"), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(strings.TrimPrefix(l, "  "), " ")
	}
	return strings.Join(lines, "\n") + "\n"
}

// dash is s, or - when it is empty.
func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/2SSK/tops/internal/catalog"
	"github.com/2SSK/tops/internal/datastore/postgres"
	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/plan"
	"github.com/2SSK/tops/internal/render"
	"github.com/2SSK/tops/internal/rollout"
	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
	"golang.org/x/sync/errgroup"
)

// factsCalls is what the bootstrap plan asks of node i: what is there now.
type factsCalls interface {
	Facts(ctx context.Context, i int, args wire.FactsArgs) (wire.Facts, error)
}

// bootstrapPlan is what bootstrap found before it asks (app-flow "bootstrap" 2 to 4): whether
// it resumes, each node's plan and what the run needs of it, or why it refuses.
type bootstrapPlan struct {
	env      *fleet.Env
	resume   bool
	store    postgres.Store
	nodes    []plan.NodePlan // in spec order; none when the sizes or the store refused
	run      []rollout.Node  // what the run needs of each node
	warnings []string
	refusals []refusal
}

// planBootstrap runs bootstrap's preflight and plan on what was read under the lock: the
// sizes, each node's hello, the store. A refusal of the sizes or the store plans no node; a
// node's refusal plans it and the others, so every refusal shows at once.
func planBootstrap(ctx context.Context, env *fleet.Env, sized *capacityDocument, hellos []wire.Hello, store postgres.Store, secrets fleet.Secrets, nodes factsCalls) (*bootstrapPlan, error) {
	p := &bootstrapPlan{env: env, store: store}
	if sized.DB.Error != "" {
		return nil, &term.UserError{
			Code: "unhealthy.unreachable",
			What: "cannot read the limits of " + sized.DB.Host,
			Why:  sized.DB.Error,
		}
	}
	for _, err := range sized.refusals {
		p.refusals = append(p.refusals, toRefusal(err))
	}
	resume, err := rollout.CheckStore(env.Cluster.Cluster, store)
	if err != nil {
		p.refusals = append(p.refusals, toRefusal(err))
	}
	if len(p.refusals) > 0 {
		return p, nil
	}
	p.resume = resume
	inputs, c, err := renderEnv(env, sized.Sized, secrets)
	if err != nil {
		return nil, err
	}
	if err := p.planNodes(ctx, inputs, c, hellos, secrets, nodes); err != nil {
		return nil, err
	}
	return p, nil
}

// planNodes renders each node, reads its facts and checks it, in parallel.
func (p *bootstrapPlan) planNodes(ctx context.Context, inputs []render.NodeInput, c *catalog.Catalog, hellos []wire.Hello, secrets fleet.Secrets, nodes factsCalls) error {
	values := make([]string, 0, len(secrets))
	for _, v := range secrets {
		values = append(values, v.Reveal())
	}
	p.nodes, p.run = make([]plan.NodePlan, len(inputs)), make([]rollout.Node, len(inputs))
	warnings, refused := make([][]string, len(inputs)), make([]error, len(inputs))
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for i, in := range inputs {
		g.Go(func() error {
			files, err := render.Render(in)
			if err != nil {
				return err
			}
			f, err := nodes.Facts(ctx, i, plan.Want(files))
			if err != nil {
				return err
			}
			n := p.env.Cluster.Nodes[i]
			p.nodes[i] = plan.Node(in.Node, p.env.Cluster.Temporal.Version, files, f, c, values)
			p.nodes[i].Validated.Checks = nil // "not staged": bootstrap stages, then validates
			p.run[i] = rollout.Node{Node: n, Arch: hellos[i].Arch, Files: files, Facts: f}
			warnings[i], refused[i] = rollout.CheckNode(n, hellos[i], f.Units, p.resume)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	for i := range inputs {
		p.warnings = append(p.warnings, warnings[i]...)
		if refused[i] != nil {
			p.refusals = append(p.refusals, toRefusal(refused[i]))
		}
	}
	return nil
}

// question is the confirmation bootstrap asks (design brief "Confirmations and typed input").
func (p *bootstrapPlan) question() string {
	names := make([]string, len(p.env.Cluster.Nodes))
	for i, n := range p.env.Cluster.Nodes {
		names[i] = n.Name
	}
	return fmt.Sprintf("bootstrap %s (%s: %s)?", p.env.Name, p.env.Cluster.Cluster, strings.Join(names, ", "))
}

// bootstrapPage is the plan bootstrap shows before it asks: what it found, each node as plan
// shows it, then the databases and the namespaces it sets up.
func bootstrapPage(p *bootstrapPlan, st term.Style) string {
	var b strings.Builder
	found := "a new cluster"
	if p.resume {
		found = "resuming: " + p.store.Host + " holds " + p.env.Cluster.Cluster
	}
	fmt.Fprintf(&b, "%s (%s)  bootstrap %d nodes · temporal-server %s · %s\n", p.env.Name, p.env.Cluster.Cluster, len(p.env.Cluster.Nodes), p.env.Cluster.Temporal.Version, found)
	for _, w := range p.warnings {
		fmt.Fprintf(&b, "%s %s\n", st.Mark(term.Warn), w)
	}
	for _, r := range p.refusals {
		fmt.Fprintf(&b, "\n%s %s: %s\n  %s\n", st.Mark(term.Fail), r.What, r.Why, r.Fix)
	}
	if len(p.refusals) > 0 {
		b.WriteString("\nbootstrap refuses until the refusals above are fixed\n")
		return b.String()
	}
	for _, n := range p.nodes {
		b.WriteString(nodePage(n, st))
	}
	fmt.Fprintf(&b, "\ndatastore %s\n", p.store.Host)
	for _, db := range []string{postgres.Persistence, postgres.Visibility} {
		if _, ok := p.store.Owners[db]; ok {
			fmt.Fprintf(&b, "  %s %-20s exists: schema set up or migrated\n", st.Mark(term.Skip), db)
		} else {
			fmt.Fprintf(&b, "  %s %-20s created, schema set up\n", st.Mark(term.Add), db)
		}
	}
	b.WriteString("\nnamespaces, once every role is back\n")
	for _, ns := range p.env.Cluster.Namespaces {
		fmt.Fprintf(&b, "  %s %-20s retention %s, unless it exists\n", st.Mark(term.Add), ns.Name, ns.Retention)
	}
	return b.String()
}

// refused is the plan's first refusal, already on the page (exit 3), or nil.
func (p *bootstrapPlan) refused() error {
	if len(p.refusals) == 0 {
		return nil
	}
	r := p.refusals[0]
	return &term.Reported{
		Err: &term.UserError{
			Code: r.Code,
			What: r.What,
			Why:  r.Why,
			Fix:  r.Fix,
		},
	}
}

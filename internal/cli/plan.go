package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/2SSK/tops/internal/catalog"
	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/plan"
	"github.com/2SSK/tops/internal/render"
	"github.com/2SSK/tops/internal/rollout"
	"github.com/2SSK/tops/internal/settings"
	"github.com/2SSK/tops/internal/sizing"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"
)

// planDocument is the --json result of tops plan (backend schema "--json outputs": Plan).
type planDocument struct {
	Kind        string          `json:"kind"`
	TopsVersion string          `json:"topsVersion"`
	Env         string          `json:"env"`
	Cluster     string          `json:"cluster"`
	Changes     bool            `json:"changes"`
	Drift       bool            `json:"drift"`
	Nodes       []plan.NodePlan `json:"nodes"`
	Refusals    []refusal       `json:"refusals"`
	capacity    *capacityDocument
	targets     []rollout.Target // what apply needs of each node, in spec order
}

// refusal is one reason apply would not start.
type refusal struct {
	Code string `json:"code"`
	What string `json:"what"`
	Why  string `json:"why,omitempty"`
	Fix  string `json:"fix,omitempty"`
}

// nodeCalls is what plan asks of node i, the i-th of the spec: what is there, and whether the
// release staged there accepts the rendered files.
type nodeCalls interface {
	Facts(ctx context.Context, i int, args wire.FactsArgs) (wire.Facts, error)
	Validate(ctx context.Context, i int, v wire.Validate) (wire.ValidateResult, error)
}

// Facts reads node i's facts.
func (c *connected) Facts(ctx context.Context, i int, args wire.FactsArgs) (wire.Facts, error) {
	return c.nodes[i].Facts(ctx, args)
}

// Validate checks node i's rendered files with its staged release.
func (c *connected) Validate(ctx context.Context, i int, v wire.Validate) (wire.ValidateResult, error) {
	return c.nodes[i].Validate(ctx, v)
}

func newPlanCommand(opts *Options) *cobra.Command {
	return &cobra.Command{
		Use:     "plan",
		Short:   "Show what apply change on every node, changing nothing",
		GroupID: "change",
		Args:    usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			env, err := loadEnv(cmd, opts)
			if err != nil {
				return err
			}
			doc, err := planOnNodes(cmd, opts, env)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if opts.JSON {
				err = term.WriteJSON(out, doc)
			} else {
				_, err = io.WriteString(out, planPage(doc, StyleFor(out, *opts)))
			}
			if err != nil {
				return err
			}
			return doc.exit()
		},
	}
}

// planOnNodes checks the spec, connects, sizes every node, and plans each from its facts
func planOnNodes(cmd *cobra.Command, opts *Options, env *fleet.Env) (*planDocument, error) {
	secrets, consts, err := checkedSpec(cmd.Context(), env)
	if err != nil {
		return nil, err
	}
	c, err := connect(cmd, opts, env)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	sized, err := sizeNodes(cmd.Context(), env, consts, secrets, c)
	if err != nil {
		return nil, err
	}
	reader := frontendReader(env, c)
	defer func() { _ = reader.Close() }()
	return planEnv(cmd.Context(), env, sized, secrets, c, liveReader{env: env, secrets: secrets, c: c, reader: reader})
}

// checkedSpec is what a command that changes or plans the cluster needs before it dials a
// node: a valid spec, its secrets, and the sizing constants of its Temporal.
func checkedSpec(ctx context.Context, env *fleet.Env) (fleet.Secrets, sizing.Constants, error) {
	errs, warnings, err := check(ctx, env)
	if err != nil {
		return nil, sizing.Constants{}, err
	}
	if len(errs) > 0 {
		return nil, sizing.Constants{}, invalidSpec(env, errs, warnings)
	}
	secrets, err := env.ReadSecrets()
	if err != nil {
		return nil, sizing.Constants{}, err
	}
	consts, err := sizingConstants(env)
	if err != nil {
		return nil, sizing.Constants{}, err
	}
	return secrets, consts, nil
}

// planEnv renders every node and plans it against its facts, then checks the safety rules
// against the running cluster. A sizing refusal plans nothing: there are no sizes to render
// the refused node's files from.
func planEnv(ctx context.Context, env *fleet.Env, sized *capacityDocument, secrets fleet.Secrets, nodes nodeCalls, live liveCalls) (*planDocument, error) {
	doc := &planDocument{
		Kind: "Plan", TopsVersion: Version, Env: env.Name, Cluster: env.Cluster.Cluster, Nodes: []plan.NodePlan{}, Refusals: []refusal{}, capacity: sized,
	}
	for _, err := range sized.refusals {
		doc.Refusals = append(doc.Refusals, toRefusal(err))
	}
	if len(doc.Refusals) > 0 || sized.DB.Error != "" {
		return doc, nil
	}
	inputs, c, err := renderEnv(env, sized.Sized, secrets)
	if err != nil {
		return nil, err
	}

	var rejected []refusal
	if doc.targets, rejected, err = planNodes(ctx, env, inputs, c, revealed(secrets), nodes); err != nil {
		return nil, err
	}
	for _, t := range doc.targets {
		doc.Nodes = append(doc.Nodes, t.Plan)
	}
	refused, err := checkLive(ctx, env, doc.Nodes, live)
	if err != nil {
		return nil, err
	}
	doc.Refusals = append(doc.Refusals, slices.Concat(rejected, refused)...)
	doc.pending()
	return doc, nil
}

// pending sets whether the plan's nodes change, and whether any drifted.
func (d *planDocument) pending() {
	d.Changes = slices.ContainsFunc(d.Nodes, plan.NodePlan.Changes)
	d.Drift = slices.ContainsFunc(d.Nodes, func(n plan.NodePlan) bool {
		return slices.ContainsFunc(n.Files, func(f plan.FileChange) bool {
			return f.Drift
		})
	})
}

// revealed is the values of secrets: what no diff may show.
func revealed(secrets fleet.Secrets) []string {
	values := make([]string, 0, len(secrets))
	for _, v := range secrets {
		values = append(values, v.Reveal())
	}
	return values
}

// planNodes renders and plans each node, in parallel, and validates its files with the
// spec's release where it is staged. A file the release refuses is a refusal of the plan.
func planNodes(ctx context.Context, env *fleet.Env, inputs []render.NodeInput, c *catalog.Catalog, secrets []string, nodes nodeCalls) ([]rollout.Target, []refusal, error) {
	version := env.Cluster.Temporal.Version
	targets := make([]rollout.Target, len(inputs))
	rejected := make([][]refusal, len(inputs))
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
			targets[i] = rollout.Target{
				Node: rollout.Node{
					Node:  env.Cluster.Nodes[i],
					Files: files,
					Facts: f,
				},
				Index: i,
				Plan:  plan.Node(in.Node, version, files, f, c, secrets),
			}
			if !slices.Contains(f.Releases, version) {
				return nil // the node's plan says: not validated, not staged
			}
			r, err := nodes.Validate(ctx, i, plan.Validate(version, files))
			if err != nil {
				return err
			}
			targets[i].Plan.Validated.OK = len(r.Rejected) == 0
			for _, rej := range r.Rejected {
				rejected[i] = append(rejected[i], toRefusal(plan.Rejected(in.Node, version, rej)))
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, nil, err
	}
	return targets, slices.Concat(rejected...), nil
}

// renderEnv is every node's render input: the spec, the sizes, each role's merged dynamic
// config, and the secrets; and the catalog the plan classifies the changed keys with.
func renderEnv(env *fleet.Env, sizes []sizing.NodeSize, secrets fleet.Secrets) ([]render.NodeInput, *catalog.Catalog, error) {
	c, err := env.Catalog()
	if err != nil {
		return nil, nil, err
	}
	layers, _, err := env.Settings(c) // check has refused a spec with problems
	if err != nil {
		return nil, nil, err
	}
	dynamic := map[string]settings.File{}
	for _, role := range spec.Roles {
		dynamic[role] = layers.Merge(role, c)
	}
	e := render.Env{Name: env.Name, Cluster: env.Cluster, Sizes: sizes, Dynamic: dynamic, Secrets: secrets}
	return e.Inputs(), c, nil
}

func toRefusal(err error) refusal {
	var ue *term.UserError
	if errors.As(err, &ue) {
		return refusal{Code: ue.Code, What: ue.What, Why: ue.Why, Fix: ue.Fix}
	}
	return refusal{Code: "unexpected", What: err.Error()}
}

// exit is the command's result after the plan is out: refused's, changes or drift pending
// (2), else nothing to do (0).
func (d *planDocument) exit() error {
	if err := d.refused(); err != nil {
		return err
	}
	if d.Changes || d.Drift {
		return &term.Reported{
			Err: &term.UserError{
				Code: "pending.changes",
				What: "apply would change " + d.Env,
			},
		}
	}
	return nil
}

// refused is why apply would not start: a refusal (3) or an unreadable store (5), or nil. The
// page already showed it.
func (d *planDocument) refused() error {
	if err := d.capacity.exit(); err != nil {
		return err
	}
	if len(d.Refusals) > 0 {
		r := d.Refusals[0]
		return &term.Reported{
			Err: &term.UserError{
				Code: r.Code,
				What: r.What,
				Why:  r.Why,
				Fix:  r.Fix,
			},
		}
	}
	return nil
}

// planPage is the human output (app-flow "plan"): the plan, then the command that applies it.
func planPage(d *planDocument, st term.Style) string {
	page := changesPage(d, st)
	if len(d.Refusals) == 0 && (d.Changes || d.Drift) {
		page += "apply with: tops -e " + d.Env + " apply\n"
	}
	return page
}

// changesPage is the plan as plan and apply show it: per node and role, each file and what
// happens to the role, then what it counts.
func changesPage(d *planDocument, st term.Style) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%s)  plan for %d nodes%s\n", d.Env, d.Cluster, len(d.Nodes), validatedOn(d.Nodes))
	for _, r := range d.Refusals {
		fmt.Fprintf(&b, "\n%s %s: %s\n  %s\n", st.Mark(term.Fail), r.What, r.Why, r.Fix)
	}
	if d.capacity.DB.Error != "" {
		fmt.Fprintf(&b, "\n%s database unreachable: %s\n", st.Mark(term.Fail), d.capacity.DB.Error)
	}
	for _, n := range d.Nodes {
		b.WriteString(nodePage(n, st))
	}
	b.WriteString(d.summary())
	return b.String()
}

// validatedOn says on how many nodes the target Temporal checked the rendered files, so a
// plan never looks validated when it was not.
func validatedOn(nodes []plan.NodePlan) string {
	if len(nodes) == 0 {
		return ""
	}
	ok := countOf(nodes, func(n plan.NodePlan) bool { return n.Validated.OK })
	if ok == len(nodes) {
		return fmt.Sprintf(" · validated with temporal-server %s on %d nodes", nodes[0].Validated.Release, ok)
	}
	return fmt.Sprintf(" · validated on %d of %d nodes", ok, len(nodes))
}

// summary is what the plan counts, or why there is nothing to count.
func (d *planDocument) summary() string {
	switch {
	case len(d.Nodes) > 0 && len(d.Refusals) > 0:
		return "\napply refuses until the refusals above are fixed\n"
	case len(d.Refusals) > 0 || d.capacity.DB.Error != "":
		return "\nnothing planned until the refusals above are fixed\n"
	}
	if !d.Changes && !d.Drift {
		return "\nnothing to do\n"
	}
	changing, restarts, drift := 0, 0, 0
	for _, n := range d.Nodes {
		if n.Changes() {
			changing++
		}
		restarts += countOf(n.Roles, func(r plan.RoleChange) bool { return r.Restart })
		drift += countOf(n.Files, func(f plan.FileChange) bool { return f.Drift })
	}
	return fmt.Sprintf("\n%d nodes change · %d restarts · %d drift\n", changing, restarts, drift)
}

// countOf is how many of s match.
func countOf[T any](s []T, match func(T) bool) int {
	n := 0
	for _, v := range s {
		if match(v) {
			n++
		}
	}
	return n
}

// nodePage is one node: its shared files, then each role's files and what happens to it.
func nodePage(n plan.NodePlan, st term.Style) string {
	var b strings.Builder
	for _, check := range n.Validated.Checks {
		fmt.Fprintf(&b, "  %s %s\n", st.Mark(term.Warn), check)
	}
	b.WriteString(rolePage(n, ""))
	for _, r := range n.Roles {
		b.WriteString(rolePage(n, r.Role))
	}
	for _, f := range n.Files {
		if f.Drift {
			fmt.Fprintf(&b, "  %s drift: %s is not what tops last wrote; apply overwrites it\n", st.Mark(term.Warn), f.Path)
		}
	}
	if b.Len() == 0 {
		return "\n" + n.Name + "  no changes\n"
	}
	return "\n" + n.Name + "\n" + b.String()
}

// fileSign marks a file's action on the page
var fileSign = map[plan.Action]string{plan.Create: "+", plan.Update: "~", plan.Remove: "-"}

// rolePage is one role's files and its unit's action; role "" is the node's shared files.
func rolePage(n plan.NodePlan, role string) string {
	var b strings.Builder
	for _, f := range n.Files {
		if f.Role != role {
			continue
		}
		what := string(f.Action)
		if f.Action == plan.Update {
			what = string(f.Effect)
		}
		fmt.Fprintf(&b, "    %s %-60s %s\n", fileSign[f.Action], f.Path, what)
		for line := range strings.Lines(f.Diff) {
			b.WriteString("        " + line)
		}
	}
	for _, r := range n.Roles {
		if r.Role == role {
			b.WriteString(roleLine(r))
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return "  " + cmp.Or(role, "shared") + "\n" + b.String()
}

// roleLine is what happens to a role's unit, or nothing for a role kept as it is.
func roleLine(r plan.RoleChange) string {
	switch {
	case r.Action == plan.Start:
		return "    + starts " + r.Role + "\n"
	case r.Action == plan.Stop:
		return "    - stops " + r.Role + "\n"
	case r.Restart:
		return "    → restarts " + r.Role + because(r.Keys, true) + "\n"
	case r.HotReload:
		return "    ↻ reloads " + r.Role + ", no restart" + because(r.Keys, false) + "\n"
	}
	return ""
}

// because is the changed keys that decide a restart, or a reload, each with its class.
func because(keys []plan.KeyChange, restart bool) string {
	var why []string
	for _, k := range keys {
		switch {
		case restart && k.Apply == "hot":
		case k.Apply == "unknown":
			why = append(why, k.Key+" is unclassified, restarting to be safe")
		default:
			why = append(why, k.Key+" is "+k.Apply)
		}
	}
	if len(why) == 0 {
		return ""
	}
	return " (" + strings.Join(why, "; ") + ")"
}

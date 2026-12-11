package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/2SSK/tops/internal/cluster"
	"github.com/2SSK/tops/internal/rollout"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/term"
)

// systemNamespace is the namespace Temporal keeps for itself.
const systemNamespace = "temporal-system"

// namespacesDocument is ns list --json (backend schema "Namespaces").
type namespacesDocument struct {
	Kind        string         `json:"kind"`
	TopsVersion string         `json:"topsVersion"`
	Env         string         `json:"env"`
	Cluster     string         `json:"cluster"`
	Through     string         `json:"through"` // the frontend node that listed them
	Namespaces  []namespaceRow `json:"namespaces"`
}

// namespaceRow is one namespace: as the cluster lists it, who manages it, and what ns ensure
// would change.
type namespaceRow struct {
	Name        string           `json:"name"`
	State       string           `json:"state"`             // registered, deprecated, deleted; "" when not created
	RetentionMs int64            `json:"retentionMs"`       // as listed; 0 when not created
	Running     *int64           `json:"running,omitempty"` // running
	Managed     string           `json:"managed"`           // spec, system, unmanaged
	Change      *namespaceChange `json:"change,omitempty"`  // what ns ensure would do
}

// namespaceChange is what ns ensure does to a namespace of the spec.
type namespaceChange struct {
	Action      string `json:"action"` // create, update
	RetentionMs int64  `json:"retentionMs"`
}

func newNsCommand(opts *Options) *cobra.Command {
	list := &cobra.Command{
		Use:   "list",
		Short: "List the namespaces: state, retention, running workflows, and who manages each",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return nsList(cmd, opts)
		},
	}
	ns := &cobra.Command{
		Use:     "ns",
		Short:   "List the namespaces (ns list); ns ensure puts the spec's in place",
		GroupID: "look",
		Args:    usageArgs(cobra.NoArgs),
		RunE:    list.RunE,
	}
	ns.AddCommand(list)
	return ns
}

func nsList(cmd *cobra.Command, opts *Options) error {
	env, err := loadEnv(cmd, opts)
	if err != nil {
		return err
	}
	c, _, err := connectEach(cmd, opts, env)
	if err != nil {
		return err
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(cmd.Context(), readLimit)
	defer cancel()
	reader := frontendReader(env, c)
	defer func() { _ = reader.Close() }()
	listed, through, err := listNamespaces(ctx, reader, frontendNames(env))
	if err != nil {
		return err
	}
	rows := namespaceRows(env.Cluster.Namespaces, listed)
	for i, r := range rows {
		if r.State == "registered" {
			if n, err := reader.Running(ctx, through, r.Name); err == nil {
				rows[i].Running = &n
			}
		}
	}
	doc := &namespacesDocument{
		Kind:        "Namespaces",
		TopsVersion: Version,
		Env:         env.Name,
		Cluster:     env.Cluster.Cluster,
		Through:     through,
		Namespaces:  rows,
	}
	out := cmd.OutOrStdout()
	if opts.JSON {
		return term.WriteJSON(out, doc)
	}
	_, err = io.WriteString(out, namespacesPage(doc, StyleFor(out, *opts)))
	return err
}

// listNamespaces is the namespaces as the first of frontends that answers lists them, and
// which it was. When none answers it is unhealthy.unreachable, exit 5.
func listNamespaces(ctx context.Context, r *cluster.Reader, frontends []string) ([]cluster.Namespace, string, error) {
	var errs []error
	for _, node := range frontends {
		listed, err := r.Namespaces(ctx, node)
		if err == nil {
			return listed, node, nil
		}
		errs = append(errs, err)
	}
	return nil, "", &term.UserError{
		Code: "unhealthy.unreachable",
		What: "no frontend lists the namespaces",
		Why:  errors.Join(errs...).Error(),
		Fix:  "tops -e <env> status shows which roles are down",
	}
}

// namespaceRows is the spec's namespaces, in spec order, each as listed and with what ns
// ensure would change; then every other namespace listed, by name. tops never changes or
// deletes one the spec does not name.
func namespaceRows(want []spec.Namespace, listed []cluster.Namespace) []namespaceRow {
	byName := map[string]cluster.Namespace{}
	for _, ns := range listed {
		byName[ns.Name] = ns
	}

	changes := map[string]rollout.NamespaceChange{}
	for _, c := range rollout.NamespaceChanges(want, listed) {
		changes[c.Name] = c
	}

	var rows []namespaceRow

	for _, w := range want {
		r := listedRow(byName[w.Name], "spec")
		r.Name = w.Name

		if c, ok := changes[w.Name]; ok {
			r.Change = &namespaceChange{
				Action:      c.Action,
				RetentionMs: c.Retention.Milliseconds(),
			}
		}
		rows = append(rows, r)
	}

	for _, ns := range listed {
		if slices.ContainsFunc(want, func(w spec.Namespace) bool {
			return w.Name == ns.Name
		}) {
			continue
		}

		managed := "unmanaged"
		if ns.Name == systemNamespace {
			managed = "system"
		}

		rows = append(rows, listedRow(ns, managed))
	}

	return rows
}

// listedRow is ns as listed, managed by managed.
func listedRow(ns cluster.Namespace, managed string) namespaceRow {
	return namespaceRow{
		Name:        ns.Name,
		State:       ns.State,
		RetentionMs: ns.Retention.Milliseconds(),
		Managed:     managed,
	}
}

// retention is a retention in milliseconds as the spec writes it, - when there is none.
func retention(ms int64) string {
	if ms == 0 {
		return "-"
	}
	return rollout.Hours(time.Duration(ms) * time.Millisecond)
}

// namespacesPage is the human output (app-flow "ns list"): a row per namespace with its mark,
// + to create and ~ to update for ns ensure, then what ns ensure would do.
func namespacesPage(d *namespacesDocument, st term.Style) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%s)  namespaces through %s\n\n", d.Env, d.Cluster, d.Through)
	rows := [][]string{{"  namespace", "state", "retention", "running", "managed", ""}}
	creates, updates := 0, 0
	for _, r := range d.Namespaces {
		mark, kept, action := term.OK, retention(r.RetentionMs), ""
		switch {
		case r.Change != nil && r.Change.Action == "create":
			mark, kept, action = term.Add, retention(r.Change.RetentionMs), "create"
			creates++
		case r.Change != nil:
			mark, kept, action = term.Change, kept+" \u2192 "+retention(r.Change.RetentionMs), "update"
			updates++
		case r.Managed != "spec":
			mark = term.Skip
		}
		running := "-"
		if r.Running != nil {
			running = strconv.FormatInt(*r.Running, 10)
		}
		rows = append(rows, []string{st.Mark(mark) + " " + r.Name, dash(r.State), kept, running, r.Managed, action})
	}
	b.WriteString(markTable(rows) + "\n")
	if creates+updates == 0 {
		b.WriteString("the spec's namespaces are in place\n")
		return b.String()
	}

	fmt.Fprintf(&b, "not as the spec says: %d to create, %d to update. apply with: tops -e %s ns ensure\n", creates, updates, d.Env)
	return b.String()
}

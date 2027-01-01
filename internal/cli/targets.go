package cli

import (
	"cmp"
	"encoding/json"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/render"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/term"
)

// jobs are the scrape jobs targets knows: each role's metrics port. node_exporter's joins with T6.
var jobs = []string{"temporal"}

// targetGroup is one group of a Prometheus file_sd file: the targets, and the labels each
// scrape of them carries.
type targetGroup struct {
	Targets []string          `json:"targets"`
	Labels  map[string]string `json:"labels"`
}

func newTargetsCommand(opts *Options) *cobra.Command {
	var job string
	cmd := &cobra.Command{
		Use:   "targets [--job temporal]",
		Short: "Print the Prometheus scrape targets of the spec, as file_sd JSON",
		Long: `Prints a Prometheus file_sd array: one group per role instance, its metrics port on its
node's address, labelled with job, env, cluster, node and role. It reads the spec alone, no
node, and sorts by node, then role, so a file it writes changes only when the spec does.`,
		Example: `  tops -e lab targets > targets/lab.json
  tops -e lab targets --job temporal`,
		GroupID: "integrate",
		Args:    usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runTargets(cmd, opts, job)
		},
	}
	cmd.Flags().StringVar(&job, "job", "", "only this job's targets: "+strings.Join(jobs, ", "))
	return cmd
}

// runTargets is app-flow "targets": no lock, no node; the file_sd JSON with or without --json,
// which it already is.
func runTargets(cmd *cobra.Command, opts *Options, job string) error {
	if job != "" && !slices.Contains(jobs, job) {
		return &term.UserError{Code: "usage.invalid", What: job + " is not a job", Fix: "use one of " + strings.Join(jobs, ", ")}
	}
	env, err := loadEnv(cmd, opts)
	if err != nil {
		return err
	}
	if errs := spec.Validate(env.Cluster); len(errs) > 0 {
		return invalidSpec(env, errs, nil)
	}
	_, err = io.WriteString(cmd.OutOrStdout(), fileSD(temporalTargets(env)))
	return err
}

// temporalTargets is a group per role instance of env on its metrics port, by node, then role.
func temporalTargets(env *fleet.Env) []targetGroup {
	var groups []targetGroup
	for _, n := range env.Cluster.Nodes {
		for _, role := range n.Roles {
			groups = append(groups, targetGroup{
				Targets: []string{net.JoinHostPort(n.Address, strconv.Itoa(render.PortsOf(role).Metrics))},
				Labels:  map[string]string{"job": "temporal", "env": env.Name, "cluster": env.Cluster.Cluster, "node": n.Name, "role": role},
			})
		}
	}
	slices.SortFunc(groups, func(a, b targetGroup) int {
		return cmp.Or(strings.Compare(a.Labels["node"], b.Labels["node"]), strings.Compare(a.Labels["role"], b.Labels["role"]))
	})
	return groups
}

// fileSD is groups as a file_sd array, a group per line: a change to one group is a change to
// its line. json.Marshal writes a map's keys sorted, so the same groups are the same bytes.
func fileSD(groups []targetGroup) string {
	if len(groups) == 0 {
		return "[]\n"
	}
	lines := make([]string, len(groups))
	for i, g := range groups {
		b, _ := json.Marshal(g) // strings only: it cannot fail
		lines[i] = "  " + string(b)
	}
	return "[\n" + strings.Join(lines, ",\n") + "\n]\n"
}

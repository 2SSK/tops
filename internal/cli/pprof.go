package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/render"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/term"
	"github.com/spf13/cobra"
)

// The CPU profiles pprof takes: long enough to sample, short enough to wait for.
const (
	minProfileSeconds = 1
	maxProfileSeconds = 300
)

type profileDocument struct {
	Kind        string `json:"kind"`
	TopsVersion string `json:"topsVersion"`
	Env         string `json:"env"`
	Cluster     string `json:"cluster"`
	Node        string `json:"node"`
	Role        string `json:"role"`
	Profile     string `json:"profile"` // cpu or heap
	Seconds     int    `json:"seconds"` // how long a cpu profile sampled; 0 for heap
	Path        string `json:"path"`    // the file written, absolute
	Bytes       int64  `json:"bytes"`
}

// pprofFlags are pprof's flags.
type pprofFlags struct {
	node    string
	seconds int
}

func newPprofCommand(opts *Options) *cobra.Command {
	f := pprofFlags{seconds: 30}
	cmd := &cobra.Command{
		Use:   "pprof <role> --node N [cpu|heap] [--seconds 30]",
		Short: "Save a CPU or heap profile of one role on one node",
		Long: `Fetches a profile from the role's pprof port, which
  listens on the node's loopback
  only, through the SSH connection, and writes it to
  ./pprof-<node>-<role>-<kind>-<time>.pb.gz.
  A cpu profile (the default) samples for --seconds first; a heap profile is the
  memory in use now.`,
		Example: `  tops -e lab pprof history --node vps-01 heap
    tops -e lab pprof matching --node vps-03 cpu --seconds 10`,
		GroupID: "look",
		Args:    usageArgs(cobra.RangeArgs(1, 2)),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPprof(cmd, opts, f, args)
		},
	}
	cmd.Flags().StringVar(&f.node, "node", "", "the node the profile the role on (required)")
	cmd.Flags().IntVar(&f.seconds, "seconds", f.seconds, "how long a cpu profile samples")
	return cmd
}

// runPprof is app-flow "pprof": no lock, no helper; one tunnel to the role's pprof port, the
// profile written to a temporary file in the working directory, renamed when whole.
func runPprof(cmd *cobra.Command, opts *Options, f pprofFlags, args []string) error {
	env, err := loadEnv(cmd, opts)
	if err != nil {
		return err
	}
	node, err := pprofNode(env, args[0], f.node)
	if err != nil {
		return err
	}
	doc, err := pprofDocument(env, f, args, cmd.Flags().Changed("seconds"))
	if err != nil {
		return err
	}
	cwd, err := opts.Getwd()
	if err != nil {
		return err
	}
	doc.Path = filepath.Join(cwd, fmt.Sprintf("pprof-%s-%s-%s-%s.pb.gz", doc.Node, doc.Role, doc.Profile, time.Now().UTC().Format("20060102T150405Z")))
	if doc.Bytes, err = fetchProfile(cmd, opts, env, node, doc); err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if opts.JSON {
		return term.WriteJSON(out, doc)
	}
	_, err = io.WriteString(out, pprofPage(doc, StyleFor(out, *opts)))
	return err
}

// pprofNode is the node of env that pprof profiles role on: it must name one, and it must run
// the role.
func pprofNode(env *fleet.Env, role, node string) (spec.Node, error) {
	i := slices.IndexFunc(env.Cluster.Nodes, func(n spec.Node) bool {
		return n.Name == node
	})
	switch {
	case !slices.Contains(spec.Roles, role):
		return spec.Node{}, &term.UserError{
			Code: "usage.invalid",
			What: role + " is not a role",
			Fix:  "use one of " + strings.Join(spec.Roles, ", "),
		}
	case node == "":
		return spec.Node{}, &term.UserError{
			Code: "usage.invalid",
			What: "pprof takes --node",
			Fix:  "tops -e " + env.Name + " pprof " + role + " --node " + env.Cluster.Nodes[0].Name + " heap",
		}
	case i < 0:
		return spec.Node{}, &term.UserError{
			Code: "usage.invalid",
			What: "--node " + node + " is not a node of " + env.Name,
			Fix:  "use one of " + strings.Join(nodeNames(env), ", "),
		}
	}
	return env.Cluster.Nodes[i], runs(env, role, node)
}

// pprofDocument is the profile args and f ask for: cpu (the default) or heap, and --seconds
// (set says it was given) only for cpu, within bounds.
func pprofDocument(env *fleet.Env, f pprofFlags, args []string, set bool) (*profileDocument, error) {
	doc := &profileDocument{Kind: "Profile", TopsVersion: Version, Env: env.Name, Cluster: env.Cluster.Cluster, Node: f.node, Role: args[0], Profile: "cpu", Seconds: f.seconds}
	if kind := args[1:]; len(kind) > 0 {
		doc.Profile = kind[0]
	}
	usage := func(what, fix string) error { return &term.UserError{Code: "usage.invalid", What: what, Fix: fix} }
	switch {
	case doc.Profile != "cpu" && doc.Profile != "heap":
		return nil, usage(doc.Profile+" is not a profile", "use cpu or heap")
	case doc.Profile == "heap" && set:
		return nil, usage("--seconds is for a cpu profile", "leave it out: a heap profile is the memory in use now")
	case doc.Profile == "heap":
		doc.Seconds = 0
	case doc.Seconds < minProfileSeconds || doc.Seconds > maxProfileSeconds:
		return nil, usage("--seconds "+strconv.Itoa(doc.Seconds)+" is not within "+strconv.Itoa(minProfileSeconds)+" and "+strconv.Itoa(maxProfileSeconds), "use --seconds 30")
	}
	return doc, nil
}

// fetchProfile reaches node, says what it takes and for how long, and saves the profile at
// doc.Path: its size.
func fetchProfile(cmd *cobra.Command, opts *Options, env *fleet.Env, node spec.Node, doc *profileDocument) (int64, error) {
	d, err := newDialer(cmd, opts, env)
	if err != nil {
		return 0, err
	}
	defer func() { _ = d.Close() }()
	c, err := d.Dial(cmd.Context(), node.Name, node.Address)
	if err != nil {
		return 0, err
	}
	defer func() { _ = c.Close() }()
	errOut := cmd.ErrOrStderr()
	_, _ = fmt.Fprintln(errOut, StyleFor(errOut, *opts).Mark(term.Skip)+" "+profileNotice(doc))
	return saveProfile(cmd.Context(), c.DialContext, render.PortsOf(doc.Role).Pprof, doc)
}

// profileNotice is said before the profile starts: a cpu profile takes its seconds.
func profileNotice(doc *profileDocument) string {
	if doc.Profile == "cpu" {
		return fmt.Sprintf("cpu profile of %s on %s for %ds …", doc.Role, doc.Node, doc.Seconds)
	}
	return fmt.Sprintf("heap profile of %s on %s …", doc.Role, doc.Node)
}

// saveProfile fetches doc's profile from port through dial and writes it at doc.Path: to a
// temporary file beside it first, renamed once whole, so a profile cut short leaves nothing.
func saveProfile(ctx context.Context, dial dialFunc, port int, doc *profileDocument) (int64, error) {
	path := "/debug/pprof/heap"
	if doc.Profile == "cpu" {
		path = "/debug/pprof/profile?seconds=" + strconv.Itoa(doc.Seconds)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(doc.Seconds)*time.Second+readLimit)
	defer cancel()
	resp, err := getLoopback(ctx, dial, port, path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	tmp, err := os.CreateTemp(filepath.Dir(doc.Path), "."+filepath.Base(doc.Path)+".*")
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(tmp, resp.Body)
	err = errors.Join(err, tmp.Close())
	if err == nil && n == 0 {
		err = errors.New("the port sent an empty profile")
	}
	if err == nil {
		err = os.Rename(tmp.Name(), doc.Path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return 0, fmt.Errorf("profile %s of %s on %s: %w", doc.Profile, doc.Role, doc.Node, err)
	}
	return n, nil
}

// pprofPage is the human output (app-flow "pprof"): the file, and how to open it.
func pprofPage(doc *profileDocument, st term.Style) string {
	name := filepath.Base(doc.Path)
	return fmt.Sprintf("%s wrote %s (%d KiB)\n  open with: go tool pprof -http=: %s\n", st.Mark(term.OK), name, (doc.Bytes+1023)/1024, name)
}

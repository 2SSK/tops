package rollout

import (
	"context"
	"fmt"
	"time"

	"github.com/2SSK/tops/internal/cluster"
	"github.com/2SSK/tops/internal/gate"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/term"
)

const (
	nsPollEvery = time.Second      // between reads of the frontend that do not list the namespace yet
	nsTimeout   = 30 * time.Second // how long Ensure waits for each frontend
)

// NamespaceCalls is what keeping namespaces asks of the frontends: *cluster.Reader.
type NamespaceCalls interface {
	Namespaces(ctx context.Context, node string) ([]cluster.Namespace, error)
	Register(ctx context.Context, node, name string, retention time.Duration) error
	SetRetention(ctx context.Context, node, name string, retention time.Duration) error
}

// NamespaceChange is one namespace of the spec that is missing (create) or keeps closed
// workflows for another time than the spec says (update, from Was).
type NamespaceChange struct {
	Name      string
	Action    string // create, update
	Retention time.Duration
	Was       time.Duration
}

// NamespaceChanges is what makes have as want says, in want's order. A namespace want does
// not name is never a change: tops neither updates nor deletes it.
func NamespaceChanges(want []spec.Namespace, have []cluster.Namespace) []NamespaceChange {
	listed := map[string]cluster.Namespace{}
	for _, ns := range have {
		listed[ns.Name] = ns
	}
	out := []NamespaceChange{}
	for _, ns := range want {
		retention, _ := spec.ParseDuration(ns.Retention) // the spec was validated
		got, ok := listed[ns.Name]
		switch {
		case !ok:
			out = append(out, NamespaceChange{Name: ns.Name, Action: "create", Retention: retention})
		case got.Retention != retention:
			out = append(out, NamespaceChange{Name: ns.Name, Action: "update", Retention: retention, Was: got.Retention})
		}
	}
	return out
}

// Namespaces puts the spec's namespaces in place through the first frontend, then waits
// until every frontend lists them as the spec says.
type Namespaces struct {
	Calls     NamespaceCalls
	Frontends []string // the spec's frontend nodes, in spec order
	Want      []spec.Namespace
	Clock     gate.Clock
}

// Ensure creates each missing namespace and sets each retention that differs, then waits:
// read every second, every frontend must list every namespace with its retention. It gives
// up after 30 seconds with the first frontend that does not. It returns what it changed.
func (n Namespaces) Ensure(ctx context.Context) ([]NamespaceChange, error) {
	first := n.Frontends[0]
	have, err := n.Calls.Namespaces(ctx, first)
	if err != nil {
		return nil, err
	}
	changes := NamespaceChanges(n.Want, have)
	for i, c := range changes {
		if c.Action == "create" {
			err = n.Calls.Register(ctx, first, c.Name, c.Retention)
		} else {
			err = n.Calls.SetRetention(ctx, first, c.Name, c.Retention)
		}
		if err != nil {
			return changes[:i], err
		}
	}
	return changes, n.wait(ctx)
}

func (n Namespaces) wait(ctx context.Context) error {
	start := n.Clock.Now()
	for {
		node, why := n.unseen(ctx)
		switch {
		case node == "":
			return nil
		case n.Clock.Now().Sub(start) >= nsTimeout:
			return &term.UserError{
				Code: "rollout.namespace_unseen",
				What: fmt.Sprintf("the namespaces are not as the spec says on %s after %s", node, nsTimeout),
				Why:  why,
				Fix:  fmt.Sprintf("the change is made; look at the frontend on %s, then run the command again", node),
			}
		}
		if err := n.Clock.Sleep(ctx, nsPollEvery); err != nil {
			return err
		}
	}
}

// unseen is the first frontend that does not list the namespaces as the spec says, and why;
// "" when every frontend does.
func (n Namespaces) unseen(ctx context.Context) (node, why string) {
	for _, node := range n.Frontends {
		have, err := n.Calls.Namespaces(ctx, node)
		if err != nil {
			return node, err.Error()
		}
		if changes := NamespaceChanges(n.Want, have); len(changes) > 0 {
			c := changes[0]
			if c.Action == "create" {
				return node, "it does not list " + c.Name
			}
			return node, fmt.Sprintf("it lists %s with retention %s, not %s", c.Name, hours(c.Was), hours(c.Retention))
		}
	}
	return "", ""
}

// hours is a retention as the spec usually writes it: "72h".
func hours(d time.Duration) string {
	if d%time.Hour == 0 {
		return fmt.Sprintf("%dh", d/time.Hour)
	}
	return d.String()
}

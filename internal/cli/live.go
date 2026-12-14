package cli

import (
	"context"
	"errors"
	"slices"

	"github.com/2SSK/tops/internal/cluster"
	"github.com/2SSK/tops/internal/datastore/postgres"
	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/plan"
	"github.com/2SSK/tops/internal/safety"
	"github.com/2SSK/tops/internal/term"
)

// liveCalls is what plan reads of the running cluster: its identity, and the clusters the
// spec's store holds.
type liveCalls interface {
	Identity(ctx context.Context) (cluster.Identity, error)
	Store(ctx context.Context) (postgres.Store, error)
}

// liveReader reads the running cluster through the frontends' tunnels, and store
// through the first node's.
type liveReader struct {
	env     *fleet.Env
	secrets fleet.Secrets
	c       *connected
	reader  *cluster.Reader
}

// Identity is the cluster's identity as the first frontend that answers reports it.
func (l liveReader) Identity(ctx context.Context) (cluster.Identity, error) {
	var errs []error
	for _, node := range frontendNames(l.env) {
		v, err := l.reader.Describe(ctx, node)
		if err == nil {
			return v.Identity, nil
		}
		errs = append(errs, err)
	}
	return cluster.Identity{}, errors.Join(errs...)
}

// Store is the store at the spec's address, as the first node reaches it.
func (l liveReader) Store(ctx context.Context) (postgres.Store, error) {
	return postgres.Read(ctx, storeConfig(l.env, l.secrets, l.c.nodes[0]))
}

// checkLive is the safety rules a change of the running cluster must pass (PRD "Safety"):
// no node's release changes, and, once tops has started a role anywhere, the immutables
// and the store's identity hold. A cluster whose identity cannot be read is not changed:
// rollback, which needs no plan, is how a broken apply is undone.
func checkLive(ctx context.Context, env *fleet.Env, nodes []plan.NodePlan, live liveCalls) ([]refusal, error) {
	running := map[string]string{}
	started := false
	for _, n := range nodes {
		running[n.Name] = n.Version.Live
		started = started || slices.ContainsFunc(n.Roles, func(r plan.RoleChange) bool { return r.Action != plan.Start })
	}
	rules := []error{safety.VersionChange(env.Cluster.Temporal.Version, running)}
	if started {
		id, err := live.Identity(ctx)
		if err != nil {
			return nil, &term.UserError{
				Code: "unhealthy.unreachable",
				What: "no frontend tells the identity of " + env.Cluster.Cluster,
				Why:  err.Error(),
				Fix:  "tops -e " + env.Name + " status shows which roles are down",
			}
		}
		store, err := live.Store(ctx)
		if err != nil {
			return nil, &term.UserError{
				Code: "unhealthy.unreachable",
				What: "cannot read the clusters " + env.Cluster.Persistence.Postgres.Host + " holds",
				Why:  err.Error(),
			}
		}
		rules = append(rules, safety.Immutable(env.Cluster, id), safety.StoreIdentity(id, store.Host, store.Clusters))
	}
	var refusals []refusal
	for _, err := range rules {
		if err != nil {
			refusals = append(refusals, toRefusal(err))
		}
	}
	return refusals, nil
}

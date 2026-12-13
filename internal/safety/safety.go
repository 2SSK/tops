// Package safety holds the refusals a change of a running cluster checks before it touches a
// node: pure functions of what the spec wants and what was read, each nil or
// a *term.UserError (exit 3). The rules of szies live in sizing (node too small, headroom
// DB budget), those of rings in gate (ring incomplete, last frontend, unknown member), and
// the confirmation's in cli (no TTY).
package safety

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/2SSK/tops/internal/cluster"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/term"
)

// Immutable refuses a spec that differs from the live cluster in what is fixed once it runs
// "Persistence identitiy": its name, its shard count, the kind of its persistence and
// visibility stores. A node's address is not here: the old one still in a ring is an
// unknown member (gate).
func Immutable(want *spec.Cluster, live cluster.Identity) error {
	kind := storeKind(want.Persistence)
	switch {
	case want.Cluster != live.ClusterName:
		return immutable(fmt.Sprintf("`cluster: %s`, the live cluster is %s, fixed forever", want.Cluster, live.ClusterName), "set `cluster: "+live.ClusterName+"`, or build a new cluster")
	case want.Shards != live.Shards:
		return immutable(fmt.Sprintf("`shards: %d`, the live cluster has %d, fixed forever", want.Shards, live.Shards), fmt.Sprintf("set `shards: %d`", live.Shards))
	case !strings.HasPrefix(live.PersistenceStore, kind):
		return immutable(fmt.Sprintf("persistence is %s, the live cluster's is %s, fixed forever", kind, live.PersistenceStore), "build a new cluster on the other store")
	case !strings.HasPrefix(live.VisibilityStore, kind):
		return immutable(fmt.Sprintf("visibility is %s, the live cluster's is %s, fixed forever", kind, live.VisibilityStore), "build a new cluster on the other store")
	}
	return nil
}

func immutable(why, fix string) error {
	return &term.UserError{
		Code: "refused.immutable",
		What: "not applying",
		Why:  why,
		Fix:  fix,
	}
}

// storeKind is the kind of store p names, as Temporal's store name start: postgres for
// postgres12 and postgres12_pgx.
func storeKind(p spec.Persistence) string {
	if p.Postgres != nil {
		return "postgres"
	}
	return ""
}

// StoreIdentity refuses a store at host that does not hold the live cluster: held is the
// cluster_metadata_info read there, each cluster's id by its name. Temporal pointed at
// another store with its schema would start a second, empty cluster of the same name.
func StoreIdentity(live cluster.Identity, host string, held map[string]string) error {
	id, ok := held[live.ClusterName]
	if ok && id == live.ClusterID {
		return nil
	}
	why := fmt.Sprintf("%s holds no cluster %s (%s)", host, live.ClusterName, short(live.ClusterID))
	if ok {
		why = fmt.Sprintf("%s holds another cluster %s (%s, the live one is %s)", host, live.ClusterName, short(id), short(live.ClusterID))
	}
	return &term.UserError{
		Code: "refused.store_identity",
		What: "not applying",
		Why:  why,
		Fix:  "point at the store that holds it",
	}
}

// short is an id as a person c ompares it: its first 4 characters.
func short(id string) string {
	if len(id) <= 4 {
		return id
	}
	return id[:4] + "\u2026"
}

// VersionChange refuses an apply that would change the Temporal version: want is the spec's,
// running each node's (none where nothing is installed yet). A version changes only through
// upgrade, which migrates the schema and goes one minor at a time.
func VersionChange(want string, running map[string]string) error {
	byVersion := map[string][]string{}
	for node, v := range running {
		if v != "" && v != want {
			byVersion[v] = append(byVersion[v], node)
		}
	}
	if len(byVersion) == 0 {
		return nil
	}
	var parts []string
	for _, v := range slices.Sorted(maps.Keys(byVersion)) {
		nodes := byVersion[v]
		slices.Sort(nodes)
		who := strings.Join(nodes, ", ") + " run"
		switch {
		case len(nodes) == len(running):
			who = "the nodes run"
		case len(nodes) == 1:
			who = nodes[0] + " runs"
		}
		parts = append(parts, who+" "+v)
	}
	return &term.UserError{
		Code: "refused.version_change",
		What: "not applying",
		Why:  fmt.Sprintf("the spec says %s; %s", want, strings.Join(parts, "; ")),
		Fix:  fmt.Sprintf("change versions with tops -e <env> upgrade %s, not apply", want),
	}
}

// without is what stops when the last instance of each role does.
var without = map[string]string{
	"frontend": "no client could reach the cluster",
	"history":  "no shard would have an owner",
	"matching": "no task would be handed to a worker",
	"worker":   "system workflows would stop",
}

// LastRoleInstance refuses to stop role on node when no other node runs it: active is the
// roles whose  units are active, by node. A role that is not active on node stops nothing.
func LastRoleInstance(role, node string, active map[string][]string) error {
	if !slices.Contains(active[node], role) {
		return nil
	}
	for other, roles := range active {
		if other != node && slices.Contains(roles, role) {
			return nil
		}
	}
	return &term.UserError{
		Code: "refused.last_role_instance",
		What: fmt.Sprintf("not stopping %s on %s", role, node),
		Why:  fmt.Sprintf("it is the only %s; %s", role, without[role]),
		Fix:  "add " + role + " to another node first",
	}
}

// ForceWithYes refuses --force with -y: --force asks for the node's name, which only a
// person can type.
func ForceWithYes(force, yes bool) error {
	if !force || !yes {
		return nil
	}
	return &term.UserError{
		Code: "refused.force_with_yes",
		What: "--force needs a person",
		Why:  "-y cannot answer the node-name question",
		Fix:  "drop -y",
	}
}

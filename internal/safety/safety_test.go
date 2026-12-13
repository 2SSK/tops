package safety

import (
	"errors"
	"testing"

	"github.com/2SSK/tops/internal/cluster"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/term"
)

// live is the lab's cluster as DescribeCluster reports it.
var live = cluster.Identity{ClusterName: "tops-e2e", ClusterID: "6b0e2f1a-9c1e", Shards: 512, PersistenceStore: "postgres12", VisibilityStore: "postgres12", ServerVersion: "1.31.3"}

// check wants err to be nil when want is, else exactly want, exit 3.
func check(t *testing.T, err error, want *term.UserError) {
	t.Helper()
	if want == nil {
		if err != nil {
			t.Errorf("err = %v, want none", err)
		}
		return
	}
	var ue *term.UserError
	if !errors.As(err, &ue) || *ue != *want || term.ExitCode(err) != 3 {
		t.Errorf("err = %#v\nwant  %#v (exit 3)", err, want)
	}
}

func lab() *spec.Cluster {
	return &spec.Cluster{Cluster: "tops-e2e", Shards: 512, Persistence: spec.Persistence{Postgres: &spec.Postgres{Host: "10.80.0.20", Port: 5432}}}
}

// TestImmutable: the spec as the live cluster is passes, whichever postgres plugin it runs;
// each immutable that differs is refused, the first in the order name, shards, persistence,
// visibility, with the value to set back.
func TestImmutable(t *testing.T) {
	pgx := live
	pgx.PersistenceStore, pgx.VisibilityStore = "postgres12_pgx", "postgres12_pgx"
	mysql, mysqlVisibility := live, live
	mysql.PersistenceStore, mysqlVisibility.VisibilityStore = "mysql8", "mysql8"
	for _, tc := range []struct {
		name string
		edit func(*spec.Cluster)
		live cluster.Identity
		want *term.UserError
	}{
		{"as live", func(*spec.Cluster) {}, live, nil},
		{"pgx plugin", func(*spec.Cluster) {}, pgx, nil},
		{"cluster", func(c *spec.Cluster) { c.Cluster = "other" }, live, &term.UserError{Code: "refused.immutable", What: "not applying", Why: "`cluster: other`, the live cluster is tops-e2e, fixed forever", Fix: "set `cluster: tops-e2e`, or build a new cluster"}},
		{"shards", func(c *spec.Cluster) { c.Shards = 1024 }, live, &term.UserError{Code: "refused.immutable", What: "not applying", Why: "`shards: 1024`, the live cluster has 512, fixed forever", Fix: "set `shards: 512`"}},
		{"shards one less", func(c *spec.Cluster) { c.Shards = 511 }, live, &term.UserError{Code: "refused.immutable", What: "not applying", Why: "`shards: 511`, the live cluster has 512, fixed forever", Fix: "set `shards: 512`"}},
		{"name before shards", func(c *spec.Cluster) { c.Cluster, c.Shards = "other", 1024 }, live, &term.UserError{Code: "refused.immutable", What: "not applying", Why: "`cluster: other`, the live cluster is tops-e2e, fixed forever", Fix: "set `cluster: tops-e2e`, or build a new cluster"}},
		{"persistence", func(*spec.Cluster) {}, mysql, &term.UserError{Code: "refused.immutable", What: "not applying", Why: "persistence is postgres, the live cluster's is mysql8, fixed forever", Fix: "build a new cluster on the other store"}},
		{"visibility", func(*spec.Cluster) {}, mysqlVisibility, &term.UserError{Code: "refused.immutable", What: "not applying", Why: "visibility is postgres, the live cluster's is mysql8, fixed forever", Fix: "build a new cluster on the other store"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := lab()
			tc.edit(want)
			check(t, Immutable(want, tc.live), tc.want)
		})
	}
}

// TestStoreIdentity: a store that holds the live cluster, by name and id, passes, also next
// to others; one without it, or with another cluster of the same name, is refused.
func TestStoreIdentity(t *testing.T) {
	for _, tc := range []struct {
		name string
		held map[string]string
		want *term.UserError
	}{
		{"holds it", map[string]string{"tops-e2e": "6b0e2f1a-9c1e"}, nil},
		{"holds it and another", map[string]string{"other": "aaaa-bbbb", "tops-e2e": "6b0e2f1a-9c1e"}, nil},
		{"empty", map[string]string{}, &term.UserError{Code: "refused.store_identity", What: "not applying", Why: "10.80.0.21 holds no cluster tops-e2e (6b0e…)", Fix: "point at the store that holds it"}},
		{"another", map[string]string{"other": "aaaa-bbbb"}, &term.UserError{Code: "refused.store_identity", What: "not applying", Why: "10.80.0.21 holds no cluster tops-e2e (6b0e…)", Fix: "point at the store that holds it"}},
		{"same name, another id", map[string]string{"tops-e2e": "c0ffee00-1111"}, &term.UserError{Code: "refused.store_identity", What: "not applying", Why: "10.80.0.21 holds another cluster tops-e2e (c0ff…, the live one is 6b0e…)", Fix: "point at the store that holds it"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, StoreIdentity(live, "10.80.0.21", tc.held), tc.want)
		})
	}
}

// TestShort: an id is cut to 4 characters, unless it is not longer.
func TestShort(t *testing.T) {
	for in, want := range map[string]string{"6b0e2f1a": "6b0e…", "6b0e": "6b0e", "6b0": "6b0", "": ""} {
		if got := short(in); got != want {
			t.Errorf("short(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestVersionChange: nodes on the spec's version, or with nothing installed, pass; any node
// on another version is refused, each version with its nodes, sorted.
func TestVersionChange(t *testing.T) {
	fix := "change versions with tops -e <env> upgrade 1.31.3, not apply"
	for _, tc := range []struct {
		name    string
		running map[string]string
		want    *term.UserError
	}{
		{"same", map[string]string{"vps-01": "1.31.3", "vps-02": "1.31.3"}, nil},
		{"nothing installed", map[string]string{"vps-01": "1.31.3", "vps-04": ""}, nil},
		{"no nodes", map[string]string{}, nil},
		{"all older", map[string]string{"vps-01": "1.30.7", "vps-02": "1.30.7", "vps-03": "1.30.7"}, &term.UserError{Code: "refused.version_change", What: "not applying", Why: "the spec says 1.31.3; the nodes run 1.30.7", Fix: fix}},
		{"one", map[string]string{"vps-01": "1.31.3", "vps-02": "1.30.7", "vps-03": "1.31.3"}, &term.UserError{Code: "refused.version_change", What: "not applying", Why: "the spec says 1.31.3; vps-02 runs 1.30.7", Fix: fix}},
		{"two, two versions", map[string]string{"vps-01": "1.31.3", "vps-02": "1.30.7", "vps-03": "1.30.7", "vps-04": "1.31.4"},
			&term.UserError{Code: "refused.version_change", What: "not applying", Why: "the spec says 1.31.3; vps-02, vps-03 run 1.30.7; vps-04 runs 1.31.4", Fix: fix}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, VersionChange("1.31.3", tc.running), tc.want)
		})
	}
}

// TestLastRoleInstance: a role another node still runs may stop, and one not active on the
// node stops nothing; the only instance is refused, saying what would stop with it.
func TestLastRoleInstance(t *testing.T) {
	active := map[string][]string{
		"vps-01": {"frontend", "history", "matching", "worker"},
		"vps-02": {"frontend", "history", "matching"},
		"vps-03": {"frontend"},
	}
	for _, tc := range []struct {
		role, node string
		want       *term.UserError
	}{
		{"frontend", "vps-03", nil},
		{"history", "vps-02", nil},
		{"worker", "vps-02", nil},
		{"worker", "vps-01", &term.UserError{Code: "refused.last_role_instance", What: "not stopping worker on vps-01", Why: "it is the only worker; system workflows would stop", Fix: "add worker to another node first"}},
	} {
		t.Run(tc.role+" on "+tc.node, func(t *testing.T) {
			check(t, LastRoleInstance(tc.role, tc.node, active), tc.want)
		})
	}
	alone := map[string][]string{"vps-01": {"frontend", "history", "matching"}}
	for role, why := range map[string]string{
		"frontend": "it is the only frontend; no client could reach the cluster",
		"history":  "it is the only history; no shard would have an owner",
		"matching": "it is the only matching; no task would be handed to a worker",
	} {
		var ue *term.UserError
		if err := LastRoleInstance(role, "vps-01", alone); !errors.As(err, &ue) || ue.Why != why {
			t.Errorf("%s alone: %v, want why %q", role, err, why)
		}
	}
}

// TestForceWithYes: either alone passes; both are refused.
func TestForceWithYes(t *testing.T) {
	for _, tc := range []struct {
		force, yes bool
		want       *term.UserError
	}{
		{false, false, nil},
		{true, false, nil},
		{false, true, nil},
		{true, true, &term.UserError{Code: "refused.force_with_yes", What: "--force needs a person", Why: "-y cannot answer the node-name question", Fix: "drop -y"}},
	} {
		check(t, ForceWithYes(tc.force, tc.yes), tc.want)
	}
}

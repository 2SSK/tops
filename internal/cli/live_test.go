package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/2SSK/tops/internal/cluster"
	"github.com/2SSK/tops/internal/datastore/postgres"
	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
)

const labClusterID = "bcc386f8-0d1e-4c3a-9b52-6f0e2a7d1c44"

// fakeLive is a running cluster and its store, as plan reads them.
type fakeLive struct {
	id       cluster.Identity
	idErr    error
	store    postgres.Store
	storeErr error
	asked    int
}

func (f *fakeLive) Identity(context.Context) (cluster.Identity, error) {
	f.asked++
	return f.id, f.idErr
}

func (f *fakeLive) Store(context.Context) (postgres.Store, error) {
	f.asked++
	return f.store, f.storeErr
}

// labLive is the lab as bootstrap left it: the spec's cluster, its store holding it.
func labLive() *fakeLive {
	return &fakeLive{
		id:    cluster.Identity{ClusterName: "tops-e2e", ClusterID: labClusterID, Shards: 512, PersistenceStore: "postgres12", VisibilityStore: "postgres12", ServerVersion: "1.31.3"},
		store: postgres.Store{Host: "10.80.0.20", Clusters: map[string]string{"tops-e2e": labClusterID}},
	}
}

// livePlan plans the lab as tops applied it, against live.
func livePlan(t *testing.T, answer func(int, wire.FactsArgs) wire.Facts, live liveCalls) (*planDocument, error) {
	t.Helper()
	env, sized := sizedLab(t, labHellos, limitsOf(vpsPG, nil))
	if answer == nil {
		answer = applied(env)
	}
	return planEnv(t.Context(), env, sized, labSecrets, &fakeNodes{answer: answer}, live)
}

// TestPlanLiveHolds: the running cluster is the spec's and its store holds it: nothing
// refused, nothing to do.
func TestPlanLiveHolds(t *testing.T) {
	live := labLive()
	d, err := livePlan(t, nil, live)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Refusals) != 0 || live.asked != 2 || d.exit() != nil {
		t.Errorf("refusals = %+v, asked %d", d.Refusals, live.asked)
	}
}

// TestPlanLiveNotStarted: on nodes where tops started no role yet there is no cluster to
// compare with: plan does not ask.
func TestPlanLiveNotStarted(t *testing.T) {
	live := &fakeLive{idErr: errors.New("no frontend")}
	d, err := livePlan(t, bare, live)
	if err != nil || live.asked != 0 || len(d.Refusals) != 0 {
		t.Errorf("err = %v, asked %d, refusals %+v", err, live.asked, d.Refusals)
	}
}

// TestPlanLiveRefusals: each rule that fails is a refusal on the page and in --json, and
// plan exits 3.
func TestPlanLiveRefusals(t *testing.T) {
	tests := []struct {
		name   string
		live   func(*fakeLive)
		answer func(env func(int, wire.FactsArgs) wire.Facts) func(int, wire.FactsArgs) wire.Facts
		want   refusal
	}{
		{
			name: "shards",
			live: func(f *fakeLive) { f.id.Shards = 1024 },
			want: refusal{Code: "refused.immutable", What: "not applying", Why: "`shards: 512`, the live cluster has 1024, fixed forever", Fix: "set `shards: 1024`"},
		},
		{
			name: "another store",
			live: func(f *fakeLive) {
				f.store.Clusters = map[string]string{"tops-e2e": "77aa0000-0000-4000-8000-000000000000"}
			},
			want: refusal{Code: "refused.store_identity", What: "not applying", Why: "10.80.0.20 holds another cluster tops-e2e (77aa…, the live one is bcc3…)", Fix: "point at the store that holds it"},
		},
		{
			name: "an empty store",
			live: func(f *fakeLive) { f.store.Clusters = nil },
			want: refusal{Code: "refused.store_identity", What: "not applying", Why: "10.80.0.20 holds no cluster tops-e2e (bcc3…)", Fix: "point at the store that holds it"},
		},
		{
			name: "a node on another release",
			answer: func(applied func(int, wire.FactsArgs) wire.Facts) func(int, wire.FactsArgs) wire.Facts {
				return func(i int, args wire.FactsArgs) wire.Facts {
					f := applied(i, args)
					f.Current = "/opt/temporal/releases/1.31.3"
					if i == 1 {
						f.Current = "/opt/temporal/releases/1.31.2"
					}
					return f
				}
			},
			want: refusal{Code: "refused.version_change", What: "not applying", Why: "the spec says 1.31.3; vps-02 runs 1.31.2", Fix: "change versions with tops -e <env> upgrade 1.31.3, not apply"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			live := labLive()
			if tt.live != nil {
				tt.live(live)
			}
			var answer func(int, wire.FactsArgs) wire.Facts
			if tt.answer != nil {
				answer = tt.answer(applied(labEnv(t)))
			}
			d, err := livePlan(t, answer, live)
			if err != nil {
				t.Fatal(err)
			}
			if len(d.Refusals) != 1 || d.Refusals[0] != tt.want {
				t.Errorf("refusals = %+v\nwant       %+v", d.Refusals, tt.want)
			}
			if got := term.ExitCode(d.exit()); got != 3 {
				t.Errorf("exit = %d, want 3", got)
			}
			contains(t, planPage(d, term.Style{}), tt.want.Why, "\napply refuses until the refusals above are fixed\n")
		})
	}
}

// TestPlanLiveUnreadable: a cluster tops started whose identity or store cannot be read is
// not planned: unhealthy.unreachable, exit 5.
func TestPlanLiveUnreadable(t *testing.T) {
	for name, live := range map[string]*fakeLive{
		"no frontend answers": {idErr: errors.New("describe the cluster through vps-01: connection refused")},
		"the store":           {store: postgres.Store{}, storeErr: errors.New("cannot reach 10.80.0.20:5432")},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := livePlan(t, nil, live)
			var ue *term.UserError
			if !errors.As(err, &ue) || ue.Code != "unhealthy.unreachable" || term.ExitCode(err) != 5 || !strings.Contains(ue.Why, "10.80.0.20:5432") && !strings.Contains(ue.Why, "connection refused") {
				t.Errorf("err = %v", err)
			}
		})
	}
}

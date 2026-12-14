package cli

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/2SSK/tops/internal/datastore/postgres"
	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
)

// bootHellos is the lab's nodes as hello finds them before a bootstrap: Ubuntu 24.04, clocks
// synchronized, only sshd listening; vps-03 is arm64.
func bootHellos() []wire.Hello {
	hellos := slices.Clone(labHellos)
	for i := range hellos {
		hellos[i].OS, hellos[i].ClockSynced, hellos[i].Arch = "ubuntu 24.04", true, "amd64"
		hellos[i].Listeners = []wire.Listener{{Port: 22, Address: "0.0.0.0", Process: "sshd"}}
	}
	hellos[2].Arch = "arm64"
	return hellos
}

// emptyStore is VPSLAB's PostgreSQL before any bootstrap: no database, a user that may create
// them.
var emptyStore = postgres.Store{Host: "10.80.0.20", User: "temporal", CanCreate: true, Owners: map[string]string{}}

// planLab plans a bootstrap of the lab from hellos and store, with facts from answer.
func planLab(t *testing.T, hellos []wire.Hello, store postgres.Store, ff *fakeNodes) *bootstrapPlan {
	t.Helper()
	env, sized := sizedLab(t, hellos, limitsOf(vpsPG, nil))
	p, err := planBootstrap(t.Context(), env, sized, hellos, store, labSecrets, ff)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestBootstrapPlanFresh: fresh nodes and an empty store: no refusal, no resume; each node
// planned from its facts, and the run gets each node's arch, files and facts.
func TestBootstrapPlanFresh(t *testing.T) {
	ff := &fakeNodes{answer: bare}
	p := planLab(t, bootHellos(), emptyStore, ff)
	if p.resume || len(p.refusals) != 0 || len(p.warnings) != 0 || p.refused() != nil {
		t.Fatalf("resume %v, refusals %+v, warnings %q", p.resume, p.refusals, p.warnings)
	}
	checkRun(t, p, ff)
	if p.run[0].Arch != "amd64" || p.run[2].Arch != "arm64" {
		t.Errorf("arches %s, %s", p.run[0].Arch, p.run[2].Arch)
	}
	if q := p.question(); q != "bootstrap lab (tops-e2e: vps-01, vps-02, vps-03)?" {
		t.Errorf("question %q", q)
	}
}

// checkRun checks that each node of p was planned in spec order, with every file it gets,
// and that the run gets those files and the facts read for them.
func checkRun(t *testing.T, p *bootstrapPlan, ff *fakeNodes) {
	t.Helper()
	for i, want := range []int{18, 18, 10} {
		r := p.run[i]
		if r.Name != p.env.Cluster.Nodes[i].Name || len(r.Files) != want || len(r.Facts.Files) != want || len(ff.asked[i].Want) != want {
			t.Errorf("node %d: %s with %d files, %d facts", i, r.Name, len(r.Files), len(r.Facts.Files))
		}
		if !p.nodes[i].Changes() || len(p.nodes[i].Validated.Checks) != 0 {
			t.Errorf("%s's plan: %+v", r.Name, p.nodes[i])
		}
	}
}

// TestBootstrapPageFresh: the page says what bootstrap found, then each node as plan shows
// it, but not as unvalidated: bootstrap validates after it stages. Then the databases it
// creates and the namespaces it ensures. Never the password.
func TestBootstrapPageFresh(t *testing.T) {
	page := bootstrapPage(planLab(t, bootHellos(), emptyStore, &fakeNodes{answer: bare}), term.Style{Unicode: true})
	contains(t, page,
		"lab (tops-e2e)  bootstrap 3 nodes · temporal-server 1.31.3 · a new cluster\n",
		"\nvps-03\n  shared\n    + /etc/systemd/system/temporal@.service",
		"    + starts matching\n",
		"\ndatastore 10.80.0.20\n  + temporal             created, schema set up\n  + temporal_visibility  created, schema set up\n",
		"\nnamespaces, once every role is back\n  + default              retention 72h, unless it exists\n  + drills               retention 24h, unless it exists\n",
	)
	for _, no := range []string{"not validated", labPassword, "apply with"} {
		if strings.Contains(page, no) {
			t.Errorf("the page shows %q", no)
		}
	}
}

// TestBootstrapPlanResume: a store that holds this cluster resumes: the nodes' own units and
// temporal's sockets on their ports are no refusal, and the page says so.
func TestBootstrapPlanResume(t *testing.T) {
	hellos := bootHellos()
	for i := range hellos {
		hellos[i].Listeners = append(hellos[i].Listeners, wire.Listener{Port: 7233, Address: "10.80.0.11", User: "temporal"})
	}
	running := func(i int, args wire.FactsArgs) wire.Facts {
		f := bare(i, args)
		f.Units = map[string]wire.UnitState{"temporal@frontend.service": {Active: "active", Enabled: true}}
		return f
	}
	store := emptyStore
	store.Owners, store.Clusters = map[string]string{postgres.Persistence: "temporal", postgres.Visibility: "temporal"}, map[string]string{"tops-e2e": "bcc3"}
	p := planLab(t, hellos, store, &fakeNodes{answer: running})
	if !p.resume || len(p.refusals) != 0 {
		t.Fatalf("resume %v, refusals %+v", p.resume, p.refusals)
	}
	if p.run[1].Facts.Units["temporal@frontend.service"].Active != "active" {
		t.Error("the run does not get the facts' units")
	}
	contains(t, bootstrapPage(p, term.Style{}),
		" · temporal-server 1.31.3 · resuming: 10.80.0.20 holds tops-e2e\n",
		"\n  -    temporal             exists: schema set up or migrated\n",
	)
}

// TestBootstrapPlanStoreRefused: a store bootstrap must not touch refuses before any node
// is read or planned; the page says only that, and the exit is 3.
func TestBootstrapPlanStoreRefused(t *testing.T) {
	store := emptyStore
	store.Clusters = map[string]string{"prod": "0d0d"}
	ff := &fakeNodes{answer: bare}
	p := planLab(t, bootHellos(), store, ff)
	if len(p.refusals) != 1 || p.refusals[0].Code != "refused.datastore_in_use" || len(p.nodes) != 0 || len(ff.asked) != 0 {
		t.Fatalf("refusals %+v, %d nodes, asked %d", p.refusals, len(p.nodes), len(ff.asked))
	}
	page := bootstrapPage(p, term.Style{Unicode: true})
	contains(t, page, "\n✗ not bootstrapping: 10.80.0.20 holds cluster prod\n", "\nbootstrap refuses until the refusals above are fixed\n")
	if strings.Contains(page, "datastore 10.80.0.20") {
		t.Error("a refused plan shows what it would do")
	}
	var reported *term.Reported
	if err := p.refused(); !errors.As(err, &reported) || term.ExitCode(err) != 3 {
		t.Errorf("refused = %v", err)
	}
}

// TestBootstrapPlanNodesRefused: every node's refusal shows, in spec order, and every node
// is still planned; a clock that is not synchronized is a warning.
func TestBootstrapPlanNodesRefused(t *testing.T) {
	hellos := bootHellos()
	hellos[0].ClockSynced = false
	hellos[1].OS = "debian 12"
	hellos[2].Listeners = append(hellos[2].Listeners, wire.Listener{Port: 7233, Address: "0.0.0.0", Process: "nginx"})
	p := planLab(t, hellos, emptyStore, &fakeNodes{answer: bare})
	codes := []string{}
	for _, r := range p.refusals {
		codes = append(codes, r.Code+" "+r.What)
	}
	if want := []string{"refused.unsupported_os not bootstrapping on vps-02", "refused.ports_in_use not bootstrapping on vps-03"}; !slices.Equal(codes, want) {
		t.Errorf("refusals %q, want %q", codes, want)
	}
	if len(p.nodes) != 3 || len(p.warnings) != 1 || !strings.Contains(p.warnings[0], "vps-01 is not synchronized") {
		t.Errorf("%d nodes, warnings %q", len(p.nodes), p.warnings)
	}
	contains(t, bootstrapPage(p, term.Style{Unicode: true}), "\n! the clock on vps-01 is not synchronized", "7233 is used by nginx")
}

// TestBootstrapPlanTooSmall: a node the sizes refuse is a refusal before any node is read,
// together with the store's.
func TestBootstrapPlanTooSmall(t *testing.T) {
	hellos := bootHellos()
	hellos[2] = hello(200, 1)
	store := emptyStore
	store.Owners = map[string]string{postgres.Persistence: "postgres"}
	ff := &fakeNodes{answer: bare}
	p := planLab(t, hellos, store, ff)
	codes := []string{}
	for _, r := range p.refusals {
		codes = append(codes, r.Code)
	}
	if len(codes) < 2 || codes[0] != "refused.node_too_small" || codes[len(codes)-1] != "refused.datastore_access" || len(ff.asked) != 0 {
		t.Errorf("refusals %q, asked %d", codes, len(ff.asked))
	}
}

// TestBootstrapPlanFails: limits that cannot be read are the store unreachable (exit 5);
// facts that cannot be read are that error.
func TestBootstrapPlanFails(t *testing.T) {
	env, sized := sizedLab(t, bootHellos(), limitsOf(vpsPG, errors.New("connection refused")))
	_, err := planBootstrap(t.Context(), env, sized, bootHellos(), emptyStore, labSecrets, &fakeNodes{answer: bare})
	if code(err) != "unhealthy.unreachable" || term.ExitCode(err) != 5 {
		t.Errorf("limits: %v", err)
	}
	down := errors.New("helper.failed")
	env, sized = sizedLab(t, bootHellos(), limitsOf(vpsPG, nil))
	if _, err := planBootstrap(t.Context(), env, sized, bootHellos(), emptyStore, labSecrets, &fakeNodes{answer: bare, err: down}); !errors.Is(err, down) {
		t.Errorf("facts: %v", err)
	}
}

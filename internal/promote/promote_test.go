package promote

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/2SSK/tops/internal/catalog"
	"github.com/2SSK/tops/internal/fleet"
	"github.com/2SSK/tops/internal/term"
)

// fixture is a copy of the fleet fixture: lab, and staging, which has neither the drills
// namespace nor an overrides.yaml. files replaces or adds files in it; "" removes one.
func fixture(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	err := filepath.WalkDir("../fleet/testdata/fleet", func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path) //nolint:gosec // the test's own fixture
		if err != nil {
			return err
		}
		dst := filepath.Join(root, strings.TrimPrefix(path, "../fleet/testdata/fleet/"))
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return err
		}
		return os.WriteFile(dst, data, 0o600) //nolint:gosec // under the test's own directory
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		path := filepath.Join(root, name)
		if content == "" {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// planAll is the promotion of every group of lab into staging.
func planAll(t *testing.T, root string) (*Promotion, error) {
	t.Helper()
	from, to := envs(t, root)
	return Plan(from, to, nil, false)
}

func envs(t *testing.T, root string) (*fleet.Env, *fleet.Env) {
	t.Helper()
	from, err := fleet.Load(root, "lab")
	if err != nil {
		t.Fatal(err)
	}
	to, err := fleet.Load(root, "staging")
	if err != nil {
		t.Fatal(err)
	}
	return from, to
}

// after is each file of p as Write would leave it, by name.
func after(p *Promotion) map[string]string {
	out := map[string]string{}
	for _, f := range p.Files {
		out[f.File] = string(f.after)
	}
	return out
}

const (
	stagingCluster  = "environments/staging/cluster.yaml"
	stagingSettings = "environments/staging/overrides.yaml"
	labCluster      = "environments/lab/cluster.yaml"
)

// stagingYAML is staging's cluster.yaml as an operator keeps it: comments, blank lines, a
// namespace lab does not have, another retention, a log level.
const stagingYAML = `# staging: promoted from lab
cluster: tops-e2e-staging
temporal:
  version: 1.31.3 # upgrade changes this
  cli: 1.8.0
  logLevel: warn

shards: 512
persistence:
  postgres:
    host: 10.81.0.20
    user: temporal
ssh:
  user: deploy
  key: keys/id_ed25519

# Namespaces tops ensures.
namespaces:
  - { name: default, retention: "168h" } # a week here
  - { name: legacy, retention: 24h }

nodes:
  - name: stg-01
    address: 10.81.0.11
    roles: [frontend, history, matching, worker]
  - name: stg-02
    address: 10.81.0.12
    roles: [frontend, history, matching, worker]
`

// TestPlanFixture: lab into the fixture's staging adds the drills namespace after default,
// and creates overrides.yaml with lab's key, as lab's file spells it.
func TestPlanFixture(t *testing.T) {
	p, err := planAll(t, fixture(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		stagingCluster: strings.Replace(readFixture(t, stagingCluster), "  - { name: default, retention: 72h }\n",
			"  - { name: default, retention: 72h }\n  - { name: drills, retention: 24h }\n", 1),
		stagingSettings: "frontend.namespaceRPS:\n  - value: 400\n    constraints: { namespace: drills }\n  - value: 2400\n",
	}
	if got := after(p); !reflect.DeepEqual(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	edits := [][]Edit{
		{{Path: "namespaces.drills", Action: Add, Now: "24h"}},
		{{Path: "frontend.namespaceRPS", Action: Add}},
	}
	if p.Version != nil || len(p.Skipped) != 0 || len(p.Files) != 2 || !reflect.DeepEqual(p.Files[0].Edits, edits[0]) || !reflect.DeepEqual(p.Files[1].Edits, edits[1]) {
		t.Errorf("promotion %+v", p)
	}
}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("../fleet/testdata/fleet", name)) //nolint:gosec // the test's own fixture
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestPlanInPlace: each value changes on its own line, and every other line, comments and
// blank lines included, stays: scalars and a retention set in place, a namespace removed,
// one added after the last.
func TestPlanInPlace(t *testing.T) {
	p, err := planAll(t, fixture(t, map[string]string{stagingCluster: stagingYAML}))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.NewReplacer(
		"  cli: 1.8.0\n", "  cli: 1.9.1\n",
		"  logLevel: warn\n", "  logLevel: info\n",
		`retention: "168h" } # a week here`, "retention: 72h } # a week here",
		"  - { name: legacy, retention: 24h }\n", "  - { name: drills, retention: 24h }\n",
	).Replace(stagingYAML)
	if got := after(p)[stagingCluster]; got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	edits := []Edit{
		{Path: "namespaces.default", Action: Change, Was: "168h", Now: "72h"},
		{Path: "namespaces.legacy", Action: Remove, Was: "24h"},
		{Path: "temporal.cli", Action: Change, Was: "1.8.0", Now: "1.9.1"},
		{Path: "temporal.logLevel", Action: Change, Was: "warn", Now: "info"},
		{Path: "namespaces.drills", Action: Add, Now: "24h"},
	}
	if got := p.Files[0].Edits; !sameEdits(got, edits) {
		t.Errorf("edits %+v\nwant  %+v", got, edits)
	}
}

// sameEdits compares edits in any order: they come in the diff's order of paths.
func sameEdits(got, want []Edit) bool {
	if len(got) != len(want) {
		return false
	}
	for _, w := range want {
		found := false
		for _, g := range got {
			found = found || g == w
		}
		if !found {
			return false
		}
	}
	return true
}

// TestPlanAdds: a key added under temporal:, after what it has; namespaces added to an
// empty list, to a key with none, and as a new key at the end.
func TestPlanAdds(t *testing.T) {
	lab := strings.Replace(readFixture(t, labCluster), "  logLevel: info\n", "  logLevel: debug\n", 1)
	base := readFixture(t, stagingCluster)
	for name, tt := range map[string]struct{ staging, want string }{
		"empty list": {
			strings.Replace(base, "namespaces:\n  - { name: default, retention: 72h }\n", "namespaces: []\n", 1),
			strings.Replace(base, "  - { name: default, retention: 72h }\n", "  - { name: default, retention: 72h }\n  - { name: drills, retention: 24h }\n", 1),
		},
		"no list": {
			strings.Replace(base, "namespaces:\n  - { name: default, retention: 72h }\n", "namespaces:\n", 1),
			strings.Replace(base, "  - { name: default, retention: 72h }\n", "  - { name: default, retention: 72h }\n  - { name: drills, retention: 24h }\n", 1),
		},
		"no key": {
			strings.Replace(base, "namespaces:\n  - { name: default, retention: 72h }\n", "", 1),
			strings.Replace(base, "namespaces:\n  - { name: default, retention: 72h }\n", "", 1) +
				"namespaces:\n  - { name: default, retention: 72h }\n  - { name: drills, retention: 24h }\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := planAll(t, fixture(t, map[string]string{labCluster: lab, stagingCluster: tt.staging}))
			if err != nil {
				t.Fatal(err)
			}
			want := strings.Replace(tt.want, "  cli: 1.9.1\n", "  cli: 1.9.1\n  logLevel: debug\n", 1)
			if got := after(p)[stagingCluster]; got != want {
				t.Errorf("got\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// TestPlanOverrides: a key both set is replaced by lab's lines, one only staging sets is
// removed, one only lab sets is added after the last; comments between keys stay.
func TestPlanOverrides(t *testing.T) {
	lab := "# lab's proven values\nfrontend.namespaceRPS:\n  - value: 2400\nhistory.cacheTTL:\n  - value: 10m\n"
	staging := "frontend.namespaceRPS: # staging's\n  - value: 400\n\n# remove when promoted\nmatching.numTaskqueueReadPartitions:\n  - value: 8\n"
	root := fixture(t, map[string]string{"environments/lab/overrides.yaml": lab, stagingSettings: staging})
	p, err := planAll(t, root)
	if err != nil {
		t.Fatal(err)
	}
	want := "frontend.namespaceRPS:\n  - value: 2400\n\n# remove when promoted\nhistory.cacheTTL:\n  - value: 10m\n"
	if got := after(p)[stagingSettings]; got != want {
		t.Errorf("got\n%q\nwant\n%q", got, want)
	}
	// An empty {} file takes the keys in its place.
	root = fixture(t, map[string]string{stagingSettings: "# none yet\n{}\n"})
	if p, err = planAll(t, root); err != nil {
		t.Fatal(err)
	}
	if got := after(p)[stagingSettings]; got != "# none yet\nfrontend.namespaceRPS:\n  - value: 400\n    constraints: { namespace: drills }\n  - value: 2400\n" {
		t.Errorf("{}: %q", got)
	}
	// Removing every key leaves an empty file: it sets nothing.
	root = fixture(t, map[string]string{"environments/lab/overrides.yaml": "", stagingSettings: "history.cacheTTL:\n  - value: 10m\n"})
	if p, err = planAll(t, root); err != nil {
		t.Fatal(err)
	}
	if got, ok := after(p)[stagingSettings]; !ok || got != "" {
		t.Errorf("all removed: %q, %v", got, ok)
	}
}

// TestPlanOnly: --only limits the promotion to its groups; temporal.version is shown, never
// written, with versions.
func TestPlanOnly(t *testing.T) {
	staging := strings.Replace(stagingYAML, "version: 1.31.3", "version: 1.31.1", 1)
	root := fixture(t, map[string]string{stagingCluster: staging})
	from, to := envs(t, root)
	p, err := Plan(from, to, []string{"versions"}, false)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(staging, "  cli: 1.8.0\n", "  cli: 1.9.1\n", 1)
	if len(p.Files) != 1 || after(p)[stagingCluster] != want || !reflect.DeepEqual(p.Version, &Version{From: "1.31.3", To: "1.31.1"}) {
		t.Errorf("versions: %+v\n%s", p, after(p)[stagingCluster])
	}
	if p, err = Plan(from, to, []string{"settings"}, false); err != nil {
		t.Fatal(err)
	}
	if len(p.Files) != 2 || p.Version != nil || len(p.Files[0].Edits) != 1 || p.Files[0].Edits[0].Path != "temporal.logLevel" {
		t.Errorf("settings: %+v", p)
	}
}

// TestPlanUnknownSetting: a setting the catalog of staging's minor does not know refuses the
// promotion; with --partial it is left out, and the rest promoted.
func TestPlanUnknownSetting(t *testing.T) {
	from, to := envs(t, fixture(t, nil))
	d, err := fleet.Diff(from, to)
	if err != nil {
		t.Fatal(err)
	}
	planned := func(partial bool) (*Promotion, error) {
		pl, err := newPlanner(from, to)
		if err != nil {
			t.Fatal(err)
		}
		pl.toCat = &catalog.Catalog{Temporal: "1.30"} // knows no setting
		return pl.plan(d.Promotable, partial)
	}
	_, err = planned(false)
	var ue *term.UserError
	if !errors.As(err, &ue) || ue.Code != "refused.unknown_setting" || !strings.Contains(ue.What, "frontend.namespaceRPS") {
		t.Errorf("refusal %v", err)
	}
	p, err := planned(true)
	if err != nil || !reflect.DeepEqual(p.Skipped, []string{"frontend.namespaceRPS"}) || len(p.Files) != 1 || p.Files[0].File != stagingCluster {
		t.Errorf("partial: %+v, %v", p, err)
	}
}

// TestPlanNothing: an environment into itself changes nothing.
func TestPlanNothing(t *testing.T) {
	root := fixture(t, nil)
	from, _ := envs(t, root)
	p, err := Plan(from, from, nil, false)
	if err != nil || len(p.Files) != 0 || p.Version != nil {
		t.Errorf("%+v, %v", p, err)
	}
}

// TestPlanFlow: a flow list of namespaces with items, and a flow temporal: that would get a
// key, are not edited in place; a flow temporal: whose keys are only set is.
func TestPlanFlow(t *testing.T) {
	base := readFixture(t, stagingCluster)
	debug := strings.Replace(readFixture(t, labCluster), "  logLevel: info\n", "  logLevel: debug\n", 1)
	flowTemporal := strings.Replace(base, "temporal:\n  version: 1.31.3\n  cli: 1.9.1\n", "temporal: { version: 1.31.3, cli: 1.8.0 }\n", 1)
	for name, files := range map[string]map[string]string{
		"namespaces": {stagingCluster: strings.Replace(base, "namespaces:\n  - { name: default, retention: 72h }\n", "namespaces: [{ name: default, retention: 72h }]\n", 1)},
		"temporal":   {stagingCluster: flowTemporal, labCluster: debug},
	} {
		_, err := planAll(t, fixture(t, files))
		var ue *term.UserError
		if !errors.As(err, &ue) || ue.Code != "spec.unsupported" {
			t.Errorf("%s: %v", name, err)
		}
	}
	p, err := planAll(t, fixture(t, map[string]string{stagingCluster: flowTemporal}))
	if err != nil || !strings.HasPrefix(after(p)[stagingCluster], "cluster: tops-e2e-staging\ntemporal: { version: 1.31.3, cli: 1.9.1 }\n") {
		t.Errorf("%v\n%s", err, after(p)[stagingCluster])
	}
}

// TestWriteRestore: Write leaves each file as planned, overrides.yaml created; Restore puts
// cluster.yaml back and removes the created file.
func TestWriteRestore(t *testing.T) {
	root := fixture(t, nil)
	before := readFixture(t, stagingCluster)
	p, err := planAll(t, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Write(root); err != nil {
		t.Fatal(err)
	}
	for name, content := range after(p) {
		if got, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(got) != content { //nolint:gosec // under the test's directory
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
	if err := p.Restore(root); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(root, stagingCluster)); err != nil || string(got) != before { //nolint:gosec // under the test's directory
		t.Errorf("cluster.yaml not restored: %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(root, stagingSettings)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("overrides.yaml left: %v", err)
	}
}

// TestWriteFails: a file that cannot be written puts back those already written.
func TestWriteFails(t *testing.T) {
	root := fixture(t, nil)
	before := readFixture(t, stagingCluster)
	p, err := planAll(t, root)
	if err != nil {
		t.Fatal(err)
	}
	p.Files[1].File = "environments/nowhere/overrides.yaml"
	if err := p.Write(root); err == nil {
		t.Fatal("no error")
	}
	if got, _ := os.ReadFile(filepath.Join(root, stagingCluster)); string(got) != before { //nolint:gosec // under the test's directory
		t.Errorf("cluster.yaml not put back: %q", got)
	}
}

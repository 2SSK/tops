package plan

import (
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"testing/quick"

	"github.com/2SSK/tops/internal/render"
	"github.com/2SSK/tops/internal/wire"
)

const (
	historyDynamic  = "/etc/temporal/dynamicconfig-history.yaml"
	frontendDynamic = "/etc/temporal/dynamicconfig-frontend.yaml"
	historyLimits   = "/etc/systemd/system/temporal@history.service.d/limits.conf"
)

// wantHistory is history's dynamic config as tops renders it: a restart key and a hot one
// (class-1.31.yaml).
const wantHistory = "# rendered\nhistory.cacheTTL:\n  - value: 1h\nlimit.maxIDLength:\n  - value: 1000\n"

// dynamicFiles is files() with each role's dynamic config and history's drop-in.
func dynamicFiles() render.FileSet {
	return append(files(),
		render.File{Path: frontendDynamic, Content: []byte("frontend.namespaceRPS:\n  - value: 2400\n"), Mode: 0o640, Owner: "root", Group: "temporal", Role: "frontend", Effect: render.Dynamic},
		render.File{Path: historyDynamic, Content: []byte(wantHistory), Mode: 0o640, Owner: "root", Group: "temporal", Role: "history", Effect: render.Dynamic},
		render.File{Path: historyLimits, Content: []byte("[Service]\nMemoryMax=1200M\n"), Mode: 0o644, Owner: "root", Group: "root", Role: "history", Effect: render.RestartRole},
	)
}

// planWith plans dynamicFiles() on a node where the last apply wrote them, and each path of
// live now holds that content instead.
func planWith(live map[string]string) NodePlan {
	f := installedOf(dynamicFiles())
	for path, content := range live {
		edit(f, path, content)
		f.Applied.Files[path] = wire.AppliedFile{SHA256: f.Files[path].SHA256} // an earlier apply, not a hand edit
	}
	return Node("vps-01", "1.31.3", dynamicFiles(), f, cat, nil)
}

// role is the plan's change for role r.
func role(t *testing.T, p NodePlan, r string) RoleChange {
	t.Helper()
	for _, c := range p.Roles {
		if c.Role == r {
			return c
		}
	}
	t.Fatalf("no role %s in %+v", r, p.Roles)
	return RoleChange{}
}

// file is the plan's change for path.
func file(t *testing.T, p NodePlan, path string) FileChange {
	t.Helper()
	for _, c := range p.Files {
		if c.Path == path {
			return c
		}
	}
	t.Fatalf("no file %s in %+v", path, p.Files)
	return FileChange{}
}

// TestDynamicClasses: the classes of the keys that change decide hot-reload or restart (TRD
// "Plan": the two dynamicconfig rows).
func TestDynamicClasses(t *testing.T) {
	tests := []struct {
		name   string
		live   map[string]string
		effect render.Effect
		want   RoleChange
	}{
		{
			name:   "hot key",
			live:   map[string]string{historyDynamic: "history.cacheTTL:\n  - value: 1h\nlimit.maxIDLength:\n  - value: 500\n"},
			effect: render.HotReload,
			want:   RoleChange{Role: "history", Action: Keep, HotReload: true, Keys: []KeyChange{{"limit.maxIDLength", "hot"}}},
		},
		{
			name:   "restart key",
			live:   map[string]string{historyDynamic: "history.cacheTTL:\n  - value: 2h\nlimit.maxIDLength:\n  - value: 1000\n"},
			effect: render.RestartRole,
			want:   RoleChange{Role: "history", Action: Keep, Restart: true, Keys: []KeyChange{{"history.cacheTTL", "restart"}}},
		},
		{
			name:   "hot and restart: restart, both named",
			live:   map[string]string{historyDynamic: "history.cacheTTL:\n  - value: 2h\nlimit.maxIDLength:\n  - value: 500\n"},
			effect: render.RestartRole,
			want:   RoleChange{Role: "history", Action: Keep, Restart: true, Keys: []KeyChange{{"history.cacheTTL", "restart"}, {"limit.maxIDLength", "hot"}}},
		},
		{
			name:   "key added",
			live:   map[string]string{historyDynamic: "history.cacheTTL:\n  - value: 1h\n"},
			effect: render.HotReload,
			want:   RoleChange{Role: "history", Action: Keep, HotReload: true, Keys: []KeyChange{{"limit.maxIDLength", "hot"}}},
		},
		{
			name:   "hot key removed",
			live:   map[string]string{historyDynamic: wantHistory + "history.shutdownDrainDuration:\n  - value: 30s\n"},
			effect: render.HotReload,
			want:   RoleChange{Role: "history", Action: Keep, HotReload: true, Keys: []KeyChange{{"history.shutdownDrainDuration", "hot"}}},
		},
		{
			name:   "restart key removed",
			live:   map[string]string{historyDynamic: wantHistory + "history.cacheSizeBasedLimit:\n  - value: true\n"},
			effect: render.RestartRole,
			want:   RoleChange{Role: "history", Action: Keep, Restart: true, Keys: []KeyChange{{"history.cacheSizeBasedLimit", "restart"}}},
		},
		{
			name:   "constraint added",
			live:   map[string]string{historyDynamic: "history.cacheTTL:\n  - value: 1h\nlimit.maxIDLength:\n  - value: 1000\n    constraints: {namespace: perf}\n"},
			effect: render.HotReload,
			want:   RoleChange{Role: "history", Action: Keep, HotReload: true, Keys: []KeyChange{{"limit.maxIDLength", "hot"}}},
		},
		{
			name:   "only the comment differs: written, no key changes",
			live:   map[string]string{historyDynamic: "# by hand\n" + wantHistory},
			effect: render.HotReload,
			want:   RoleChange{Role: "history", Action: Keep, HotReload: true},
		},
		{
			name:   "copy does not parse: restart",
			live:   map[string]string{historyDynamic: "history.cacheTTL: [\n"},
			effect: render.RestartRole,
			want:   RoleChange{Role: "history", Action: Keep, Restart: true},
		},
		{
			name:   "unclassified key: planned as a restart",
			live:   map[string]string{frontendDynamic: "frontend.namespaceRPS:\n  - value: 1200\n"},
			effect: render.RestartRole,
			want:   RoleChange{Role: "frontend", Action: Keep, Restart: true, Keys: []KeyChange{{"frontend.namespaceRPS", "unknown"}}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := planWith(tt.live)
			for path := range tt.live {
				if got := file(t, p, path).Effect; got != tt.effect {
					t.Errorf("effect = %q, want %q", got, tt.effect)
				}
			}
			if got := role(t, p, tt.want.Role); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("role = %+v\nwant   %+v", got, tt.want)
			}
		})
	}
}

// TestDynamicModeOnly: the right content with the wrong mode is written; nothing restarts.
func TestDynamicModeOnly(t *testing.T) {
	f := installedOf(dynamicFiles())
	st := f.Files[historyDynamic]
	st.Mode = "0644"
	f.Files[historyDynamic] = st
	p := Node("vps-01", "1.31.3", dynamicFiles(), f, cat, nil)
	if c := file(t, p, historyDynamic); c.Action != Update || c.Effect != render.HotReload {
		t.Errorf("file = %+v", c)
	}
	if got := role(t, p, "history"); !got.HotReload || got.Restart || got.Keys != nil {
		t.Errorf("history = %+v", got)
	}
}

// TestDynamicMissing: a kept role whose dynamic config was deleted gets it back with a
// restart: there are no keys to compare.
func TestDynamicMissing(t *testing.T) {
	f := installedOf(dynamicFiles())
	f.Files[historyDynamic] = wire.FileState{Exists: false}
	p := Node("vps-01", "1.31.3", dynamicFiles(), f, cat, nil)
	if c := file(t, p, historyDynamic); c.Action != Create || c.Effect != render.RestartRole || !c.Drift {
		t.Errorf("file = %+v", c)
	}
	if got := role(t, p, "history"); !got.Restart || got.HotReload {
		t.Errorf("history = %+v", got)
	}
}

// TestOneRestartPerRole: limits.conf and history.env change GOMEMLIMIT and MemoryMax
// together, next to a hot key: one restart of history, the hot key still named.
func TestOneRestartPerRole(t *testing.T) {
	p := planWith(map[string]string{
		historyLimits:               "[Service]\nMemoryMax=1000M\n",
		"/etc/temporal/history.env": "GOMEMLIMIT=800MiB\n",
		historyDynamic:              "history.cacheTTL:\n  - value: 1h\nlimit.maxIDLength:\n  - value: 500\n",
	})
	if file(t, p, historyDynamic).Effect != render.HotReload {
		t.Errorf("the file's own effect is still hot-reload")
	}
	restarts := 0
	for _, r := range p.Roles {
		if r.Restart {
			restarts++
		}
	}
	want := RoleChange{Role: "history", Action: Keep, Restart: true, Keys: []KeyChange{{"limit.maxIDLength", "hot"}}}
	if got := role(t, p, "history"); restarts != 1 || !reflect.DeepEqual(got, want) {
		t.Errorf("%d restarts, history = %+v", restarts, got)
	}
}

// TestSharedFileOverHotKey: temporal.env restarts every role, so a hot key of one is no
// reason to spare it.
func TestSharedFileOverHotKey(t *testing.T) {
	p := planWith(map[string]string{
		"/etc/temporal/temporal.env": "# header\nTOPS_PG_PASSWORD=older\n",
		historyDynamic:               "history.cacheTTL:\n  - value: 1h\nlimit.maxIDLength:\n  - value: 500\n",
	})
	for _, r := range p.Roles {
		if !r.Restart || r.HotReload {
			t.Errorf("%s = %+v", r.Role, r)
		}
	}
}

// secretPair is a password the spec holds and an older one the node holds.
type secretPair struct{ want, old string }

// Generate makes two passwords of 8 to 32 printable characters. * is left out: a password of
// stars would be found in every masked diff.
func (secretPair) Generate(r *rand.Rand, _ int) reflect.Value {
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789!@#$%^&()-_=+[]{};:,.<>?/~ '\"\\|`"
	word := func() string {
		b := make([]byte, 8+r.Intn(25))
		for i := range b {
			b[i] = chars[r.Intn(len(chars))]
		}
		return string(b)
	}
	return reflect.ValueOf(secretPair{want: word(), old: word()})
}

// TestNoSecretInAnyDiff: whatever the passwords, no diff and no field of the plan holds
// either: the old one in temporal.env, the new one there and in a file it leaked into.
func TestNoSecretInAnyDiff(t *testing.T) {
	property := func(s secretPair) bool {
		fs := dynamicFiles()
		fs[0].Content = []byte("# header\nTOPS_PG_PASSWORD=" + s.want + "\n")
		f := installedOf(fs)
		edit(f, "/etc/temporal/temporal.env", "# header\nTOPS_PG_PASSWORD="+s.old+"\n")
		edit(f, "/etc/temporal/history.env", "PW="+s.want+"\nGOMEMLIMIT=1MiB\n")
		p := Node("vps-01", "1.31.3", fs, f, cat, []string{s.want})
		out := fmt.Sprintf("%+v", p)
		return len(p.Files) == 2 && !strings.Contains(out, s.want) && !strings.Contains(out, s.old)
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 500}); err != nil {
		t.Error(err)
	}
}

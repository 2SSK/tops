package helper

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/2SSK/tops/internal/wire"
)

// historyCgroup is where history's process runs, as /proc/4242/cgroup says.
const historyCgroup = "system.slice/system-temporal.slice/temporal@history.service"

// topNode is twoRoles with history's cgroup v2 files, as a 6.x kernel writes them, and its
// env file; matching, which failed, has none.
func topNode(t *testing.T, sd *fakeSystemd) Host {
	t.Helper()
	h := hostWith(t, sd)
	for name, content := range map[string]string{
		"proc/4242/cgroup":                        "0::/" + historyCgroup + "\n",
		"etc/temporal/history.env":                "GOMEMLIMIT=270MiB\nGOMAXPROCS=2\n",
		"cgroup/" + historyCgroup + "/cpu.stat":   "usage_usec 5000000\nuser_usec 4000000\nsystem_usec 1000000\n",
		"cgroup/" + historyCgroup + "/cpu.weight": "209\n",
		"cgroup/" + historyCgroup + "/cpu.pressure": "some avg10=1.50 avg60=0.80 avg300=0.20 total=123\n" +
			"full avg10=0.00 avg60=0.00 avg300=0.00 total=0\n",
		"cgroup/" + historyCgroup + "/memory.current": "142606336\n",
		"cgroup/" + historyCgroup + "/memory.peak":    "201326592\n",
		"cgroup/" + historyCgroup + "/memory.high":    "514850816\n",
		"cgroup/" + historyCgroup + "/memory.max":     "max\n",
		"cgroup/" + historyCgroup + "/memory.pressure": "some avg10=0.25 avg60=0.10 avg300=0.00 total=99\n" +
			"full avg10=0.10 avg60=0.00 avg300=0.00 total=9\n",
		"cgroup/" + historyCgroup + "/memory.events": "low 0\nhigh 12\nmax 0\noom 1\noom_kill 1\noom_group_kill 0\n",
	} {
		p := filepath.Join(h.Root, name)
		must(t, os.MkdirAll(filepath.Dir(p), 0o750))
		must(t, os.WriteFile(p, []byte(content), 0o600))
	}
	return h
}

// TestTop: history's cgroup through its MainPID, memory.max of max as 0, the some lines of
// pressure, every memory event, GOMEMLIMIT from its env file; failed matching has only its
// state. Its CPU did not move during the sample: 0%.
func TestTop(t *testing.T) {
	sd := twoRoles()
	got, err := topNode(t, sd).Top(t.Context(), wire.TopArgs{Units: []string{"temporal@history.service", "temporal@matching.service"}, SampleMs: 1})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]wire.Top{
		"temporal@history.service": {
			Active: "active", CPUWeight: 209, CPUPressure10: 1.5,
			MemCurrent: 142606336, MemPeak: 201326592, MemHigh: 514850816, MemMax: 0, MemPressure10: 0.25,
			Events:    map[string]int64{"low": 0, "high": 12, "max": 0, "oom": 1, "oom_kill": 1, "oom_group_kill": 0},
			NRestarts: 2, Since: since, GoMemLimit: "270MiB",
		},
		"temporal@matching.service": {Active: "failed", Events: map[string]int64{}},
	}
	if !reflect.DeepEqual(got.Units, want) {
		t.Errorf("got  %+v\nwant %+v", got.Units, want)
	}
	if !sd.closed {
		t.Error("the D-Bus connection was not closed")
	}
}

// TestTopProcessGone: a MainPID whose process ended before its cgroup was read is a unit
// with only its state.
func TestTopProcessGone(t *testing.T) {
	sd := twoRoles()
	sd.props["temporal@history.service"]["MainPID"] = uint32(9999)
	got, err := topNode(t, sd).Top(t.Context(), wire.TopArgs{Units: []string{"temporal@history.service"}, SampleMs: 1})
	if err != nil {
		t.Fatal(err)
	}
	if h := got.Units["temporal@history.service"]; h.Active != "active" || h.MemCurrent != 0 || h.GoMemLimit != "270MiB" {
		t.Errorf("%+v", h)
	}
}

// TestTopFails: systemd, a cgroup that is not v2, a cgroup file that does not parse, and an
// ended context each fail the op.
func TestTopFails(t *testing.T) {
	units := wire.TopArgs{Units: []string{"temporal@history.service"}, SampleMs: 1}
	for name, tt := range map[string]struct {
		failOn string
		file   string
		with   string
	}{
		"no systemd":     {failOn: "names"},
		"no properties":  {failOn: "unit"},
		"cgroup v1 only": {file: "proc/4242/cgroup", with: "12:memory:/x\n"},
		"bad cpu.stat":   {file: "cgroup/" + historyCgroup + "/cpu.stat", with: "usage_usec lots\n"},
		"bad weight":     {file: "cgroup/" + historyCgroup + "/cpu.weight", with: "heavy\n"},
		"bad pressure":   {file: "cgroup/" + historyCgroup + "/memory.pressure", with: "some avg10=x\n"},
		"no avg10":       {file: "cgroup/" + historyCgroup + "/cpu.pressure", with: "full avg10=0.00\n"},
		"bad events":     {file: "cgroup/" + historyCgroup + "/memory.events", with: "oom\n"},
		"bad memory":     {file: "cgroup/" + historyCgroup + "/memory.current", with: "-\n"},
	} {
		t.Run(name, func(t *testing.T) {
			sd := twoRoles()
			sd.failOn = tt.failOn
			h := topNode(t, sd)
			if tt.file != "" {
				must(t, os.WriteFile(filepath.Join(h.Root, tt.file), []byte(tt.with), 0o600))
			}
			if _, err := h.Top(t.Context(), units); err == nil {
				t.Error("no error")
			}
		})
	}
	h := topNode(t, twoRoles())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := h.Top(ctx, wire.TopArgs{Units: units.Units}); err == nil {
		t.Error("an ended context: no error")
	}
	h.Systemd = func(context.Context) (Systemd, error) { return nil, os.ErrPermission }
	if _, err := h.Top(t.Context(), units); err == nil {
		t.Error("no D-Bus: no error")
	}
}

// TestReadTopCPU: CPU is the usage the cgroup added over the sample, against one core.
func TestReadTopCPU(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "cpu.stat"), []byte("usage_usec 2500000\n"), 0o600))
	var top wire.Top
	if err := readTop(&top, dir, 1000000, time.Second); err != nil {
		t.Fatal(err)
	}
	if top.CPUPercentOfCore != 150 || top.CPUWeight != 0 || top.MemHigh != 0 || len(top.Events) != 0 {
		t.Errorf("%+v: want 150%% of a core, and the files that are missing 0", top)
	}
}

// TestRunTop: top answers through Run, and refuses what is not a role's unit, no unit, and a
// sample out of range.
func TestRunTop(t *testing.T) {
	env := Env{Host: topNode(t, twoRoles()), Root: true}
	request := func(args string) string {
		b, err := json.Marshal(wire.Request{RunID: "r-1", By: "ssk@thinkpad", Args: json.RawMessage(args)})
		must(t, err)
		return string(b)
	}
	code, resp, _ := run(t, env, wire.OpTop, request(`{"units":["temporal@history.service"],"sampleMs":1}`))
	var res wire.TopResult
	if code != ExitOK || json.Unmarshal(resp.Result, &res) != nil || res.Units["temporal@history.service"].CPUWeight != 209 {
		t.Errorf("exit %d, %+v, %s", code, resp.Error, resp.Result)
	}
	for name, args := range map[string]string{
		"not a role":   `{"units":["sshd.service"]}`,
		"no unit":      `{"units":[]}`,
		"negative":     `{"units":["temporal@history.service"],"sampleMs":-1}`,
		"over 10s":     `{"units":["temporal@history.service"],"sampleMs":10001}`,
		"unknown args": `{"units":["temporal@history.service"],"pid":1}`,
	} {
		if code, resp, _ := run(t, env, wire.OpTop, request(args)); code != ExitBadRequest || resp.Error.Code != codeBadRequest {
			t.Errorf("%s: exit %d, %+v, want a bad request", name, code, resp.Error)
		}
	}
}

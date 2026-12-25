package helper

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/2SSK/tops/internal/wire"
	"github.com/coreos/go-systemd/v22/dbus"
)

// The sample top takes of each unit's CPU, by default and at most.
const (
	defaultSample = time.Second
	maxSample     = 10 * time.Second
)

// Top reads each unit's cgroup v2 files, found through its MainPID: CPU as used over the
// sample, the rest as they are after it. A unit that does not run, or whose process ends
// before its cgroup is read, has only its state.
func (h Host) Top(ctx context.Context, args wire.TopArgs) (wire.TopResult, error) {
	conn, err := h.Systemd(ctx)
	if err != nil {
		return wire.TopResult{}, fmt.Errorf("connect to systemd: %w", err)
	}
	defer conn.Close()
	loaded, err := conn.ListUnitsByNamesContext(ctx, args.Units)
	if err != nil {
		return wire.TopResult{}, fmt.Errorf("list units: %w", err)
	}
	res := wire.TopResult{Units: map[string]wire.Top{}}
	runs := map[string]running{}
	for _, u := range loaded {
		t, r, err := h.topUnit(ctx, conn, u)
		if err != nil {
			return wire.TopResult{}, err
		}
		res.Units[u.Name] = t
		if r != nil {
			runs[u.Name] = *r
		}
	}
	start := time.Now()
	select {
	case <-ctx.Done():
		return wire.TopResult{}, ctx.Err()
	case <-time.After(sampleOf(args)):
	}
	elapsed := time.Since(start)
	for name, r := range runs {
		t := res.Units[name]
		if err := readTop(&t, r.dir, r.usage, elapsed); err != nil {
			return wire.TopResult{}, err
		}
		res.Units[name] = t
	}
	return res, nil
}

// running is a unit whose process runs: its cgroup directory, and its CPU usage when the
// sample began.
type running struct {
	dir   string
	usage int64
}

// topUnit is u's state, and where it runs when it does.
func (h Host) topUnit(ctx context.Context, conn Systemd, u dbus.UnitStatus) (wire.Top, *running, error) {
	st, err := h.unitState(ctx, conn, u)
	if err != nil {
		return wire.Top{}, nil, err
	}
	t := wire.Top{Active: st.Active, NRestarts: st.NRestarts, Since: st.Since, Events: map[string]int64{}}
	if t.GoMemLimit, err = h.goMemLimit(u.Name); err != nil || st.MainPID == 0 {
		return t, nil, err
	}
	dir, err := h.cgroupOf(st.MainPID)
	if errors.Is(err, fs.ErrNotExist) {
		return t, nil, nil // it ended
	}
	if err != nil {
		return wire.Top{}, nil, err
	}
	r := &running{dir: filepath.Join(h.Cgroup, dir)}
	if r.usage, err = cpuUsage(r.dir); err != nil {
		return wire.Top{}, nil, err
	}
	return t, r, nil
}

// sampleOf is how long args samples CPU.
func sampleOf(args wire.TopArgs) time.Duration {
	return cmp.Or(time.Duration(args.SampleMs)*time.Millisecond, defaultSample)
}

// checkTop refuses no unit, a unit that is not a role's, and a sample out of range.
func checkTop(args wire.TopArgs) error {
	if len(args.Units) == 0 {
		return errors.New("no unit")
	}
	for _, u := range args.Units {
		if !roleUnit.MatchString(u) {
			return fmt.Errorf("unit %q is not a role's temporal@<role>.service", u)
		}
	}
	if args.SampleMs < 0 || time.Duration(args.SampleMs)*time.Millisecond > maxSample {
		return fmt.Errorf("sample %dms is not within 0 and %s", args.SampleMs, maxSample)
	}
	return nil
}

// readTop fills t from the cgroup directory dir, its CPU usage before elapsed given.
func readTop(t *wire.Top, dir string, before int64, elapsed time.Duration) error {
	after, err := cpuUsage(dir)
	if err != nil {
		return err
	}
	t.CPUPercentOfCore = float64(after-before) / float64(elapsed.Microseconds()) * 100
	weight, err := readInt(filepath.Join(dir, "cpu.weight"))
	if err != nil {
		return err
	}
	t.CPUWeight = int(weight)
	for _, r := range []struct {
		to   *int64
		file string
	}{{&t.MemCurrent, "memory.current"}, {&t.MemPeak, "memory.peak"}, {&t.MemHigh, "memory.high"}, {&t.MemMax, "memory.max"}} {
		if *r.to, err = readInt(filepath.Join(dir, r.file)); err != nil {
			return err
		}
	}
	if t.CPUPressure10, err = readPSI(filepath.Join(dir, "cpu.pressure")); err != nil {
		return err
	}
	if t.MemPressure10, err = readPSI(filepath.Join(dir, "memory.pressure")); err != nil {
		return err
	}
	t.Events, err = readKeyed(filepath.Join(dir, "memory.events"))
	return err
}

// cgroupOf is pid's cgroup v2 path, relative to the mount: "/systemd.slice/...".
func (h Host) cgroupOf(pid int) (string, error) {
	b, err := os.ReadFile(filepath.Join(h.Proc, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return "", fmt.Errorf("read PID %d's cgroup: %w", pid, err)
	}
	for line := range strings.Lines(string(b)) {
		// cgroup v2 is the line "0::<path>".
		if p, ok := strings.CutPrefix(strings.TrimSpace(line), "0::"); ok {
			return p, nil
		}
	}
	return "", fmt.Errorf("PID %d is not in a cgroup v2 hierarchy", pid)
}

// goMemLimit is GOMEMLIMIT in the env file tops renders for unit's role, "" when it has
// none or the file is missing.
func (h Host) goMemLimit(unit string) (string, error) {
	role := strings.TrimSuffix(strings.TrimPrefix(unit, "temporal@"), ".service")
	s, ok, err := readFile(filepath.Join(h.Etc, "temporal", role+".env"))
	if !ok || err != nil {
		return "", err
	}
	for line := range strings.Lines(s) {
		if v, found := strings.CutPrefix(strings.TrimSpace(line), "GOMEMLIMIT="); found {
			return v, nil
		}
	}
	return "", nil
}

// cpuUsage is the usage_usec of the cgroup directory dir.
func cpuUsage(dir string) (int64, error) {
	stat, err := readKeyed(filepath.Join(dir, "cpu.stat"))
	return stat["usage_usec"], err
}

// readInt reads a cgroup file of one number; 0 when it is missing or "max".
func readInt(name string) (int64, error) {
	s, ok, err := readFile(name)
	if !ok || err != nil || s == "max" {
		return 0, err
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	return v, nil
}

// readKeyed reads a cgroup file of "key value" lines, as cpu.stat and memory.events are;
// none when it is missing.
func readKeyed(name string) (map[string]int64, error) {
	s, _, err := readFile(name)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		key, value, ok := strings.Cut(sc.Text(), " ")
		if !ok {
			return nil, fmt.Errorf("%s: bad line %q", name, sc.Text())
		}
		v, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		out[key] = v
	}
	return out, nil
}

// readPSI reads the "some" avg10 of a pressure file: "some avg10=0.12 avg60=... total=...".
// 0 when the file is missing
func readPSI(name string) (float64, error) {
	s, ok, err := readFile(name)
	if !ok || err != nil {
		return 0, err
	}
	for line := range strings.Lines(s) {
		rest, ok := strings.CutPrefix(line, "some ")
		if !ok {
			continue
		}
		for field := range strings.FieldsSeq(rest) {
			if v, found := strings.CutPrefix(field, "avg10="); found {
				f, err := strconv.ParseFloat(v, 64)
				if err != nil {
					return 0, fmt.Errorf("%s: %w", name, err)
				}
				return f, nil
			}
		}
	}
	return 0, fmt.Errorf("%s: no some avg10", name)
}

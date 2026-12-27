package helper

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/2SSK/tops/internal/wire"
)

// journalLines are three lines of journalctl --output=json: history's own JSON line, the
// line systemd writes about the unit, and one journald exported as bytes, not UTF-8.
var journalLines = []string{
	`{"__REALTIME_TIMESTAMP":"1798209347817550","_SYSTEMD_UNIT":"temporal@history.service","PRIORITY":"6","MESSAGE":"{\"level\":\"info\",\"msg\":\"none\"}"}`,
	`{"__REALTIME_TIMESTAMP":"1798209348000000","UNIT":"temporal@history.service","_SYSTEMD_UNIT":"init.scope","PRIORITY":"6","MESSAGE":"Started temporal@history.service - Temporal history."}`,
	`{"__REALTIME_TIMESTAMP":"1798209349000000","_SYSTEMD_UNIT":"temporal@history.service","PRIORITY":"3","MESSAGE":[104,105,255]}`,
}

// fakeJournalctl is a journalctl that writes its arguments to args, then body's output.
func fakeJournalctl(t *testing.T, h *Host, body string) string {
	t.Helper()
	dir := t.TempDir()
	args := filepath.Join(dir, "args")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + args + "\n" + body + "\n"
	h.Journalctl = filepath.Join(dir, "journalctl")
	must(t, os.WriteFile(h.Journalctl, []byte(script), 0o700)) //nolint:gosec // the test's own script
	return args
}

// printing is a script body that writes lines.
func printing(lines ...string) string {
	return "cat <<'EOF'\n" + strings.Join(lines, "\n") + "\nEOF"
}

func journalHost(t *testing.T) Host {
	t.Helper()
	h := fakeHost(t, nil)
	h.Now = func() time.Time { return time.Unix(1798209400, 0) }
	return h
}

// TestJournal: each line in order: its journald time and priority, its unit (UNIT for
// systemd's line about it), its message as text; journalctl asked for JSON, the units, the
// time and the lines.
func TestJournal(t *testing.T) {
	h := journalHost(t)
	argsFile := fakeJournalctl(t, &h, printing(journalLines...))
	var got []wire.JournalEntry
	res, err := h.Journal(t.Context(), wire.JournalArgs{Units: []string{"temporal@history.service", "temporal@matching.service"}, SinceSeconds: 600, Lines: 50, Grep: "shard"}, strings.NewReader(""), func(e wire.JournalEntry) error {
		got = append(got, e)
		return nil
	})
	if err != nil || res.Count != 3 {
		t.Fatalf("%+v, %v", res, err)
	}
	want := []wire.JournalEntry{
		{TS: time.UnixMicro(1798209347817550).UTC(), Unit: "temporal@history.service", Level: "info", Msg: `{"level":"info","msg":"none"}`, Raw: `{"level":"info","msg":"none"}`, Fields: map[string]string{}},
		{TS: time.UnixMicro(1798209348000000).UTC(), Unit: "temporal@history.service", Level: "info", Msg: "Started temporal@history.service - Temporal history.", Raw: "Started temporal@history.service - Temporal history.", Fields: map[string]string{}},
		{TS: time.UnixMicro(1798209349000000).UTC(), Unit: "temporal@history.service", Level: "error", Msg: "hi\xff", Raw: "hi\xff", Fields: map[string]string{}},
	}
	for i := range want {
		if !got[i].TS.Equal(want[i].TS) || got[i].Unit != want[i].Unit || got[i].Level != want[i].Level || got[i].Raw != want[i].Raw || got[i].Msg != want[i].Msg {
			t.Errorf("entry %d: %+v\nwant %+v", i, got[i], want[i])
		}
	}
	args, err := os.ReadFile(argsFile) //nolint:gosec // the test's own file
	must(t, err)
	if want := "--output=json\n--no-pager\n--quiet\n--unit=temporal@history.service\n--unit=temporal@matching.service\n--since=@1798208800\n--lines=50\n--grep=shard\n"; string(args) != want {
		t.Errorf("journalctl %q\nwant       %q", args, want)
	}
}

// TestJournalArgs: the default 200 lines without a time, all of them with one, and follow.
func TestJournalArgs(t *testing.T) {
	now := time.Unix(1000, 0)
	for name, tt := range map[string]struct {
		a    wire.JournalArgs
		want []string
	}{
		"default":    {wire.JournalArgs{Units: []string{"temporal@worker.service"}}, []string{"--lines=200"}},
		"since, all": {wire.JournalArgs{Units: []string{"temporal@worker.service"}, SinceSeconds: 60}, []string{"--since=@940"}},
		"follow":     {wire.JournalArgs{Units: []string{"temporal@worker.service"}, Lines: 5, Follow: true}, []string{"--lines=5", "--follow"}},
	} {
		got := journalArgs(tt.a, now)[4:]
		if !slices.Equal(got, tt.want) {
			t.Errorf("%s: %q, want %q", name, got, tt.want)
		}
	}
}

// TestJournalFollow: following, the op ends cleanly when stdin ends, journalctl killed.
func TestJournalFollow(t *testing.T) {
	h := journalHost(t)
	fakeJournalctl(t, &h, printing(journalLines[0])+"\nexec sleep 60")
	stdin, w := io.Pipe()
	n := 0
	start := time.Now()
	res, err := h.Journal(t.Context(), wire.JournalArgs{Units: []string{"temporal@history.service"}, Follow: true}, stdin, func(wire.JournalEntry) error {
		n++
		return w.Close() // the workstation's Ctrl-C
	})
	if err != nil || res.Count != 1 || n != 1 || time.Since(start) > 10*time.Second {
		t.Errorf("%+v, %v, %d entries after %s", res, err, n, time.Since(start))
	}
}

// TestJournalFails: no match for a pattern is none; journalctl failing, a line that is not
// JSON or has no time, a line each refuses, and an ended context are errors.
func TestJournalFails(t *testing.T) {
	h := journalHost(t)
	unit := wire.JournalArgs{Units: []string{"temporal@history.service"}}
	fakeJournalctl(t, &h, "exit 1")
	grep := unit
	grep.Grep = "nothing"
	if res, err := h.Journal(t.Context(), grep, strings.NewReader(""), func(wire.JournalEntry) error { return nil }); err != nil || res.Count != 0 {
		t.Errorf("no match: %+v, %v", res, err)
	}
	if _, err := h.Journal(t.Context(), unit, strings.NewReader(""), func(wire.JournalEntry) error { return nil }); err == nil || !strings.Contains(err.Error(), "journalctl") {
		t.Errorf("exit 1 without a pattern: %v", err)
	}
	for name, body := range map[string]string{
		"not json": printing("-- No entries --"),
		"no time":  printing(`{"MESSAGE":"x"}`),
	} {
		fakeJournalctl(t, &h, body)
		if _, err := h.Journal(t.Context(), unit, strings.NewReader(""), func(wire.JournalEntry) error { return nil }); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	fakeJournalctl(t, &h, printing(journalLines...))
	if _, err := h.Journal(t.Context(), unit, strings.NewReader(""), func(wire.JournalEntry) error { return io.ErrClosedPipe }); !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("each fails: %v", err)
	}
	h.Journalctl = filepath.Join(t.TempDir(), "none")
	if _, err := h.Journal(t.Context(), unit, strings.NewReader(""), func(wire.JournalEntry) error { return nil }); err == nil {
		t.Error("no journalctl: no error")
	}
}

// TestRunJournal: the op writes each entry as a journal event, then its response.
func TestRunJournal(t *testing.T) {
	h := journalHost(t)
	fakeJournalctl(t, &h, printing(journalLines[:2]...))
	request := func(args string) string {
		b, err := json.Marshal(wire.Request{RunID: "r-1", By: "ssk@thinkpad", Args: json.RawMessage(args)})
		must(t, err)
		return string(b)
	}
	var stdout, stderr bytes.Buffer
	env := Env{Host: h, Root: true, Stdin: strings.NewReader(request(`{"units":["temporal@history.service"]}`)), Stdout: &stdout}
	env.Log = slog.New(slog.NewJSONHandler(&stderr, nil))
	if code := Run(t.Context(), wire.OpJournal, env); code != ExitOK {
		t.Fatalf("exit %d: %s", code, stdout.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	var ev wire.Event
	var resp wire.Response
	if len(lines) != 3 || json.Unmarshal([]byte(lines[0]), &ev) != nil || ev.Kind != wire.EventJournal || json.Unmarshal([]byte(lines[2]), &resp) != nil || !resp.OK || string(resp.Result) != `{"count":2}` {
		t.Errorf("stdout:\n%s", stdout.String())
	}
}

// TestRunJournalRefused: what is not a role's unit, and bounds out of range, are bad requests.
func TestRunJournalRefused(t *testing.T) {
	h := journalHost(t)
	request := func(args string) string {
		b, err := json.Marshal(wire.Request{RunID: "r-1", By: "ssk@thinkpad", Args: json.RawMessage(args)})
		must(t, err)
		return string(b)
	}
	for name, args := range map[string]string{
		"not a role":    `{"units":["sshd.service"]}`,
		"no unit":       `{"units":[]}`,
		"too many":      `{"units":["temporal@history.service"],"lines":10001}`,
		"too long ago":  `{"units":["temporal@history.service"],"sinceSeconds":2592001}`,
		"multi-line":    `{"units":["temporal@history.service"],"grep":"a\nb"}`,
		"negative line": `{"units":["temporal@history.service"],"lines":-1}`,
	} {
		if code, resp, _ := run(t, Env{Host: h, Root: true}, wire.OpJournal, request(args)); code != ExitBadRequest || resp.Error.Code != codeBadRequest {
			t.Errorf("%s: exit %d, %+v, want a bad request", name, code, resp.Error)
		}
	}
}

// TestPriorityLevel: syslog's eight priorities as zap's levels.
func TestPriorityLevel(t *testing.T) {
	for p, want := range map[string]string{"0": "error", "3": "error", "4": "warn", "5": "info", "6": "info", "7": "debug", "": "info"} {
		if got := priorityLevel(p); got != want {
			t.Errorf("%q: %s, want %s", p, got, want)
		}
	}
}

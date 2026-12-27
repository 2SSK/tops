package helper

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/2SSK/tops/internal/wire"
)

// Bounds of a journal request: the lines when it names none and no time, and the most of
// each.
const (
	defaultLines = 200
	maxLines     = 10000
	maxSince     = 30 * 24 * time.Hour
	maxGrep      = 256
)

// Journal streams the journal of args' units to ecah, oldest first, as journalctl writes it:
// the newest liens, or those of the last SinceSeconds, then with Follow each new one until
// stdin ends. No match for Grep is none, not a failure.
func (h Host) Journal(ctx context.Context, args wire.JournalArgs, stdin io.Reader, each func(wire.JournalEntry) error) (wire.JournalResult, error) {
	run, stop := context.WithCancel(ctx)
	defer stop()
	if args.Follow {
		go func() {
			_, _ = io.Copy(io.Discard, stdin) // the workstation closes stdin to end the follow
			stop()
		}()
	}
	cmd := exec.CommandContext(run, h.Journalctl, journalArgs(args, h.Now())...) //nolint:gosec // fixed flags; units and the pattern were checked
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return wire.JournalResult{}, err
	}
	if err := cmd.Start(); err != nil {
		return wire.JournalResult{}, fmt.Errorf("start journalctl: %w", err)
	}
	n, streamErr := stream(out, each)
	if streamErr != nil {
		stop() // nobody reads what journalctl writes next
	}
	return journalEnd(ctx, run, n, streamErr, cmd.Wait(), args.Grep != "", stderr.String())
}

// journalEnd is how a journal op that streamed n entries ended: its context done, a line it
//
//	could not pass on, followed until stdin ended or read to its end, or no match for its
//
// pattern, which journalctl exits 1 for; else journalctl failed.
func journalEnd(ctx, run context.Context, n int, streamErr, waitErr error, grep bool, stderr string) (wire.JournalResult, error) {
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return wire.JournalResult{}, ctx.Err()
	case streamErr != nil:
		return wire.JournalResult{}, streamErr
	case run.Err() != nil, waitErr == nil:
		return wire.JournalResult{Count: n}, nil
	case errors.As(waitErr, &exit) && exit.ExitCode() == 1 && n == 0 && grep:
		return wire.JournalResult{}, nil
	}
	return wire.JournalResult{}, fmt.Errorf("journalctl: %w: %s", waitErr, strings.TrimSpace(stderr))
}

// stream passes each line journalctl writes to each, and is how many it passed.
func stream(out io.Reader, each func(wire.JournalEntry) error) (int, error) {
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 64<<10), 4<<20) // a stack trace makes a long line
	n := 0
	for sc.Scan() {
		e, err := journalEntry(sc.Bytes())
		if err != nil {
			return n, err
		}
		if err := each(e); err != nil {
			return n, err
		}
		n++
	}
	return n, sc.Err()
}

// journalArgs is journalctl's comand line for a: JSON, one unit flag each, the time and the
// lines, the pattern, and follow.
func journalArgs(a wire.JournalArgs, now time.Time) []string {
	args := []string{"--output=json", "--no-pager", "--quiet"}
	for _, u := range a.Units {
		args = append(args, "--unit="+u)
	}
	if a.SinceSeconds > 0 {
		args = append(args, "--since=@"+strconv.FormatInt(now.Add(-time.Duration(a.SinceSeconds)*time.Second).Unix(), 10))
	}
	lines := a.Lines
	if lines == 0 && a.SinceSeconds == 0 {
		lines = defaultLines
	}
	if lines > 0 {
		args = append(args, "--lines="+strconv.Itoa(lines))
	}
	if a.Grep != "" {
		args = append(args, "--grep="+a.Grep)
	}
	if a.Follow {
		args = append(args, "--follow")
	}
	return args
}

// checkJournal refuses no unit, a unit that is not a role's, and lines, time or a pattern
// out of bounds.
func checkJournal(a wire.JournalArgs) error {
	if len(a.Units) == 0 {
		return errors.New("no unit")
	}
	for _, u := range a.Units {
		if !roleUnit.MatchString(u) {
			return fmt.Errorf("unit %q is not a role's temporal@<role>.service", u)
		}
	}
	switch {
	case a.Lines < 0 || a.Lines > maxLines:
		return fmt.Errorf("lines %d is not within 0 and %d", a.Lines, maxLines)
	case a.SinceSeconds < 0 || time.Duration(a.SinceSeconds)*time.Second > maxSince:
		return fmt.Errorf("since %ds is not within 0 and %s", a.SinceSeconds, maxSince)
	case len(a.Grep) > maxGrep || strings.ContainsAny(a.Grep, "\n\x00"):
		return fmt.Errorf("grep is longer than %d bytes or has a newline", maxGrep)
	}
	return nil
}

// journalEntry is one line of journalctl --output=json: its time, its unti (UNIT for systemd's
// own lines about one), its priority as a level, and its message, which journald exports as
// an array of bytes when it is not UTF-8.
func journalEntry(line []byte) (wire.JournalEntry, error) {
	var f struct {
		Realtime string          `json:"__REALTIME_TIMESTAMP"`
		Unit     string          `json:"UNIT"`
		Systemd  string          `json:"_SYSTEMD_UNIT"`
		Priority string          `json:"PRIORITY"`
		Message  json.RawMessage `json:"MESSAGE"`
	}
	if err := json.Unmarshal(line, &f); err != nil {
		return wire.JournalEntry{}, fmt.Errorf("journalctl wrote %q, %w", line, err)
	}
	usec, err := strconv.ParseInt(f.Realtime, 10, 64)
	if err != nil {
		return wire.JournalEntry{}, fmt.Errorf("journal time %q: %w", f.Realtime, err)
	}
	e := wire.JournalEntry{TS: time.UnixMicro(usec).UTC(), Unit: f.Unit, Level: priorityLevel(f.Priority), Fields: map[string]string{}}
	if e.Unit == "" {
		e.Unit = f.Systemd
	}
	var text string
	var raw []byte
	switch {
	case json.Unmarshal(f.Message, &text) == nil:
		e.Raw = text
	case json.Unmarshal(f.Message, &raw) == nil:
		e.Raw = string(raw)
	}
	e.Msg = e.Raw
	return e, nil
}

// priorityLevel is a syslog priority as a level: 0 to 3 error, 4 warn, 7 debug, the rest info.
func priorityLevel(p string) string {
	switch p {
	case "0", "1", "2", "3":
		return "error"
	case "4":
		return "warn"
	case "7":
		return "debug"
	}
	return "info"
}

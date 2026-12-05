package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/2SSK/tops/internal/term"
)

// failingReader is a terminal that cannot be read.
type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("input/output error") }

// TestConfirm: only "y" is yes, with or without its newline; every other answer, none at
// all included, refuses with refused.not_confirmed. The question ends with [y/N].
func TestConfirm(t *testing.T) {
	opts := &Options{Interactive: true}
	for answer, yes := range map[string]bool{"y\n": true, "y": true, "  y \n": true, "Y\n": false, "yes\n": false, "n\n": false, "\n": false, "": false} {
		var out bytes.Buffer
		err := confirm(t.Context(), opts, false, strings.NewReader(answer), &out, "bootstrap lab?", "not bootstrapping lab")
		if out.String() != "bootstrap lab? [y/N] " {
			t.Errorf("asked %q", out.String())
		}
		if yes != (err == nil) {
			t.Errorf("%q: err = %v", answer, err)
		}
		if !yes && code(err) != "refused.not_confirmed" {
			t.Errorf("%q: code %s", answer, code(err))
		}
	}
}

// TestConfirmWithoutAsking: -y asks nothing; without a terminal, or with --json, tops does
// not ask and refuses with refused.no_tty, also when -y would not be needed to read stdin.
func TestConfirmWithoutAsking(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts Options
		yes  bool
		why  string
	}{
		{"-y", Options{}, true, ""},
		{"-y --json", Options{JSON: true}, true, ""},
		{"no terminal", Options{}, false, "no terminal and no -y"},
		{"--json", Options{JSON: true, Interactive: true}, false, "--json and no -y"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			err := confirm(t.Context(), &tc.opts, tc.yes, strings.NewReader("y\n"), &out, "bootstrap lab?", "not bootstrapping lab")
			if out.Len() != 0 {
				t.Errorf("asked %q", out.String())
			}
			var ue *term.UserError
			switch {
			case tc.why == "" && err != nil:
				t.Errorf("err = %v", err)
			case tc.why != "" && (!errors.As(err, &ue) || ue.Code != "refused.no_tty" || ue.Why != tc.why || ue.What != "not bootstrapping lab without confirmation"):
				t.Errorf("err = %#v", err)
			}
		})
	}
}

// TestConfirmUnreadable: an answer that cannot be read is that error, not a no.
func TestConfirmUnreadable(t *testing.T) {
	err := confirm(t.Context(), &Options{Interactive: true}, false, failingReader{}, &bytes.Buffer{}, "bootstrap lab?", "not bootstrapping lab")
	if err == nil || err.Error() != "input/output error" {
		t.Errorf("err = %v", err)
	}
}

// TestConfirmInterrupted: Ctrl-C while tops waits for the answer ends the wait at once, on
// a line of its own, with the signal as the error: exit 130, not a refusal.
func TestConfirmInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	stdin, typed := io.Pipe() // a terminal nobody types on
	defer func() { _ = typed.Close() }()
	interrupt := errors.New("interrupt signal received")
	time.AfterFunc(50*time.Millisecond, func() { cancel(fmt.Errorf("%w: %w", interrupt, context.Canceled)) })
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- confirm(ctx, &Options{Interactive: true}, false, stdin, &out, "bootstrap lab?", "not bootstrapping lab")
	}()
	select {
	case err := <-done:
		if !errors.Is(err, interrupt) || term.ExitCode(err) != 130 {
			t.Errorf("err = %v (exit %d), want the interrupt, exit 130", err, term.ExitCode(err))
		}
		if out.String() != "bootstrap lab? [y/N] \n" {
			t.Errorf("wrote %q, want the question and a newline", out.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("confirm still waits for an answer after Ctrl-C")
	}
}

// code is err's code, "" when it is not a *term.UserError.
func code(err error) string {
	var ue *term.UserError
	if errors.As(err, &ue) {
		return ue.Code
	}
	return ""
}

package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/2SSK/tops/internal/term"
)

// confirm asks question on out and reads the answer from in (design brief "Confirmations and
// no, and refuses with not as its what. -y (yes) answers without asking. with no terminal
// typed input"). Only "y" is yes: anything else, an empty line or the end of input too, is
// to ask on, or with --json, nobody can answer: confirm refuses at once instead of waiting.
// Ctrl-C while it waits ends the wait with ctx's cause: the run is interrupted, exit 130.
func confirm(ctx context.Context, opts *Options, yes bool, in io.Reader, out io.Writer, question, not string) error {
	if yes {
		return nil
	}
	if opts.JSON || !opts.Interactive {
		why := "no terminal and no -y"
		if opts.JSON {
			why = "--json and no -y"
		}
		return &term.UserError{
			Code: "refused.no_tty",
			What: not + " without confirmation",
			Why:  why,
			Fix:  "add -y",
		}
	}
	if _, err := fmt.Fprintf(out, "%s [y/N] ", question); err != nil {
		return err
	}
	answer, err := readLine(ctx, in)
	if err != nil {
		_, _ = fmt.Fprintln(out) // end the question's line before the error
		return err
	}
	if strings.TrimSpace(answer) != "y" {
		return &term.UserError{
			Code: "refused.not_confirmed",
			What: not,
			Why:  "the answer was not y",
			Fix:  "nothing changed; run it again and answer y",
		}
	}
	return nil
}

// readLine reads one line from in, or what is left at the end of input until ctx is done.
// The read then goes on in the background: a terminal read cannot be cancelled, and tops is
// about to exit.
func readLine(ctx context.Context, in io.Reader) (string, error) {
	type read struct {
		line string
		err  error
	}
	got := make(chan read, 1)
	go func() {
		line, err := bufio.NewReader(in).ReadString('\n')
		if errors.Is(err, io.EOF) {
			err = nil
		}
		got <- read{line, err}
	}()
	select {
	case <-ctx.Done():
		return "", context.Cause(ctx)
	case r := <-got:
		return r.line, r.err
	}
}

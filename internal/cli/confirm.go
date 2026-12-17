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
// typed input") . Only "y" is yes: anything else, an empty line or the end of input too, is
// no, and refuses with not as its  what. -y (yes) answers without asking. With no terminal
// to ask on, or with --json, nobody can answer: confirm refuses at once instead of waiting.
func confirm(ctx context.Context, opts *Options, yes bool, in io.Reader, out io.Writer, question, not string) error {
	if yes {
		return nil
	}
	return ask(ctx, opts, in, out, question+" [y/N] ", "y", not, "add -y")
}

// confirmForce asks for the name of the node --force touches without its gate: what only a
// person can type, so nothing answers it for them.
func confirmForce(ctx context.Context, opts *Options, in io.Reader, out io.Writer, node, not string) error {
	return ask(ctx, opts, in, out, "--force: type the node name to skip its safety check: ", node, not, "run it on a terminal, without --json")
}

// ask writes prompt on out and reads the answer from in: anything but want refuses with not
// as its what. With nobody to answer it refuses at once, and noTTY is the fix.
func ask(ctx context.Context, opts *Options, in io.Reader, out io.Writer, prompt, want, not, noTTY string) error {
	if opts.JSON || !opts.Interactive {
		why := "no terminal and no -y"
		if opts.JSON {
			why = "--json and no -y"
		}
		return &term.UserError{
			Code: "refused.no_tty",
			What: not + " without confirmation",
			Why:  why,
			Fix:  noTTY,
		}
	}
	if _, err := io.WriteString(out, prompt); err != nil {
		return err
	}
	answer, err := readLine(ctx, in)
	if err != nil {
		_, _ = fmt.Fprintln(out) // end the question's line before the error
		return err
	}
	if strings.TrimSpace(answer) != want {
		return &term.UserError{
			Code: "refused.not_confirmed",
			What: not,
			Why:  "the answer was not " + want,
			Fix:  "nothing changed; run it again and answer " + want,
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

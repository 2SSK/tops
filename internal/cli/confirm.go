package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/2SSK/tops/internal/term"
)

// confirm asks question on out and reads the answer from in (design brief "Confirmations and
// typed input"). Only "y" is yes: anything else, an empty line or the end of input too, is
// no, and refuses with not as its what. -y (yes) answers without asking. With no terminal
// to ask on, or with --json, nobody can answer: confirm refuses at once instead of waiting.
func confirm(opts *Options, yes bool, in io.Reader, out io.Writer, question, not string) error {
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
	answer, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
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

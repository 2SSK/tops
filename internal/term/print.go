package term

import (
	"errors"
	"io"
	"strings"
)

// PrintError writes err for the operator: what happened, why, and how to fix it, then its
// code and, once the run has one, the run log that tells the rest.
func PrintError(w io.Writer, style Style, err error, runLog string) error {
	mark := style.Mark(Fail) + " "
	var b strings.Builder

	var ue *UserError
	if !errors.As(err, &ue) {
		b.WriteString(mark + err.Error() + "\n")
		if runLog != "" {
			b.WriteString("  (run log: " + runLog + ")\n")
		}
	} else {
		b.WriteString(mark + ue.What + "\n")
		if ue.Why != "" {
			b.WriteString("  why: " + ue.Why + "\n")
		}
		if ue.Fix != "" {
			b.WriteString("  fix: " + ue.Fix + "\n")
		}
		if runLog != "" {
			b.WriteString("  (code: " + ue.Code + ", run log: " + runLog + ")\n")
		} else {
			b.WriteString("  (code: " + ue.Code + ")\n")
		}
	}

	_, err = io.WriteString(w, b.String())
	return err
}

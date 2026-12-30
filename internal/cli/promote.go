package cli

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/2SSK/tops/internal/promote"
	"github.com/2SSK/tops/internal/term"
	"github.com/spf13/cobra"
)

// promotionDocument is promote --json.
type promotionDocument struct {
	Kind        string `json:"kind"`
	TopsVersion string `json:"topsVersion"`
	From        string `json:"from"`
	To          string `json:"to"`
	Written     bool   `json:"written"`
	*promote.Promotion
}

func newPromoteCommand(opts *Options) *cobra.Command {
	var only []string
	var partial, yes bool
	cmd := &cobra.Command{
		Use:   "promote <from> <to>",
		Short: "Write one environment's proven values into another's files",
		Long: `Writes what tops diff lists as promotable
  from <from> into <to>'s cluster.yaml and
  overrides.yaml, at the lines it changes: comments, blank lines and
  order stay. It never writes
  <to>'s identity, nor temporal.version: that is tops -e <to>
  upgrade. It validates <to> after
  writing, and puts the files back if that fails. No node is
  contacted.`,
		Example: `  tops promote lab staging
    tops promote lab staging --only settings,versions`,
		GroupID: "spec",
		Args:    usageArgs(cobra.ExactArgs(2)),
		PreRunE: refuseEnv(opts),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPromote(cmd, opts, args[0], args[1], only,
				partial, yes)
		},
	}
	cmd.Flags().StringSliceVar(&only, "only", nil, "promote only these groups: "+strings.Join(promote.Groups, ", "))
	cmd.Flags().BoolVar(&partial, "partial", false, "leave out the settings <to>'s Temporal minor does not know")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "write without asking")
	return cmd
}

// runPromote is app-flow "promote": the edits shown, asked, written, and <to> valid after
// then, or its files put back.
func runPromote(cmd *cobra.Command, opts *Options, fromName, toName string, only []string, partial, yes bool) error {
	root, doc, err := planPromotion(opts, fromName, toName, only, partial)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	st := StyleFor(out, *opts)
	if !opts.JSON {
		if _, err := io.WriteString(out, promotePage(doc, st)); err != nil {
			return err
		}
	}
	if len(doc.Files) > 0 {
		question := fmt.Sprintf("write %s in environments'%s?", count(len(doc.Files), "file"), doc.To)
		if err := confirm(cmd.Context(), opts, yes, cmd.InOrStdin(), cmd.ErrOrStderr(), question, "not promoting "+doc.From+" into "+doc.To); err != nil {
			return err
		}
		if err := writeValid(root, doc); err != nil {
			return err
		}
		doc.Written = true
	}
	if opts.JSON {
		return term.WriteJSON(out, doc)
	}
	end := "nothing to promote\n"
	if doc.Written {
		end = fmt.Sprintf("%s wrote %s. review with: git diff environments/%s\n", st.Mark(term.OK), count(len(doc.Files), "file"), doc.To)
	}
	_, err = io.WriteString(out, end)
	return err
}

// planPromotion is the fleet root, and the promotion of fromName into toName, bot valid, of
// the groups only name
func planPromotion(opts *Options, fromName, toName string, only []string, partial bool) (string, *promotionDocument, error) {
	for _, g := range only {
		if !slices.Contains(promote.Groups, g) {
			return "", nil, &term.UserError{Code: "usage.invalid", What: "--only" + g + " is not a group", Fix: "use " + strings.Join(promote.Groups, ", ")}
		}
	}
	root, err := fleetRoot(opts)
	if err != nil {
		return "", nil, err
	}
	from, err := loadValid(root, fromName)
	if err != nil {
		return "", nil, err
	}
	to, err := loadValid(root, toName)
	if err != nil {
		return "", nil, err
	}
	p, err := promote.Plan(from, to, only, partial)
	if err != nil {
		return "", nil, err
	}
	return root, &promotionDocument{Kind: "Promotion", TopsVersion: Version, From: from.Name, To: to.Name, Promotion: p}, nil
}

// writeValid writes doc's files under root, then validates its target: when that fails, the
// files are put back and the promotion is spec.invalid.
func writeValid(root string, doc *promotionDocument) error {
	if err := doc.Write(root); err != nil {
		return err
	}
	_, invalid := loadValid(root, doc.To)
	if invalid == nil {
		return nil
	}
	return errors.Join(&term.UserError{
		Code: "spec.invalid",
		What: doc.To + " would be invalid after the promotion: its files are back as they were",
		Why:  invalid.Error(),
		Fix:  "promote again with --only, or edit environments/" + doc.To + " and run tops -e " + doc.To + " validate",
	}, doc.Restore(root))
}

// promotePage is the eidts per file, temporal.version when it differs, and the settings
// --partial leaves out.
func promotePage(d *promotionDocument, st term.Style) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s → %s\n", d.From, d.To)
	for _, f := range d.Files {
		fmt.Fprintf(&b, "  %s\n", f.File)
		for _, e := range f.Edits {
			fmt.Fprintf(&b, "    %s\n", editLine(e, st))
		}
	}
	if v := d.Version; v != nil {
		fmt.Fprintf(&b, "  %s temporal.version %s vs %s not written: tops -e %s upgrade %s\n", st.Mark(term.Warn), v.From, v.To, d.To, v.From)
	}
	for _, key := range d.Skipped {
		fmt.Fprintf(&b, "  %s %s left out: not a setting of %s's Temporal minor (--partial)\n", st.Mark(term.Skip), key, d.To)
	}
	return b.String()
}

// editLine is one edit: its mark, its path, and a scalar's values.
func editLine(e promote.Edit, st term.Style) string {
	mark, values := term.Change, ""
	switch {
	case e.Action == promote.Add:
		mark, values = term.Add, e.Now
	case e.Action == promote.Remove:
		mark, values = term.Remove, e.Was
	case e.Was != "" || e.Now != "":
		values = dash(e.Was) + " → " + dash(e.Now)
	}
	line := st.Mark(mark) + " " + e.Path
	if values != "" {
		line += "  " + values
	}
	return line
}

package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestRootHelpShowsGroups(t *testing.T) {
	cmd := NewRootCommand(&Options{})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--help"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}

	for _, group := range []string{"Spec:", "Integrate:", "Change:", "Look:"} {
		if !strings.Contains(out.String(), group) {
			t.Errorf("help is missing group %q\n%s", group, out.String())
		}
	}
}

// TestHelpNotIndented: no line of any command's Long or Example starts with a tab. They are
// raw strings, so a continuation line indented with the code becomes part of the help.
func TestHelpNotIndented(t *testing.T) {
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if c.Name() == "completion" {
			return // cobra's own, which tabs its shell snippets
		}
		for _, text := range []string{c.Long, c.Example} {
			for line := range strings.SplitSeq(text, "\n") {
				if strings.HasPrefix(line, "\t") {
					t.Errorf("%s: %q", c.CommandPath(), line)
				}
			}
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(NewRootCommand(&Options{}))
}

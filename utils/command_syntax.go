package utils

import "fmt"

// CommandSyntaxHints numbers the notes below a command ACL table.
type CommandSyntaxHints []string

// Mark prefixes a table cell with the number of its syntax hint, if any.
func (h *CommandSyntaxHints) Mark(command, hint string) string {
	hint = SanitizeServerHint(hint)
	if hint == "" {
		return command
	}
	*h = append(*h, hint)
	return fmt.Sprintf("[%d] %s", len(*h), command)
}

// PrintTable writes the rows before their numbered hints.
func (h CommandSyntaxHints) PrintTable(ios *IOStreams, rows any) error {
	if err := ios.PrintTable(rows); err != nil {
		return err
	}
	for i, hint := range h {
		_, _ = fmt.Fprintf(ios.ErrOut, "[%d] %s\n", i+1, hint)
	}
	return nil
}

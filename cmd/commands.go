package cmd

import (
	"slices"
	"strings"

	"github.com/alpacax/alpacon-cli/utils"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

type catalog struct {
	Version        string           `json:"version"`
	ExitCodes      []exitCode       `json:"exit_codes"`
	InheritedFlags []catalogFlag    `json:"inherited_flags,omitempty"`
	Commands       []catalogCommand `json:"commands"`
}

type catalogCommand struct {
	Path              string        `json:"path"`
	Kind              string        `json:"kind"`
	Runnable          bool          `json:"runnable"`
	Aliases           []string      `json:"aliases"`
	Use               string        `json:"use"`
	Short             string        `json:"short"`
	Long              string        `json:"long,omitempty"`
	Example           string        `json:"example,omitempty"`
	ManualFlagParsing bool          `json:"manual_flag_parsing,omitempty"`
	Flags             []catalogFlag `json:"flags"`
}

type catalogFlag struct {
	Name       string `json:"name"`
	Shorthand  string `json:"shorthand,omitempty"`
	Type       string `json:"type"`
	Default    string `json:"default"`
	Usage      string `json:"usage"`
	Required   bool   `json:"required"`
	Persistent bool   `json:"persistent"`
}

func newCommandsCmd(ios *utils.IOStreams) *cobra.Command {
	return &cobra.Command{
		Use:   "commands [COMMAND...]",
		Short: "Print the command tree as JSON for agents",
		Long: `Prints every command this CLI offers as one JSON document, whatever --output says:
its path, aliases, usage, descriptions, examples, flags, and whether it is a group
(it has subcommands), a leaf, or a help topic, with the exit codes once at the top.
runnable says whether the command runs on its own; exec and websh are groups that do.

A persistent flag is listed once, on the command that declares it; with a COMMAND
path, those declared above it come under inherited_flags. -h/--help is listed on
every command whose flags Cobra parses, since each takes its own. A flag is
required when Cobra enforces it or its usage ends in "(required)"; default is the
flag's own text form, such as [] for an empty list. Hidden and deprecated commands
and flags are left out, and so is the whole kube group when Kubernetes commands
aren't available in this workspace.

A command with manual_flag_parsing parses its own flags, so they are listed in its
long description or example instead of under flags; it takes -h and --help, never
--help=true.`,
		Example: `  # The whole tree
  alpacon commands

  # One group, and the paths of its commands
  alpacon commands work-session | jq -r '.commands[].path'`,
		Args: cobra.ArbitraryArgs,
		RunE: utils.WithExitError(func(cmd *cobra.Command, args []string) error {
			return runCommands(ios, cmd.Root(), args)
		}),
	}
}

func runCommands(ios *utils.IOStreams, root *cobra.Command, path []string) error {
	top, err := findVisible(root, path)
	if err != nil {
		return err
	}
	doc := catalog{Version: utils.Version, ExitCodes: exitCodes}
	if top.HasParent() {
		doc.InheritedFlags = catalogFlags(top.InheritedFlags(), true)
	}
	walkVisible(top, func(c *cobra.Command) { doc.Commands = append(doc.Commands, describeCommand(c)) })

	if err := utils.PrintJSONValue(ios.Out, doc); err != nil {
		return utils.NewExitError("print the command catalog: %s", err)
	}
	return nil
}

func findVisible(root *cobra.Command, path []string) (*cobra.Command, error) {
	current := root
	for _, word := range path {
		at := slices.IndexFunc(current.Commands(), func(c *cobra.Command) bool {
			return visible(c) && (c.Name() == word || c.HasAlias(word))
		})
		if at < 0 {
			return nil, utils.NewUsageExitError("%s", utils.RejectUnknownSubcommand("Run 'alpacon commands' for the whole tree.")(current, []string{word}))
		}
		current = current.Commands()[at]
	}
	return current, nil
}

func walkVisible(c *cobra.Command, fn func(*cobra.Command)) {
	fn(c)
	for _, sub := range c.Commands() {
		if visible(sub) {
			walkVisible(sub, fn)
		}
	}
}

func visible(c *cobra.Command) bool { return !c.Hidden && c.Deprecated == "" }

func describeCommand(c *cobra.Command) catalogCommand {
	kind := "topic"
	switch {
	case slices.ContainsFunc(c.Commands(), visible):
		kind = "group"
	case c.Runnable():
		kind = "leaf"
	}
	flags := catalogFlags(c.LocalNonPersistentFlags(), false)
	if !c.DisableFlagParsing {
		flags = append(flags, catalogFlag{Name: "help", Shorthand: "h", Type: "bool", Default: "false", Usage: "help for " + c.Name()})
	}
	flags = append(flags, catalogFlags(c.PersistentFlags(), true)...)
	return catalogCommand{
		Path:              c.CommandPath(),
		Kind:              kind,
		Runnable:          c.Runnable(),
		Aliases:           append([]string{}, c.Aliases...),
		Use:               c.Use,
		Short:             c.Short,
		Long:              c.Long,
		Example:           c.Example,
		ManualFlagParsing: c.DisableFlagParsing,
		Flags:             flags,
	}
}

func catalogFlags(set *pflag.FlagSet, persistent bool) []catalogFlag {
	flags := []catalogFlag{}
	set.VisitAll(func(f *pflag.Flag) {
		if f.Hidden || f.Deprecated != "" || f.Annotations[cobra.FlagSetByCobraAnnotation] != nil {
			return
		}
		flags = append(flags, catalogFlag{
			Name:       f.Name,
			Shorthand:  f.Shorthand,
			Type:       f.Value.Type(),
			Default:    f.DefValue,
			Usage:      f.Usage,
			Required:   slices.Equal(f.Annotations[cobra.BashCompOneRequiredFlag], []string{"true"}) || strings.HasSuffix(f.Usage, "(required)"),
			Persistent: persistent,
		})
	})
	return flags
}

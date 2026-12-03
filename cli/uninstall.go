package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/blaxel-ai/toolkit/cli/agentsetup"
	"github.com/blaxel-ai/toolkit/cli/core"
	"github.com/spf13/cobra"
)

func init() {
	core.RegisterCommand("uninstall", UninstallCmd)
}

type uninstallOptions struct {
	yes, dryRun, skipSkills, skipMCP bool
	interactive                      bool
	home                             string
	env                              func(string) string
	mcp                              agentsetup.MCPEnv
	in                               io.Reader
	out                              io.Writer
}

const uninstallDocsURL = "https://docs.blaxel.ai/cli-reference/commands/bl_uninstall"

var errUninstallIncomplete = errors.New("uninstall incomplete")

func UninstallCmd() *cobra.Command {
	options := uninstallOptions{}
	cmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove the skills and MCP servers bl setup added to coding agents",
		Long: `Undo bl setup: remove the Blaxel agent skills and MCP servers that bl setup,
bl skills and bl mcp added to the coding agents on this machine. Once anything
is removed, CLI upgrades and the install scripts leave the skills and MCP
servers out, and automatic skills updates stay off, until you run bl setup.

Only what Blaxel wrote and nobody changed since is removed. MCP server entries
you configured or edited yourself, skills you edited, and skills managed by
another tool (a link in ~/.agents/skills) are kept, and listed.

In a terminal, uninstall lists what it removes and asks first; --yes removes it
without asking. Without a terminal and without --yes, it only lists it.
--dry-run lists it and changes nothing.

Uninstall never deletes bl itself. To remove the CLI too, undo the way it was
installed, then delete ~/.blaxel, which holds your logins and settings:

` + "```" + `
Homebrew     brew uninstall blaxel
install.sh   rm ~/.local/bin/bl ~/.local/bin/blaxel, then delete the lines
             under "# Added by the Blaxel installer" in your shell profile
install.ps1  Remove-Item -Recurse $env:LOCALAPPDATA\blaxel, then take that
             folder off your user Path
` + "```" + ``,
		Example: `  # See what would be removed, without changing anything
  bl uninstall --dry-run

  # Remove the skills and MCP servers without asking
  bl uninstall --yes

  # Remove only the MCP servers
  bl uninstall --skip-skills`,
		Args:         cobra.NoArgs,
		SilenceUsage: true, SilenceErrors: true,
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			options.home, options.env = home, os.Getenv
			options.mcp = agentsetup.NewMCPEnv(home)
			options.interactive = core.IsTerminalInteractive()
			options.in, options.out = os.Stdin, cmd.OutOrStdout()
			err = runUninstall(cmd.Context(), options)
			if errors.Is(err, errUninstallIncomplete) {
				core.Exit(1)
			}
			return err
		},
	}
	cmd.Flags().BoolVarP(&options.yes, "yes", "y", false, "Remove without asking")
	cmd.Flags().BoolVar(&options.dryRun, "dry-run", false, "List what would be removed and change nothing")
	cmd.Flags().BoolVar(&options.skipSkills, "skip-skills", false, "Keep the Blaxel agent skills")
	cmd.Flags().BoolVar(&options.skipMCP, "skip-mcp", false, "Keep the Blaxel MCP servers")
	return cmd
}

func runUninstall(ctx context.Context, options uninstallOptions) error {
	plan, err := agentsetup.PlanUninstall(ctx, agentsetup.UninstallOptions{
		Home: options.home, Env: options.env, MCP: options.mcp, SkipSkills: options.skipSkills, SkipMCP: options.skipMCP,
	})
	if err != nil {
		return err
	}
	out := options.out
	if len(plan.Remove) == 0 {
		_, _ = fmt.Fprintln(out, "Nothing to remove: no Blaxel skills or MCP servers from bl setup were found.")
		printUninstallKept(out, options.home, plan.Keep)
		printCLIRemoval(out)
		return nil
	}
	_, _ = fmt.Fprintln(out, "bl uninstall removes:")
	printUninstallItems(out, options.home, plan.Remove)
	printUninstallKept(out, options.home, plan.Keep)
	switch {
	case options.dryRun:
		_, _ = fmt.Fprintln(out, "\nDry run: nothing was removed. Run bl uninstall to remove these.")
		printCLIRemoval(out)
		return nil
	case options.yes:
	case !options.interactive:
		_, _ = fmt.Fprintln(out, "\nNothing was removed. To remove these, run: bl uninstall --yes")
		return errUninstallIncomplete
	default:
		_, _ = fmt.Fprint(out, "\nRemove these? [y/N] ")
		answer, _ := bufio.NewReader(options.in).ReadString('\n')
		if answer = strings.ToLower(strings.TrimSpace(answer)); answer != "y" && answer != "yes" {
			_, _ = fmt.Fprintln(out, "Nothing was removed.")
			return nil
		}
	}
	items, err := plan.Run(ctx)
	if err != nil {
		return err
	}
	var removed, failed []agentsetup.UninstallItem
	for _, item := range items {
		if item.Err != nil {
			failed = append(failed, item)
		} else {
			removed = append(removed, item)
		}
	}
	if len(removed) > 0 {
		_, _ = fmt.Fprintln(out, "\nRemoved:")
		printUninstallItems(out, options.home, removed)
	}
	if len(failed) > 0 {
		_, _ = fmt.Fprintln(out, "\nNot removed:")
		for _, item := range failed {
			_, _ = fmt.Fprintf(out, "  %s  %s\n", displayHomePath(options.home, item.Path), item.Err)
		}
	}
	isHold := func(item agentsetup.UninstallItem) bool { return item.Group == agentsetup.UninstallGroupHold }
	if slices.ContainsFunc(removed, func(item agentsetup.UninstallItem) bool { return !isHold(item) }) {
		_, _ = fmt.Fprintln(out, "\nRestart your coding agents so they stop loading them.")
	}
	if len(removed) > 0 && !slices.ContainsFunc(failed, isHold) {
		_, _ = fmt.Fprintln(out, "CLI upgrades leave them out until you run bl setup, which adds them back.")
	}
	printCLIRemoval(out)
	if len(failed) > 0 {
		return errUninstallIncomplete
	}
	return nil
}

func printUninstallItems(out io.Writer, home string, items []agentsetup.UninstallItem) {
	group := ""
	for _, item := range items {
		if item.Group != group {
			group = item.Group
			_, _ = fmt.Fprintf(out, "  %s\n", group)
		}
		line := "    " + displayHomePath(home, item.Path)
		if item.Detail != "" {
			line += "  " + item.Detail
		}
		_, _ = fmt.Fprintln(out, line)
	}
}

func printUninstallKept(out io.Writer, home string, kept []agentsetup.UninstallItem) {
	if len(kept) == 0 {
		return
	}
	_, _ = fmt.Fprintln(out, "\nKept:")
	for _, item := range kept {
		_, _ = fmt.Fprintf(out, "  %s  %s\n", displayHomePath(home, item.Path), item.Detail)
	}
}

func printCLIRemoval(out io.Writer) {
	_, _ = fmt.Fprintln(out, "\nTo remove the bl CLI as well: "+uninstallDocsURL)
}

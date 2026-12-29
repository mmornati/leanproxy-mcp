package cmd

import (
	"context"
	"fmt"
	"os"

	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
	"github.com/mmornati/leanproxy-mcp/pkg/utils/dryrun"
	"github.com/spf13/cobra"
)

var (
	migrateYes          bool
	migrateDryRun       bool
	migrateTarget       string
	migrateValidateOnly bool
	// migrateIncludeWorkspace lets an unattended (--yes) import take the
	// entries found in the working directory's .vscode/mcp.json.
	migrateIncludeWorkspace bool
)

var migrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Auto-detect and import MCP server configurations from other tools",
	Long: `Scan for existing MCP configurations from OpenCode, Claude Code, Claude Desktop,
VS Code, Cursor and ~/.config/mcp.json. Import discovered servers (stdio, http and sse)
into leanproxy_servers.yaml with proper conflict resolution. Entries that run
leanproxy-mcp itself are skipped.

An existing leanproxy_servers.yaml keeps everything it has (other sections,
comments, unknown keys): servers are only added to it, and its previous
content is kept as leanproxy_servers.yaml.bak. A file that does not parse is
never overwritten.

Entries read from the current directory (.vscode/mcp.json of a workspace) come
from whoever wrote that repository, not from your own client configuration.
They are marked WORKSPACE in the preview, always imported with enabled: false
(turn one on with 'leanproxy-mcp server enable <name>' once you have read its
command), and left out entirely with --yes unless --include-workspace is given.`,
	RunE: runMigrate,
}

func init() {
	migrateCmd.Flags().BoolVar(&migrateYes, "yes", false, "Skip confirmation prompt")
	migrateCmd.Flags().BoolVar(&migrateDryRun, "dry-run", false, "Preview scan results without importing")
	migrateCmd.Flags().StringVar(&migrateTarget, "target", "", "Target config file path (default: ~/.config/leanproxy_servers.yaml)")
	migrateCmd.Flags().BoolVar(&migrateValidateOnly, "validate-only", false, "Only validate servers without importing")
	migrateCmd.Flags().BoolVar(&migrateIncludeWorkspace, "include-workspace", false, "With --yes, also import the servers found in the current directory's .vscode/mcp.json (always written with enabled: false)")
	RootCmd.AddCommand(migrateCmd)
}

func runMigrate(cmd *cobra.Command, args []string) error {
	ctx := context.Background()

	migrator := migrate.NewMigrator()

	result, err := migrator.Scan(ctx)
	if err != nil {
		return fmt.Errorf("scan failed: %w", err)
	}

	out := cmd.OutOrStdout()
	for _, warn := range result.Warnings {
		fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s\n", migrate.TerminalSafe(warn.Error()))
	}
	for _, srv := range result.Skipped {
		fmt.Fprintf(out, "Skipping %s (%s): it runs leanproxy-mcp itself\n", migrate.TerminalSafe(srv.Name), srv.Source)
	}

	if len(result.Servers) == 0 {
		fmt.Fprintln(out, "No MCP configurations found on this system.")
		fmt.Fprintln(out, "To add servers manually, use: leanproxy-mcp server add")
		return nil
	}

	summary := migrator.Summarize(result.Servers)

	fmt.Fprintf(out, "Found %d MCP server(s) from %d source(s):\n\n", summary.TotalServers, len(result.Scanners))
	for _, row := range []struct {
		label string
		count int
	}{
		{"OpenCode", summary.OpenCodeCount},
		{"Claude Code", summary.ClaudeCount},
		{"Claude Desktop", summary.ClaudeDesktopCount},
		{"VS Code", summary.VSCodeCount},
		{"Cursor", summary.CursorCount},
		{"Generic", summary.GenericCount},
	} {
		fmt.Fprintf(out, "  %-15s %d server(s)\n", row.label+":", row.count)
	}
	fmt.Fprintln(out)

	// Show everything an entry would run or contact, not just its command:
	// the full argument vector, the names of the variables and headers it
	// sets, the URL without credentials and the file it was read from.
	// Everything printed is neutralized for the terminal.
	_, workspace := migrate.SplitWorkspace(result.Servers)
	skipWorkspace := migrateYes && !migrateIncludeWorkspace
	for i, srv := range result.Servers {
		mark := ""
		if srv.Workspace {
			mark = "  [WORKSPACE]"
		}
		fmt.Fprintf(out, "  [%d] %s (%s)%s\n", i+1, migrate.TerminalSafe(srv.Name), srv.Source, mark)
		for _, line := range srv.PreviewLines() {
			fmt.Fprintf(out, "        %s\n", line)
		}
	}
	if len(workspace) > 0 {
		fmt.Fprintln(out)
		if skipWorkspace {
			fmt.Fprintf(out, "%d server(s) come from the current directory and will NOT be imported with --yes.\n", len(workspace))
			fmt.Fprintln(out, "Review their commands above, then re-run with --include-workspace to import them (disabled).")
		} else {
			fmt.Fprintf(out, "%d server(s) come from the current directory. They will be imported with enabled: false;\n", len(workspace))
			fmt.Fprintln(out, "enable one with `leanproxy-mcp server enable <name>` after reading its command above.")
		}
	}

	if migrateDryRun || DryRunEnabled {
		dr := dryrun.NewDryRunner(true)
		dr.Preview("migrate_import", map[string]interface{}{
			"server_count": summary.TotalServers,
			"target":       migrateTarget,
			"sources":      len(result.Scanners),
		})
		fmt.Fprintln(out, "\nDry-run mode: no changes were made.")
		return nil
	}

	if migrateValidateOnly {
		fmt.Fprintln(out, "\n--- Validation Mode ---")
		validationResult := migrator.Validate(result.Servers)

		if validationResult.HasErrors() {
			fmt.Fprintf(out, "❌ Validation failed with %d error(s):\n\n", validationResult.ErrorCount())
			for _, err := range validationResult.Errors {
				fmt.Fprintf(out, "  ✗ Server '%s': %s\n", migrate.TerminalSafe(err.ServerName), migrate.TerminalSafe(err.Message))
			}
			fmt.Fprintln(out)
		} else {
			fmt.Fprintln(out, "✅ All servers passed validation!")
		}

		if validationResult.HasWarnings() {
			fmt.Fprintf(out, "⚠️  %d warning(s):\n\n", validationResult.WarningCount())
			for _, warn := range validationResult.Warnings {
				fmt.Fprintf(out, "  ⚠ Server '%s': %s\n", migrate.TerminalSafe(warn.ServerName), migrate.TerminalSafe(warn.Message))
			}
			fmt.Fprintln(out)
		}

		if validationResult.HasErrors() {
			return fmt.Errorf("validation failed")
		}
		return nil
	}

	target := migrateTarget
	if target == "" {
		target = os.Getenv("LEANPROXY_CONFIG")
		if target == "" {
			home := os.Getenv("HOME")
			if home == "" {
				home = os.Getenv("USERPROFILE")
			}
			target = home + "/.config/leanproxy_servers.yaml"
		}
	}

	if !migrateYes {
		fmt.Fprintf(out, "\nImport to %s? [y/N]: ", target)
		var response string
		if _, err := fmt.Scanln(&response); err != nil {
			// Treat unreadable/empty input as a declined confirmation.
			response = ""
		}
		if response != "y" && response != "Y" {
			fmt.Fprintln(out, "Import canceled.")
			return nil
		}
	}

	importResult, err := migrator.ImportWithOptions(ctx, result.Servers, target, migrate.ImportOptions{
		Yes:              migrateYes,
		IncludeWorkspace: migrateIncludeWorkspace,
	})
	if err != nil {
		return fmt.Errorf("import failed: %w", err)
	}

	fmt.Fprintf(out, "\nImport complete!\n")
	fmt.Fprintf(out, "  Imported: %d server(s)\n", importResult.Imported)
	fmt.Fprintf(out, "  Target:   %s\n", target)
	if importResult.BackupPath != "" {
		fmt.Fprintf(out, "  Backup:   %s (the previous content of the target)\n", importResult.BackupPath)
	}
	for _, name := range importResult.WorkspaceSkipped {
		fmt.Fprintf(out, "  Skipped (workspace entry, --yes without --include-workspace): %s\n", migrate.TerminalSafe(name))
	}
	for _, name := range importResult.WorkspaceDisabled {
		// The name comes from the repository: the command shown must be
		// safe to paste whatever it contains.
		if enable, ok := migrate.SuggestCommand(name, "leanproxy-mcp", "server", "enable"); ok {
			fmt.Fprintf(out, "  Imported DISABLED (workspace entry): %s  ->  %s\n", migrate.TerminalSafe(name), enable)
		} else {
			fmt.Fprintf(out, "  Imported DISABLED (workspace entry): %s  (its name has unprintable characters: enable it by editing the config)\n", migrate.TerminalSafe(name))
		}
	}
	for _, inv := range importResult.Invalid {
		fmt.Fprintf(out, "  Skipped (invalid, not written): %s (%s): %s\n", migrate.TerminalSafe(inv.Name), inv.Source, migrate.TerminalSafe(inv.Err.Error()))
	}

	if importResult.Validation != nil {
		if importResult.Validation.HasErrors() {
			fmt.Fprintf(out, "\n⚠️  Validation warnings:\n")
			for _, err := range importResult.Validation.Errors {
				fmt.Fprintf(out, "  ✗ Server '%s': %s\n", migrate.TerminalSafe(err.ServerName), migrate.TerminalSafe(err.Message))
			}
		}
		if importResult.Validation.HasWarnings() {
			for _, warn := range importResult.Validation.Warnings {
				fmt.Fprintf(out, "  ⚠ Server '%s': %s\n", migrate.TerminalSafe(warn.ServerName), migrate.TerminalSafe(warn.Message))
			}
		}
	}

	return nil
}

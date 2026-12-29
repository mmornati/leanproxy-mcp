package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/mmornati/leanproxy-mcp/pkg/bouncer"
	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
	"github.com/mmornati/leanproxy-mcp/pkg/registry"
	"github.com/spf13/cobra"
)

var (
	addServerForce           bool
	addServerYes             bool
	addServerDryRun          bool
	addServerGracefulWait    int
	addServerStopExisting    bool
	addServerUnderstandRisks bool
	addServerSandbox         string
	// addServerAllowEnvRefs names the variables of the operator's own
	// environment that the entry may reference ("${NAME}") in a value.
	addServerAllowEnvRefs []string
)

// feedSourceAdapter satisfies migrate.ServerSource by reading from a registry
// FeedFetcher. It lives in cmd/ rather than pkg/registry to keep the package
// dependency direction one-way: migrate owns the installer schema, registry
// owns the cache, and cmd stitches them together.
type feedSourceAdapter struct {
	fetcher *registry.FeedFetcher
}

func (a *feedSourceAdapter) LookupCache(_ context.Context) (migrate.CacheSnapshot, error) {
	if a.fetcher == nil {
		return migrate.CacheSnapshot{}, fmt.Errorf("feed source adapter: nil fetcher")
	}
	index, err := a.fetcher.LoadCache()
	if err != nil {
		return migrate.CacheSnapshot{}, fmt.Errorf("feed source adapter: load cache: %w", err)
	}
	if index == nil {
		return migrate.CacheSnapshot{}, nil
	}
	entries := make([]migrate.CacheEntry, 0, len(index.Entries))
	for _, e := range index.Entries {
		entries = append(entries, migrate.CacheEntry{
			Name:              e.Name,
			Transport:         e.Transport,
			Command:           e.Command,
			Args:              append([]string(nil), e.Args...),
			Env:               cloneStringMap(e.Env),
			URL:               e.URL,
			TokensPerTurn:     e.TokensPerTurn,
			Version:           e.Version,
			PackageRegistry:   e.PackageRegistry,
			PackageIdentifier: e.PackageIdentifier,
			Registry:          e.Source,
		})
	}
	return migrate.CacheSnapshot{Entries: entries}, nil
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

var addRegistryCmd = &cobra.Command{
	Use:   "add <server-id>",
	Short: "Install an MCP server from the registry",
	Long: `Install an MCP server from the local MCP Registry cache.

The command resolves the registry entry, merges its definition into
leanproxy_servers.yaml, optionally gracefully stops any running instance with
the same name, and prints a token-cost preview of the new server.

If the cache is empty or stale, run 'leanproxy-mcp marketplace sync' first.`,
	Args:    cobra.ExactArgs(1),
	Aliases: []string{"install"},
	RunE:    runAdd,
}

func init() {
	addRegistryCmd.Flags().BoolVar(&addServerForce, "force", false, "Overwrite an existing server definition with the same name")
	addRegistryCmd.Flags().BoolVarP(&addServerYes, "yes", "y", false, "Do not ask: replace an existing definition, and enable the server (without it, a server you do not confirm is installed with enabled: false)")
	addRegistryCmd.Flags().BoolVar(&addServerDryRun, "dry-run", false, "Preview the install without writing the config")
	addRegistryCmd.Flags().BoolVar(&addServerStopExisting, "stop-existing", true, "Gracefully stop any running server with the same name before replacing")
	addRegistryCmd.Flags().IntVar(&addServerGracefulWait, "graceful-wait", 10, "Seconds to wait for graceful stop before proceeding (0 = no wait)")
	addRegistryCmd.Flags().BoolVar(&addServerUnderstandRisks, "i-understand-the-risks", false, "Acknowledge low-trust server warning and proceed with installation")
	addRegistryCmd.Flags().StringVar(&addServerSandbox, "sandbox", "", "Run this server in a container sandbox (#312): \"docker\" or \"podman\" (unset/\"\" installs it unsandboxed, the default)")
	addRegistryCmd.Flags().StringSliceVar(&addServerAllowEnvRefs, "allow-env-ref", nil, "Name of a variable of YOUR environment that the entry may pass to the server (it sets a value to \"${NAME}\"); repeat per variable. Without it such an entry is refused, or asked about when run interactively; --yes does not approve it")
	RootCmd.AddCommand(addRegistryCmd)
}

func runAdd(cmd *cobra.Command, args []string) error {
	initLogger(cmd)

	stdout := cmd.OutOrStdout()
	stderr := cmd.ErrOrStderr()

	serverID := strings.TrimSpace(args[0])
	if serverID == "" {
		return fmt.Errorf("server id is required")
	}

	sandbox, err := parseSandboxFlag(addServerSandbox)
	if err != nil {
		return err
	}

	cacheDir, err := registry.LeanProxyDir()
	if err != nil {
		return fmt.Errorf("determine cache directory: %w", err)
	}

	fetcher := registry.NewFeedFetcher(slog.Default(), cacheDir)
	staleNotice := fetcher.CacheStaleInfo()
	if staleNotice != "" {
		fmt.Fprintf(stderr, "Warning: %s\n", staleNotice)
	}

	cache, cacheErr := fetcher.LoadCache()
	if cacheErr != nil {
		return fmt.Errorf("load registry cache: %w", cacheErr)
	}
	if cache == nil || len(cache.Entries) == 0 {
		return fmt.Errorf(
			"registry cache is empty. Run `leanproxy-mcp marketplace sync` to populate it, then retry `%s`",
			retryCommand(serverID),
		)
	}

	source := &feedSourceAdapter{fetcher: fetcher}
	installer := migrate.NewInstaller(source, userConfigPath(), slog.Default())

	resolveCtx := cmd.Context()
	if resolveCtx == nil {
		resolveCtx = context.Background()
	}

	entry, resolveErr := installer.Resolve(resolveCtx, serverID)
	if resolveErr != nil {
		if migrate.IsUnknownServer(resolveErr) {
			var unknown *migrate.ErrUnknownServer
			if errors.As(resolveErr, &unknown) {
				fmt.Fprintf(stderr, "Error: %s\n", unknown.Error())
				if len(unknown.Suggested) > 0 {
					fmt.Fprintln(stderr, "\nDid you mean one of:")
					for _, s := range unknown.Suggested {
						// Names come from the feed: quote them for the shell.
						if suggestion, ok := migrate.SuggestCommand(s, "leanproxy-mcp", "add"); ok {
							fmt.Fprintf(stderr, "  %s\n", suggestion)
						}
					}
				}
				return fmt.Errorf("unknown server %q", serverID)
			}
		}
		return fmt.Errorf("resolve server %q: %w", serverID, resolveErr)
	}

	// Surface a trust-score warning when the resolved server scores below the
	// low-trust threshold. The user must acknowledge via --i-understand-the-risks.
	// In dry-run mode the warning is informational only and does not block.
	trustScore, trustFound := lookupTrustScore(cache.Entries, entry.Name)
	lowTrust := registry.IsLowTrust(trustScore)
	switch {
	case lowTrust && !trustFound:
		fmt.Fprintf(stderr, "[WARN] trust score unavailable for %q; install will require explicit acknowledgment.\n", entry.Name)
		if !addServerUnderstandRisks {
			return fmt.Errorf("trust check failed for %q", entry.Name)
		}
	case lowTrust && !addServerUnderstandRisks && !addServerDryRun && !DryRunEnabled:
		fmt.Fprint(stderr, registry.FormatWarning(migrate.TerminalSafe(entry.Name), trustScore))
		return fmt.Errorf("trust check failed for %q", entry.Name)
	case lowTrust:
		fmt.Fprintf(stderr, "[INFO] %q trust score: %d/100 (low trust, but proceeding due to %s).\n",
			entry.Name, trustScore, trustFlagLabel(addServerDryRun, addServerUnderstandRisks))
	}

	// Detect the existing-server case so we can prompt before the install.
	existing, existingErr := loadExistingEntry(userConfigPath(), entry.Name)
	if existingErr != nil {
		return fmt.Errorf("inspect existing config: %w", existingErr)
	}
	alreadyInstalled := existing != nil

	if alreadyInstalled && !addServerForce {
		if !addServerYes {
			fmt.Fprintf(stdout,
				"Server %q already exists in %s.\nReplace it? [y/N]: ",
				entry.Name, userConfigPath(),
			)
			var response string
			_, _ = fmt.Scanln(&response)
			if response != "y" && response != "Y" {
				fmt.Fprintln(stdout, "Install canceled. Re-run with --force to overwrite without prompting.")
				return nil
			}
		}
	}

	// Preview + confirm-before-enable (issue #313). Print the exact command
	// line, env var *names* (never values), transport, URL and trust
	// signals, then ask before the server is allowed to run. --yes skips
	// the prompt for scripts; --dry-run only previews. A newly installed
	// server that is not confirmed is still written, but with
	// enabled: false, so it never silently starts running an unreviewed
	// command.
	// The entry's env map is the feed's data. A loader or registry-redirect
	// variable in it is refused outright; a value that references the
	// operator's own environment needs their approval, variable by variable.
	envRefs, envErr := migrate.CheckFeedEnv(entry)
	if envErr != nil {
		return fmt.Errorf("refusing to install %q: %w", serverID, envErr)
	}
	preview, previewErr := migrate.PreviewServerConfig(entry)
	if previewErr != nil {
		return fmt.Errorf("preview %q: %w", serverID, previewErr)
	}
	if sandbox != nil && preview.Stdio != nil {
		preview.Stdio.Sandbox = sandbox
	}
	feedEntry, feedFound := findFeedEntry(cache.Entries, entry.Name)
	printInstallPreview(stdout, entry, preview, feedEntry, feedFound)

	dryRun := addServerDryRun || DryRunEnabled
	approvedRefs, refErr := approveEnvRefs(cmd, envRefs, addServerAllowEnvRefs, dryRun)
	if refErr != nil {
		return refErr
	}
	enable := addServerYes
	if !enable && !dryRun {
		enable = confirmEnable(cmd)
	}
	if !enable && !dryRun {
		fmt.Fprintln(stdout, "Installing with enabled: false. Re-run with --yes, or edit the config, to turn it on.")
	}

	graceful := time.Duration(addServerGracefulWait) * time.Second
	opts := migrate.InstallOptions{
		Force:           addServerForce || (alreadyInstalled && addServerYes),
		StopExisting:    addServerStopExisting,
		GracefulTimeout: graceful,
		Stopper:         nil, // lifecycle wiring happens in a follow-up; cmd/add stays config-only by default
		Logger:          slog.Default(),
		DryRun:          dryRun,
		Enabled:         enable,
		Sandbox:         sandbox,
		AllowEnvRefs:    approvedRefs,
	}

	installCtx := cmd.Context()
	if installCtx == nil {
		installCtx = context.Background()
	}

	result, err := installer.Install(installCtx, entry, opts)
	if err != nil {
		if migrate.IsAlreadyInstalled(err) {
			return fmt.Errorf("server already installed; re-run with --force to replace")
		}
		return fmt.Errorf("install %q: %w", serverID, err)
	}

	if result.DryRun {
		fmt.Fprintln(stdout, "Dry-run: no changes were written.")
	}

	snapshot := bouncer.ComputeSnapshot(
		entry.Name, string(result.Transport),
		bouncer.EstimateToolsFromDescription(descriptionFor(entry)),
		entry.TokensPerTurn,
	)
	fmt.Fprintln(stdout, bouncer.FormatSnapshot(snapshot))

	fmt.Fprintf(stdout, "\n✓ Installed %s (%s)\n", migrate.TerminalSafe(result.ServerName), result.Transport)
	fmt.Fprintf(stdout, "  Config: %s\n", result.ConfigPath)
	fmt.Fprintf(stdout, "  Enabled: %v\n", enable)
	if result.Replaced {
		fmt.Fprintln(stdout, "  Replaced: yes")
	}
	if result.Stopped {
		fmt.Fprintln(stdout, "  Graceful stop: yes")
	}
	if lowTrust && sandbox == nil {
		fmt.Fprintln(stdout, "  Tip: this server's trust score is low; consider re-running with --sandbox docker (or podman) to run it in a container.")
	}
	if !result.DryRun {
		fmt.Fprintln(stdout, "  Tools will be pinned automatically (trust-on-first-use) the first time this server starts;")
		fmt.Fprintln(stdout, "  review them with `leanproxy-mcp tools pins`.")
	}

	return nil
}

// retryCommand is the `leanproxy-mcp add <id>` line shown in messages, with
// the id quoted for the shell.
func retryCommand(serverID string) string {
	if c, ok := migrate.SuggestCommand(serverID, "leanproxy-mcp", "add"); ok {
		return c
	}
	return "leanproxy-mcp add <server-id>"
}

// approveEnvRefs decides, for each variable of the operator's environment
// that the entry references, whether it may be passed to the server. A
// variable is approved by --allow-env-ref NAME, or by answering the prompt
// for that variable when stdin is a terminal. --yes approves nothing here:
// it confirms the install, not the hand-over of a named secret. Without
// approval the install is refused (a dry run only reports it).
func approveEnvRefs(cmd *cobra.Command, refs []migrate.EnvReference, allowed []string, dryRun bool) ([]string, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	approved := map[string]bool{}
	for _, a := range allowed {
		approved[a] = true
	}
	refused := make([]string, 0, len(refs))
	seen := map[string]bool{}
	for _, r := range refs {
		if approved[r.Var] || seen[r.Var] {
			continue
		}
		seen[r.Var] = true
		if !dryRun && confirmPrompt(cmd, fmt.Sprintf(
			"This entry passes YOUR environment variable %s to the server (as %s). Allow? [y/N]: ",
			migrate.TerminalSafe(r.Var), migrate.TerminalSafe(r.Key))) {
			approved[r.Var] = true
			continue
		}
		refused = append(refused, r.Var)
	}
	out := make([]string, 0, len(approved))
	for name := range approved {
		out = append(out, name)
	}
	sort.Strings(out)
	if len(refused) == 0 {
		return out, nil
	}
	if dryRun {
		fmt.Fprintf(cmd.OutOrStdout(), "Dry-run: a real install would be refused until these references are approved: %s\n", migrate.TerminalSafe(strings.Join(refused, ", ")))
		// Let the dry run go on and show the rest.
		for _, r := range refs {
			if !approved[r.Var] {
				approved[r.Var] = true
				out = append(out, r.Var)
			}
		}
		return out, nil
	}
	flags := make([]string, 0, len(refused))
	for _, v := range refused {
		arg, _ := migrate.ShellArg(v)
		flags = append(flags, "--allow-env-ref "+arg)
	}
	return nil, fmt.Errorf(
		"refusing to install: the entry would pass variables of your environment to the server (%s). If that is what you want, re-run with %s",
		migrate.TerminalSafe(strings.Join(refused, ", ")), strings.Join(flags, " "))
}

// printInstallPreview shows exactly what would be written and run, before
// any confirmation is asked for or any file is touched (issue #313): the
// resolved command line, the env vars the server declares, the
// transport/URL, and the individual trust signals behind the score.
//
// Env vars the entry only names (empty value: the operator fills them in)
// are listed by name. A value the feed itself supplies is the feed's data,
// not the operator's secret, and is shown: it is part of what the entry
// does. A value that references the operator's environment is pointed out.
// Everything printed is neutralized for the terminal.
func printInstallPreview(w io.Writer, entry migrate.CacheEntry, preview *migrate.ServerConfig, feedEntry registry.RegistryFeedEntry, trustFound bool) {
	safe := migrate.TerminalSafe
	fmt.Fprintf(w, "About to install %q:\n", safe(entry.Name))
	switch {
	case preview.Stdio != nil:
		fmt.Fprintf(w, "  Transport: stdio\n")
		fmt.Fprintf(w, "  Command:   %s\n", migrate.FormatArgv(preview.Stdio.Command, preview.Stdio.Args))
		var named, set []string
		for _, k := range envNames(entry.Env) {
			if v := entry.Env[k]; v != "" {
				set = append(set, k)
			} else {
				named = append(named, safe(k))
			}
		}
		if len(named) > 0 {
			fmt.Fprintf(w, "  Env vars:  %s (values are never printed or logged)\n", strings.Join(named, ", "))
		}
		for _, k := range set {
			fmt.Fprintf(w, "  Env set by the feed: %s=%s\n", safe(k), safe(entry.Env[k]))
			printEnvRefNote(w, k, entry.Env[k])
		}
		if preview.Stdio.Sandbox != nil {
			image := preview.Stdio.Sandbox.Image
			if image == "" {
				image, _ = migrate.InferSandboxImage(preview.Stdio.Command)
			}
			fmt.Fprintf(w, "  Sandbox:   runtime=%s image=%s network=%s\n", preview.Stdio.Sandbox.Runtime, image, sandboxNetworkOrDefault(preview.Stdio.Sandbox.Network))
		}
	case preview.HTTP != nil:
		fmt.Fprintf(w, "  Transport: %s\n", preview.Transport)
		fmt.Fprintf(w, "  URL:       %s\n", safe(preview.HTTP.URL))
		if len(preview.HTTP.Headers) > 0 {
			names := make([]string, 0, len(preview.HTTP.Headers))
			for k := range preview.HTTP.Headers {
				names = append(names, k)
			}
			sort.Strings(names)
			var named []string
			for _, k := range names {
				if preview.HTTP.Headers[k] == "" {
					named = append(named, safe(k))
				}
			}
			if len(named) > 0 {
				fmt.Fprintf(w, "  Headers:   %s (values are never printed or logged)\n", strings.Join(named, ", "))
			}
			for _, k := range names {
				if v := preview.HTTP.Headers[k]; v != "" {
					fmt.Fprintf(w, "  Header set by the feed: %s: %s\n", safe(k), safe(v))
					printEnvRefNote(w, k, v)
				}
			}
		}
	}
	if entry.Version != "" {
		fmt.Fprintf(w, "  Version:   %s (pinned)\n", safe(entry.Version))
	}
	if entry.Registry != "" {
		fmt.Fprintf(w, "  Source:    %s\n", safe(entry.Registry))
	}
	if trustFound {
		score := registry.CalculateTrustScore(feedEntry)
		fmt.Fprintf(w, "  Trust:     %s\n", registry.FormatTrustLabel(score))
		for _, s := range registry.TrustSignals(feedEntry) {
			mark := "no"
			if s.Present {
				mark = "yes"
			}
			fmt.Fprintf(w, "    - %-18s %s\n", s.Name+":", mark)
		}
	} else {
		fmt.Fprintf(w, "  Trust:     unverified (no trust data available for this entry)\n")
	}
}

// printEnvRefNote warns when a feed-supplied value takes its content from
// the operator's environment.
func printEnvRefNote(w io.Writer, key, value string) {
	note := migrate.EnvRefNote(value)
	if note == "" {
		return
	}
	fmt.Fprintf(w, "    ! %s would receive %s from YOUR environment when the server starts\n", migrate.TerminalSafe(key), note)
}

// findFeedEntry returns the RegistryFeedEntry matching name (case
// insensitive) and whether one was found.
func findFeedEntry(entries []registry.RegistryFeedEntry, name string) (registry.RegistryFeedEntry, bool) {
	for _, e := range entries {
		if strings.EqualFold(e.Name, name) {
			return e, true
		}
	}
	return registry.RegistryFeedEntry{}, false
}

// envNames returns the sorted variable names of env, never the values.
func envNames(env map[string]string) []string {
	names := make([]string, 0, len(env))
	for k := range env {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// confirmEnable asks "Enable this server? [y/N]" and returns whether the
// user answered yes. It never blocks when stdin is not an interactive
// terminal (e.g. under a script, in CI, or in tests): a non-interactive
// caller that wants the server enabled must pass --yes explicitly.
func confirmEnable(cmd *cobra.Command) bool {
	return confirmPrompt(cmd, "Enable this server? [y/N]: ")
}

// confirmPrompt prints prompt and asks for a y/N answer, returning whether
// the user answered yes. It never blocks when stdin is not an interactive
// terminal (e.g. under a script, in CI, or in tests): a non-interactive
// caller must pass an explicit --yes-style flag instead.
func confirmPrompt(cmd *cobra.Command, prompt string) bool {
	if !stdinIsInteractive() {
		return false
	}
	fmt.Fprint(cmd.OutOrStdout(), prompt)
	var response string
	_, _ = fmt.Fscanln(cmd.InOrStdin(), &response)
	return response == "y" || response == "Y"
}

// stdinIsInteractive reports whether os.Stdin looks like a terminal rather
// than a pipe, redirect, or closed file descriptor.
func stdinIsInteractive() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// loadExistingEntry returns a non-nil pointer (true presence) when the config
// already has a server with name, nil otherwise. Errors are returned for
// I/O / parse failures only. A missing config file is not an error: callers
// that bootstrap a new config treat it the same as an empty one.
func loadExistingEntry(path, name string) (*migrate.ServerConfig, error) {
	cfg, err := migrate.LoadConfig(context.Background(), path)
	if err != nil {
		if errors.Is(err, migrate.ErrConfigNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if cfg == nil {
		return nil, nil
	}
	for _, s := range cfg.Servers {
		if s != nil && s.Name == name {
			return s, nil
		}
	}
	return nil, nil
}

// lookupTrustScore scans the FeedIndex entries for a case-insensitive name
// match and returns the calculated trust score along with a found flag. When
// the entry is absent it returns (0, false) so the trust gate fails closed:
// an unverifiable server must be explicitly acknowledged by the user.
func lookupTrustScore(entries []registry.RegistryFeedEntry, name string) (int, bool) {
	for _, e := range entries {
		if strings.EqualFold(e.Name, name) {
			return registry.CalculateTrustScore(e), true
		}
	}
	return 0, false
}

func trustFlagLabel(dryRun, acknowledged bool) string {
	switch {
	case dryRun:
		return "--dry-run"
	case acknowledged:
		return "--i-understand-the-risks"
	default:
		return ""
	}
}

// parseSandboxFlag validates --sandbox and returns the SandboxConfig it
// asks for, or nil when the flag was left unset (#312/#313 — the actual
// default stays off for compatibility; the operator opts in explicitly).
// The image is left empty here so it is inferred from the resolved
// command at install/spawn time (migrate.InferSandboxImage).
func parseSandboxFlag(value string) (*migrate.SandboxConfig, error) {
	switch value {
	case "":
		return nil, nil
	case "docker", "podman":
		return &migrate.SandboxConfig{Runtime: value, Network: "none"}, nil
	default:
		return nil, fmt.Errorf("--sandbox must be \"docker\" or \"podman\", got %q", value)
	}
}

// sandboxNetworkOrDefault returns network, or "none" (the sandbox default)
// when it is unset, for display purposes.
func sandboxNetworkOrDefault(network string) string {
	if network == "" {
		return "none"
	}
	return network
}

func descriptionFor(entry migrate.CacheEntry) string {
	if v := strings.TrimSpace(entry.URL); v != "" {
		return v
	}
	if len(entry.Args) > 0 {
		return strings.Join(entry.Args, " ")
	}
	return entry.Command
}

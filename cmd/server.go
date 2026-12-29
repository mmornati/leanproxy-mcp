package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mmornati/leanproxy-mcp/pkg/cache/embedder"
	"github.com/mmornati/leanproxy-mcp/pkg/dashboard"
	"github.com/mmornati/leanproxy-mcp/pkg/mcp"
	"github.com/mmornati/leanproxy-mcp/pkg/metrics"
	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
	"github.com/mmornati/leanproxy-mcp/pkg/pool"
	"github.com/mmornati/leanproxy-mcp/pkg/registry"
	"github.com/mmornati/leanproxy-mcp/pkg/statusfile"
	"github.com/mmornati/leanproxy-mcp/pkg/streamhttp"
	"github.com/mmornati/leanproxy-mcp/pkg/toolpin"
	"github.com/mmornati/leanproxy-mcp/pkg/toolsearch"
	"github.com/mmornati/leanproxy-mcp/pkg/toolstore"
	"github.com/spf13/cobra"
)

var serverCmd = &cobra.Command{
	Use:   "server",
	Short: "Manage MCP server configurations",
	Long:  `Add, remove, list, enable, or disable MCP servers in leanproxy_servers.yaml`,
}

func init() {
	RootCmd.AddCommand(serverCmd)
}

func userConfigPath() string {
	if path := os.Getenv("LEANPROXY_CONFIG"); path != "" {
		return path
	}
	home := os.Getenv("HOME")
	if home == "" {
		home = os.Getenv("USERPROFILE")
	}
	return filepath.Join(home, ".config", "leanproxy_servers.yaml")
}

var addCmd = &cobra.Command{
	Use:   "add <name> [command] [args...]",
	Short: "Add a new MCP server",
	Long: `Add an MCP server to the config file.

A stdio server is a command LeanProxy runs:
  leanproxy-mcp server add files npx -y @modelcontextprotocol/server-filesystem ~/notes

A remote server is a URL (--url implies --transport http):
  leanproxy-mcp server add github --url https://api.githubcopilot.com/mcp/ --header "Authorization: Bearer $TOKEN"

A running "server run" picks the new server up within a few seconds; no
restart is needed.`,
	Args: cobra.MinimumNArgs(1),
	RunE: runServerAdd,
}

var addFlags struct {
	env       []string
	cwd       string
	transport string
	url       string
	headers   []string
}

func init() {
	addCmd.Flags().StringArrayVar(&addFlags.env, "env", []string{}, "Environment variables (KEY=value)")
	addCmd.Flags().StringVar(&addFlags.cwd, "cwd", "", "Working directory for the command")
	addCmd.Flags().StringVar(&addFlags.transport, "transport", "stdio", "Transport type (stdio, http, sse)")
	addCmd.Flags().StringVar(&addFlags.url, "url", "", "URL of a remote server (http or sse transport)")
	addCmd.Flags().StringArrayVar(&addFlags.headers, "header", nil, "HTTP header sent to a remote server (\"Name: value\", repeatable)")
	serverCmd.AddCommand(addCmd)
}

func runServerAdd(cmd *cobra.Command, args []string) error {
	spec := dashboard.ServerSpec{
		Name:      args[0],
		Transport: addFlags.transport,
		Env:       addFlags.env,
		CWD:       addFlags.cwd,
		URL:       addFlags.url,
	}
	if spec.URL != "" && !cmd.Flags().Changed("transport") {
		spec.Transport = string(registry.TransportHTTP)
	}
	if len(args) > 1 {
		spec.Command, spec.Args = args[1], args[2:]
	}
	if spec.URL != "" && spec.Command != "" {
		return errors.New("give either a command (stdio) or --url (http, sse), not both")
	}
	for _, h := range addFlags.headers {
		k, v, ok := strings.Cut(h, ":")
		if !ok || strings.TrimSpace(k) == "" {
			return fmt.Errorf("--header %q is not \"Name: value\"", h)
		}
		if spec.Headers == nil {
			spec.Headers = make(map[string]string)
		}
		spec.Headers[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	newServer, err := serverConfigFromSpec(spec)
	if err != nil {
		return err
	}

	cfg, err := migrate.LoadConfig(context.Background(), userConfigPath())
	if err != nil {
		if !errors.Is(err, migrate.ErrConfigNotFound) {
			return fmt.Errorf("failed to load config: %w", err)
		}
		cfg = nil
	}
	if cfg == nil {
		cfg = &migrate.Config{
			Version: "1.0",
			Servers: []*migrate.ServerConfig{},
		}
	}
	if err := appendServer(cfg, newServer); err != nil {
		return err
	}

	if err := saveConfig(userConfigPath(), cfg); err != nil {
		return fmt.Errorf("failed to save config: %w", err)
	}

	fmt.Printf("Server %q added successfully\n", spec.Name)
	return nil
}

var removeCmd = &cobra.Command{
	Use:   "remove <name>",
	Short: "Remove an MCP server",
	Args:  cobra.ExactArgs(1),
	RunE:  runServerRemove,
}

func init() {
	serverCmd.AddCommand(removeCmd)
}

func runServerRemove(cmd *cobra.Command, args []string) error {
	name := args[0]

	cfg, err := migrate.LoadConfig(context.Background(), userConfigPath())
	if err != nil {
		if !errors.Is(err, migrate.ErrConfigNotFound) {
			return fmt.Errorf("failed to load config: %w", err)
		}
		cfg = nil
	}
	if cfg == nil || len(cfg.Servers) == 0 {
		return fmt.Errorf("no servers configured")
	}

	found := -1
	for i, srv := range cfg.Servers {
		if srv.Name == name {
			found = i
			break
		}
	}

	if found == -1 {
		return fmt.Errorf("server %q not found", name)
	}

	fmt.Printf("Remove server %q? [y/N]: ", name)
	var response string
	_, _ = fmt.Scanln(&response) // EOF / empty input means "no"
	if response != "y" && response != "Y" {
		fmt.Println("Canceled.")
		return nil
	}

	cfg.Servers = append(cfg.Servers[:found], cfg.Servers[found+1:]...)

	if err := saveConfig(userConfigPath(), cfg); err != nil {
		return fmt.Errorf("failed to save config: %w", err)
	}

	fmt.Printf("Server %q removed successfully\n", name)
	return nil
}

var listCmd = &cobra.Command{
	Use:   "list",
	Short: "List all configured MCP servers",
	RunE:  runServerList,
}

var listFlags struct {
	source string
}

func init() {
	listCmd.Flags().StringVar(&listFlags.source, "source", "", "Filter by source (opencode, claude, vscode, cursor, generic)")
	serverCmd.AddCommand(listCmd)
}

func runServerList(cmd *cobra.Command, args []string) error {
	cfg, err := migrate.LoadConfig(context.Background(), userConfigPath())
	if err != nil {
		if !errors.Is(err, migrate.ErrConfigNotFound) {
			return fmt.Errorf("failed to load config: %w", err)
		}
		cfg = nil
	}
	if cfg == nil || len(cfg.Servers) == 0 {
		fmt.Println("No servers configured.")
		return nil
	}

	fmt.Printf("%-20s %-10s %-15s %s\n", "NAME", "STATUS", "TRANSPORT", "COMMAND")
	fmt.Println("--------------------------------------------------------------")

	for _, srv := range cfg.Servers {
		status := "enabled"
		if srv.Enabled != nil && !*srv.Enabled {
			status = "disabled"
		}

		cmdStr := ""
		if srv.Stdio != nil {
			cmdStr = srv.Stdio.Command
			if len(srv.Stdio.Args) > 0 {
				cmdStr += " " + joinStrings(srv.Stdio.Args)
			}
		} else if srv.HTTP != nil {
			cmdStr = srv.HTTP.URL
		}

		fmt.Printf("%-20s %-10s %-15s %s\n", srv.Name, status, srv.Transport, cmdStr)
	}

	fmt.Printf("\n%d server(s)\n", len(cfg.Servers))
	return nil
}

var enableCmd = &cobra.Command{
	Use:   "enable <name>",
	Short: "Enable a disabled MCP server",
	Args:  cobra.ExactArgs(1),
	RunE:  runServerEnable,
}

func init() {
	serverCmd.AddCommand(enableCmd)
}

func runServerEnable(cmd *cobra.Command, args []string) error {
	name := args[0]

	cfg, err := migrate.LoadConfig(context.Background(), userConfigPath())
	if err != nil {
		if !errors.Is(err, migrate.ErrConfigNotFound) {
			return fmt.Errorf("failed to load config: %w", err)
		}
		cfg = nil
	}
	if cfg == nil {
		return fmt.Errorf("no servers configured")
	}

	found := false
	for _, srv := range cfg.Servers {
		if srv.Name == name {
			enabled := true
			srv.Enabled = &enabled
			found = true
			break
		}
	}

	if !found {
		return fmt.Errorf("server %q not found", name)
	}

	if err := saveConfig(userConfigPath(), cfg); err != nil {
		return fmt.Errorf("failed to save config: %w", err)
	}

	fmt.Printf("Server %q enabled\n", name)
	return nil
}

var disableCmd = &cobra.Command{
	Use:   "disable <name>",
	Short: "Disable an MCP server",
	Args:  cobra.ExactArgs(1),
	RunE:  runServerDisable,
}

func init() {
	serverCmd.AddCommand(disableCmd)
}

var runCmd = &cobra.Command{
	Use:   "run",
	Short: "Run leanproxy-mcp as an MCP server (stdio, or Streamable HTTP)",
	Long: `Run leanproxy-mcp as a Model Context Protocol server that proxies
requests to configured MCP servers.

With --stdio it reads JSON-RPC requests from stdin and writes responses to
stdout: one client, the IDE that spawned it.

With --http <host:port> it serves the MCP Streamable HTTP transport at
http://<host:port>/mcp: one shared local gateway that any number of MCP
clients reach by URL, all sharing one set of child servers. It binds
loopback addresses by default, requires a bearer token (the serve token:
--http-token, else $LEANPROXY_SERVE_TOKEN, else
~/.config/leanproxy/serve.token, generated on first start), and rejects
requests whose Host or Origin header is not allowed. --no-auth drops the
token, on a loopback address only.

Exactly one of --stdio and --http is required.

Example:
  leanproxy-mcp server run --stdio
  leanproxy-mcp server run --stdio --config /path/to/config.yaml
  leanproxy-mcp server run --stdio --log-file /tmp/leanproxy.log
  leanproxy-mcp server run --http 127.0.0.1:8765
  leanproxy-mcp server run --http 127.0.0.1:8765 --http-allowed-origins https://app.example
  leanproxy-mcp server run --stdio --exposure passthrough

Exposure: clients with native tool search (Claude Code, Claude Desktop,
Cursor, VS Code) get every upstream tool listed as <server>__<tool>
(passthrough); any other client gets LeanProxy's discovery router
(search_tools, invoke_tool, ...). --exposure forces one mode for every
client; the exposure: config block sets it per client. Mode auto picks
passthrough for a small tool list and the router for a large one
(exposure.auto_max_tokens).`,
	RunE: runServerRun,
}

var runFlags struct {
	stdio              bool
	config             string
	logFile            string
	logLevel           string
	verbose            bool
	http               string
	httpToken          string
	httpAllowedHosts   []string
	httpAllowedOrigins []string
	noAuth             bool
	exposure           string
	idleExit           time.Duration
	dashboardOptional  bool
	endpoints          endpointFlags
}

func init() {
	runCmd.Flags().BoolVar(&runFlags.stdio, "stdio", false, "Run in stdio mode (read JSON-RPC from stdin)")
	runCmd.Flags().StringVar(&runFlags.config, "config", "", "Path to leanproxy_servers.yaml config file")
	runCmd.Flags().StringVar(&runFlags.logFile, "log-file", "", "Path to log file")
	runCmd.Flags().StringVar(&runFlags.logLevel, "log-level", "info", "Log level (debug, info, warn, error)")
	runCmd.Flags().BoolVarP(&runFlags.verbose, "verbose", "v", false, "Enable verbose logging")
	runCmd.Flags().StringVar(&runFlags.http, "http", "", "Serve the MCP Streamable HTTP transport on this address (e.g. 127.0.0.1:8765) instead of stdio")
	runCmd.Flags().StringVar(&runFlags.httpToken, "http-token", "", "Bearer token HTTP clients must send (default: $"+serveTokenEnv+", else ~/.config/leanproxy/serve.token, generated on first start)")
	runCmd.Flags().StringSliceVar(&runFlags.httpAllowedHosts, "http-allowed-hosts", nil, "Extra Host header values accepted by the HTTP front end, beyond the bind host and loopback names (adds to server.http.allowed_hosts)")
	runCmd.Flags().StringSliceVar(&runFlags.httpAllowedOrigins, "http-allowed-origins", nil, "Browser origins (https://app.example) allowed to call the HTTP front end (adds to server.http.allowed_origins)")
	runCmd.Flags().BoolVar(&runFlags.noAuth, "no-auth", false, "Serve --http without a bearer token (only allowed on a loopback address)")
	runCmd.Flags().DurationVar(&runFlags.idleExit, "idle-exit", 0, "With --http: stop once no client has been connected for this long (e.g. 10m); 0 keeps running. Used by `connect`, which starts the gateway on demand")
	runFlags.endpoints.register(runCmd, "")
	// Passed by `connect` when it starts the gateway with the default
	// dashboard address: the dashboard then is a convenience, not a
	// condition for serving MCP.
	runCmd.Flags().BoolVar(&runFlags.dashboardOptional, "dashboard-optional", false, "Keep running without the dashboard or metrics endpoint when its address cannot be bound")
	_ = runCmd.Flags().MarkHidden("dashboard-optional")
	runCmd.Flags().StringVar(&runFlags.exposure, "exposure", "", "Force how the upstream tools are exposed to every client: auto, router, passthrough or hybrid (default: per client, see exposure: in the config)")
	serverCmd.AddCommand(runCmd)

	var healthCmd = &cobra.Command{
		Use:   "health <server_name>",
		Short: "Check if an MCP server is healthy and responding",
		Args:  cobra.ExactArgs(1),
		RunE:  runServerHealth,
	}
	healthCmd.Flags().StringVar(&runFlags.config, "config", "", "Path to leanproxy_servers.yaml config file")
	healthCmd.Flags().DurationVar(&healthTimeout, "timeout", 10*time.Second, "Health check timeout")
	serverCmd.AddCommand(healthCmd)
}

// pinFlushTimeout bounds how long shutdown waits for a pin comparison in
// progress to write the pin file and log its events.
const pinFlushTimeout = 2 * time.Second

func runServerRun(cmd *cobra.Command, args []string) error {
	initLogger(cmd)

	if err := checkRunModeFlags(runFlags.stdio, runFlags.http, runFlags.httpToken, runFlags.noAuth,
		len(runFlags.httpAllowedHosts)+len(runFlags.httpAllowedOrigins) > 0); err != nil {
		return err
	}
	if err := checkIdleExit(runFlags.idleExit, runFlags.http); err != nil {
		return err
	}

	configPath := runFlags.config
	if configPath == "" {
		configPath = userConfigPath()
	}

	ctx := context.Background()

	cfg, err := migrate.LoadConfig(ctx, configPath)
	if err != nil {
		if !errors.Is(err, migrate.ErrConfigNotFound) {
			return fmt.Errorf("failed to load config: %w", err)
		}
		cfg = nil
	}
	if cfg == nil || len(cfg.Servers) == 0 {
		// A shared HTTP gateway may start empty: servers are added later,
		// from the dashboard or with `server add`, and picked up by the
		// config watcher. A stdio proxy with nothing to proxy is a mistake.
		if runFlags.http == "" {
			return fmt.Errorf("no servers configured in %s", configPath)
		}
		if cfg == nil {
			cfg = &migrate.Config{Version: "1.0"}
		}
	}

	// Exposure modes (#322): resolved (and the flag validated) before
	// anything starts.
	exposureResolver, err := newExposureResolver(cfg, runFlags.exposure)
	if err != nil {
		return err
	}

	// The HTTP front end's security settings are resolved before anything
	// starts: a non-loopback address without a token is refused, and the
	// token file is created on first start.
	var httpOpts *streamhttp.Options
	if runFlags.http != "" {
		if err := checkHTTPOrigins(runFlags.httpAllowedOrigins); err != nil {
			return err
		}
		home, _ := os.UserHomeDir()
		token, source, err := httpAuthSettings(runFlags.http, runFlags.httpToken, runFlags.noAuth, os.Getenv(serveTokenEnv), home)
		if err != nil {
			return err
		}
		opts := httpFrontendOptions(cfg, runFlags.http, token, runFlags.httpAllowedHosts, runFlags.httpAllowedOrigins)
		if err := streamhttp.CheckOptions(opts); err != nil {
			return err
		}
		if token == "" {
			slog.Warn("HTTP front end authentication disabled (--no-auth): any local process can drive the upstream servers", "listen", runFlags.http)
		} else {
			slog.Info("HTTP front end authentication enabled", "token_source", source)
		}
		httpOpts = &opts
	}

	// Signals are caught from here on, before anything is started: one
	// that arrives while the servers are starting waits in the channel and
	// begins an orderly shutdown as soon as the proxy is up, instead of
	// killing the process and leaving the servers it already started.
	sigChan := make(chan os.Signal, 2)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	// Claim the MCP port before anything is started: a gateway that loses
	// the race for it (two `connect` starting one at the same moment) must
	// not spawn, and then stop, a full set of upstream servers.
	var mcpListener net.Listener
	if httpOpts != nil {
		ln, err := net.Listen("tcp", httpOpts.Addr)
		if err != nil {
			return fmt.Errorf("HTTP front end: %w", err)
		}
		mcpListener = ln
	}
	// Closed on every return that comes before the front end takes it.
	releaseListener := func() {
		if mcpListener != nil {
			_ = mcpListener.Close()
		}
	}

	telemetryProvider := initTelemetry(ctx, cfg)

	stdioPool := pool.NewStdioPool(5, 5*time.Minute, slog.Default())
	httpPool := pool.NewHTTPClientPool(slog.Default())
	ssePool := pool.NewSSEPool(slog.Default())
	unifiedPool := pool.NewUnifiedPool(stdioPool, httpPool, ssePool, slog.Default())

	reconnect := cfg.EffectiveReconnect()
	// Always push the reconnect settings: the Disabled flag is what makes
	// reconnect.enabled=false a real master switch for crash auto-restart,
	// instead of silently keeping the built-in defaults.
	stdioPool.SetReconnect(pool.ReconnectSettings{
		Disabled:           !reconnect.Enabled,
		MaxRestartAttempts: reconnect.MaxRestartAttempts,
		RestartBackoff:     reconnect.RestartBackoff,
		StableWindow:       reconnect.StableWindow,
	})

	// The server manager applies the config's server list to the pools,
	// now and again whenever the file changes.
	manager := newServerManager(configPath, unifiedPool, slog.Default())

	frontendLabel := "stdio"
	if httpOpts != nil {
		frontendLabel = "http"
	}
	initUsageStore(frontendLabel)

	// Dashboard and /metrics (off unless --dashboard-bind/--metrics-bind),
	// fed from the usage store like `serve`'s. Bound here, before the
	// upstream servers start, for the same reason as the MCP port; the
	// manager's views are empty until attach, further down.
	metricsSrv, dashboardSrv, err := startOptionalEndpoints(runFlags.endpoints, manager, runFlags.dashboardOptional)
	if err != nil {
		releaseListener()
		return err
	}
	var endpointsOnce sync.Once
	stopEndpoints := func() {
		endpointsOnce.Do(func() {
			if metricsSrv != nil {
				_ = metricsSrv.Close()
			}
			if dashboardSrv != nil {
				_ = dashboardSrv.Close()
			}
		})
	}
	defer stopEndpoints()

	// What a previous proxy left running because it was killed is stopped
	// before this one starts its own servers, and this one records what it
	// starts for the next (see pool.SweepOrphans for what it will and will
	// not signal).
	if statusDir, err := statusfile.EnsureDir(); err != nil {
		slog.Warn("upstream servers will not be recorded for cleanup after a crash", "error", err)
	} else {
		pool.SweepOrphans(statusDir, slog.Default())
		stdioPool.EnableChildRegistry(statusDir)
	}

	if manager.start(ctx, cfg) == 0 {
		slog.Warn("no servers started")
	}

	var healthChecker *pool.HealthChecker
	var healthCancel context.CancelFunc
	if reconnect.Enabled && reconnect.HealthInterval > 0 {
		healthChecker = pool.NewHealthChecker(stdioPool, slog.Default())
		healthChecker.SetMaxFailures(reconnect.MaxFailures)
		healthCtx, cancel := context.WithCancel(context.Background())
		healthCancel = cancel
		go healthChecker.Start(healthCtx, reconnect.HealthInterval)
		slog.Info("auto-reconnect enabled",
			"interval", reconnect.HealthInterval,
			"max_failures", reconnect.MaxFailures,
			"max_restart_attempts", reconnect.MaxRestartAttempts,
			"restart_backoff", reconnect.RestartBackoff,
			"stable_window", reconnect.StableWindow)
	}

	var cache toolstore.Cache
	fileCache, err := toolstore.NewFileCache(slog.Default())
	if err != nil {
		slog.Warn("failed to create tool cache, using no-op cache", "error", err)
		cache = toolstore.NewNoOpCache()
	} else {
		cache = fileCache
	}

	statusListen := "stdio"
	if httpOpts != nil {
		statusListen = "http://" + httpOpts.Addr + streamhttp.DefaultEndpoint
	}
	statusStore, err := statusfile.NewFileStatusStore(statusListen, slog.Default())
	if err != nil {
		slog.Warn("failed to create status store", "error", err)
	} else {
		slog.Info("status file enabled", "path", statusStore.GetFilePath())
		updateStdioServerStatusOnce(statusStore, stdioPool)
	}
	flushUsageSnapshotNow()

	// Response token governor (#319), off by default. Built before
	// closePools so shutdown removes its spilled results.
	gov := mcp.NewGovernor(cfg.Response)

	// closePools stops the health checker before closing the pools so no
	// health-triggered restart can race the shutdown sweep and orphan a
	// freshly spawned process. It runs once, from the signal handler or
	// after the stdio front end returns (EOF / shutdown).
	refreshCtx, stopRefresh := context.WithCancel(ctx)
	var closeOnce sync.Once
	// pinner is set once the handler is built, further down.
	var pinner *toolpin.Pinner
	closePools := func() {
		closeOnce.Do(func() {
			// The dashboard port is released first: while the pools stop
			// (seconds) the MCP port is already free, and a gateway that
			// `connect` starts in that window must find both free.
			stopEndpoints()
			// A pin comparison in progress has already shown its result
			// to the client: let it reach the pin file and the log.
			if !pinner.Wait(pinFlushTimeout) {
				slog.Warn("tool pinning: a pin file update was still in progress at shutdown")
			}
			// Also stops the status publisher: nothing rewrites the
			// status file from here on.
			stopRefresh()
			if healthCancel != nil {
				healthCancel()
			}
			if healthChecker != nil {
				healthChecker.Stop()
			}
			// The three pools and the telemetry flush stop side by side.
			// The stdio pool bounds itself (grace period, then SIGKILL)
			// and is always waited for: its children must be gone. A
			// remote upstream that does not answer its close is not
			// worth outliving the service manager's patience for.
			stdioDone := make(chan struct{})
			go func() {
				defer close(stdioDone)
				_ = stdioPool.Close()
			}()
			remoteDone := make(chan struct{})
			go func() {
				defer close(remoteDone)
				var wg sync.WaitGroup
				wg.Add(3)
				go func() { defer wg.Done(); _ = httpPool.Close() }()
				go func() { defer wg.Done(); _ = ssePool.Close() }()
				go func() {
					defer wg.Done()
					shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					if err := telemetryProvider.Shutdown(shutdownCtx); err != nil {
						slog.Warn("telemetry: shutdown error", "error", err)
					}
				}()
				wg.Wait()
			}()
			<-stdioDone
			timer := time.NewTimer(remotePoolCloseTimeout)
			defer timer.Stop()
			select {
			case <-remoteDone:
			case <-timer.C:
				slog.Warn("remote upstream servers did not close in time, exiting anyway", "waited", remotePoolCloseTimeout)
			}
			gov.Close()
			flushUsageSnapshotNow()
		})
	}

	// shutdown tracks the signals: the first starts the orderly shutdown,
	// one more during it means "now" (a stop that takes too long, an
	// impatient Ctrl-C): the children are killed outright and the process
	// exits.
	var shuttingDown atomic.Bool
	forceExit := func() {
		slog.Warn("second signal during shutdown: killing the upstream servers and exiting now")
		if statusStore != nil {
			statusStore.RemoveFile()
		}
		stdioPool.Kill()
		os.Exit(1)
	}
	// beginShutdown runs once, at the very start of a shutdown whatever
	// started it (a signal, --idle-exit, the client closing stdin).
	var beginOnce sync.Once
	beginShutdown := func() {
		beginOnce.Do(func() {
			shuttingDown.Store(true)
			stopEndpoints()
			// The HTTP front end gives requests in flight up to
			// httpShutdownGrace; the pools do not wait that long for it.
			go func() {
				time.Sleep(poolCloseDelay)
				closePools()
			}()
		})
	}

	// httpSig is the front end's view of the first signal.
	httpSig := make(chan os.Signal, 1)
	go func() {
		for sig := range sigChan {
			if shuttingDown.Load() {
				forceExit()
			}
			if httpOpts != nil {
				shuttingDown.Store(true)
				httpSig <- sig
				continue
			}
			shuttingDown.Store(true)
			go func() {
				slog.Info("shutting down server")
				if statusStore != nil {
					statusStore.RemoveFile()
				}
				stopEndpoints()
				closePools()
				os.Exit(0)
			}()
		}
	}()

	handler := mcp.NewHandlerWithToolStore(unifiedPool, slog.Default(), cache)
	handler.SetExposure(exposureResolver)
	for _, srv := range cfg.Servers {
		if srv.TimeoutValue > 0 {
			handler.SetTimeout(srv.Name, srv.TimeoutValue)
		}
	}

	// search_tools index (#305): BM25 by default, hybrid (BM25 + embedding
	// similarity) only when tool_search.hybrid is enabled.
	configureToolSearch(refreshCtx, handler, cfg.ToolSearch)

	// Tool pinning (#310): every refresh below is compared with the pins
	// before its tools reach the cache.
	pinner = newToolPinner(cfg)
	pins := mcp.NewToolPins(pinner)
	handler.SetToolPins(pins)
	slog.Info(pins.Summary())

	// Serve immediately from the persistent tool cache and refresh every
	// server's tools in the background (#297): no request ever waits for
	// another server's tools/list.
	handler.LoadPersistentToolCache()
	handler.StartBackgroundRefresh(refreshCtx)

	// Token Firewall: the same redaction + injection middlewares `serve`
	// runs, on by default (built-in patterns when there is no bouncer block).
	firewall := mcp.NewFirewall(cfg.Bouncer, cfg.Injection)

	// Response cache (issue #299), off by default. It MUST be installed
	// outermost, ahead of the firewall middlewares: see the ordering
	// explanation on mcp.ResponseCache.
	respCache := mcp.NewResponseCache(cfg.ResponseCache)
	respCache.SetToolSource(handler)

	// Per-tool policy (#314): allow / deny / confirm per tool, and no
	// calls to tools a server does not advertise.
	pol := newPolicy(cfg, firewall)
	handler.SetPolicy(pol)
	slog.Info(pol.Summary())
	gov.SetInjectionGuard(firewall.Injection)
	handler.SetGovernor(gov)
	slog.Info(gov.Summary())
	// Call log: the last tool calls (who, what, how long, how it ended),
	// for the dashboard. In memory only, never arguments or results.
	callLog := mcp.NewCallLog(0)
	handler.Use(tracedMiddlewares(handler, respCache, firewall, pins, pol, gov, handler.CallLogMiddleware(callLog))...)
	// Code mode (#325, experimental, -tags codemode only): innermost, so
	// execute_code itself and every tool call its program makes pass
	// every stage above.
	installCodeMode(handler, cfg)

	// Server-to-client requests, progress and resource updates from the
	// upstreams (#308): per-server policy (allow_sampling, roots), the same
	// firewall on relayed traffic.
	handler.ConfigureRelay(cfg.Servers)
	handler.SetRelayFirewall(firewall)
	handler.AttachUpstreamRelay(refreshCtx)
	logFirewallStatus(firewall)
	logResponseCacheStatus(respCache)
	metrics.SetResponseCacheProvider(func() metrics.ResponseCacheMetric {
		return toMetricsResponseCache(respCache)
	})
	metrics.SetResponseGovernorProvider(gov.Stats)

	// The dashboard's servers / clients / calls views get their data.
	manager.attach(handler, callLog, pinner, statusListen)
	// Hot reload of the server list: on a change of the config file and,
	// for the long-lived HTTP gateway, on SIGHUP. A stdio proxy keeps the
	// default SIGHUP behavior (exit when its terminal goes away).
	go manager.watch(refreshCtx)
	if httpOpts != nil {
		go reloadOnSignal(refreshCtx, manager)
	}
	if statusStore != nil {
		go manager.publishStatus(refreshCtx, statusStore)
	}
	if dashboardSrv != nil && statusStore != nil {
		statusStore.SetDashboard("http://" + dashboardSrv.Addr)
	}

	if httpOpts != nil {
		// The front end closes its listener first when it stops, whatever
		// made it stop: that is where the shutdown begins.
		ln := &closeHookListener{Listener: mcpListener, onClose: beginShutdown}
		err := handleHTTP(handler, *httpOpts, ln, httpSig, closePools, statusStore, runFlags.idleExit)
		// Also on the paths where the front end never started.
		if statusStore != nil {
			statusStore.RemoveFile()
		}
		return err
	}

	frontendOpts := stdioFrontendOptions{
		MaxConcurrent: cfg.EffectiveMaxConcurrentRequests(),
		ShutdownGrace: defaultStdioShutdownGrace,
		MaxLineBytes:  cfg.EffectiveMaxLineBytes(),
	}
	return handleStdio(ctx, handler, frontendOpts, closePools, statusStore)
}

// configureToolSearch builds the handler's search_tools index from the
// `tool_search:` config block and, when hybrid mode is enabled, starts the
// background embedding of tool descriptions (stopped with ctx). A hybrid
// block whose embedder cannot be created leaves search_tools on BM25.
func configureToolSearch(ctx context.Context, handler *mcp.Handler, cfg *toolsearch.Config) {
	ix := handler.ConfigureToolSearch(cfg.Options())
	if !cfg.HybridEnabled() {
		return
	}
	emb, err := embedder.NewFromConfig(cfg.Hybrid.Embedder, slog.Default())
	if err != nil {
		slog.Warn("tool_search.hybrid: embedder unavailable, search_tools uses BM25 only", "error", err)
		return
	}
	context.AfterFunc(ctx, func() { _ = emb.Close() })
	ix.EnableHybrid(ctx, toolSearchEmbedder{emb})
	slog.Info("tool search: hybrid ranking enabled", "provider", cfg.Hybrid.Embedder.Provider)
}

// toolSearchEmbedder adapts a pkg/cache/embedder client to
// toolsearch.Embedder.
type toolSearchEmbedder struct{ emb embedder.Embedder }

func (a toolSearchEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	out, err := a.emb.Embed(ctx, embedder.EmbedRequest{ToolName: text})
	if err != nil {
		return nil, err
	}
	return out.Vector, nil
}

// logFirewallStatus logs the one-line firewall summary at startup, plus a
// warning when redaction was explicitly turned off.
func logFirewallStatus(fw *mcp.Firewall) {
	slog.Info(fw.Summary())
	if !fw.Redaction.Enabled() {
		slog.Warn("bouncer: secret redaction explicitly disabled in config; secrets will pass through verbatim")
	}
}

// logResponseCacheStatus logs whether the response cache (issue #299) is
// active. It stays silent when disabled, since that is the default.
func logResponseCacheStatus(rc *mcp.ResponseCache) {
	if rc.Enabled() {
		slog.Info("response cache enabled")
	}
}

// toMetricsResponseCache adapts a *mcp.ResponseCache's stats to the metrics
// package's own type, so pkg/metrics never needs to import pkg/mcp.
func toMetricsResponseCache(rc *mcp.ResponseCache) metrics.ResponseCacheMetric {
	s := rc.Stats()
	return metrics.ResponseCacheMetric{
		Enabled:   rc.Enabled(),
		Hits:      s.Hits,
		Misses:    s.Misses,
		Evictions: s.Evictions,
		Bytes:     s.Bytes,
		Entries:   s.Entries,
	}
}

func updateStdioServerStatusOnce(statusStore *statusfile.FileStatusStore, stdioPool *pool.StdioPool) {
	if statusStore == nil || stdioPool == nil {
		return
	}

	servers := stdioPool.ListServers()
	statuses := make([]statusfile.ServerStatus, 0, len(servers))

	for _, name := range servers {
		state, _ := stdioPool.GetServerState(name)
		stats, _ := stdioPool.GetServerStats(name)

		status := statusfile.ServerStatus{
			Name:         name,
			RequestCount: stats.RequestCount,
			ErrorCount:   stats.ErrorCount,
			RestartCount: stats.RestartCount,
		}

		switch state {
		case pool.StateIdle, pool.StateRunning, pool.StateBusy:
			status.Status = "running"
		case pool.StateError:
			status.Status = "error"
		case pool.StateStopped, pool.StateStopping:
			status.Status = "stopped"
		default:
			status.Status = "unknown"
		}

		statuses = append(statuses, status)
	}

	statusStore.UpdateServers(statuses)
}

func runServerDisable(cmd *cobra.Command, args []string) error {
	name := args[0]

	cfg, err := migrate.LoadConfig(context.Background(), userConfigPath())
	if err != nil {
		if !errors.Is(err, migrate.ErrConfigNotFound) {
			return fmt.Errorf("failed to load config: %w", err)
		}
		cfg = nil
	}
	if cfg == nil {
		return fmt.Errorf("no servers configured")
	}

	found := false
	for _, srv := range cfg.Servers {
		if srv.Name == name {
			enabled := false
			srv.Enabled = &enabled
			found = true
			break
		}
	}

	if !found {
		return fmt.Errorf("server %q not found", name)
	}

	if err := saveConfig(userConfigPath(), cfg); err != nil {
		return fmt.Errorf("failed to save config: %w", err)
	}

	fmt.Printf("Server %q disabled\n", name)
	return nil
}

func saveConfig(path string, cfg *migrate.Config) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}

	data, err := migrate.MarshalConfig(cfg)
	if err != nil {
		return err
	}

	return os.WriteFile(path, data, 0600)
}

func joinStrings(strs []string) string {
	result := ""
	for _, s := range strs {
		result += s + " "
	}
	return result
}

// handleStdio runs the concurrent stdio front end on os.Stdin/os.Stdout
// until EOF or a `shutdown` request, then runs cleanup (which stops the
// health checker and closes the pools, so no child process is orphaned).
func handleStdio(ctx context.Context, handler *mcp.Handler, opts stdioFrontendOptions, cleanup func(), statusStore *statusfile.FileStatusStore) error {
	slog.Info("leanproxy-mcp stdio mode started", "max_concurrent_requests", opts.MaxConcurrent)

	defer func() {
		if statusStore != nil {
			statusStore.RemoveFile()
		}
	}()

	err := serveStdio(ctx, os.Stdin, os.Stdout, handler, opts)
	cleanup()
	return err
}

func writeStdioResponse(writer *bufio.Writer, resp *mcp.Response) {
	if resp != nil && resp.Result == nil && resp.Error == nil {
		// Belt-and-braces: Handler.HandleRequest already guards against this,
		// but the writer never emits invalid JSON-RPC (neither result nor
		// error) regardless of how the response reached it.
		slog.Error("stdio: response had neither result nor error, replacing with internal error", "id", resp.ID)
		resp = &mcp.Response{
			JSONRPC: mcp.JSONRPCVersion,
			Error:   mcp.NewError(mcp.ErrCodeInternalError, "internal error: empty response"),
			ID:      resp.ID,
		}
	}

	data, err := json.Marshal(resp)
	if err != nil {
		slog.Error("failed to marshal response", "error", err)
		return
	}
	writeJSONLine(writer, data)
	writer.Flush()
}

func trimStdioNewline(data []byte) []byte {
	if len(data) > 0 && data[len(data)-1] == '\n' {
		data = data[:len(data)-1]
	}
	if len(data) > 0 && data[len(data)-1] == '\r' {
		data = data[:len(data)-1]
	}
	return data
}

var healthTimeout time.Duration

func runServerHealth(cmd *cobra.Command, args []string) error {
	serverName := args[0]

	info, err := statusfile.ReadCurrentStatus()
	hasRunningInstance := err == nil && info != nil

	if hasRunningInstance {
		for _, s := range info.Servers {
			if s.Name == serverName && s.Status == "running" {
				var uptime time.Duration
				if s.Uptime != "" {
					uptime, _ = time.ParseDuration(s.Uptime)
				}
				fmt.Printf("✓ Server %q is healthy (status: running, uptime: %v)\n", serverName, uptime)
				fmt.Printf("  Note: Connected to running LeanProxy instance (PID: %d)\n", info.PID)
				return nil
			}
		}
		if info.PID > 0 {
			fmt.Printf("Note: Found running LeanProxy (PID: %d) but server %q may have stopped\n", info.PID, serverName)
			fmt.Printf("      Attempting to restart server...\n")
		}
	}

	configPath := runFlags.config
	if configPath == "" {
		configPath = userConfigPath()
	}

	ctx := context.Background()

	cfg, err := migrate.LoadConfig(ctx, configPath)
	if err != nil {
		if !errors.Is(err, migrate.ErrConfigNotFound) {
			return fmt.Errorf("failed to load config: %w", err)
		}
		cfg = nil
	}
	if cfg == nil {
		return fmt.Errorf("no servers configured in %s", configPath)
	}

	var serverCfg *migrate.ServerConfig
	for _, s := range cfg.Servers {
		if s.Name == serverName {
			serverCfg = s
			break
		}
	}
	if serverCfg == nil {
		return fmt.Errorf("server %q not found in config", serverName)
	}

	if serverCfg.Enabled != nil && !*serverCfg.Enabled {
		return fmt.Errorf("server %q is disabled", serverName)
	}

	logger := slog.Default()

	stdioP := pool.NewStdioPool(2, healthTimeout, logger)
	httpP := pool.NewHTTPClientPool(logger)
	sseP := pool.NewSSEPool(logger)

	switch serverCfg.Transport {
	case "stdio":
		if err := stdioP.StartServer(ctx, serverCfg); err != nil {
			return fmt.Errorf("failed to start stdio server: %w", err)
		}
	case "http":
		if err := httpP.StartServer(ctx, serverCfg); err != nil {
			return fmt.Errorf("failed to start http server: %w", err)
		}
	case "sse":
		if err := sseP.StartServer(ctx, serverCfg); err != nil {
			return fmt.Errorf("failed to start sse server: %w", err)
		}
	default:
		return fmt.Errorf("unsupported transport type: %s", serverCfg.Transport)
	}

	start := time.Now()

	initialized := false
	var resp *pool.Response
	var healthErr error

	switch serverCfg.Transport {
	case "stdio":
		_, initErr := stdioP.SendRequestToServerWithID(ctx, serverName, mcp.MethodInitialize, []byte(`{"protocolVersion":"`+mcp.LatestProtocolVersion+`","capabilities":{},"clientInfo":{"name":"leanproxy-healthcheck","version":"1.0"}}`), healthTimeout, 1)
		if initErr != nil {
			return fmt.Errorf("failed to initialize server: %w", initErr)
		}
		initialized = true
		resp, healthErr = stdioP.SendRequestToServerWithID(ctx, serverName, mcp.MethodPing, nil, healthTimeout, 2)
	case "http":
		resp, healthErr = httpP.SendRequestToServerWithID(ctx, serverName, mcp.MethodPing, nil, healthTimeout, 1)
	case "sse":
		resp, healthErr = sseP.SendRequestToServerWithID(ctx, serverName, mcp.MethodPing, nil, healthTimeout, 1)
	}
	elapsed := time.Since(start)

	if healthErr != nil {
		return fmt.Errorf("health check failed for %q: %w", serverName, healthErr)
	}

	if resp != nil && resp.Error != nil {
		return fmt.Errorf("health check returned error for %q: %s", serverName, resp.Error.Message)
	}

	fmt.Printf("✓ Server %q is healthy (latency: %v)\n", serverName, elapsed)
	if initialized {
		if hasRunningInstance {
			fmt.Printf("  Note: Server was stopped in running LeanProxy, restarted successfully\n")
		} else {
			fmt.Printf("  Note: Started new LeanProxy instance for health check\n")
		}
	}
	return nil
}

const (
	// poolCloseDelay is how long after a shutdown began the upstream
	// servers start being stopped. The HTTP front end waits up to
	// httpShutdownGrace for requests in flight; letting the pools wait for
	// all of it, then for their own grace periods, used to add up to more
	// than a service manager allows (launchd: about 20 s). A request still
	// running after this delay fails as its server stops.
	poolCloseDelay = 2 * time.Second
	// remotePoolCloseTimeout bounds the wait for HTTP and SSE upstreams
	// (and the telemetry flush) to close, counted once the stdio servers
	// are stopped.
	remotePoolCloseTimeout = 5 * time.Second
)

// closeHookListener calls onClose, once, right before closing the listener
// it wraps.
type closeHookListener struct {
	net.Listener
	once    sync.Once
	onClose func()
}

func (l *closeHookListener) Close() error {
	l.once.Do(l.onClose)
	return l.Listener.Close()
}

// startOptionalEndpoints is endpointFlags.startEndpoints, except that with
// optional set an address that cannot be bound turns that endpoint off
// (with a warning) instead of failing the start. Only a failure to listen
// is forgiven: a refused configuration (a non-loopback bind without a
// token) stays an error.
func startOptionalEndpoints(f endpointFlags, admin dashboard.Admin, optional bool) (metricsSrv, dashboardSrv *http.Server, err error) {
	for attempt := 0; ; attempt++ {
		metricsSrv, dashboardSrv, err = f.startEndpoints(admin)
		var opErr *net.OpError
		if err == nil || !optional || attempt >= 2 || !errors.As(err, &opErr) || opErr.Op != "listen" {
			return metricsSrv, dashboardSrv, err
		}
		// startEndpoints binds the metrics endpoint first and names the
		// endpoint that failed.
		if strings.Contains(err.Error(), "dashboard endpoint") {
			slog.Warn("dashboard address is not available, continuing without the dashboard (the MCP front end is not affected)",
				"bind", f.dashboardBind, "error", err)
			f.dashboardBind = "off"
		} else {
			slog.Warn("metrics address is not available, continuing without the metrics endpoint (the MCP front end is not affected)",
				"bind", f.metricsBind, "error", err)
			f.metricsBind = "off"
		}
	}
}

package cmd

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/mmornati/leanproxy-mcp/internal/logx"
	"github.com/spf13/cobra"
)

var RootCmd = &cobra.Command{
	Use:   "leanproxy-mcp",
	Short: "LeanProxy MCP - one MCP server in front of all your MCP servers",
	Long: `LeanProxy MCP aggregates your MCP servers behind one, to spend fewer tokens on
tool definitions and results and to keep secrets and untrusted tools in check.

An MCP client reaches it in one of these ways:
  - "leanproxy-mcp connect": the client's stdio command; relays to one gateway
    shared by every client, started on demand
  - "leanproxy-mcp server run --http ADDR": the shared gateway itself
  - "leanproxy-mcp server run --stdio": a proxy of its own for one client

It also redacts secrets, applies a per-tool policy, pins tool definitions,
caches and trims results, and installs servers from the MCP Registry.

For full documentation, see: https://github.com/mmornati/leanproxy-mcp#readme`,
	SilenceUsage: true,
}

var GlobalConfigPath string
var DryRunEnabled bool

func Execute() error {
	// Registered here rather than in an init() in completion.go: Go runs a
	// package's init() functions in filename order, and "completion.go"
	// sorts before "root.go", so registering flag completions from an
	// init() there ran before the persistent flags below existed on
	// RootCmd. By the time Execute is called, every package init() (in
	// this file and every other) has already run, so the flags are
	// guaranteed to exist.
	registerCustomCompletions(RootCmd)
	return RootCmd.Execute()
}

func init() {
	RootCmd.PersistentFlags().BoolP("verbose", "v", false, "Enable verbose logging")
	RootCmd.PersistentFlags().String("log-level", "info", "Log level (debug, info, warn, error)")
	RootCmd.PersistentFlags().StringVar(&GlobalConfigPath, "config", "", "Path to leanproxy_servers.yaml config file")
	RootCmd.PersistentFlags().BoolP("dry-run", "n", false, "Preview actions without making changes")
	RootCmd.PersistentFlags().String("log-file", "", "Path to log file (logs to stderr if not specified)")
}

func initLogger(cmd *cobra.Command) {
	logFile, _ := cmd.Flags().GetString("log-file")
	logLevelStr, _ := cmd.Flags().GetString("log-level")
	verbose, _ := cmd.Flags().GetBool("verbose")

	var level slog.Level
	switch logLevelStr {
	case "debug":
		level = slog.LevelDebug
	case "info":
		level = slog.LevelInfo
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}

	if verbose {
		level = slog.LevelDebug
	}

	var handler slog.Handler

	if logFile != "" {
		dir := filepath.Dir(logFile)
		if err := os.MkdirAll(dir, 0750); err != nil {
			slog.Warn("failed to create log directory", "path", dir, "error", err)
		}
		// Rotated at 20 MiB (one ".1" backup): a long-running proxy must
		// not fill the disk with its own log.
		f, err := logx.OpenRotating(logFile, 0)
		if err != nil {
			slog.Warn("failed to open log file", "path", logFile, "error", err)
			handler = slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})
		} else {
			handler = slog.NewTextHandler(f, &slog.HandlerOptions{Level: level})
		}
		// A gateway started by `connect` has its stderr appended to
		// "<log file>.stderr" by its parent, where nothing rotates it
		// (it holds what bypasses the logger: a crash, the runtime's own
		// messages). Cut it at start when it grew past its cap.
		if cut, err := logx.CapAppendFile(os.Stderr, logFile+".stderr", 0); err != nil {
			defer func() { slog.Warn("failed to cap the stderr file", "path", logFile+".stderr", "error", err) }()
		} else if cut {
			defer func() {
				slog.Info("stderr file was over its size limit: its tail was moved to a backup and it was emptied", "path", logFile+".stderr", "backup", logFile+".stderr.1")
			}()
		}
	} else {
		handler = slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})
	}

	logger := slog.New(handler)
	slog.SetDefault(logger)
}

func verboseEnabled(cmd *cobra.Command) bool {
	v, err := cmd.Flags().GetBool("verbose")
	if err != nil {
		return false
	}
	return v
}

func logError(format string, args ...interface{}) {
	slog.Error(fmt.Sprintf(format, args...))
	os.Exit(1)
}

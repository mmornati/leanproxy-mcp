package cmd

import (
	"errors"

	"github.com/spf13/cobra"
)

// errServeRemoved is what `leanproxy-mcp serve` answers since its
// line-delimited JSON-RPC over TCP front end, which no MCP client speaks,
// was removed.
var errServeRemoved = errors.New("`leanproxy-mcp serve` was removed: no MCP client speaks its line-delimited TCP protocol.\n" +
	"To run a shared gateway, use:        leanproxy-mcp server run --http 127.0.0.1:8765\n" +
	"To connect an MCP client, have it run: leanproxy-mcp connect")

// serveCmd only explains what replaced it. It takes any flag (an old
// service file or client config still passes serve's) and starts nothing.
var serveCmd = &cobra.Command{
	Use:                "serve",
	Short:              "Removed: use `server run --http` or `connect`",
	Long:               errServeRemoved.Error(),
	Hidden:             true,
	DisableFlagParsing: true,
	SilenceUsage:       true,
	RunE: func(*cobra.Command, []string) error {
		return errServeRemoved
	},
}

func init() {
	RootCmd.AddCommand(serveCmd)
}

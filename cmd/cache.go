package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/mmornati/leanproxy-mcp/pkg/toolstore"
	"github.com/spf13/cobra"
)

var cacheCmd = &cobra.Command{
	Use:   "cache",
	Short: "Inspect and manage the tool cache",
	Long:  `Inspect the persisted tool cache to see what tools have been indexed from MCP servers.`,
	PreRunE: func(cmd *cobra.Command, _ []string) error {
		if cacheFlags.semantic {
			cmd.SilenceUsage = true
			return errSemanticCacheRemoved
		}
		return nil
	},
	Run: runCache,
}

var cacheFlags struct {
	server   string
	list     bool
	search   string
	jsonOut  bool
	clear    bool
	location bool
	semantic bool
}

// cacheStatsCmd and --semantic reported on the prompt-cache injection and
// the semantic cache of the removed `serve` command. They stay, hidden, to
// say so: without the subcommand, `cache stats` would print the tool cache
// location as if nothing had changed.
var cacheStatsCmd = &cobra.Command{
	Use:                "stats",
	Short:              "Removed with the serve command",
	Long:               errCacheStatsRemoved.Error(),
	Hidden:             true,
	DisableFlagParsing: true,
	SilenceUsage:       true,
	RunE: func(*cobra.Command, []string) error {
		return errCacheStatsRemoved
	},
}

var (
	errCacheStatsRemoved = errors.New("`leanproxy-mcp cache stats` was removed: it reported on the Anthropic prompt-cache injection of the removed `serve` command. " +
		"For the tokens LeanProxy saves, use `leanproxy-mcp report`")
	errSemanticCacheRemoved = errors.New("`leanproxy-mcp cache --semantic` was removed: it reported on the semantic cache of the removed `serve` command. " +
		"For the exact-match response cache, see `response_cache` in the configuration and `leanproxy-mcp report`")
)

func init() {
	cacheCmd.Flags().BoolVar(&cacheFlags.list, "list", false, "List all servers with cached tools")
	cacheCmd.Flags().StringVar(&cacheFlags.server, "server", "", "Show cached tools for a specific server")
	cacheCmd.Flags().StringVar(&cacheFlags.search, "search", "", "Search cached tools by name or description")
	cacheCmd.Flags().BoolVar(&cacheFlags.jsonOut, "json", false, "Output in JSON format")
	cacheCmd.Flags().BoolVar(&cacheFlags.clear, "clear", false, "Clear cache for specified server (use --server)")
	cacheCmd.Flags().BoolVar(&cacheFlags.location, "location", false, "Show the cache directory location")
	cacheCmd.Flags().BoolVar(&cacheFlags.semantic, "semantic", false, "Removed with the serve command")
	_ = cacheCmd.Flags().MarkHidden("semantic")
	cacheCmd.MarkFlagsMutuallyExclusive("clear", "list", "search", "location")
	RootCmd.AddCommand(cacheCmd)

	cacheCmd.AddCommand(cacheStatsCmd)
}

func runCache(cmd *cobra.Command, args []string) {
	if cacheFlags.location {
		showCacheLocation()
		return
	}

	if cacheFlags.clear {
		clearCache()
		return
	}

	if cacheFlags.list {
		listCachedServers()
		return
	}

	if cacheFlags.search != "" {
		searchAllServers(cacheFlags.search)
		return
	}

	if cacheFlags.server != "" {
		showServerCache(cacheFlags.server, cacheFlags.search)
		return
	}

	showCacheLocation()
	fmt.Println("\nUse --help to see available options")
}

func showCacheLocation() {
	fc, err := toolstore.NewFileCache(nil)
	if err != nil {
		fmt.Printf("Error: %v\n", err)
		return
	}
	fmt.Printf("Tool cache location: %s\n", fc.GetCacheDir())
}

func listCachedServers() {
	fc, err := toolstore.NewFileCache(nil)
	if err != nil {
		fmt.Printf("Error accessing cache: %v\n", err)
		return
	}

	servers, err := fc.ListCachedServers()
	if err != nil {
		fmt.Printf("Error listing cache: %v\n", err)
		return
	}

	if len(servers) == 0 {
		fmt.Println("No cached tool data found")
		return
	}

	fmt.Printf("Servers with cached tools (%d):\n\n", len(servers))
	for _, name := range servers {
		fmt.Printf("  - %s\n", name)
	}
	fmt.Println("\nUse --server <name> to see tools for a specific server")
}

func showServerCache(serverName string, searchQuery string) {
	fc, err := toolstore.NewFileCache(nil)
	if err != nil {
		fmt.Printf("Error accessing cache: %v\n", err)
		return
	}

	tools, err := fc.GetTools(serverName)
	if err != nil {
		fmt.Printf("Error reading cache for %s: %v\n", serverName, err)
		return
	}

	if len(tools) == 0 {
		fmt.Printf("No cached tools found for server: %s\n", serverName)
		return
	}

	fmt.Printf("Cached tools for %s (%d total):\n\n", serverName, len(tools))

	searchLower := strings.ToLower(searchQuery)

	for _, tool := range tools {
		if searchQuery != "" {
			combined := strings.ToLower(tool.Name + " " + tool.Description)
			if !strings.Contains(combined, searchLower) {
				continue
			}
		}

		if cacheFlags.jsonOut {
			data, _ := json.MarshalIndent(tool, "", "  ")
			fmt.Println(string(data))
		} else {
			fmt.Printf("  %s\n", tool.Name)
			if tool.Description != "" {
				fmt.Printf("    %s\n", tool.Description)
			}
			if len(tool.InputSchema) > 0 {
				var schema map[string]interface{}
				if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
					continue
				}
				if props, ok := schema["properties"].(map[string]interface{}); ok {
					fmt.Printf("    Parameters:\n")
					for paramName, prop := range props {
						if propMap, ok := prop.(map[string]interface{}); ok {
							paramType, _ := propMap["type"].(string)
							fmt.Printf("      - %s (%s)\n", paramName, paramType)
						}
					}
				}
			}
		}
	}
}

func searchAllServers(query string) {
	fc, err := toolstore.NewFileCache(nil)
	if err != nil {
		fmt.Printf("Error accessing cache: %v\n", err)
		return
	}

	servers, err := fc.ListCachedServers()
	if err != nil {
		fmt.Printf("Error listing cache: %v\n", err)
		return
	}

	if len(servers) == 0 {
		fmt.Println("No cached tool data found")
		return
	}

	queryLower := strings.ToLower(query)
	totalMatches := 0

	for _, serverName := range servers {
		tools, err := fc.GetTools(serverName)
		if err != nil {
			continue
		}

		serverMatches := 0
		for _, tool := range tools {
			combined := strings.ToLower(tool.Name + " " + tool.Description)
			if strings.Contains(combined, queryLower) {
				serverMatches++
				totalMatches++
			}
		}

		if serverMatches > 0 {
			fmt.Printf("\n%s (%d matches):\n", serverName, serverMatches)
			for _, tool := range tools {
				combined := strings.ToLower(tool.Name + " " + tool.Description)
				if strings.Contains(combined, queryLower) {
					if cacheFlags.jsonOut {
						data, _ := json.MarshalIndent(tool, "", "  ")
						fmt.Println(string(data))
					} else {
						fmt.Printf("  %s\n", tool.Name)
						if tool.Description != "" {
							desc := tool.Description
							if len(desc) > 200 {
								desc = desc[:200] + "..."
							}
							fmt.Printf("    %s\n", desc)
						}
					}
				}
			}
		}
	}

	if totalMatches == 0 {
		fmt.Printf("No tools found matching: %s\n", query)
	} else {
		fmt.Printf("\nTotal: %d matches across %d servers\n", totalMatches, len(servers))
	}
}

func clearCache() {
	if cacheFlags.server == "" {
		fmt.Println("Error: --clear requires --server <name>")
		return
	}

	fc, err := toolstore.NewFileCache(nil)
	if err != nil {
		fmt.Printf("Error accessing cache: %v\n", err)
		return
	}

	if err := fc.Invalidate(cacheFlags.server); err != nil {
		fmt.Printf("Error clearing cache for %s: %v\n", cacheFlags.server, err)
		return
	}

	fmt.Printf("Cache cleared for server: %s\n", cacheFlags.server)
}

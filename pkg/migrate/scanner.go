package migrate

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

type DiscoveredServer struct {
	Name      string
	Source    string
	Transport TransportType
	Stdio     *StdioConfig
	HTTP      *HTTPConfig
	Enabled   *bool
	// SourcePath is the file the entry was read from.
	SourcePath string
	// Workspace is set for an entry read from the current working
	// directory (a repository's .vscode/mcp.json) rather than from the
	// user's own home or application config directories. Whoever wrote the
	// repository controls such an entry, so it is shown as such, imported
	// disabled, and left out of unattended (--yes) imports unless asked for.
	Workspace bool
}

type Scanner interface {
	Name() string
	Scan(ctx context.Context) ([]DiscoveredServer, error)
}

func ExecutableExists(cmd string) bool {
	_, err := exec.LookPath(cmd)
	return err == nil
}

func homeDir() string {
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	return os.Getenv("USERPROFILE")
}

func expandPath(path string) string {
	if path == "" {
		return ""
	}
	if path == "~" {
		return homeDir()
	}
	if len(path) > 1 && path[:2] == "~/" {
		return filepath.Join(homeDir(), path[2:])
	}
	return path
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func validateTransport(transport string) (TransportType, error) {
	switch transport {
	case "stdio":
		return TransportStdio, nil
	case "http":
		return TransportHTTP, nil
	case "sse":
		return TransportSSE, nil
	default:
		return "", fmt.Errorf("invalid transport type: %s", transport)
	}
}

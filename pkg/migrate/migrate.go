package migrate

import (
	"context"
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

type ScanResult struct {
	Scanners []string
	Servers  []DiscoveredServer
	// Skipped are entries that run LeanProxy itself (see
	// IsLeanProxyServer); they are not imported.
	Skipped []DiscoveredServer
	// Warnings are files or entries that could not be read. They do not
	// stop the scan of the other files.
	Warnings []error
}

type MigrationSummary struct {
	OpenCodeCount int
	ClaudeCount   int
	// ClaudeDesktopCount counts Claude Desktop's servers.
	ClaudeDesktopCount int
	VSCodeCount        int
	CursorCount        int
	GenericCount       int
	TotalServers       int
}

func (s *MigrationSummary) Total() int {
	return s.OpenCodeCount + s.ClaudeCount + s.ClaudeDesktopCount + s.VSCodeCount + s.CursorCount + s.GenericCount
}

type ImportResult struct {
	Imported   int
	Duplicates int
	Errors     []error
	Validation *ValidationResult
	// BackupPath is where the previous content of the target was kept, when
	// the target already existed.
	BackupPath string
	// WorkspaceDisabled names the imported servers that came from the
	// working directory and were therefore written with enabled: false.
	WorkspaceDisabled []string
	// WorkspaceSkipped names the working-directory entries left out of an
	// unattended import (ImportOptions.Yes without IncludeWorkspace).
	WorkspaceSkipped []string
	// Invalid lists the entries that were not written because they would
	// not pass the config's validation.
	Invalid []InvalidServer
}

// InvalidServer is a discovered entry Import refused to write.
type InvalidServer struct {
	Name   string
	Source string
	Err    error
}

type Migrator struct {
	scanners []Scanner
}

func NewMigrator() *Migrator {
	return &Migrator{
		scanners: []Scanner{
			&OpenCodeScanner{},
			&ClaudeScanner{},
			&ClaudeDesktopScanner{},
			&VSCodeScanner{},
			&CursorScanner{},
			&GenericScanner{},
		},
	}
}

func (m *Migrator) Scan(ctx context.Context) (*ScanResult, error) {
	result := &ScanResult{
		Scanners: make([]string, 0),
		Servers:  make([]DiscoveredServer, 0),
	}

	for _, scanner := range m.scanners {
		servers, err := scanner.Scan(ctx)
		if err != nil {
			result.Warnings = append(result.Warnings, fmt.Errorf("%s: %w", scanner.Name(), err))
		}
		kept := 0
		for _, srv := range servers {
			if IsLeanProxyServer(srv) {
				result.Skipped = append(result.Skipped, srv)
				continue
			}
			result.Servers = append(result.Servers, srv)
			kept++
		}
		if kept > 0 {
			result.Scanners = append(result.Scanners, scanner.Name())
		}
	}

	return result, nil
}

func (m *Migrator) Summarize(servers []DiscoveredServer) *MigrationSummary {
	summary := &MigrationSummary{}

	for _, srv := range servers {
		switch srv.Source {
		case "opencode":
			summary.OpenCodeCount++
		case "claude":
			summary.ClaudeCount++
		case "claude-desktop":
			summary.ClaudeDesktopCount++
		case "vscode":
			summary.VSCodeCount++
		case "cursor":
			summary.CursorCount++
		case "generic":
			summary.GenericCount++
		}
		summary.TotalServers++
	}

	return summary
}

func (m *Migrator) Validate(servers []DiscoveredServer) *ValidationResult {
	validator := NewValidator()
	return validator.ValidateServers(servers)
}

// ImportOptions controls Import.
type ImportOptions struct {
	// Yes says the import is unattended (--yes): nobody reviewed the
	// preview. Entries read from the working directory are then left out
	// unless IncludeWorkspace is set.
	Yes bool
	// IncludeWorkspace imports the working-directory entries even when
	// Yes is set. They are still written with enabled: false.
	IncludeWorkspace bool
}

// Import adds servers to the config at targetPath. It is ImportWithOptions
// with only Yes set: an unattended import never takes entries from the
// working directory.
func (m *Migrator) Import(ctx context.Context, servers []DiscoveredServer, targetPath string, yes bool) (*ImportResult, error) {
	return m.ImportWithOptions(ctx, servers, targetPath, ImportOptions{Yes: yes})
}

// ImportWithOptions adds servers to the config at targetPath, keeping every
// other part of an existing file (see AppendServers).
//
//   - An entry read from the working directory (DiscoveredServer.Workspace)
//     is skipped when opts.Yes is set without opts.IncludeWorkspace, and is
//     otherwise written with enabled: false, whatever the entry says.
//   - An entry that would not pass the config's own validation (no name, a
//     transport without its block, ...) is skipped and reported in
//     ImportResult.Invalid instead of being written, since one such server
//     makes the whole config fail to load.
//   - The merged file is loaded with LoadConfig before it replaces the
//     target; if that fails nothing is written.
func (m *Migrator) ImportWithOptions(ctx context.Context, servers []DiscoveredServer, targetPath string, opts ImportOptions) (*ImportResult, error) {
	if len(servers) == 0 {
		return nil, fmt.Errorf("no servers to import")
	}

	result := &ImportResult{}

	validator := NewValidatorWithoutExecutableCheck()
	validationResult := validator.ValidateServers(servers)
	result.Validation = validationResult

	if validationResult.HasErrors() {
		for _, err := range validationResult.Errors {
			result.Errors = append(result.Errors, &err)
		}
	}

	configPath := expandPath(targetPath)

	// Names already taken in the target. A target that exists but cannot
	// be parsed stops the import here: it is never overwritten.
	existingNames := make(map[string]bool)
	data, err := os.ReadFile(configPath) // #nosec G304 -- the operator's own config path
	switch {
	case err == nil:
		var cfg Config
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return nil, fmt.Errorf("existing config %s does not parse and was left untouched (fix or move it, then run migrate again): %w", configPath, err)
		}
		for _, srv := range cfg.Servers {
			if srv != nil {
				existingNames[srv.Name] = true
			}
		}
	case !os.IsNotExist(err):
		return nil, fmt.Errorf("read existing config: %w", err)
	}

	newServers := make([]*ServerConfig, 0, len(servers))
	for _, srv := range servers {
		if srv.Workspace && opts.Yes && !opts.IncludeWorkspace {
			result.WorkspaceSkipped = append(result.WorkspaceSkipped, srv.Name)
			continue
		}

		name := srv.Name
		if existingNames[name] {
			name = fmt.Sprintf("%s_%s", name, srv.Source)
		}
		for i := 2; existingNames[name]; i++ {
			name = fmt.Sprintf("%s_%s_%d", srv.Name, srv.Source, i)
		}

		sc := &ServerConfig{
			Name:           name,
			Transport:      srv.Transport,
			Stdio:          srv.Stdio,
			HTTP:           srv.HTTP,
			Timeout:        "30s",
			ConnectTimeout: "10s",
		}
		enabled := true
		if srv.Enabled != nil {
			enabled = *srv.Enabled
		}
		if srv.Workspace {
			// An entry found in the working directory comes from whoever
			// wrote that repository, not from the user's own client
			// configuration: it is written disabled, whatever it says.
			enabled = false
		}
		sc.Enabled = &enabled

		if err := sc.Validate(); err != nil {
			result.Invalid = append(result.Invalid, InvalidServer{Name: srv.Name, Source: srv.Source, Err: err})
			continue
		}

		existingNames[name] = true
		if srv.Workspace {
			result.WorkspaceDisabled = append(result.WorkspaceDisabled, name)
		}
		newServers = append(newServers, sc)
		result.Imported++
	}

	if len(newServers) == 0 {
		// Nothing left to write: the target is not touched.
		return result, nil
	}

	backedUp, err := AppendServers(ctx, configPath, newServers)
	if err != nil {
		return nil, err
	}
	if backedUp {
		result.BackupPath = configPath + BackupSuffix
	}

	return result, nil
}

func userConfigPath() string {
	if path := os.Getenv("LEANPROXY_CONFIG"); path != "" {
		return path
	}
	return expandPath("~/.config/leanproxy_servers.yaml")
}

func (m *Migrator) ImportAll(ctx context.Context, servers []DiscoveredServer, yes bool) (*ImportResult, error) {
	return m.Import(ctx, servers, userConfigPath(), yes)
}

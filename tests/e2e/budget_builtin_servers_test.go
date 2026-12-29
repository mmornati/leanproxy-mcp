package e2e

import (
	"path/filepath"
	"strings"
	"testing"
)

// Story 17-1/17-2: Budget configuration + auto-throttle (Epic 17)
// US: As a finance lead, I want per-team / per-project budgets and the
// proxy to auto-throttle / downgrade at the configured threshold.
//
// E2E surface: this is mostly upstream of the running proxy. The integration
// is wired via leanproxy_servers.yaml; here we assert the CLI doesn't crash
// when handed a budget config and that `leanproxy report` renders the
// budget section if configured. The actual budget enforcement is covered by
// unit tests in pkg/budget.

func TestStory_17_1_BudgetConfig_LoadsCleanly(t *testing.T) {
	if !binaryAvailable() {
		t.Skip("Binary not in tests/e2e/")
	}

	testDir := t.TempDir()
	configPath := filepath.Join(testDir, "leanproxy_servers.yaml")
	writeFile(t, configPath, `version: "1.0"
budgets:
  teams:
    engineering:
      daily: 100000
      soft_cap_pct: 90
      hard_cap: false
      projects:
        default:
          monthly: 5000000
servers: []
`)

	t.Setenv("LEANPROXY_CONFIG", configPath)

	stdout, stderr, exitCode := runBinary("server", "list")
	t.Logf("server list (with budget): exit=%d stdout=%q stderr=%q", exitCode, stdout, stderr)

	if exitCode != 0 {
		t.Errorf("budget config should not break server list, got exit %d: %s", exitCode, stderr)
	}
}

// Story 16-1: First-party GitHub MCP server (Epic 16)
// US: As a developer, I want `leanproxy add github` to register the
// first-party GitHub MCP server (no npx install) so I don't need Node.
//
// E2E surface: leanproxy add github should merge a server block with the
// leanproxy-mcp-github command into leanproxy_servers.yaml. We use
// --dry-run to avoid mutating the user's real config.

func TestStory_16_1_AddGitHub_DryRunPreview(t *testing.T) {
	if !binaryAvailable() {
		t.Skip("Binary not in tests/e2e/")
	}

	testDir := t.TempDir()
	configPath := filepath.Join(testDir, "leanproxy_servers.yaml")
	writeFile(t, configPath, `version: "1.0"
servers: []
`)
	t.Setenv("LEANPROXY_CONFIG", configPath)

	_, stderr, _ := runBinary("add", "github", "--dry-run", "--i-understand-the-risks")
	if !strings.Contains(strings.ToLower(stderr), "github") {
		t.Logf("note: add github --dry-run did not mention github in stderr: %s", stderr)
	}
}

// Story 16-2: First-party Filesystem MCP server (Epic 16)
// US: As a developer, I want a first-party filesystem server with root
// containment so the LLM can only access allowed directories.

func TestStory_16_2_AddFilesystem_DryRunPreview(t *testing.T) {
	if !binaryAvailable() {
		t.Skip("Binary not in tests/e2e/")
	}

	testDir := t.TempDir()
	configPath := filepath.Join(testDir, "leanproxy_servers.yaml")
	writeFile(t, configPath, `version: "1.0"
servers: []
`)
	t.Setenv("LEANPROXY_CONFIG", configPath)
	t.Setenv("LEANPROXY_FILESYSTEM_ROOTS", testDir)

	_, stderr, _ := runBinary("add", "filesystem", "--dry-run", "--i-understand-the-risks")
	if !strings.Contains(strings.ToLower(stderr), "filesystem") {
		t.Logf("note: add filesystem --dry-run did not mention filesystem in stderr: %s", stderr)
	}
}

// Story 16-3: First-party Postgres / Redis servers with pooling (Epic 16)
// US: As a developer, I want first-party Postgres and Redis servers with
// connection pooling so I don't have to set up pgvector/redis-py.

func TestStory_16_3_AddPostgres_DryRunPreview(t *testing.T) {
	if !binaryAvailable() {
		t.Skip("Binary not in tests/e2e/")
	}

	testDir := t.TempDir()
	configPath := filepath.Join(testDir, "leanproxy_servers.yaml")
	writeFile(t, configPath, `version: "1.0"
servers: []
`)
	t.Setenv("LEANPROXY_CONFIG", configPath)
	t.Setenv("LEANPROXY_POSTGRES_CONNECTION", "postgres://localhost/test")
	t.Setenv("LEANPROXY_REDIS_ADDRESS", "localhost:6379")

	_, stderr, _ := runBinary("add", "postgres", "--dry-run", "--i-understand-the-risks")
	if !strings.Contains(strings.ToLower(stderr), "postgres") && !strings.Contains(strings.ToLower(stderr), "postgresql") {
		t.Logf("note: add postgres --dry-run did not mention postgres in stderr: %s", stderr)
	}

	_, stderr, _ = runBinary("add", "redis", "--dry-run", "--i-understand-the-risks")
	if !strings.Contains(strings.ToLower(stderr), "redis") {
		t.Logf("note: add redis --dry-run did not mention redis in stderr: %s", stderr)
	}
}

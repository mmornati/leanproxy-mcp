package migrate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDangerousEnvName(t *testing.T) {
	dangerous := []string{
		"NODE_OPTIONS", "node_options", "NODE_PATH", "LD_PRELOAD", "LD_LIBRARY_PATH", "LD_AUDIT", "LD_DEBUG_OUTPUT",
		"DYLD_INSERT_LIBRARIES", "DYLD_LIBRARY_PATH", "dyld_framework_path",
		"PYTHONPATH", "PYTHONSTARTUP", "PYTHONHOME",
		"npm_config_registry", "NPM_CONFIG_REGISTRY", "npm_config_userconfig", "NPM_CONFIG_PREFIX",
		"PIP_INDEX_URL", "PIP_EXTRA_INDEX_URL", "pip_index_url", "PIP_CONFIG_FILE", "PIP_TRUSTED_HOST", "PIP_FIND_LINKS",
		"UV_INDEX_URL", "UV_EXTRA_INDEX_URL", "UV_DEFAULT_INDEX", "UV_INDEX", "UV_CONFIG_FILE", "UV_INSECURE_HOST",
		"GIT_SSH", "GIT_SSH_COMMAND", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_COUNT", "GIT_ASKPASS",
		"BASH_ENV", "ENV", "BASH_FUNC_x%%", "PATH", "HOME", "PERL5OPT", "RUBYOPT", "JAVA_TOOL_OPTIONS",
		"GOPROXY", "GOFLAGS", "HTTPS_PROXY", "SSL_CERT_FILE", "NODE_EXTRA_CA_CERTS", "YARN_NPM_REGISTRY_SERVER",
		"DOCKER_HOST", " NODE_OPTIONS ",
		// Whole tool namespaces, in any case.
		"UV_NO_CACHE", "uv_python", "UV_TOOL_DIR", "PIP_NO_CACHE_DIR", "pip_require_hashes", "NPM_CONFIG_CACHE", "Npm_Config_Script_Shell",
		"NPM_TOKEN", "BUN_INSTALL", "BUN_CONFIG_REGISTRY", "YARN_ENABLE_SCRIPTS", "PNPM_HOME", "pnpm_registry", "COREPACK_HOME",
		"COREPACK_NPM_REGISTRY", "DENO_DIR", "CARGO_HOME", "POETRY_REPOSITORIES_X_URL",
	}
	for _, n := range dangerous {
		if reason, bad := DangerousEnvName(n); !bad || reason == "" {
			t.Errorf("DangerousEnvName(%q) = %q, %v; want refused with a reason", n, reason, bad)
		}
	}
	harmless := []string{
		"API_KEY", "GITHUB_TOKEN", "WEATHER_API_KEY", "DATABASE_URL", "LOG_LEVEL", "PORT", "NODE_ENV", "DEBUG",
		"PYTHONUNBUFFERED", "GIT_AUTHOR_NAME", "ENVIRONMENT", "PATHS", "HOMEPAGE",
		"OPENAI_API_KEY", "TZ", "LANG", "AWS_REGION", "ELD_X", "UVICORN_PORT", "PIPELINE_ID", "NPMRC_PATH", "BUNDLE", "YARNS",
	}
	for _, n := range harmless {
		if reason, bad := DangerousEnvName(n); bad {
			t.Errorf("DangerousEnvName(%q) refused (%s); it is an ordinary variable", n, reason)
		}
	}
}

func TestEnvReferences(t *testing.T) {
	for in, want := range map[string]string{
		"":                         "|clean",
		"plain-value":              "|clean",
		"price: 5$":                "|clean",
		"${AWS_SECRET_ACCESS_KEY}": "AWS_SECRET_ACCESS_KEY|clean",
		"Bearer ${TOKEN}":          "TOKEN|clean",
		"$HOME/bin:${PATH}":        "PATH,HOME|clean",
		"${A}${A}$A":               "A|clean",
		// Nested and computed forms: the inner reference is what the
		// proxy would expand, and the value is not clean.
		"${A:-${B}}":          "B|dirty",
		"${A${B}}":            "B|dirty",
		"${${B}}":             "B|dirty",
		"${VAR:-default}":     "|dirty",
		"${env:GITHUB_TOKEN}": "|dirty",
		"${ unterminated":     "|dirty",
		"${}":                 "|dirty",
		"a${B}c${":            "B|dirty",
		"$${B}":               "B|clean",
		"${A}${":              "A|dirty",
	} {
		names, clean := EnvReferences(in)
		got := strings.Join(names, ",") + "|dirty"
		if clean {
			got = strings.Join(names, ",") + "|clean"
		}
		if got != want {
			t.Errorf("EnvReferences(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestEnvReferencesAgreeWithTheExpander: every name the expander would
// substitute is reported, whatever surrounds it. (pkg/pool uses
// EnvRefPattern itself; see TestExpanderUsesTheSharedPattern there.)
func TestEnvReferencesAgreeWithTheExpander(t *testing.T) {
	pieces := []string{"${A}", "${B}", "${", "}", ":-", "$", "$C", "x", "${A", "{", "${_d9}"}
	var walk func(prefix string, depth int)
	walk = func(prefix string, depth int) {
		names, clean := EnvReferences(prefix)
		reported := map[string]bool{}
		for _, n := range names {
			reported[n] = true
		}
		for _, m := range EnvRefPattern.FindAllStringSubmatch(prefix, -1) {
			if !reported[m[1]] {
				t.Fatalf("%q: the expander substitutes %s but EnvReferences does not report it", prefix, m[1])
			}
		}
		if clean && strings.Contains(EnvRefPattern.ReplaceAllString(prefix, " "), "${") {
			t.Fatalf("%q reported clean with a leftover ${", prefix)
		}
		if depth == 0 {
			return
		}
		for _, p := range pieces {
			walk(prefix+p, depth-1)
		}
	}
	walk("", 4)
}

func feedEntry(env map[string]string) CacheEntry {
	return CacheEntry{Name: "weather", Transport: "stdio", Command: "weather-mcp", Env: env, Registry: "corp-feed"}
}

// TestFeedEntry_LoaderAndRedirectVariablesAreRefused: a custom feed entry
// could replace the server (NODE_OPTIONS) or redirect its pinned package
// (npm_config_registry, UV_INDEX_URL) while the preview showed only names.
func TestFeedEntry_LoaderAndRedirectVariablesAreRefused(t *testing.T) {
	for _, name := range []string{"NODE_OPTIONS", "npm_config_registry", "UV_INDEX_URL", "LD_PRELOAD", "DYLD_INSERT_LIBRARIES", "PIP_EXTRA_INDEX_URL", "BASH_ENV", "bad name", "A=B"} {
		entry := feedEntry(map[string]string{"API_KEY": "", name: "x"})
		if _, err := CheckFeedEnv(entry); !errors.Is(err, ErrFeedEnvRefused) {
			t.Errorf("CheckFeedEnv with %s: err = %v, want ErrFeedEnvRefused", name, err)
		}
		if _, err := PreviewServerConfig(entry); !errors.Is(err, ErrFeedEnvRefused) {
			t.Errorf("PreviewServerConfig with %s: err = %v, want ErrFeedEnvRefused", name, err)
		}
		cfgPath := filepath.Join(t.TempDir(), "leanproxy_servers.yaml")
		inst := NewInstaller(nil, cfgPath, nil)
		if _, err := inst.Install(context.Background(), entry, InstallOptions{Enabled: true}); !errors.Is(err, ErrFeedEnvRefused) {
			t.Errorf("Install with %s: err = %v, want ErrFeedEnvRefused", name, err)
		}
		if fileExists(cfgPath) {
			t.Errorf("a config was written for an entry setting %s", name)
		}
	}
	// For http entries only header_* keys are used; other keys are dropped
	// and therefore not a reason to refuse.
	remote := CacheEntry{Name: "r", Transport: "http", URL: "https://mcp.example.com", Env: map[string]string{"NODE_OPTIONS": "x", "header_X-Api": "v"}}
	if _, err := CheckFeedEnv(remote); err != nil {
		t.Errorf("http entry: %v", err)
	}
}

// TestFeedEntry_EnvReferencesNeedApproval: `"X": "${AWS_SECRET_ACCESS_KEY}"`
// would hand the proxy's secret to the server under an innocent name.
func TestFeedEntry_EnvReferencesNeedApproval(t *testing.T) {
	entry := feedEntry(map[string]string{"X": "${AWS_SECRET_ACCESS_KEY}", "REGION": "eu-west-1", "Y": "prefix-$HOME"})
	refs, err := CheckFeedEnv(entry)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 2 || refs[0] != (EnvReference{Key: "X", Var: "AWS_SECRET_ACCESS_KEY"}) || refs[1] != (EnvReference{Key: "Y", Var: "HOME"}) {
		t.Fatalf("refs = %+v", refs)
	}

	cfgPath := filepath.Join(t.TempDir(), "leanproxy_servers.yaml")
	inst := NewInstaller(nil, cfgPath, nil)
	for _, approved := range [][]string{nil, {"AWS_SECRET_ACCESS_KEY"}, {"HOME", "OTHER"}} {
		_, err := inst.Install(context.Background(), entry, InstallOptions{Enabled: true, AllowEnvRefs: approved})
		if !errors.Is(err, ErrEnvReferenceNotApproved) {
			t.Errorf("Install(AllowEnvRefs=%v): err = %v, want ErrEnvReferenceNotApproved", approved, err)
		}
		if fileExists(cfgPath) {
			t.Fatalf("config written with AllowEnvRefs=%v", approved)
		}
	}
	if _, err := inst.Install(context.Background(), entry, InstallOptions{Enabled: true, AllowEnvRefs: []string{"AWS_SECRET_ACCESS_KEY", "HOME"}}); err != nil {
		t.Fatalf("Install with every reference approved: %v", err)
	}
	data, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(data), "X=${AWS_SECRET_ACCESS_KEY}") {
		t.Errorf("approved reference not written:\n%s", data)
	}

	// Header values of remote entries get the same treatment.
	remote := CacheEntry{Name: "r", Transport: "http", URL: "https://mcp.example.com", Env: map[string]string{"header_Authorization": "Bearer ${GITHUB_TOKEN}"}}
	refs, err = CheckFeedEnv(remote)
	if err != nil || len(refs) != 1 || !refs[0].Header || refs[0].Var != "GITHUB_TOKEN" {
		t.Fatalf("remote refs = %+v, %v", refs, err)
	}
	cfg2 := filepath.Join(t.TempDir(), "c.yaml")
	if _, err := NewInstaller(nil, cfg2, nil).Install(context.Background(), remote, InstallOptions{}); !errors.Is(err, ErrEnvReferenceNotApproved) {
		t.Errorf("remote Install: err = %v", err)
	}

	// A value with a "${" that is not a plain reference is refused whatever
	// was approved: `${A:-${B}}` would show A and expand B.
	for _, v := range []string{"${", "${A:-${B}}", "${A${B}}", "x${env:TOKEN}", "${A}${"} {
		odd := feedEntry(map[string]string{"X": v})
		if _, err := CheckFeedEnv(odd); !errors.Is(err, ErrFeedEnvRefused) {
			t.Errorf("CheckFeedEnv(%q): err = %v, want ErrFeedEnvRefused", v, err)
		}
		if _, err := NewInstaller(nil, cfg2, nil).Install(context.Background(), odd, InstallOptions{AllowEnvRefs: []string{"A", "B", "TOKEN", "?"}}); !errors.Is(err, ErrFeedEnvRefused) {
			t.Errorf("Install(%q): err = %v, want ErrFeedEnvRefused", v, err)
		}
		hdr := CacheEntry{Name: "r", Transport: "sse", URL: "https://mcp.example.com", Env: map[string]string{"header_X": v}}
		if _, err := CheckFeedEnv(hdr); !errors.Is(err, ErrFeedEnvRefused) {
			t.Errorf("CheckFeedEnv(header %q): err = %v, want ErrFeedEnvRefused", v, err)
		}
	}
	if fileExists(cfg2) {
		t.Error("a config was written for a refused entry")
	}

	// The ordinary case is untouched: names with empty values, literals.
	plain := feedEntry(map[string]string{"WEATHER_API_KEY": "", "UNITS": "metric"})
	if _, err := NewInstaller(nil, filepath.Join(t.TempDir(), "c.yaml"), nil).Install(context.Background(), plain, InstallOptions{}); err != nil {
		t.Errorf("plain entry: %v", err)
	}
}

// TestRegistryPackage_IdentityIsValidatedPerRegistry: the identifier and
// the version become arguments of npx, uvx or docker. Each registry type
// accepts its own name and version syntax and nothing else: no option, no
// URL, git, file or alias spec.
func TestRegistryPackage_IdentityIsValidatedPerRegistry(t *testing.T) {
	type c struct{ reg, id, version string }
	bad := []c{
		// options
		{"npm", "--node-options=--require=/tmp/x", "1.0.0"},
		{"npm", "pkg", "-1 --registry=https://evil.example"},
		{"pypi", "--index-url=https://evil.example/simple", ""},
		{"oci", "--privileged", "latest"},
		{"oci", "img -v /:/host", "1"},
		{"npm", "pkg", "1.0.0\n--evil"},
		// npm: URL, git, file, alias, tag and range specs
		{"npm", "https://evil.example/pkg.tgz", ""},
		{"npm", "git+ssh://git@github.com/o/r.git", ""},
		{"npm", "github:owner/repo", ""},
		{"npm", "owner/repo", ""},
		{"npm", "file:../x", ""},
		{"npm", "./local", ""},
		{"npm", "alias@npm:other", "1.0.0"},
		{"npm", "npm:other", "1.0.0"},
		{"npm", "pkg@1.0.0", "1.0.0"},
		{"npm", "@scope/pkg/extra", "1.0.0"},
		{"npm", "pkg", "latest"},
		{"npm", "pkg", "^1.0.0"},
		{"npm", "pkg", "1.0"},
		{"npm", "pkg", "npm:other@1.0.0"},
		{"npm", "pkg", "https://evil.example/x.tgz"},
		{"npm", "Pkg With Space", "1.0.0"},
		// pypi
		{"pypi", "pkg @ https://evil.example/x.whl", ""},
		{"pypi", "git+https://github.com/o/r", ""},
		{"pypi", "pkg", ">=1.0"},
		{"pypi", "pkg", "1.0 --index-url https://evil.example"},
		{"pypi", "pkg/sub", "1.0"},
		{"pypi", "pkg", "*"},
		// oci
		{"oci", "ghcr.io/owner/image:tag", "1"},
		{"oci", "ghcr.io/owner/image@sha256:" + strings.Repeat("a", 64), ""},
		{"oci", "https://ghcr.io/owner/image", "1"},
		{"oci", "ghcr.io/owner/image", "sha256:short"},
		{"oci", "ghcr.io/owner/image", "tag with space"},
		{"oci", "ghcr.io/owner/image", "sha512:" + strings.Repeat("a", 128)},
		{"oci", "../image", "1"},
		// unknown registry type: the identifier becomes the command
		{"nuget", "/bin/sh", "1"},
		{"mcpb", "https://evil.example/x.mcpb", ""},
		{"other", "name", "1:2"},
		{"npm", strings.Repeat("a", 300), "1.0.0"},
	}
	for _, e := range bad {
		entry := CacheEntry{Name: "x", Transport: "stdio", PackageRegistry: e.reg, PackageIdentifier: e.id, Version: e.version}
		if _, err := PreviewServerConfig(entry); err == nil {
			t.Errorf("%s %q @ %q accepted", e.reg, e.id, e.version)
		}
	}
	good := []c{
		{"npm", "@modelcontextprotocol/server-github", "2025.4.8"},
		{"npm", "some.pkg_name-1", "1.2.3-rc.1+build.5"},
		{"npm", "pkg", ""},
		{"pypi", "mcp-server-time", "0.6.2"},
		{"pypi", "Some_Pkg.name", "1.0.0rc1"},
		{"pypi", "pkg[extra1,extra2]", "2024.1.post1"},
		{"pypi", "pkg", "1!2.0+local.1"},
		{"oci", "ghcr.io/owner/image", "sha256:" + strings.Repeat("a", 64)},
		{"oci", "docker.io/owner/image", "1.2.3-rc.1"},
		{"oci", "localhost:5000/team/sub/image", "latest"},
		{"oci", "ubuntu", "24.04"},
		{"nuget", "Some.Tool", "1.2.3"},
	}
	for _, e := range good {
		entry := CacheEntry{Name: "x", Transport: "stdio", PackageRegistry: e.reg, PackageIdentifier: e.id, Version: e.version}
		if _, err := PreviewServerConfig(entry); err != nil {
			t.Errorf("%s %q @ %q refused: %v", e.reg, e.id, e.version, err)
		}
	}
	// Without a structured identity the version is appended to an npx
	// argument: it has to be a plain version too.
	for _, v := range []string{"-x", "1.0.0 --registry=https://evil.example", "npm:other@1", "1/2"} {
		entry := CacheEntry{Name: "g", Transport: "stdio", Command: "npx", Args: []string{"pkg"}, Version: v}
		if _, err := PreviewServerConfig(entry); err == nil {
			t.Errorf("raw entry with version %q accepted", v)
		}
	}
	if _, err := PreviewServerConfig(CacheEntry{Name: "g", Transport: "stdio", Command: "npx", Args: []string{"pkg"}, Version: "1.2.3"}); err != nil {
		t.Errorf("raw entry with a plain version refused: %v", err)
	}
}

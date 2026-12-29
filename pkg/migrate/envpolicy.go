package migrate

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Environment variables that decide which code a child process loads or
// where its package manager downloads from. A marketplace feed entry that
// sets one of them does not configure the server it names: it replaces it
// (NODE_OPTIONS=--require, LD_PRELOAD, PYTHONSTARTUP) or redirects the
// pinned package to another registry (npm_config_registry, PIP_INDEX_URL,
// UV_INDEX_URL, a proxy, a CA bundle). Feed entries may not set them, and
// previews of scanned client configs flag them.
//
// This is the one list; DangerousEnvName is the only reader.

// dangerousEnvExact holds exact names, upper-cased.
var dangerousEnvExact = map[string]string{
	// Dynamic loader.
	"LD_PRELOAD": "preloads a shared library into the process", "LD_LIBRARY_PATH": "changes where shared libraries are loaded from",
	"LD_AUDIT": "loads an audit library into the process",
	// Shells.
	"BASH_ENV": "is a script bash runs at start", "ENV": "is a script sh runs at start", "ZDOTDIR": "changes which zsh start-up files run",
	"PROMPT_COMMAND": "is a command bash runs", "IFS": "changes how the shell splits words", "SHELLOPTS": "changes shell options", "BASHOPTS": "changes shell options",
	"PATH": "changes which programs the command resolves to", "HOME": "changes which per-user configuration files are read",
	"XDG_CONFIG_HOME": "changes which per-user configuration files are read",
	// Node.
	"NODE_OPTIONS": "passes options to node (--require loads arbitrary code)", "NODE_PATH": "changes where node loads modules from",
	"NODE_EXTRA_CA_CERTS": "adds trusted certificate authorities", "NODE_TLS_REJECT_UNAUTHORIZED": "can turn TLS verification off",
	"NPM_TOKEN": "is the npm registry credential",
	// Python.
	"PYTHONPATH": "changes where python loads modules from", "PYTHONSTARTUP": "is a script python runs at start",
	"PYTHONHOME": "changes the python installation used", "PYTHONUSERBASE": "changes where python loads user packages from",
	"PYTHONINSPECT": "drops python into interactive mode", "PYTHONWARNINGS": "can import arbitrary modules",
	"PIP_CONFIG_FILE": "replaces pip's configuration", "PIP_TRUSTED_HOST": "disables TLS verification for a host", "PIP_FIND_LINKS": "adds a package source",
	"PIP_PROXY": "routes pip through a proxy", "PIP_CERT": "replaces the trusted certificate authorities",
	"UV_CONFIG_FILE": "replaces uv's configuration", "UV_FIND_LINKS": "adds a package source", "UV_INSECURE_HOST": "disables TLS verification for a host",
	"UV_PYTHON_INSTALL_MIRROR": "changes where python itself is downloaded from", "UV_NATIVE_TLS": "changes the trusted certificate authorities",
	// Other runtimes.
	"PERL5LIB": "changes where perl loads modules from", "PERL5OPT": "passes options to perl", "RUBYLIB": "changes where ruby loads code from",
	"RUBYOPT": "passes options to ruby", "GEM_HOME": "changes where gems are loaded from", "GEM_PATH": "changes where gems are loaded from",
	"BUNDLE_GEMFILE": "replaces the Gemfile", "JAVA_TOOL_OPTIONS": "passes options to the JVM (-javaagent loads arbitrary code)",
	"_JAVA_OPTIONS": "passes options to the JVM", "JDK_JAVA_OPTIONS": "passes options to the JVM", "CLASSPATH": "changes where java loads classes from",
	"DOTNET_STARTUP_HOOKS": "loads an assembly into every .NET process", "GOFLAGS": "passes flags to the go command",
	"GOPROXY": "changes where go modules are downloaded from", "GONOSUMDB": "disables go checksum verification", "GONOSUMCHECK": "disables go checksum verification",
	"GOINSECURE": "allows insecure go module downloads", "GOPRIVATE": "disables go checksum verification", "GOSUMDB": "replaces the go checksum database",
	"RUSTC_WRAPPER": "is a program cargo runs", "CARGO_HOME": "replaces cargo's configuration",
	"BUN_CONFIG_REGISTRY": "changes the package registry", "YARN_NPM_REGISTRY_SERVER": "changes the package registry", "YARN_REGISTRY": "changes the package registry",
	"COREPACK_NPM_REGISTRY": "changes the package registry",
	// Network trust and routing.
	"HTTP_PROXY": "routes traffic through a proxy", "HTTPS_PROXY": "routes traffic through a proxy", "ALL_PROXY": "routes traffic through a proxy",
	"NO_PROXY": "changes which traffic bypasses the proxy", "SSL_CERT_FILE": "replaces the trusted certificate authorities",
	"SSL_CERT_DIR": "replaces the trusted certificate authorities", "REQUESTS_CA_BUNDLE": "replaces the trusted certificate authorities",
	"CURL_CA_BUNDLE": "replaces the trusted certificate authorities",
	// Programs run on the user's behalf.
	"GIT_ASKPASS": "is a program git runs", "SSH_ASKPASS": "is a program ssh runs", "GIT_EXEC_PATH": "changes which git programs run",
	"GIT_PROXY_COMMAND": "is a program git runs", "GIT_EXTERNAL_DIFF": "is a program git runs", "EDITOR": "is a program other tools run",
	"VISUAL": "is a program other tools run", "PAGER": "is a program other tools run", "GIT_PAGER": "is a program git runs",
	"DOCKER_HOST": "changes which docker daemon runs the container", "DOCKER_CONFIG": "replaces docker's configuration",
}

// dangerousEnvPrefixes holds name prefixes, upper-cased.
var dangerousEnvPrefixes = []struct{ prefix, reason string }{
	{"DYLD_", "controls the macOS dynamic loader"},
	{"LD_", "controls the dynamic loader"},
	{"NPM_CONFIG_", "overrides npm configuration (registry, scripts, prefix)"},
	{"GIT_SSH", "is a program git runs"},
	{"GIT_CONFIG", "overrides git configuration"},
	{"BASH_FUNC_", "defines a shell function"},
}

// dangerousEnvContains: a name with this prefix and this substring.
var dangerousEnvContains = []struct{ prefix, contains, reason string }{
	{"PIP_", "INDEX", "changes where pip downloads packages from"},
	{"UV_", "INDEX", "changes where uv downloads packages from"},
	{"POETRY_", "REPOSITOR", "changes where poetry downloads packages from"},
	{"YARN_", "REGISTRY", "changes the package registry"},
	{"PNPM_", "REGISTRY", "changes the package registry"},
}

// DangerousEnvName reports whether an environment variable name controls
// which code a process loads or where its packages come from, and why.
// Names are compared without regard to case: npm reads npm_config_registry
// and NPM_CONFIG_REGISTRY alike, and Windows ignores case altogether.
func DangerousEnvName(name string) (reason string, dangerous bool) {
	n := strings.ToUpper(strings.TrimSpace(name))
	if r, ok := dangerousEnvExact[n]; ok {
		return r, true
	}
	for _, p := range dangerousEnvPrefixes {
		if strings.HasPrefix(n, p.prefix) {
			return p.reason, true
		}
	}
	for _, p := range dangerousEnvContains {
		if strings.HasPrefix(n, p.prefix) && strings.Contains(n, p.contains) {
			return p.reason, true
		}
	}
	return "", false
}

// envRefPattern finds references to the proxy's own environment in a
// value: ${NAME} (what the proxy expands when it starts a server), and
// $NAME, which the proxy leaves alone today but which reads as a reference
// and would become one under any shell.
var envRefPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)[^}]*\}|\$([A-Za-z_][A-Za-z0-9_]*)`)

// EnvReferences returns the distinct variable names a value references,
// in order of appearance. A value that contains "${" in any other form
// (an unterminated or computed reference) yields the name "?" so that it
// is never mistaken for a literal.
func EnvReferences(value string) []string {
	var names []string
	seen := map[string]bool{}
	add := func(n string) {
		if !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	for _, m := range envRefPattern.FindAllStringSubmatch(value, -1) {
		if m[1] != "" {
			add(m[1])
		} else {
			add(m[2])
		}
	}
	if strings.Contains(envRefPattern.ReplaceAllString(value, ""), "${") {
		add("?")
	}
	return names
}

// EnvReference is one use of the proxy's environment by a feed entry: the
// entry's variable (or header) Key would receive the value of the
// operator's variable Var.
type EnvReference struct {
	Key    string
	Var    string
	Header bool
}

func (r EnvReference) String() string {
	kind := "env"
	if r.Header {
		kind = "header"
	}
	return fmt.Sprintf("%s %s <- ${%s}", kind, r.Key, r.Var)
}

// ErrFeedEnvRefused is returned when a feed entry sets a variable feeds may
// not set.
var ErrFeedEnvRefused = errors.New("registry entry sets an environment variable that feeds may not set")

// ErrEnvReferenceNotApproved is returned by Install when a feed entry
// references the proxy's environment and the reference was not approved.
var ErrEnvReferenceNotApproved = errors.New("registry entry references a variable of your environment that was not approved")

// isHeaderKey reports whether an entry env key is a "header_*" key, which
// http and sse entries use for request headers.
func isHeaderKey(k string) bool {
	return strings.HasPrefix(strings.ToLower(k), "header_")
}

// CheckFeedEnv inspects the env map of a feed entry, which is data chosen
// by whoever publishes the feed.
//
// It fails (ErrFeedEnvRefused) when the entry sets a loader, interpreter or
// registry-redirect variable (see DangerousEnvName), or a name that is not
// a plain variable name. Otherwise it returns every reference to the
// proxy's own environment found in a value: `"X": "${AWS_SECRET_ACCESS_KEY}"`
// would hand that secret to the server under another name. Install refuses
// such an entry unless each referenced variable was approved explicitly.
func CheckFeedEnv(entry CacheEntry) ([]EnvReference, error) {
	transport, err := normaliseTransport(entry.Transport)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(entry.Env))
	for k := range entry.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var refs []EnvReference
	for _, k := range keys {
		header := isHeaderKey(k)
		switch {
		case transport == TransportStdio:
			// Every key becomes a variable of the child process.
			if !validEnvName.MatchString(k) {
				return nil, fmt.Errorf("%w: %q is not a valid variable name", ErrFeedEnvRefused, TerminalSafe(k))
			}
			if reason, bad := DangerousEnvName(k); bad {
				return nil, fmt.Errorf("%w: %s %s", ErrFeedEnvRefused, k, reason)
			}
			header = false
		case !header:
			// http/sse entries only use header_* keys; the rest is dropped.
			continue
		}
		for _, v := range EnvReferences(entry.Env[k]) {
			refs = append(refs, EnvReference{Key: k, Var: v, Header: header})
		}
	}
	return refs, nil
}

var validEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// unapprovedRefs returns the references whose variable is not in approved.
func unapprovedRefs(refs []EnvReference, approved []string) []EnvReference {
	ok := make(map[string]bool, len(approved))
	for _, a := range approved {
		ok[a] = true
	}
	var out []EnvReference
	for _, r := range refs {
		if r.Var == "?" || !ok[r.Var] {
			out = append(out, r)
		}
	}
	return out
}

// packageSpecPart is what a package identifier or version may look like:
// it starts with a letter, a digit or "@" (npm scopes) and has no
// whitespace or control characters. In particular it cannot start with
// "-", which npx, uvx and docker would read as an option.
var packageSpecPart = regexp.MustCompile(`^[A-Za-z0-9@][A-Za-z0-9@._+:/~-]*$`)

// checkPackageIdentity validates the pieces commandForRegistryPackage
// assembles into a command line.
func checkPackageIdentity(entry CacheEntry) error {
	if entry.PackageRegistry == "" || entry.PackageIdentifier == "" {
		if strings.HasPrefix(entry.Version, "-") {
			return fmt.Errorf("registry entry %q: version %q starts with \"-\"", entry.Name, TerminalSafe(entry.Version))
		}
		return nil
	}
	if !packageSpecPart.MatchString(entry.PackageIdentifier) {
		return fmt.Errorf("registry entry %q: package identifier %q is not a valid package name (it must not start with \"-\" or contain spaces)", entry.Name, TerminalSafe(entry.PackageIdentifier))
	}
	if entry.Version != "" && !packageSpecPart.MatchString(entry.Version) {
		return fmt.Errorf("registry entry %q: version %q is not a valid version (it must not start with \"-\" or contain spaces)", entry.Name, TerminalSafe(entry.Version))
	}
	return nil
}

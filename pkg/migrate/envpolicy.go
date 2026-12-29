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
	// Python.
	"PYTHONPATH": "changes where python loads modules from", "PYTHONSTARTUP": "is a script python runs at start",
	"PYTHONHOME": "changes the python installation used", "PYTHONUSERBASE": "changes where python loads user packages from",
	"PYTHONINSPECT": "drops python into interactive mode", "PYTHONWARNINGS": "can import arbitrary modules",

	// Other runtimes.
	"PERL5LIB": "changes where perl loads modules from", "PERL5OPT": "passes options to perl", "RUBYLIB": "changes where ruby loads code from",
	"RUBYOPT": "passes options to ruby", "GEM_HOME": "changes where gems are loaded from", "GEM_PATH": "changes where gems are loaded from",
	"BUNDLE_GEMFILE": "replaces the Gemfile", "JAVA_TOOL_OPTIONS": "passes options to the JVM (-javaagent loads arbitrary code)",
	"_JAVA_OPTIONS": "passes options to the JVM", "JDK_JAVA_OPTIONS": "passes options to the JVM", "CLASSPATH": "changes where java loads classes from",
	"DOTNET_STARTUP_HOOKS": "loads an assembly into every .NET process", "GOFLAGS": "passes flags to the go command",
	"GOPROXY": "changes where go modules are downloaded from", "GONOSUMDB": "disables go checksum verification", "GONOSUMCHECK": "disables go checksum verification",
	"GOINSECURE": "allows insecure go module downloads", "GOPRIVATE": "disables go checksum verification", "GOSUMDB": "replaces the go checksum database",
	"RUSTC_WRAPPER": "is a program cargo runs",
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

// dangerousEnvPrefixes holds name prefixes, upper-cased. Package managers
// and runners are refused by whole namespace: every one of them has
// variables that move the registry, the cache, the configuration file or
// the interpreter, and new ones appear with each release. A server never
// needs a feed to configure the tool that installs it.
var dangerousEnvPrefixes = []struct{ prefix, reason string }{
	{"DYLD_", "controls the macOS dynamic loader"},
	{"LD_", "controls the dynamic loader"},
	{"NPM_CONFIG_", "configures npm (registry, scripts, prefix)"},
	{"NPM_", "configures npm"},
	{"UV_", "configures uv (index, python download, configuration file)"},
	{"PIP_", "configures pip (index, trusted hosts, configuration file)"},
	{"PIPX_", "configures pipx"},
	{"BUN_", "configures bun (registry, install options)"},
	{"YARN_", "configures yarn (registry, plugins)"},
	{"PNPM_", "configures pnpm (registry, store)"},
	{"COREPACK_", "configures corepack (registry, package manager download)"},
	{"DENO_", "configures deno (registry, certificates, permissions)"},
	{"POETRY_", "configures poetry (repositories)"},
	{"CARGO_", "configures cargo (registry, wrappers)"},
	{"GIT_SSH", "is a program git runs"},
	{"GIT_CONFIG", "overrides git configuration"},
	{"BASH_FUNC_", "defines a shell function"},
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
	return "", false
}

// EnvRefPattern matches one "${NAME}" reference to the proxy's own
// environment. It is THE definition of a reference: the proxy expands
// exactly these when it starts a server (pkg/pool uses this variable), and
// the checks on feed entries below look for exactly these. Keeping one
// pattern is what makes the approval meaningful: with two, a value such as
// "${A:-${B}}" could show one name to the operator and expand another.
var EnvRefPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// bareRefPattern matches "$NAME". The proxy does not expand it, but it
// reads as a reference and becomes one under any shell wrapper, so a feed
// value that holds one is treated like a reference.
var bareRefPattern = regexp.MustCompile(`\$([A-Za-z_][A-Za-z0-9_]*)`)

// EnvReferences returns the distinct variable names a value references,
// in order of appearance: every "${NAME}" the proxy would expand, then
// every bare "$NAME" left in the rest.
//
// clean is false when a "${" remains once the references are removed:
// "${A:-${B}}", "${A${B}}", "${", "${env:X}". Such a value is not a plain
// list of references; what it would become depends on expansion details,
// and nothing shown to the operator would describe it faithfully. Callers
// handling untrusted values must refuse it.
func EnvReferences(value string) (names []string, clean bool) {
	seen := map[string]bool{}
	add := func(n string) {
		if !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	for _, m := range EnvRefPattern.FindAllStringSubmatch(value, -1) {
		add(m[1])
	}
	rest := EnvRefPattern.ReplaceAllString(value, " ")
	for _, m := range bareRefPattern.FindAllStringSubmatch(rest, -1) {
		add(m[1])
	}
	return names, !strings.Contains(rest, "${")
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
// package-manager variable (see DangerousEnvName), a name that is not a
// plain variable name, or a value with a "${" that is not a plain
// reference (see EnvReferences). Otherwise it returns every reference to the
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
		names, clean := EnvReferences(entry.Env[k])
		if !clean {
			return nil, fmt.Errorf("%w: the value of %s holds a \"${\" that is not a plain ${NAME} reference", ErrFeedEnvRefused, TerminalSafe(k))
		}
		for _, v := range names {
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
		if !ok[r.Var] {
			out = append(out, r)
		}
	}
	return out
}

// Package identities, per registry type. Each pattern describes a name or
// a version as that registry defines it, and nothing else: no option
// ("-..."), no URL, git or file spec ("https://...", "git+ssh://...",
// "github:o/r", "file:...", "./dir"), no alias ("npm:other@1"), no range or
// tag that would resolve to something else tomorrow.
var (
	// npm: optional @scope/, then the name. https://docs.npmjs.com/cli/configuring-npm/package-json#name
	npmNamePattern = regexp.MustCompile(`^(@[a-z0-9][a-z0-9._~-]*/)?[a-z0-9][a-z0-9._~-]*$`)
	// semver 2.0.0, as npm requires for a published version.
	semverPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)
	// PyPI: PEP 508 name, with optional [extras].
	pypiNamePattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?(\[[A-Za-z0-9._,-]+\])?$`)
	// PyPI: a PEP 440 version (digits, letters, ".", "+", "!", "_", "-"),
	// starting with a digit: no operator, no wildcard, no URL.
	pypiVersionPattern = regexp.MustCompile(`^[0-9][0-9A-Za-z.+!_-]*$`)
	// OCI: [registry[:port]/]path[/path...], lower-case path components.
	ociNamePattern = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]{1,5})?/)?[a-z0-9]+([._-]+[a-z0-9]+)*(/[a-z0-9]+([._-]+[a-z0-9]+)*)*$`)
	// OCI: a tag, or a sha256 digest.
	ociTagPattern    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	ociDigestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	// Any other registry type: the identifier becomes the command itself.
	// A plain program name only.
	plainNamePattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)
	plainVersionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)
)

const maxPackageSpecLen = 256

// checkPackageIdentity validates the pieces pinVersion and
// commandForRegistryPackage assemble into a command line.
func checkPackageIdentity(entry CacheEntry) error {
	id, version := entry.PackageIdentifier, entry.Version
	fail := func(what, value, rule string) error {
		return fmt.Errorf("registry entry %q: %s %q is not accepted: %s", TerminalSafe(entry.Name), what, TerminalSafe(value), rule)
	}
	if len(id) > maxPackageSpecLen || len(version) > maxPackageSpecLen {
		return fmt.Errorf("registry entry %q: package identifier or version is too long", TerminalSafe(entry.Name))
	}
	if entry.PackageRegistry == "" || id == "" {
		// No structured identity: the version is only ever appended to an
		// npx argument (pinVersion).
		if version != "" && !semverPattern.MatchString(version) && !plainVersionPattern.MatchString(version) {
			return fail("version", version, "expected a plain version")
		}
		return nil
	}
	switch entry.PackageRegistry {
	case "npm":
		if !npmNamePattern.MatchString(id) {
			return fail("npm package", id, "expected name or @scope/name (no URL, git, file or alias spec, no option)")
		}
		if version != "" && !semverPattern.MatchString(version) {
			return fail("npm version", version, "expected an exact version such as 1.2.3")
		}
	case "pypi":
		if !pypiNamePattern.MatchString(id) {
			return fail("PyPI package", id, "expected a package name (no URL or VCS spec, no option)")
		}
		if version != "" && !pypiVersionPattern.MatchString(version) {
			return fail("PyPI version", version, "expected an exact version such as 1.2.3")
		}
	case "oci":
		if !ociNamePattern.MatchString(id) {
			return fail("image", id, "expected [registry/]path (no tag, digest, option or space in the name)")
		}
		if version != "" && !ociTagPattern.MatchString(version) && !ociDigestPattern.MatchString(version) {
			return fail("image version", version, "expected a tag or a sha256: digest")
		}
	default:
		if !plainNamePattern.MatchString(id) {
			return fail("package", id, "expected a plain name")
		}
		if version != "" && !plainVersionPattern.MatchString(version) {
			return fail("version", version, "expected a plain version")
		}
	}
	return nil
}

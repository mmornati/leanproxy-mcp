package migrate

import (
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// TerminalSafe returns s with every character that could act on a terminal
// or mislead the reader made visible instead of sent raw: control
// characters (ESC and the other C0/C1 codes, so no ANSI escape sequence
// survives, and also newlines and carriage returns, which could forge
// extra preview lines or overwrite one), DEL, and invisible or
// direction-changing format characters (zero-width spaces and joiners,
// bidi overrides and isolates, the BOM). Each is replaced by its Go
// escape (\x1b, \n, \u202e), so an operator reviewing a preview sees that
// something was there. Invalid UTF-8 becomes \ufffd.
//
// Everything a preview prints that comes from a scanned client config or
// a marketplace feed must go through it.
func TerminalSafe(s string) string {
	clean := true
	for _, r := range s {
		if unsafeForTerminal(r) {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 16)
	for _, r := range s {
		if unsafeForTerminal(r) {
			q := strconv.QuoteRuneToASCII(r)
			b.WriteString(q[1 : len(q)-1])
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func unsafeForTerminal(r rune) bool {
	switch {
	case r == unicode.ReplacementChar:
		return true
	case r < 0x20 || r == 0x7f:
		return true
	case r >= 0x80 && r <= 0x9f: // C1 controls (0x9b is a one-byte CSI)
		return true
	case r == 0x2028 || r == 0x2029: // line and paragraph separators
		return true
	}
	return unicode.Is(unicode.Cf, r)
}

// ScrubURL returns rawURL without the credentials it may carry, for
// display: the userinfo password and the value of every query parameter
// are replaced by "***" (a user name and the parameter names are kept so
// the operator can still see that credentials are present). A string that
// does not parse as a URL is returned with everything after "?" and any
// "user:pass@" masked the same way, best effort. The result is
// TerminalSafe.
func ScrubURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" {
		s := rawURL
		if i := strings.IndexByte(s, '?'); i >= 0 {
			s = s[:i] + "?***"
		}
		if at := strings.LastIndexByte(s, '@'); at >= 0 {
			if sep := strings.Index(s, "://"); sep >= 0 && sep+3 <= at {
				s = s[:sep+3] + "***@" + s[at+1:]
			}
		}
		return TerminalSafe(s)
	}
	out := u.Scheme + "://"
	if u.User != nil {
		if name := u.User.Username(); name != "" {
			out += url.User(name).String()
		}
		if _, has := u.User.Password(); has {
			out += ":***"
		}
		out += "@"
	}
	out += u.Host + u.EscapedPath()
	if u.RawQuery != "" {
		parts := strings.FieldsFunc(u.RawQuery, func(r rune) bool { return r == '&' || r == ';' })
		for i, p := range parts {
			name, _, hasValue := strings.Cut(p, "=")
			if hasValue {
				parts[i] = name + "=***"
			}
		}
		out += "?" + strings.Join(parts, "&")
	}
	if u.Fragment != "" {
		out += "#***"
	}
	return TerminalSafe(out)
}

// FormatArgv renders a command and its arguments as one line in which the
// boundaries between arguments are unambiguous: an argument that is empty
// or contains a space or a quote is double-quoted. The result is
// TerminalSafe.
func FormatArgv(command string, args []string) string {
	parts := make([]string, 0, len(args)+1)
	for _, a := range append([]string{command}, args...) {
		a = TerminalSafe(a)
		if a == "" || strings.ContainsAny(a, " \"'") {
			a = `"` + strings.ReplaceAll(a, `"`, `\"`) + `"`
		}
		parts = append(parts, a)
	}
	return strings.Join(parts, " ")
}

// EnvNames returns the sorted, TerminalSafe variable names of "KEY=VALUE"
// entries; values are never returned.
func EnvNames(env []string) []string {
	names := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		names = append(names, TerminalSafe(name))
	}
	sort.Strings(names)
	return names
}

// PreviewLines describes a discovered server for the migrate preview: what
// would run (the full argument vector, not just the command), which
// environment variables or headers it sets (names only), where it connects
// (credentials masked), which file it was read from, and whether that file
// is in the working directory. Every line is TerminalSafe.
func (s DiscoveredServer) PreviewLines() []string {
	var lines []string
	switch {
	case s.Stdio != nil:
		lines = append(lines, "command: "+FormatArgv(s.Stdio.Command, s.Stdio.Args))
		if names := EnvNames(s.Stdio.Env); len(names) > 0 {
			lines = append(lines, "env:     "+strings.Join(names, ", ")+" (names only; values are not shown)")
		}
	case s.HTTP != nil:
		lines = append(lines, fmt.Sprintf("url:     %s %s", TerminalSafe(string(s.Transport)), ScrubURL(s.HTTP.URL)))
		if len(s.HTTP.Headers) > 0 {
			names := make([]string, 0, len(s.HTTP.Headers))
			for k := range s.HTTP.Headers {
				names = append(names, TerminalSafe(k))
			}
			sort.Strings(names)
			lines = append(lines, "headers: "+strings.Join(names, ", ")+" (names only; values are not shown)")
		}
	}
	if s.SourcePath != "" {
		lines = append(lines, "from:    "+TerminalSafe(s.SourcePath))
	}
	if s.Workspace {
		lines = append(lines,
			"WORKSPACE: read from the current directory, not from your own client configuration.",
			"           Whoever wrote this repository chose this command. It is imported with enabled: false.")
	}
	return lines
}

// SplitWorkspace separates the entries read from the working directory
// from those read from the user's own configuration.
func SplitWorkspace(servers []DiscoveredServer) (own, workspace []DiscoveredServer) {
	for _, s := range servers {
		if s.Workspace {
			workspace = append(workspace, s)
		} else {
			own = append(own, s)
		}
	}
	return own, workspace
}

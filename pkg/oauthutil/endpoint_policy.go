package oauthutil

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// EndpointPolicy decides which OAuth endpoints (authorization server,
// token, registration, metadata) LeanProxy may contact on behalf of one MCP
// resource. The URLs of those endpoints come from documents the resource
// and its authorization server publish, so a remote server could otherwise
// point LeanProxy at services of this machine or of the local network
// (blind SSRF):
//
//   - plain http on a loopback address is accepted only when the MCP
//     resource itself is on loopback (a local development setup);
//   - for a public resource, an endpoint on a loopback, private,
//     link-local, CGNAT or unspecified address is refused, https included.
//
// An endpoint that shares its origin with one of TrustedOrigins, URLs the
// operator wrote in the configuration (http.auth.auth_server_metadata_url,
// http.auth.credentials_issuer), only has to pass ValidateSecureURL: the
// operator chose it. Nothing else is trusted: not a URL found by discovery,
// not one saved by an earlier sign-in.
//
// The check has two halves. Validate looks at the URL: literal addresses,
// "localhost" and names under ".localhost". A host name that resolves to a
// local address passes it, so the HTTP clients of this package also check
// the address actually connected to (CheckDialAddress, from the dialer's
// Control hook), after DNS and for every connection. A resource reached by
// host name counts as public, whatever it resolves to; its own host name
// is always acceptable for its endpoints.
//
// Limit: a request that goes through an HTTP proxy (HTTPS_PROXY) is
// resolved by the proxy, so only the URL half applies to it.
//
// The zero value (no ResourceURL) only applies ValidateSecureURL.
type EndpointPolicy struct {
	// ResourceURL is the MCP endpoint the OAuth flow is for.
	ResourceURL string
	// TrustedOrigins are operator-configured URLs; only their scheme, host
	// and port matter. Empty values are ignored.
	TrustedOrigins []string
}

// ValidateEndpointURL applies EndpointPolicy{ResourceURL: resourceURL,
// TrustedOrigins: trusted} to raw.
func ValidateEndpointURL(resourceURL, raw string, trusted ...string) error {
	return EndpointPolicy{ResourceURL: resourceURL, TrustedOrigins: trusted}.Validate(raw)
}

// resourceScope is where the MCP resource of a policy lives.
type resourceScope int

const (
	scopePublic  resourceScope = iota // a host name, or a public address
	scopePrivate                      // a literal private or link-local address
	scopeLocal                        // this machine
)

func (p EndpointPolicy) scope() (resourceScope, string, error) {
	resource, err := url.Parse(p.ResourceURL)
	if err != nil || resource.Hostname() == "" {
		return scopePublic, "", fmt.Errorf("invalid MCP resource URL %q", p.ResourceURL)
	}
	host := resource.Hostname()
	switch {
	case isLoopbackHost(host) || isLocalName(host):
		return scopeLocal, host, nil
	case isPrivateLiteral(host):
		return scopePrivate, host, nil
	}
	return scopePublic, host, nil
}

func (p EndpointPolicy) trusts(u *url.URL) bool {
	for _, trusted := range p.TrustedOrigins {
		if t, err := url.Parse(trusted); trusted != "" && err == nil && t.Host != "" && sameOrigin(t, u) {
			return true
		}
	}
	return false
}

// Validate reports whether the OAuth endpoint raw may be contacted.
func (p EndpointPolicy) Validate(raw string) error {
	if err := ValidateSecureURL(raw); err != nil {
		return err
	}
	if p.ResourceURL == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid absolute URL %q", raw)
	}
	if p.trusts(u) {
		return nil
	}
	scope, _, err := p.scope()
	if err != nil {
		return err
	}
	host := u.Hostname()
	switch {
	case scope == scopeLocal:
		// A local resource may use anything ValidateSecureURL accepts.
		return nil
	case isLoopbackHost(host) || isLocalName(host):
		return fmt.Errorf("URL %q is on this machine, but the MCP resource %q is not: refusing a loopback OAuth endpoint", raw, Origin(p.ResourceURL))
	case scope == scopePrivate:
		// A resource on the local network may use an authorization server
		// there too.
		return nil
	case isPrivateLiteral(host):
		return fmt.Errorf("URL %q is a private or link-local address, but the MCP resource %q is public: refusing the OAuth endpoint", raw, Origin(p.ResourceURL))
	}
	return nil
}

// guardsDial reports whether a connection made for u must have its
// resolved address checked: not for a local resource, an origin the
// operator configured, or the resource's own host.
func (p EndpointPolicy) guardsDial(u *url.URL) bool {
	if p.ResourceURL == "" || u == nil || p.trusts(u) {
		return false
	}
	scope, host, err := p.scope()
	if err != nil {
		return true
	}
	return scope != scopeLocal && !strings.EqualFold(canonicalHost(host), canonicalHost(u.Hostname()))
}

// CheckDialAddress is the connect-time half of the policy: address is the
// "ip:port" a connection is about to be made to, after name resolution.
// It refuses an address of this machine for a resource that is elsewhere,
// and a private or link-local address for a public resource, so a host
// name cannot be used to reach what its literal address could not.
func (p EndpointPolicy) CheckDialAddress(address string) error {
	if p.ResourceURL == "" {
		return nil
	}
	scope, _, err := p.scope()
	if err != nil {
		return err
	}
	if scope == scopeLocal {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("refusing OAuth connection to %q: not an address", address)
	}
	addr, ok := hostAddr(host)
	if !ok {
		return fmt.Errorf("refusing OAuth connection to %q: not an IP address", address)
	}
	switch {
	case addr.IsLoopback():
		return fmt.Errorf("refusing OAuth connection to %s: the name resolves to this machine, but the MCP resource %q is not on it", addr, Origin(p.ResourceURL))
	case scope == scopePublic && isPrivateAddr(addr):
		return fmt.Errorf("refusing OAuth connection to %s: the name resolves to a private or link-local address, but the MCP resource %q is public", addr, Origin(p.ResourceURL))
	}
	return nil
}

// dialControl is CheckDialAddress as a net.Dialer Control function.
func (p EndpointPolicy) dialControl(_, address string, _ syscall.RawConn) error {
	return p.CheckDialAddress(address)
}

type dialGuardKey struct{}

// guardedRoundTripper applies the connect-time half of a policy to the
// requests that need it (see EndpointPolicy.guardsDial).
type guardedRoundTripper struct {
	transport *http.Transport
	policy    EndpointPolicy
}

// guardTransport returns base with the connect-time check of policy. A
// base that is not an *http.Transport (a test double) is returned as is.
func guardTransport(base http.RoundTripper, policy EndpointPolicy) http.RoundTripper {
	t, ok := base.(*http.Transport)
	if !ok || policy.ResourceURL == "" {
		return base
	}
	if scope, _, err := policy.scope(); err == nil && scope == scopeLocal {
		return base
	}
	// A transport of its own: a connection checked (or not) under this
	// policy is never handed to a request made under another one.
	clone := t.Clone()
	if clone.IdleConnTimeout == 0 || clone.IdleConnTimeout > 30*time.Second {
		clone.IdleConnTimeout = 30 * time.Second
	}
	plain := clone.DialContext
	clone.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if ctx.Value(dialGuardKey{}) == nil {
			if plain != nil {
				return plain(ctx, network, addr)
			}
			return (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext(ctx, network, addr)
		}
		d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Control: policy.dialControl}
		return d.DialContext(ctx, network, addr)
	}
	return &guardedRoundTripper{transport: clone, policy: policy}
}

func (g *guardedRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if g.policy.guardsDial(req.URL) && !g.proxied(req) {
		req = req.WithContext(context.WithValue(req.Context(), dialGuardKey{}, true))
	}
	return g.transport.RoundTrip(req)
}

// proxied reports whether req goes through an HTTP proxy, which resolves
// the name itself: the address connected to is then the proxy's.
func (g *guardedRoundTripper) proxied(req *http.Request) bool {
	if g.transport.Proxy == nil {
		return false
	}
	proxy, err := g.transport.Proxy(req)
	return err == nil && proxy != nil
}

// canonicalHost is host without the trailing dot of a fully qualified name.
func canonicalHost(host string) string {
	return strings.TrimSuffix(host, ".")
}

// hostAddr parses host as a literal IP address the way the rest of the
// system will: one parser (net/netip), the zone dropped, an IPv4-mapped
// IPv6 address (::ffff:127.0.0.1) reduced to its IPv4 address.
func hostAddr(host string) (netip.Addr, bool) {
	addr, err := netip.ParseAddr(canonicalHost(host))
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.WithZone("").Unmap(), true
}

// ambiguousNumericHost reports whether host is not a canonical IP literal
// but would still be read as an IPv4 address by some resolver or URL
// parser: its last label is a number, decimal or 0x-prefixed ("127.1",
// "2130706433", "0x7f.0.0.1", "010.0.0.1" after normalisation). Such a
// host is refused rather than classified.
func ambiguousNumericHost(host string) bool {
	host = canonicalHost(host)
	if host == "" {
		return false
	}
	if _, ok := hostAddr(host); ok {
		// netip refuses leading zeros and short forms: this is canonical.
		return false
	}
	if strings.Contains(host, ":") {
		// An IPv6 literal netip does not accept.
		return true
	}
	last := host[strings.LastIndex(host, ".")+1:]
	if last == "" {
		return true
	}
	if lower := strings.ToLower(last); strings.HasPrefix(lower, "0x") {
		return strings.Trim(lower[2:], "0123456789abcdef") == ""
	}
	return strings.Trim(last, "0123456789") == ""
}

// isLocalName reports whether host is a name reserved for this machine.
func isLocalName(host string) bool {
	host = strings.ToLower(canonicalHost(host))
	return host == "localhost" || strings.HasSuffix(host, ".localhost")
}

var (
	// cgnat is the shared address space of RFC 6598, not routed publicly.
	cgnat = netip.MustParsePrefix("100.64.0.0/10")
	// thisNetwork is 0.0.0.0/8: "this host on this network".
	thisNetwork = netip.MustParsePrefix("0.0.0.0/8")
	// reserved is 240.0.0.0/4, which includes the broadcast address.
	reserved = netip.MustParsePrefix("240.0.0.0/4")
	// nat64 is the well-known prefix whose last 32 bits are an IPv4 address.
	nat64 = netip.MustParsePrefix("64:ff9b::/96")
)

// isPrivateAddr reports whether addr (unmapped, see hostAddr) is not
// publicly routable: private (RFC 1918, fc00::/7), link-local (which
// includes the cloud metadata address 169.254.169.254), CGNAT, "this
// network", reserved, unspecified or multicast, or the NAT64 form of one
// of those or of loopback. Loopback itself is the caller's to handle.
func isPrivateAddr(addr netip.Addr) bool {
	if nat64.Contains(addr) {
		b := addr.As16()
		v4 := netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
		return v4.IsLoopback() || isPrivateAddr(v4)
	}
	return addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() ||
		cgnat.Contains(addr) || thisNetwork.Contains(addr) || reserved.Contains(addr)
}

// isPrivateLiteral reports whether host is a literal IP address for which
// isPrivateAddr is true.
func isPrivateLiteral(host string) bool {
	addr, ok := hostAddr(host)
	return ok && isPrivateAddr(addr)
}

// ErrCrossOriginRedirect is returned by SameOriginRedirectPolicy.
var ErrCrossOriginRedirect = errors.New("refusing cross-origin redirect")

// maxRedirects is the limit net/http applies when CheckRedirect is nil.
const maxRedirects = 10

// SameOriginRedirectPolicy is an http.Client CheckRedirect function that
// follows a redirect only to the scheme, host and port of the first
// request. net/http re-sends custom headers (X-API-Key, ...) and, on
// 307/308, the request body to wherever a redirect points, and keeps
// Authorization for other ports and subdomains of the same host: an
// upstream must not be able to send them elsewhere.
func SameOriginRedirectPolicy(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	if len(via) > 0 && !sameOrigin(via[0].URL, req.URL) {
		return fmt.Errorf("%w from %s://%s to %s://%s", ErrCrossOriginRedirect,
			via[0].URL.Scheme, via[0].URL.Host, req.URL.Scheme, req.URL.Host)
	}
	return nil
}

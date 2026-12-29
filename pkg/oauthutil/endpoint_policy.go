package oauthutil

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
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
// ...), only has to pass ValidateSecureURL: the operator chose it.
//
// Limit: no DNS lookup is made, so only literal IP addresses, "localhost"
// and names under ".localhost" are recognized as local. A public host name
// that resolves to a private address is not detected here. A resource
// reached by host name counts as public, whatever it resolves to.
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
	for _, trusted := range p.TrustedOrigins {
		if t, err := url.Parse(trusted); trusted != "" && err == nil && t.Host != "" && sameOrigin(t, u) {
			return nil
		}
	}
	resource, err := url.Parse(p.ResourceURL)
	if err != nil || resource.Hostname() == "" {
		return fmt.Errorf("invalid MCP resource URL %q", p.ResourceURL)
	}
	resourceHost := resource.Hostname()
	host := u.Hostname()
	if isLoopbackHost(resourceHost) || isLocalName(resourceHost) {
		// A local resource may use anything ValidateSecureURL accepts.
		return nil
	}
	if isLoopbackHost(host) || isLocalName(host) {
		return fmt.Errorf("URL %q is on this machine, but the MCP resource %q is not: refusing a loopback OAuth endpoint", raw, Origin(p.ResourceURL))
	}
	if isPrivateLiteral(resourceHost) {
		// A resource on the local network may use an authorization server
		// there too.
		return nil
	}
	if isPrivateLiteral(host) {
		return fmt.Errorf("URL %q is a private or link-local address, but the MCP resource %q is public: refusing the OAuth endpoint", raw, Origin(p.ResourceURL))
	}
	return nil
}

// isLocalName reports whether host is a name reserved for this machine.
func isLocalName(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return host == "localhost" || strings.HasSuffix(host, ".localhost")
}

// cgnat is the shared address space of RFC 6598, not routed publicly.
var cgnat = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

// isPrivateLiteral reports whether host is a literal IP address that is not
// publicly routable: private (RFC 1918, fc00::/7), link-local (which
// includes the cloud metadata address 169.254.169.254), CGNAT, unspecified
// or multicast. Loopback is handled by isLoopbackHost.
func isPrivateLiteral(host string) bool {
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() || cgnat.Contains(ip)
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

package oauthutil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
)

const maxMetadataBytes = 1 << 20

var errUnsafeMetadataRedirect = errors.New("unsafe metadata redirect")

type ProtectedResource struct {
	MetadataURL         string
	Resource            string
	AuthorizationServer string
	Advertised          bool
}

// MetadataUnavailable identifies availability failures, not invalid metadata.
type MetadataUnavailable struct{ Err error }

func (e *MetadataUnavailable) Error() string { return e.Err.Error() }
func (e *MetadataUnavailable) Unwrap() error { return e.Err }

// ProbeResource returns metadata advertised by the MCP resource. Configured
// headers are sent only to that origin, never to a cross-origin redirect.
func ProbeResource(ctx context.Context, resourceURL string, headers ...map[string]string) ([]string, error) {
	if err := ValidateSecureURL(resourceURL); err != nil {
		return nil, fmt.Errorf("MCP resource URL: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, resourceURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create MCP OAuth probe: %w", err)
	}
	setProbeHeaders(req, headers)
	client := metadataHTTPClient()
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("probe MCP resource for OAuth challenge: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		urls := resourceMetadataURLs(resp.Header.Values("WWW-Authenticate"))
		_ = resp.Body.Close()
		if len(urls) > 0 {
			return urls, nil
		}
	} else {
		status := resp.StatusCode
		_ = resp.Body.Close()
		if status == http.StatusOK || status == http.StatusForbidden {
			return nil, nil
		}
	}

	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"leanproxy-oauth-discovery","version":"1"}}}`)
	req, err = http.NewRequestWithContext(ctx, http.MethodPost, resourceURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create MCP OAuth initialize probe: %w", err)
	}
	setProbeHeaders(req, headers)
	req.Header.Set("Content-Type", "application/json")
	resp, err = client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("probe MCP resource for OAuth challenge: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		return nil, nil
	}
	return resourceMetadataURLs(resp.Header.Values("WWW-Authenticate")), nil
}

func setProbeHeaders(req *http.Request, headers []map[string]string) {
	for _, configured := range headers {
		for name, value := range configured {
			req.Header.Set(name, value)
		}
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json, text/event-stream")
	}
}

// DiscoverProtectedResource selects validated advertised metadata first, then
// configured metadata, then endpoint-specific and origin-root well-known URLs.
func DiscoverProtectedResource(ctx context.Context, resourceURL, configuredURL string, advertised []string) (ProtectedResource, error) {
	if err := ValidateSecureURL(resourceURL); err != nil {
		return ProtectedResource{}, fmt.Errorf("MCP resource URL: %w", err)
	}
	if configuredURL != "" {
		if err := validateSameOrigin(resourceURL, configuredURL); err != nil {
			return ProtectedResource{}, fmt.Errorf("configured protected-resource metadata URL: %w", err)
		}
		if err := ValidateSecureURL(configuredURL); err != nil {
			return ProtectedResource{}, fmt.Errorf("configured protected-resource metadata URL: %w", err)
		}
	}

	for _, candidate := range advertised {
		if err := validateSameOrigin(resourceURL, candidate); err != nil {
			continue
		}
		if err := ValidateSecureURL(candidate); err != nil {
			continue
		}
		return fetchProtectedResource(ctx, resourceURL, candidate, true)
	}
	if configuredURL != "" {
		return fetchProtectedResource(ctx, resourceURL, configuredURL, true)
	}

	candidates := protectedResourceMetadataURLs(resourceURL)
	for _, candidate := range candidates {
		result, err := fetchProtectedResource(ctx, resourceURL, candidate, false)
		if err != nil {
			return ProtectedResource{}, err
		}
		if result.MetadataURL != "" {
			return result, nil
		}
	}
	return ProtectedResource{Resource: resourceURL}, nil
}

func fetchProtectedResource(ctx context.Context, resourceURL, metadataURL string, required bool) (ProtectedResource, error) {
	if err := ValidateSecureURL(metadataURL); err != nil {
		return ProtectedResource{}, fmt.Errorf("protected-resource metadata URL: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataURL, nil)
	if err != nil {
		return ProtectedResource{}, fmt.Errorf("create protected-resource metadata request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := metadataHTTPClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ProtectedResource{}, ctx.Err()
		}
		if errors.Is(err, errUnsafeMetadataRedirect) {
			return ProtectedResource{}, fmt.Errorf("fetch protected-resource metadata: %w", err)
		}
		return ProtectedResource{}, &MetadataUnavailable{Err: fmt.Errorf("fetch protected-resource metadata: %w", err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if required {
			if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNotImplemented || resp.StatusCode >= 500 {
				return ProtectedResource{}, &MetadataUnavailable{Err: fmt.Errorf("protected-resource metadata at %q returned HTTP %d", metadataURL, resp.StatusCode)}
			}
			return ProtectedResource{}, fmt.Errorf("protected-resource metadata at %q returned HTTP %d", metadataURL, resp.StatusCode)
		}
		return ProtectedResource{}, nil
	}
	var document transport.OAuthProtectedResource
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxMetadataBytes)).Decode(&document); err != nil {
		return ProtectedResource{}, fmt.Errorf("decode protected-resource metadata: %w", err)
	}
	if len(document.AuthorizationServers) > 0 {
		for _, issuer := range document.AuthorizationServers {
			if err := ValidateEndpointURL(resourceURL, issuer); err != nil {
				return ProtectedResource{}, fmt.Errorf("authorization server in protected-resource metadata: %w", err)
			}
		}
	}
	if document.Resource == "" {
		return ProtectedResource{}, errors.New("protected-resource metadata is missing its resource field")
	} else if !resourceBindsToURL(document.Resource, resourceURL) {
		return ProtectedResource{}, fmt.Errorf("protected-resource metadata resource %q does not bind to MCP resource %q", document.Resource, resourceURL)
	}
	authorizationServer := ""
	if len(document.AuthorizationServers) > 0 {
		authorizationServer = document.AuthorizationServers[0]
	}
	return ProtectedResource{
		MetadataURL:         metadataURL,
		Resource:            document.Resource,
		AuthorizationServer: authorizationServer,
		Advertised:          required,
	}, nil
}

// DiscoverAuthorizationMetadata returns the exact metadata URL to use and
// rejects insecure endpoints before OAuthHandler starts registration/login.
//
// It does not know the MCP resource: prefer DiscoverAuthorizationMetadataFor,
// which also refuses endpoints on local addresses for a public resource.
func DiscoverAuthorizationMetadata(ctx context.Context, configuredURL, authorizationServer string) (string, *transport.AuthServerMetadata, error) {
	return DiscoverAuthorizationMetadataFor(ctx, EndpointPolicy{}, configuredURL, authorizationServer)
}

// DiscoverAuthorizationMetadataFor is DiscoverAuthorizationMetadata under
// policy: the authorization server, its metadata URL and every endpoint the
// metadata names must be acceptable for the policy's MCP resource.
func DiscoverAuthorizationMetadataFor(ctx context.Context, policy EndpointPolicy, configuredURL, authorizationServer string) (string, *transport.AuthServerMetadata, error) {
	if configuredURL != "" {
		if err := policy.Validate(configuredURL); err != nil {
			return "", nil, fmt.Errorf("authorization-server metadata URL: %w", err)
		}
		metadata, err := fetchAuthorizationMetadata(ctx, policy, configuredURL)
		if err != nil {
			return "", nil, err
		}
		if metadata == nil {
			return "", nil, fmt.Errorf("authorization-server metadata at %q returned no metadata", configuredURL)
		}
		if authorizationServer != "" && !sameIssuer(metadata.Issuer, authorizationServer) {
			return "", nil, fmt.Errorf("configured authorization-server metadata issuer %q does not match protected resource authorization server %q", metadata.Issuer, authorizationServer)
		}
		if err := ValidateAuthorizationMetadataFor(policy, metadata); err != nil {
			return "", nil, err
		}
		return configuredURL, metadata, nil
	}
	if authorizationServer == "" {
		return "", nil, errors.New("protected resource did not advertise an authorization server")
	}
	if err := policy.Validate(authorizationServer); err != nil {
		return "", nil, fmt.Errorf("authorization server: %w", err)
	}
	for _, candidate := range authorizationMetadataURLs(authorizationServer) {
		metadata, err := fetchAuthorizationMetadata(ctx, policy, candidate)
		if err != nil {
			return "", nil, err
		}
		if metadata == nil {
			continue
		}
		if !sameIssuer(metadata.Issuer, authorizationServer) {
			return "", nil, fmt.Errorf("authorization-server metadata at %q declares issuer %q, not %q", candidate, metadata.Issuer, authorizationServer)
		}
		if err := ValidateAuthorizationMetadataFor(policy, metadata); err != nil {
			return "", nil, err
		}
		return candidate, metadata, nil
	}
	return "", nil, fmt.Errorf("no OAuth authorization-server metadata found for issuer %q", authorizationServer)
}

func fetchAuthorizationMetadata(ctx context.Context, policy EndpointPolicy, endpoint string) (*transport.AuthServerMetadata, error) {
	if err := ValidateSecureURL(endpoint); err != nil {
		return nil, fmt.Errorf("authorization-server metadata URL: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create authorization-server metadata request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := metadataHTTPClientFor(policy).Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch authorization-server metadata: %w", err)
	}
	defer resp.Body.Close()
	// Servers answer an unknown well-known path with 404, but also with 400,
	// 401, 403 or 405. None of them is metadata: try the next location.
	if (resp.StatusCode >= 400 && resp.StatusCode < 500) || resp.StatusCode == http.StatusNotImplemented {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("authorization-server metadata at %q returned HTTP %d", endpoint, resp.StatusCode)
	}
	var metadata transport.AuthServerMetadata
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxMetadataBytes)).Decode(&metadata); err != nil {
		return nil, fmt.Errorf("decode authorization-server metadata: %w", err)
	}
	return &metadata, nil
}

// ValidateAuthorizationMetadata checks the required fields, the security of
// every endpoint and S256 PKCE support. It does not know the MCP resource:
// prefer ValidateAuthorizationMetadataFor.
func ValidateAuthorizationMetadata(metadata *transport.AuthServerMetadata) error {
	return ValidateAuthorizationMetadataFor(EndpointPolicy{}, metadata)
}

// ValidateAuthorizationMetadataFor is ValidateAuthorizationMetadata with
// every endpoint also checked against policy.
func ValidateAuthorizationMetadataFor(policy EndpointPolicy, metadata *transport.AuthServerMetadata) error {
	if metadata == nil {
		return errors.New("authorization-server metadata is missing")
	}
	for field, endpoint := range map[string]string{
		"issuer": metadata.Issuer, "authorization_endpoint": metadata.AuthorizationEndpoint,
		"token_endpoint": metadata.TokenEndpoint, "registration_endpoint": metadata.RegistrationEndpoint,
	} {
		if endpoint == "" {
			if field == "registration_endpoint" {
				continue
			}
			return fmt.Errorf("authorization-server metadata is missing %s", field)
		}
		if err := policy.Validate(endpoint); err != nil {
			return fmt.Errorf("authorization-server %s: %w", field, err)
		}
	}
	if !contains(metadata.CodeChallengeMethodsSupported, "S256") {
		return errors.New("OAuth provider does not advertise S256 PKCE support")
	}
	return nil
}

// ValidateSecureURL accepts an absolute https URL, or an http URL on a
// loopback host, without credentials or fragment. It says nothing about
// who named the URL: for an OAuth endpoint taken from a server's metadata
// use EndpointPolicy, which also considers where the MCP resource lives.
func ValidateSecureURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawFragment != "" {
		return fmt.Errorf("invalid absolute URL %q", raw)
	}
	if !isASCII(u.Hostname()) {
		// net/http maps a Unicode host with IDNA before it connects: what
		// is validated here must be the host that is contacted.
		return fmt.Errorf("URL %q has a non-ASCII host: write it in its ASCII (punycode, xn--) form", raw)
	}
	if ambiguousNumericHost(u.Hostname()) {
		// "127.1", "0x7f.0.0.1", "2130706433": an address to some parsers
		// and a name to others.
		return fmt.Errorf("URL %q names a numeric host that is not a canonical IP address", raw)
	}
	if u.Scheme == "https" {
		return nil
	}
	if u.Scheme == "http" && isLoopbackHost(u.Hostname()) {
		return nil
	}
	return fmt.Errorf("URL %q must use HTTPS except for loopback HTTP", raw)
}

// ValidateResourceAudience checks that a stored resource identifier is bound
// to the configured MCP endpoint.
func ValidateResourceAudience(resourceURL, audience string) error {
	if err := ValidateSecureURL(resourceURL); err != nil {
		return err
	}
	if err := ValidateSecureURL(audience); err != nil {
		return err
	}
	if !resourceBindsToURL(audience, resourceURL) {
		return fmt.Errorf("OAuth resource audience %q does not bind to MCP endpoint %q", audience, resourceURL)
	}
	return nil
}

func validateSameOrigin(resourceURL, candidate string) error {
	base, err := url.Parse(resourceURL)
	if err != nil {
		return err
	}
	u, err := url.Parse(candidate)
	if err != nil || u.Host == "" || u.Scheme == "" {
		return fmt.Errorf("invalid absolute URL %q", candidate)
	}
	if !sameOrigin(base, u) {
		return fmt.Errorf("URL %q is not on the MCP resource origin", candidate)
	}
	return nil
}

func sameOrigin(a, b *url.URL) bool {
	if !strings.EqualFold(a.Scheme, b.Scheme) {
		return false
	}
	hostA, hostB := strings.ToLower(a.Hostname()), strings.ToLower(b.Hostname())
	if hostA != hostB {
		return false
	}
	return normalizedPort(a) == normalizedPort(b)
}

func normalizedPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

func resourceBindsToURL(resource, addressed string) bool {
	ur, errR := url.Parse(resource)
	ua, errA := url.Parse(addressed)
	if errR != nil || errA != nil || !sameOrigin(ur, ua) ||
		ur.RawQuery != ua.RawQuery || ur.Fragment != ua.Fragment {
		return false
	}
	resourcePath := ur.EscapedPath()
	addressedPath := ua.EscapedPath()
	resourcePath = strings.TrimSuffix(resourcePath, "/")
	if resourcePath == "" {
		return addressedPath == "" || strings.HasPrefix(addressedPath, "/")
	}
	return addressedPath == resourcePath || strings.HasPrefix(addressedPath, resourcePath+"/")
}

func protectedResourceMetadataURLs(resourceURL string) []string {
	u, err := url.Parse(resourceURL)
	if err != nil {
		return nil
	}
	origin := (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
	path := strings.Trim(u.EscapedPath(), "/")
	pathSpecific := origin + "/.well-known/oauth-protected-resource"
	if path != "" {
		pathSpecific += "/" + path
	}
	root := origin + "/.well-known/oauth-protected-resource"
	if pathSpecific == root {
		return []string{root}
	}
	return []string{pathSpecific, root}
}

func authorizationMetadataURLs(issuer string) []string {
	u, err := url.Parse(issuer)
	if err != nil {
		return nil
	}
	root := (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
	path := strings.Trim(u.EscapedPath(), "/")
	if path == "" {
		return []string{root + "/.well-known/oauth-authorization-server", root + "/.well-known/openid-configuration"}
	}
	return []string{
		root + "/.well-known/oauth-authorization-server/" + path,
		root + "/.well-known/openid-configuration/" + path,
		root + "/" + path + "/.well-known/openid-configuration",
	}
}

func resourceMetadataURLs(headers []string) []string {
	var urls []string
	for _, header := range headers {
		for i := 0; i < len(header); {
			for i < len(header) && !isTokenChar(header[i]) {
				i++
			}
			start := i
			for i < len(header) && isTokenChar(header[i]) {
				i++
			}
			if start == i {
				continue
			}
			name := header[start:i]
			for i < len(header) && (header[i] == ' ' || header[i] == '\t') {
				i++
			}
			if i >= len(header) || header[i] != '=' {
				continue
			}
			i++
			for i < len(header) && (header[i] == ' ' || header[i] == '\t') {
				i++
			}
			value, next, ok := readAuthParamValue(header, i)
			i = next
			if ok && strings.EqualFold(name, "resource_metadata") && value != "" {
				urls = append(urls, value)
			}
		}
	}
	return urls
}

func readAuthParamValue(s string, i int) (string, int, bool) {
	if i >= len(s) {
		return "", i, false
	}
	if s[i] != '"' {
		start := i
		for i < len(s) && s[i] != ',' && s[i] != ' ' && s[i] != '\t' {
			i++
		}
		return s[start:i], i, i > start
	}
	i++
	var b strings.Builder
	for i < len(s) {
		switch s[i] {
		case '\\':
			if i+1 >= len(s) {
				return "", len(s), false
			}
			i++
			b.WriteByte(s[i])
		case '"':
			return b.String(), i + 1, true
		default:
			b.WriteByte(s[i])
		}
		i++
	}
	return "", len(s), false
}

func isTokenChar(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' ||
		b >= '0' && b <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", rune(b))
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(canonicalHost(host), "localhost") {
		return true
	}
	addr, ok := hostAddr(host)
	return ok && addr.IsLoopback()
}

// IsLoopbackHost reports whether host is localhost or a loopback IP literal.
func IsLoopbackHost(host string) bool { return isLoopbackHost(host) }

// Origin returns the scheme and host of raw, or raw itself when it does not
// parse as an absolute URL.
func Origin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return raw
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
}

func sameIssuer(a, b string) bool {
	return a == b
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

func metadataHTTPClient() *http.Client { return metadataHTTPClientFor(EndpointPolicy{}) }

// metadataHTTPClientFor is the discovery client for documents whose URL
// was named by someone else (an authorization server listed by the
// resource): policy is also checked against the address connected to.
func metadataHTTPClientFor(policy EndpointPolicy) *http.Client {
	return &http.Client{
		Timeout:   15 * time.Second,
		Transport: guardTransport(http.DefaultTransport, policy),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("%w: too many redirects", errUnsafeMetadataRedirect)
			}
			if len(via) > 0 && !sameOrigin(via[0].URL, req.URL) {
				return fmt.Errorf("%w: cross-origin destination", errUnsafeMetadataRedirect)
			}
			if err := ValidateSecureURL(req.URL.String()); err != nil {
				return fmt.Errorf("%w: %v", errUnsafeMetadataRedirect, err)
			}
			return nil
		},
	}
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

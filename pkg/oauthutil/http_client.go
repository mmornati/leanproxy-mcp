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
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
)

type resourceRoundTripper struct {
	base            http.RoundTripper
	resource        string
	metadataURL     string
	metadata        *transport.AuthServerMetadata
	supportsRefresh bool
	// policy is checked on every request and redirect.
	policy EndpointPolicy

	mu sync.Mutex
}

// NewOAuthHTTPClient preserves mcp-go's redirect protections while attaching
// the validated RFC 8707 audience to token requests.
func NewOAuthHTTPClient(resource string) *http.Client {
	return newOAuthHTTPClient(resource, "", nil, nil)
}

// NewOAuthHTTPClientForMetadata also pins and validates a non-standard
// authorization metadata endpoint when one is configured.
//
// trusted are the URLs the operator wrote in the configuration
// (http.auth.auth_server_metadata_url, http.auth.credentials_issuer); see
// EndpointPolicy.TrustedOrigins. metadataURL itself is not trusted: it may
// have been discovered, or saved by an earlier sign-in.
func NewOAuthHTTPClientForMetadata(resource string, metadataURL string, trusted ...string) *http.Client {
	return newOAuthHTTPClient(resource, metadataURL, nil, trusted)
}

// NewValidatedOAuthHTTPClient pins the metadata returned to mcp-go to the
// metadata already validated during discovery. trusted is as for
// NewOAuthHTTPClientForMetadata.
func NewValidatedOAuthHTTPClient(resource, metadataURL string, metadata *transport.AuthServerMetadata, trusted ...string) *http.Client {
	return newOAuthHTTPClient(resource, metadataURL, metadata, trusted)
}

func newOAuthHTTPClient(resource, metadataURL string, metadata *transport.AuthServerMetadata, trusted []string) *http.Client {
	var expected *transport.AuthServerMetadata
	if metadata != nil {
		copy := *metadata
		expected = &copy
	}
	// The audience binds to the MCP endpoint (same origin), so it tells the
	// policy where the resource lives. Only what the operator configured is
	// trusted beyond that.
	policy := EndpointPolicy{ResourceURL: resource, TrustedOrigins: trusted}
	rt := &resourceRoundTripper{
		base: guardTransport(http.DefaultTransport, policy), resource: resource, policy: policy,
		metadataURL: metadataURL, metadata: expected, supportsRefresh: metadata == nil || contains(metadata.GrantTypesSupported, "refresh_token"),
	}
	return &http.Client{
		Transport: rt,
		Timeout:   30 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many OAuth redirects")
			}
			if err := policy.Validate(req.URL.String()); err != nil {
				return fmt.Errorf("unsafe OAuth redirect: %w", err)
			}
			if len(via) > 0 && rt.isMetadataRequest(via[0].URL) {
				if !sameOrigin(via[0].URL, req.URL) {
					return errors.New("refusing cross-origin OAuth metadata redirect")
				}
				if rt.isAuthorizationMetadataRequest(via[0].URL) {
					*req = *req.WithContext(context.WithValue(req.Context(), authMetadataRedirectKey{}, true))
				}
			}
			if len(via) > 0 && via[0].Method != http.MethodGet && via[0].Method != http.MethodHead &&
				!sameOrigin(via[0].URL, req.URL) {
				return transport.ErrCrossOriginRedirect
			}
			return nil
		},
	}
}

func (t *resourceRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.policy.Validate(req.URL.String()); err != nil {
		return nil, fmt.Errorf("refusing insecure OAuth endpoint: %w", err)
	}
	refresh := false
	var body []byte
	if req.Body != nil {
		readBody, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, fmt.Errorf("read OAuth request body: %w", err)
		}
		_ = req.Body.Close()
		body = readBody
		req.Body = io.NopCloser(bytes.NewReader(body))
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	}
	if strings.HasPrefix(strings.ToLower(req.Header.Get("Content-Type")), "application/x-www-form-urlencoded") {
		values, err := url.ParseQuery(string(body))
		if err != nil {
			return nil, fmt.Errorf("parse OAuth request body: %w", err)
		}
		grantType := values.Get("grant_type")
		refresh = grantType == "refresh_token"
		if (grantType == "authorization_code" || refresh) && t.resource != "" {
			values.Set("resource", t.resource)
			req.Body = io.NopCloser(strings.NewReader(values.Encode()))
			req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(values.Encode())), nil }
			req.ContentLength = int64(len(values.Encode()))
		}
	} else if strings.HasPrefix(strings.ToLower(req.Header.Get("Content-Type")), "application/json") && t.resource != "" {
		var payload map[string]any
		if json.Unmarshal(body, &payload) == nil {
			if _, registration := payload["redirect_uris"]; registration {
				payload["resource"] = t.resource
				if !t.supportsRefreshGrant() {
					if grants, ok := payload["grant_types"].([]any); ok {
						filtered := make([]any, 0, len(grants))
						for _, grant := range grants {
							if grant != "refresh_token" {
								filtered = append(filtered, grant)
							}
						}
						payload["grant_types"] = filtered
					}
				}
				encoded, err := json.Marshal(payload)
				if err != nil {
					return nil, fmt.Errorf("encode OAuth registration request: %w", err)
				}
				body = encoded
				req.Body = io.NopCloser(bytes.NewReader(body))
				req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
				req.ContentLength = int64(len(body))
			}
		}
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if t.isAuthorizationMetadataRequest(req.URL) || req.Context().Value(authMetadataRedirectKey{}) == true {
		if err := t.validateMetadataResponse(resp); err != nil {
			return nil, err
		}
	}
	return resp, nil
}

type authMetadataRedirectKey struct{}

func (t *resourceRoundTripper) supportsRefreshGrant() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.supportsRefresh
}

func (t *resourceRoundTripper) isMetadataRequest(u *url.URL) bool {
	if t.metadataURL != "" && u.String() == t.metadataURL {
		return true
	}
	return strings.Contains(u.EscapedPath(), "/.well-known/")
}

func (t *resourceRoundTripper) isAuthorizationMetadataRequest(u *url.URL) bool {
	if t.metadataURL != "" && u.String() == t.metadataURL {
		return true
	}
	path := strings.ToLower(u.EscapedPath())
	return strings.Contains(path, "/.well-known/oauth-authorization-server") ||
		strings.Contains(path, "/.well-known/openid-configuration")
}

func (t *resourceRoundTripper) validateMetadataResponse(resp *http.Response) error {
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	if resp.Body == nil {
		return errors.New("validated OAuth metadata response has no body")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	_ = resp.Body.Close()
	if err != nil {
		return fmt.Errorf("read validated OAuth metadata response: %w", err)
	}
	if len(body) > 1<<20 {
		return errors.New("validated OAuth metadata response exceeds 1 MiB")
	}
	var actual transport.AuthServerMetadata
	if err := json.Unmarshal(body, &actual); err != nil {
		return fmt.Errorf("decode validated OAuth metadata response: %w", err)
	}
	if actual.Issuer == "" || actual.AuthorizationEndpoint == "" || actual.TokenEndpoint == "" {
		return errors.New("OAuth authorization-server metadata changed after discovery: required fields are missing")
	}
	if err := ValidateAuthorizationMetadataFor(t.policy, &actual); err != nil {
		return fmt.Errorf("OAuth metadata changed after discovery: %w", err)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.metadata != nil && !reflect.DeepEqual(&actual, t.metadata) {
		return errors.New("OAuth authorization-server metadata changed after validated discovery")
	}
	if t.metadata == nil {
		copy := actual
		t.metadata = &copy
		t.supportsRefresh = contains(actual.GrantTypesSupported, "refresh_token")
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	return nil
}

// FixAuthorizationURLQuery repairs mcp-go's query concatenation while keeping
// endpoint parameters and the transaction parameters generated by the SDK.
func FixAuthorizationURLQuery(endpoint, generated, resource string) (string, error) {
	prefix := endpoint + "?"
	if !strings.HasPrefix(generated, prefix) {
		return "", errors.New("generated OAuth authorization URL does not match the discovered endpoint")
	}
	transaction, err := url.ParseQuery(strings.TrimPrefix(generated, prefix))
	if err != nil {
		return "", fmt.Errorf("parse generated OAuth authorization query: %w", err)
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("parse OAuth authorization endpoint: %w", err)
	}
	query := u.Query()
	for key, values := range transaction {
		query.Del(key)
		for _, value := range values {
			query.Add(key, value)
		}
	}
	if resource != "" {
		query.Set("resource", resource)
	}
	u.RawQuery = query.Encode()
	return u.String(), nil
}

package oauthutil

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/client/transport"
)

func TestEndpointPolicy(t *testing.T) {
	const public = "https://mcp.example.com/mcp"
	cases := []struct {
		name     string
		resource string
		trusted  []string
		endpoint string
		ok       bool
	}{
		{"public resource, public https endpoint", public, nil, "https://auth.example.com/token", true},
		{"public resource, loopback http endpoint", public, nil, "http://127.0.0.1:8080/token", false},
		{"public resource, localhost http endpoint", public, nil, "http://localhost:8080/token", false},
		{"public resource, loopback https endpoint", public, nil, "https://127.0.0.1/token", false},
		{"public resource, IPv6 loopback endpoint", public, nil, "https://[::1]/token", false},
		{"public resource, name under .localhost", public, nil, "https://admin.localhost/token", false},
		{"public resource, RFC 1918 endpoint", public, nil, "https://10.0.0.5/token", false},
		{"public resource, 192.168 endpoint", public, nil, "https://192.168.1.1/token", false},
		{"public resource, cloud metadata address", public, nil, "https://169.254.169.254/latest", false},
		{"public resource, CGNAT endpoint", public, nil, "https://100.64.1.1/token", false},
		{"public resource, unique local IPv6 endpoint", public, nil, "https://[fd00::1]/token", false},
		{"public resource, unspecified address", public, nil, "https://0.0.0.0/token", false},
		{"public resource, plain http public endpoint", public, nil, "http://auth.example.com/token", false},
		{"public resource, operator-configured loopback origin", public, []string{"http://127.0.0.1:8080/.well-known/oauth-authorization-server"}, "http://127.0.0.1:8080/token", true},
		{"public resource, another port than the configured origin", public, []string{"http://127.0.0.1:8080/meta"}, "http://127.0.0.1:9090/token", false},
		{"loopback resource, loopback http endpoint", "http://127.0.0.1:3000/mcp", nil, "http://127.0.0.1:8080/token", true},
		{"localhost resource, loopback http endpoint", "http://localhost:3000/mcp", nil, "http://[::1]:8080/token", true},
		{"private resource, private endpoint", "https://10.0.0.2/mcp", nil, "https://10.0.0.5/token", true},
		{"private resource, loopback endpoint", "https://10.0.0.2/mcp", nil, "http://127.0.0.1:8080/token", false},
		{"no resource, loopback http endpoint", "", nil, "http://127.0.0.1:8080/token", true},
		{"credentials in the URL", public, nil, "https://user:pw@auth.example.com/token", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateEndpointURL(tc.resource, tc.endpoint, tc.trusted...)
			if (err == nil) != tc.ok {
				t.Fatalf("ValidateEndpointURL(%q, %q) = %v, want ok=%v", tc.resource, tc.endpoint, err, tc.ok)
			}
		})
	}
}

func s256Metadata(issuer, token string) *transport.AuthServerMetadata {
	return &transport.AuthServerMetadata{
		Issuer: issuer, AuthorizationEndpoint: issuer + "/authorize", TokenEndpoint: token,
		CodeChallengeMethodsSupported: []string{"S256"},
	}
}

func TestValidateAuthorizationMetadataForRefusesLocalEndpointsOfPublicResource(t *testing.T) {
	policy := EndpointPolicy{ResourceURL: "https://mcp.example.com/mcp"}
	for _, token := range []string{"http://127.0.0.1:6379/", "https://192.168.0.10/token", "http://localhost:9090/admin/servers"} {
		md := s256Metadata("https://auth.example.com", token)
		if err := ValidateAuthorizationMetadataFor(policy, md); err == nil || !strings.Contains(err.Error(), "token_endpoint") {
			t.Fatalf("token endpoint %q: err = %v, want a token_endpoint refusal", token, err)
		}
	}
	md := s256Metadata("https://auth.example.com", "https://auth.example.com/token")
	md.RegistrationEndpoint = "http://127.0.0.1:8765/mcp"
	if err := ValidateAuthorizationMetadataFor(policy, md); err == nil || !strings.Contains(err.Error(), "registration_endpoint") {
		t.Fatalf("registration endpoint: err = %v", err)
	}
	// The resource-blind check keeps its historical meaning.
	if err := ValidateAuthorizationMetadata(s256Metadata("https://auth.example.com", "http://127.0.0.1:6379/")); err != nil {
		t.Fatalf("ValidateAuthorizationMetadata: %v", err)
	}
	// A local resource may use local endpoints.
	local := EndpointPolicy{ResourceURL: "http://127.0.0.1:3000/mcp"}
	if err := ValidateAuthorizationMetadataFor(local, s256Metadata("http://127.0.0.1:8080", "http://127.0.0.1:8080/token")); err != nil {
		t.Fatalf("local resource: %v", err)
	}
}

func TestDiscoverAuthorizationMetadataForNeverContactsLocalIssuerOfPublicResource(t *testing.T) {
	hits := 0
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_ = json.NewEncoder(w).Encode(s256Metadata("http://"+r.Host, "http://"+r.Host+"/token"))
	}))
	defer local.Close()

	policy := EndpointPolicy{ResourceURL: "https://mcp.example.com/mcp"}
	if _, _, err := DiscoverAuthorizationMetadataFor(context.Background(), policy, "", local.URL); err == nil {
		t.Fatal("a loopback issuer was accepted for a public resource")
	}
	if _, _, err := DiscoverAuthorizationMetadataFor(context.Background(), policy, local.URL+"/.well-known/oauth-authorization-server", ""); err == nil {
		t.Fatal("a loopback metadata URL was accepted for a public resource")
	}
	if hits != 0 {
		t.Fatalf("the local service was contacted %d time(s)", hits)
	}
	// Named by the operator, the same origin is accepted.
	policy.TrustedOrigins = []string{local.URL}
	if _, _, err := DiscoverAuthorizationMetadataFor(context.Background(), policy, local.URL+"/.well-known/oauth-authorization-server", ""); err != nil {
		t.Fatalf("operator-configured metadata URL: %v", err)
	}
}

func TestProtectedResourceMetadataCannotNameLocalIssuerForPublicResource(t *testing.T) {
	// fetchProtectedResource validates the issuers before returning them;
	// the resource here is public by name, the document is served locally.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"resource":              "https://mcp.example.com/mcp",
			"authorization_servers": []string{"http://127.0.0.1:9090"},
		})
	}))
	defer srv.Close()
	prev := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	defer func() { http.DefaultTransport = prev }()

	_, err := fetchProtectedResource(context.Background(), "https://mcp.example.com/mcp", srv.URL+"/.well-known/oauth-protected-resource", true)
	if err == nil || !strings.Contains(err.Error(), "authorization server in protected-resource metadata") {
		t.Fatalf("err = %v, want the local issuer refused", err)
	}
}

func TestOAuthHTTPClientRefusesLocalEndpointForPublicResource(t *testing.T) {
	hits := 0
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer local.Close()

	client := NewOAuthHTTPClient("https://mcp.example.com/mcp")
	resp, err := client.PostForm(local.URL+"/token", url.Values{"grant_type": {"authorization_code"}})
	if err == nil {
		resp.Body.Close()
		t.Fatal("a token request to a loopback endpoint was sent for a public resource")
	}
	if hits != 0 {
		t.Fatalf("the local service was contacted %d time(s)", hits)
	}
	// A loopback resource keeps working (development setups, the tests).
	resp, err = NewOAuthHTTPClient(local.URL+"/mcp").PostForm(local.URL+"/token", url.Values{"grant_type": {"authorization_code"}})
	if err != nil {
		t.Fatalf("loopback resource: %v", err)
	}
	resp.Body.Close()
}

func TestSameOriginRedirectPolicy(t *testing.T) {
	req := func(raw string) *http.Request {
		r, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	first := req("https://api.example.com/mcp")
	if err := SameOriginRedirectPolicy(req("https://api.example.com/v2/mcp"), []*http.Request{first}); err != nil {
		t.Fatalf("same-origin redirect refused: %v", err)
	}
	for _, target := range []string{
		"https://evil.example.net/mcp", "https://api.example.com:8443/mcp",
		"http://api.example.com/mcp", "https://sub.api.example.com/mcp",
	} {
		if err := SameOriginRedirectPolicy(req(target), []*http.Request{first}); !errors.Is(err, ErrCrossOriginRedirect) {
			t.Fatalf("redirect to %s: err = %v, want ErrCrossOriginRedirect", target, err)
		}
	}
	via := make([]*http.Request, 10)
	for i := range via {
		via[i] = first
	}
	if err := SameOriginRedirectPolicy(req("https://api.example.com/x"), via); err == nil {
		t.Fatal("an eleventh redirect was followed")
	}
}

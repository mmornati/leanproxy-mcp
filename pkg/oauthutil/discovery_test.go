package oauthutil

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/client/transport"
)

func TestProbeAndDiscoverAdvertisedProtectedResourceMetadata(t *testing.T) {
	var provider *httptest.Server
	provider = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mcp":
			if r.Method == http.MethodGet {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+provider.URL+`/custom/prm"`)
			w.WriteHeader(http.StatusUnauthorized)
		case "/custom/prm":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource": provider.URL + "/mcp", "authorization_servers": []string{provider.URL},
			})
		case "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer": provider.URL, "authorization_endpoint": provider.URL + "/authorize",
				"token_endpoint":                   provider.URL + "/token",
				"code_challenge_methods_supported": []string{"S256"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()

	resourceURL := provider.URL + "/mcp"
	advertised, err := ProbeResource(context.Background(), resourceURL)
	if err != nil {
		t.Fatal(err)
	}
	if len(advertised) != 1 || advertised[0] != provider.URL+"/custom/prm" {
		t.Fatalf("advertised metadata URLs = %#v", advertised)
	}
	resource, err := DiscoverProtectedResource(context.Background(), resourceURL, "", advertised)
	if err != nil {
		t.Fatal(err)
	}
	if resource.MetadataURL != advertised[0] || resource.Resource != resourceURL ||
		resource.AuthorizationServer != provider.URL || !resource.Advertised {
		t.Fatalf("discovered protected resource = %#v", resource)
	}
	metadataURL, metadata, err := DiscoverAuthorizationMetadata(context.Background(), "", resource.AuthorizationServer)
	if err != nil {
		t.Fatal(err)
	}
	if metadataURL != provider.URL+"/.well-known/oauth-authorization-server" || metadata.Issuer != provider.URL {
		t.Fatalf("authorization metadata = %q %#v", metadataURL, metadata)
	}
}

func TestDiscoverProtectedResourceIgnoresCrossOriginChallenge(t *testing.T) {
	var crossOriginRequests atomic.Int32
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		crossOriginRequests.Add(1)
	}))
	defer foreign.Close()
	resourceServer := httptest.NewServer(http.NotFoundHandler())
	defer resourceServer.Close()

	resourceURL := resourceServer.URL + "/mcp"
	result, err := DiscoverProtectedResource(context.Background(), resourceURL, "", []string{foreign.URL + "/metadata"})
	if err != nil {
		t.Fatal(err)
	}
	if result.MetadataURL != "" || result.Resource != resourceURL {
		t.Fatalf("cross-origin metadata was accepted: %#v", result)
	}
	if got := crossOriginRequests.Load(); got != 0 {
		t.Fatalf("cross-origin metadata server received %d requests", got)
	}
}

func TestProtectedResourceRedirectSecurityErrorIsNotAvailabilityFailure(t *testing.T) {
	foreign := httptest.NewServer(http.NotFoundHandler())
	defer foreign.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, foreign.URL, http.StatusFound)
	}))
	defer server.Close()
	_, err := DiscoverProtectedResource(context.Background(), server.URL+"/mcp", server.URL+"/metadata", nil)
	var unavailable *MetadataUnavailable
	if err == nil || errors.As(err, &unavailable) {
		t.Fatalf("cross-origin metadata redirect classified as availability failure: %v", err)
	}
}

func TestDiscoverProtectedResourceFallsBackToOriginMetadata(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/oauth-protected-resource" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource": server.URL + "/mcp", "authorization_servers": []string{server.URL},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	resourceURL := server.URL + "/mcp"
	result, err := DiscoverProtectedResource(context.Background(), resourceURL, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.MetadataURL != server.URL+"/.well-known/oauth-protected-resource" ||
		result.Resource != resourceURL || result.AuthorizationServer != server.URL {
		t.Fatalf("origin-root metadata result = %#v", result)
	}
}

func TestDiscoverProtectedResourceRejectsMismatchedAdvertisedResource(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"resource": server.URL + "/other", "authorization_servers": []string{server.URL},
		})
	}))
	defer server.Close()
	_, err := DiscoverProtectedResource(context.Background(), server.URL+"/mcp", "", []string{server.URL + "/metadata"})
	if err == nil || !strings.Contains(err.Error(), "does not bind") {
		t.Fatalf("mismatched resource metadata error = %v", err)
	}
}

func TestProbeResourceUsesPOSTWhenGETHasNoChallenge(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+server.URL+`/metadata"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	urls, err := ProbeResource(context.Background(), server.URL+"/mcp")
	if err != nil {
		t.Fatal(err)
	}
	if len(urls) != 1 || urls[0] != server.URL+"/metadata" {
		t.Fatalf("POST challenge metadata URLs = %#v", urls)
	}
}

func TestProbeResourceSendsConfiguredHeadersWithoutCrossOriginLeak(t *testing.T) {
	var foreignRequests atomic.Int32
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreignRequests.Add(1)
	}))
	defer foreign.Close()
	var localRequests atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		localRequests.Add(1)
		if r.Header.Get("X-Tenant") != "tenant" {
			t.Errorf("configured header = %q", r.Header.Get("X-Tenant"))
		}
		http.Redirect(w, r, foreign.URL, http.StatusTemporaryRedirect)
	}))
	defer local.Close()
	_, err := ProbeResource(context.Background(), local.URL+"/mcp", map[string]string{"X-Tenant": "tenant"})
	if err == nil {
		t.Fatal("cross-origin resource redirect was followed")
	}
	if localRequests.Load() != 1 || foreignRequests.Load() != 0 {
		t.Fatalf("local requests = %d, foreign requests = %d", localRequests.Load(), foreignRequests.Load())
	}
}

func TestDiscoverProtectedResourceAcceptsParentAudienceOnRepeat(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"resource": server.URL + "/", "authorization_servers": []string{server.URL},
		})
	}))
	defer server.Close()

	resourceURL := server.URL + "/mcp"
	metadataURL := server.URL + "/metadata"
	first, err := DiscoverProtectedResource(context.Background(), resourceURL, "", []string{metadataURL})
	if err != nil {
		t.Fatal(err)
	}
	second, err := DiscoverProtectedResource(context.Background(), resourceURL, first.MetadataURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if first.Resource != server.URL+"/" || second.Resource != first.Resource {
		t.Fatalf("parent resource changed across discovery: first=%#v second=%#v", first, second)
	}
}

func TestDiscoverAuthorizationMetadataSupportsPathIssuerAndMissingMetadata(t *testing.T) {
	var requested atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/openid-configuration/tenant" {
			requested.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer": server.URL + "/tenant", "authorization_endpoint": server.URL + "/authorize",
				"token_endpoint": server.URL + "/token", "code_challenge_methods_supported": []string{"S256"},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	metadataURL, _, err := DiscoverAuthorizationMetadata(context.Background(), "", server.URL+"/tenant")
	if err != nil {
		t.Fatal(err)
	}
	if metadataURL != server.URL+"/.well-known/openid-configuration/tenant" || requested.Load() != 1 {
		t.Fatalf("path issuer metadata URL = %q; requests=%d", metadataURL, requested.Load())
	}
	if _, _, err := DiscoverAuthorizationMetadata(context.Background(), server.URL+"/missing", server.URL); err == nil ||
		!strings.Contains(err.Error(), "returned no metadata") {
		t.Fatalf("missing configured metadata error = %v", err)
	}
}

func TestOAuthEndpointSecurityAndPKCEMetadata(t *testing.T) {
	for _, test := range []struct {
		raw  string
		want bool
	}{
		{"https://issuer.example/token", true},
		{"http://127.0.0.1:8080/token", true},
		{"http://[::1]:8080/token", true},
		{"http://issuer.example/token", false},
		{"https://user@issuer.example/token", false},
		{"https://:443/token", false},
	} {
		err := ValidateSecureURL(test.raw)
		if (err == nil) != test.want {
			t.Errorf("ValidateSecureURL(%q) error = %v, want valid=%v", test.raw, err, test.want)
		}
	}
	metadata := &transport.AuthServerMetadata{
		Issuer: "https://issuer.example", AuthorizationEndpoint: "https://issuer.example/authorize",
		TokenEndpoint: "https://issuer.example/token",
	}
	if err := ValidateAuthorizationMetadata(metadata); err == nil ||
		!strings.Contains(err.Error(), "S256") {
		t.Fatalf("metadata without S256 support error = %v", err)
	}
}

func TestOAuthHTTPClientAddsResource(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse token form: %v", err)
			}
			if got := r.Form.Get("resource"); got != server.URL+"/mcp" {
				t.Errorf("token resource = %q", got)
			}
			w.WriteHeader(http.StatusBadRequest)
		case "/register":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode registration: %v", err)
			}
			if got := body["resource"]; got != server.URL+"/mcp" {
				t.Errorf("registration resource = %v", got)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewOAuthHTTPClient(server.URL + "/mcp")
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"old"}}
	response, err := client.PostForm(server.URL+"/token", form)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	request, err := http.NewRequest(http.MethodPost, server.URL+"/register", strings.NewReader(`{"redirect_uris":["http://127.0.0.1:1234/oauth/callback"]}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err = client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
}

func TestOAuthHTTPClientPinsValidatedMetadata(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": server.URL, "authorization_endpoint": server.URL + "/changed-authorize",
			"token_endpoint": server.URL + "/token", "code_challenge_methods_supported": []string{"S256"},
		})
	}))
	defer server.Close()
	expected := &transport.AuthServerMetadata{
		Issuer: server.URL, AuthorizationEndpoint: server.URL + "/authorize",
		TokenEndpoint: server.URL + "/token", CodeChallengeMethodsSupported: []string{"S256"},
	}
	client := NewValidatedOAuthHTTPClient(server.URL+"/mcp", server.URL+"/.well-known/oauth-authorization-server", expected)
	response, err := client.Get(server.URL + "/.well-known/oauth-authorization-server")
	if err == nil {
		_ = response.Body.Close()
		t.Fatal("mutated authorization metadata was accepted")
	}
}

func TestOAuthHTTPClientFollowsSameOriginMetadataRedirectAndPinsFinalResponse(t *testing.T) {
	var changed atomic.Bool
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metadata" {
			http.Redirect(w, r, "/actual", http.StatusFound)
			return
		}
		endpoint := server.URL + "/authorize"
		if changed.Load() {
			endpoint += "-changed"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": server.URL, "authorization_endpoint": endpoint,
			"token_endpoint": server.URL + "/token", "code_challenge_methods_supported": []string{"S256"},
		})
	}))
	defer server.Close()
	metadataURL, metadata, err := DiscoverAuthorizationMetadata(context.Background(), server.URL+"/metadata", server.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := NewValidatedOAuthHTTPClient(server.URL+"/mcp", metadataURL, metadata)
	response, err := client.Get(metadataURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	changed.Store(true)
	response, err = client.Get(metadataURL)
	if err == nil {
		_ = response.Body.Close()
		t.Fatal("changed redirected metadata was accepted")
	}
}

func TestOAuthHTTPClientFollowsRefreshRedirect(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Location", server.URL+"/final")
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		if r.URL.Path != "/final" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"access_token":"new","token_type":"Bearer"}`)
	}))
	defer server.Close()

	client := NewOAuthHTTPClient(server.URL + "/mcp")
	response, err := client.PostForm(server.URL+"/token", url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {"old"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
}

func TestOAuthHTTPClientRejectsInvalidMetadata(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": "https://issuer.example", "authorization_endpoint": "https://issuer.example/auth",
			"token_endpoint": "https://issuer.example/token",
		})
	}))
	defer server.Close()
	client := NewOAuthHTTPClient(server.URL + "/mcp")
	_, err := client.Get(server.URL + "/.well-known/oauth-authorization-server")
	if err == nil || !strings.Contains(err.Error(), "S256") {
		t.Fatalf("metadata validation error = %v", err)
	}
}

func TestFixAuthorizationURLQueryPreservesExistingParameters(t *testing.T) {
	endpoint := "https://issuer.example/authorize?tenant=example"
	generated := endpoint + "?response_type=code&state=state&code_challenge=challenge"
	fixed, err := FixAuthorizationURLQuery(endpoint, generated, "https://resource.example/mcp")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(fixed)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	if query.Get("tenant") != "example" || query.Get("state") != "state" ||
		query.Get("code_challenge") != "challenge" || query.Get("resource") != "https://resource.example/mcp" {
		t.Fatalf("fixed authorization query = %#v", query)
	}
}

func TestOrigin(t *testing.T) {
	for raw, want := range map[string]string{
		"https://mcp.example.com/mcp?x=1": "https://mcp.example.com",
		"http://127.0.0.1:8080/a/b":       "http://127.0.0.1:8080",
		"https://mcp.example.com":         "https://mcp.example.com",
		"not a url":                       "not a url",
	} {
		if got := Origin(raw); got != want {
			t.Errorf("Origin(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestDiscoverAuthorizationMetadataSkipsLocationsRefusedByTheServer(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			// Some servers refuse an unknown well-known path instead of
			// answering 404.
			http.Error(w, "forbidden", http.StatusForbidden)
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer": server.URL, "authorization_endpoint": server.URL + "/authorize",
				"token_endpoint": server.URL + "/token", "code_challenge_methods_supported": []string{"S256"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	metadataURL, metadata, err := DiscoverAuthorizationMetadata(context.Background(), "", server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if metadataURL != server.URL+"/.well-known/openid-configuration" || metadata.Issuer != server.URL {
		t.Fatalf("metadata URL = %q, issuer = %q", metadataURL, metadata.Issuer)
	}
}

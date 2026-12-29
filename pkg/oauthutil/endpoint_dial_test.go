package oauthutil

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const publicResource = "https://mcp.example.com/mcp"

// Hosts that one parser reads as an address and another as a name must
// never be classified by guesswork.
func TestEndpointPolicyHasNoParserDifferential(t *testing.T) {
	refused := []string{
		"https://127.1/token",                 // short form: inet_aton reads 127.0.0.1
		"https://2130706433/token",            // one number
		"https://0x7f.0.0.1/token",            // hexadecimal
		"https://0x7f000001/token",            //
		"https://010.0.0.1/token",             // leading zero: octal to inet_aton
		"https://10.0.0.5./token",             // trailing dot
		"https://localhost./token",            //
		"https://[::ffff:127.0.0.1]/token",    // IPv4-mapped loopback
		"https://[::ffff:10.0.0.1]/token",     // IPv4-mapped private
		"https://[::ffff:a9fe:a9fe]/token",    // IPv4-mapped 169.254.169.254
		"https://[fe80::1%25eth0]/token",      // zone
		"https://[64:ff9b::a00:1]/token",      // NAT64 of 10.0.0.1
		"https://[64:ff9b::7f00:1]/token",     // NAT64 of 127.0.0.1
		"https://0.1.2.3/token",               // "this network"
		"https://255.255.255.255/token",       // broadcast
		"https://example.com.123/token",       // last label numeric
		"https://Admin.LOCALHOST./token",      //
		"https://[::ffff:100.64.0.1]/token",   // mapped CGNAT
		"https://[0:0:0:0:0:0:0:1]/token",     // long form of ::1
		"https://[::ffff:7f00:1]/token",       // hex form of the mapped loopback
		"https://[fd00::1%25en0]/token",       // unique local with a zone
		"https://[::]/token",                  // unspecified
		"https://224.0.0.1/token",             // multicast
		"https://192.168.1.1:8443/token",      //
		"https://169.254.169.254./latest",     //
		"https://0x7f.1/token",                //
		"https://0X7F.0.0.1/token",            //
		"https://1.2.3.04/token",              //
		"https://[::ffff:0.0.0.0]/token",      // mapped unspecified
		"https://0.0.0.0:8080/token",          // this machine
		"https://[64:ff9b:1::a00:1]/token",    // local-use NAT64
		"https://[2002:7f00:1::]/token",       // 6to4 of 127.0.0.1
		"https://[2002:a00:1::1]/token",       // 6to4 of 10.0.0.1
		"https://[::10.0.0.1]/token",          // IPv4-compatible
		"https://[::127.0.0.1]/token",         //
		"https://[fec0::1]/token",             // site-local
		"https://[64:ff9b::]/token",           // NAT64 of 0.0.0.0
		"https://\u0430uth.example.com/token", // Cyrillic a: IDNA would map it
		"https://ex\uff41mple.com/token",      // fullwidth a
		"https://127.0.0.\uff11/token",        // fullwidth digit
	}
	for _, raw := range refused {
		if err := ValidateEndpointURL(publicResource, raw); err == nil {
			t.Errorf("ValidateEndpointURL(public, %q) accepted", raw)
		}
	}
	accepted := []string{
		"https://auth.example.com/token",
		"https://auth.example.com./token",
		"https://8.8.8.8/token",
		"https://[2001:4860:4860::8888]/token",
		"https://x0x7f.example/token",
		"https://1e100.net/token",
		"https://xn--80a.example.com/token",
		"https://[2002:808:808::1]/token",
		"https://[64:ff9b::808:808]/token",
	}
	for _, raw := range accepted {
		if err := ValidateEndpointURL(publicResource, raw); err != nil {
			t.Errorf("ValidateEndpointURL(public, %q) = %v", raw, err)
		}
	}
	// An ambiguous numeric host is refused whatever the resource, and is
	// never taken for loopback.
	for _, raw := range []string{"http://127.1/x", "https://0x7f.0.0.1/x", "https://2130706433/x"} {
		if err := ValidateSecureURL(raw); err == nil {
			t.Errorf("ValidateSecureURL(%q) accepted", raw)
		}
	}
	if !IsLoopbackHost("::ffff:127.0.0.1") || !IsLoopbackHost("127.0.0.1.") || IsLoopbackHost("127.1") {
		t.Error("IsLoopbackHost: mapped and dotted loopback are loopback, 127.1 is not a canonical address")
	}
}

// The connect-time half: the address a name resolved to.
func TestCheckDialAddress(t *testing.T) {
	cases := []struct {
		resource, address string
		ok                bool
	}{
		{publicResource, "93.184.216.34:443", true},
		{publicResource, "[2606:2800:220:1::1]:443", true},
		{publicResource, "127.0.0.1:443", false},
		{publicResource, "[::1]:443", false},
		{publicResource, "[::ffff:127.0.0.1]:443", false},
		{publicResource, "10.1.2.3:443", false},
		{publicResource, "169.254.169.254:80", false},
		{publicResource, "[fe80::1%en0]:443", false},
		{publicResource, "[fd12::1]:443", false},
		{publicResource, "100.64.0.9:443", false},
		{publicResource, "0.0.0.0:443", false},
		{publicResource, "[::]:443", false},
		{publicResource, "[::ffff:0.0.0.0]:443", false},
		{publicResource, "[64:ff9b::7f00:1]:443", false},
		{publicResource, "[64:ff9b:1::1]:443", false},
		{publicResource, "[2002:c0a8:101::1]:443", false},
		{publicResource, "[::192.168.1.1]:443", false},
		{publicResource, "[fec0::1]:443", false},
		{publicResource, "[2002:808:808::1]:443", true},
		{"https://10.0.0.2/mcp", "0.0.0.0:443", false},
		{"https://10.0.0.2/mcp", "[::]:443", false},
		{"https://10.0.0.2/mcp", "[2002:7f00:1::]:443", false},
		{"https://10.0.0.2/mcp", "[fec0::1]:443", true},
		{publicResource, "not-an-address", false},
		{publicResource, "name.example:443", false},
		{"https://10.0.0.2/mcp", "10.0.0.5:443", true},
		{"https://10.0.0.2/mcp", "127.0.0.1:443", false},
		{"http://127.0.0.1:3000/mcp", "127.0.0.1:8080", true},
		{"http://localhost:3000/mcp", "10.0.0.5:443", true},
		{"", "127.0.0.1:8080", true},
	}
	for _, tc := range cases {
		p := EndpointPolicy{ResourceURL: tc.resource}
		// The Control function is what the dialer calls.
		if err := p.dialControl("tcp", tc.address, nil); (err == nil) != tc.ok {
			t.Errorf("resource %q, address %q: err = %v, want ok=%v", tc.resource, tc.address, err, tc.ok)
		}
	}
}

// A name that passes the URL check but resolves to this machine is refused
// when the connection is made, and nothing is sent. The test server stands
// for such a name: guardTransport does not look at the URL itself.
func TestGuardTransportChecksTheResolvedAddress(t *testing.T) {
	hits := 0
	local := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer local.Close()

	get := func(p EndpointPolicy) error {
		client := &http.Client{Transport: guardTransport(http.DefaultTransport, p)}
		resp, err := client.Get(local.URL + "/token")
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	err := get(EndpointPolicy{ResourceURL: publicResource})
	if err == nil || !strings.Contains(err.Error(), "resolves to this machine") {
		t.Fatalf("err = %v, want the connection refused by the policy", err)
	}
	if hits != 0 {
		t.Fatalf("the local service received %d request(s)", hits)
	}
	// What the operator configured is connected to.
	if err := get(EndpointPolicy{ResourceURL: publicResource, TrustedOrigins: []string{local.URL + "/meta"}}); err != nil {
		t.Fatalf("configured origin: %v", err)
	}
	// So is anything for a resource on this machine.
	if err := get(EndpointPolicy{ResourceURL: local.URL + "/mcp"}); err != nil {
		t.Fatalf("local resource: %v", err)
	}
	if hits != 2 {
		t.Fatalf("hits = %d, want 2", hits)
	}
}

// The resource's own host is not guarded; another host is.
func TestGuardsDial(t *testing.T) {
	p := EndpointPolicy{ResourceURL: "https://mcp.corp.example/mcp", TrustedOrigins: []string{"https://sso.corp.example"}}
	for raw, want := range map[string]bool{
		"https://mcp.corp.example/token":      false,
		"https://MCP.corp.example:443/meta":   false,
		"https://mcp.corp.example:8443/meta":  true,
		"http://mcp.corp.example/meta":        true,
		"https://sso.corp.example/token":      false,
		"https://sso.corp.example:8443/token": true,
		"https://auth.other.example/token":    true,
	} {
		req, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.guardsDial(req.URL); got != want {
			t.Errorf("guardsDial(%q) = %v, want %v", raw, got, want)
		}
	}
}

// The metadata URL handed to the OAuth client may be a discovered or a
// saved value: it is trusted only when the operator configured it.
func TestOAuthHTTPClientDoesNotTrustTheMetadataURLImplicitly(t *testing.T) {
	hits := 0
	local := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer local.Close()
	metadataURL := local.URL + "/.well-known/oauth-authorization-server"

	resp, err := NewOAuthHTTPClientForMetadata(publicResource, metadataURL).Get(local.URL + "/token")
	if err == nil {
		resp.Body.Close()
		t.Fatal("a saved loopback metadata URL made its origin trusted")
	}
	if hits != 0 {
		t.Fatalf("the local service received %d request(s)", hits)
	}
	if err := ValidateEndpointURL(publicResource, metadataURL); err == nil {
		t.Fatal("a stale saved metadata URL on loopback passes the policy of a public resource")
	}
	resp, err = NewOAuthHTTPClientForMetadata(publicResource, metadataURL, metadataURL).Get(local.URL + "/token")
	if err != nil {
		t.Fatalf("operator-configured metadata URL: %v", err)
	}
	resp.Body.Close()
	if hits != 1 {
		t.Fatalf("hits = %d, want 1", hits)
	}
}

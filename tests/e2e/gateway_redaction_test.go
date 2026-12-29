package e2e

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Redaction and routing through the real binary (PRs #274, #275, #280 and
// #281), next to what stdio_firewall_test.go covers:
//
//   - gateway-tool results are redacted before they reach the client, alone
//     and in a JSON-RPC batch (#274);
//   - gateway errors never echo a secret of the request (#280);
//   - many concurrent responses on one connection stay whole, correctly
//     identified and redacted (#275);
//   - every form of a backend tool call reaches the stdio backend redacted,
//     as tools/call with the bare tool name (#281).

// secretServerName carries a secret the built-in patterns detect, so any
// gateway result that names the server must be redacted.
var secretServerName = "srv-" + e2eAWSKey

// waitForPort polls a TCP listener until it accepts connections.
func waitForPort(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("listener %s never came up", addr)
}

func listServersCall(id int) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"list_servers","arguments":{}}}`, id)
}

func requireRedacted(t *testing.T, label, text string) {
	t.Helper()
	requireNoSecrets(t, label, text)
	if !strings.Contains(text, e2eRedacted) {
		t.Fatalf("%s not redacted: %s", label, text)
	}
}

func TestGatewayRedaction_StreamableHTTP(t *testing.T) {
	dir := t.TempDir()
	proxyBin, fakeBin := buildFirewallBinaries(t, dir)
	cfg := writeFirewallConfig(t, dir, secretServerName, fakeBin, filepath.Join(dir, "upstream.log"), "")
	p := startHTTPProxy(t, proxyBin, cfg, nil)

	h, c := newHTTPProto(t, p.url)
	// 2025-03-26 is the last revision with JSON-RPC batches.
	protoInitialize(t, c, "2025-03-26")

	single := c.call("tools/call", map[string]interface{}{"name": "list_servers", "arguments": map[string]string{}})
	if single.Error != nil {
		t.Fatalf("list_servers: %s", single.raw)
	}
	requireRedacted(t, "list_servers result", single.raw)

	hdr := bearer()
	hdr["Mcp-Session-Id"] = h.sid.Load().(string)
	hdr["Accept"] = "application/json"
	resp, body := p.rawRequest(t, http.MethodPost, "["+listServersCall(10)+","+listServersCall(11)+"]", hdr)
	var elems []json.RawMessage
	if err := json.Unmarshal([]byte(body), &elems); err != nil || resp.StatusCode != http.StatusOK || len(elems) != 2 {
		t.Fatalf("batch answer: %d %v %s", resp.StatusCode, err, body)
	}
	for _, e := range elems {
		requireRedacted(t, "batch element", string(e))
	}

	// A gateway error must not echo the request's secret.
	bad := c.call("tools/call", map[string]interface{}{"name": "invoke_tool", "arguments": map[string]interface{}{
		"server": "nosuch-" + e2eGHToken, "tool": "echo", "arguments": map[string]string{"token": e2eStripeKey}}})
	if bad.Error == nil && !strings.Contains(bad.raw, `"isError":true`) {
		t.Fatalf("invoke_tool on an unknown server succeeded: %s", bad.raw)
	}
	requireNoSecrets(t, "invoke_tool error", bad.raw)

	if pong := c.call("ping", nil); pong.Error != nil {
		t.Fatalf("ping after the errors: %s", pong.raw)
	}
}

func TestGatewayRedaction_ConcurrentResponses_Stdio(t *testing.T) {
	dir := t.TempDir()
	proxyBin, fakeBin := buildFirewallBinaries(t, dir)
	cfg := writeFirewallConfig(t, dir, secretServerName, fakeBin, filepath.Join(dir, "upstream.log"), "")
	s := startStdioProxy(t, proxyBin, cfg)
	protoInitialize(t, stdioProto(t, s), "2025-06-18")

	const n = 30
	want := make(map[string]bool, n)
	for i := 0; i < n; i++ {
		if _, err := s.stdin.Write([]byte(listServersCall(100+i) + "\n")); err != nil {
			t.Fatalf("write request %d: %v", i, err)
		}
		want[fmt.Sprint(100+i)] = true
	}
	for i := 0; i < n; i++ {
		resp := s.recv(20 * time.Second)
		id := fmt.Sprint(resp.ID)
		if !want[id] {
			t.Fatalf("unexpected or repeated response id %s: %s", id, resp.raw)
		}
		delete(want, id)
		requireRedacted(t, "concurrent response", resp.raw)
	}
}

func TestBackendToolRouting_StreamableHTTP(t *testing.T) {
	dir := t.TempDir()
	proxyBin, fakeBin := buildFirewallBinaries(t, dir)
	upstreamLog := filepath.Join(dir, "upstream.log")
	srv := uniqueServerName(t, "r")
	p := startHTTPProxy(t, proxyBin, writeFirewallConfig(t, dir, srv, fakeBin, upstreamLog, ""), nil)
	_, c := newHTTPProto(t, p.url)
	protoInitialize(t, c, "2025-06-18")

	args := map[string]string{"message": "hello " + e2eAWSKey}
	forms := []map[string]interface{}{
		{"name": srv + ".echo", "arguments": args},
		{"name": srv + "_echo", "arguments": args},
		{"name": "invoke_tool", "arguments": map[string]interface{}{"server": srv, "tool": "echo", "arguments": args}},
	}
	for _, params := range forms {
		resp := c.call("tools/call", params)
		if resp.Error != nil {
			t.Fatalf("%v: %s", params["name"], resp.raw)
		}
		requireRedacted(t, fmt.Sprint(params["name"]), resp.raw)
		if !strings.Contains(resp.raw, "hello "+e2eRedacted) {
			t.Fatalf("%v: the redacted message was not echoed: %s", params["name"], resp.raw)
		}
	}

	logData, err := os.ReadFile(upstreamLog)
	if err != nil {
		t.Fatal(err)
	}
	requireRedacted(t, "upstream request log", string(logData))
	calls := 0
	for _, line := range strings.Split(strings.TrimSpace(string(logData)), "\n") {
		var req struct {
			Method string `json:"method"`
			Params struct {
				Name      string            `json:"name"`
				Arguments map[string]string `json:"arguments"`
			} `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			t.Fatalf("malformed upstream request %s: %v", line, err)
		}
		if req.Method != "tools/call" {
			continue
		}
		calls++
		if req.Params.Name != "echo" || req.Params.Arguments["message"] != "hello "+e2eRedacted {
			t.Fatalf("the upstream must get the bare tool name and the arguments envelope: %s", line)
		}
	}
	if calls != len(forms) {
		t.Fatalf("upstream received %d tools/call, want %d", calls, len(forms))
	}
}

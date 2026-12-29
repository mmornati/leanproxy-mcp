package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	lperrors "github.com/mmornati/leanproxy-mcp/pkg/errors"
	"github.com/mmornati/leanproxy-mcp/pkg/pool"
)

// The tool name on spans and metrics is a name this proxy knows, never
// whatever a client put in its request: made-up names all count as
// "unknown" instead of each becoming a time series.
func TestTelemetryToolNameIsBoundedToKnownTools(t *testing.T) {
	exp := withInMemoryTracer(t)
	p := newLifecyclePool("github")
	p.setTools("github", "get_file_contents")
	h := NewHandler(p, nil)
	h.Use(TelemetryMiddleware())
	require.NoError(t, h.RefreshServerTools(context.Background(), "github"))

	invoke := func(tool string) {
		args, _ := json.Marshal(map[string]interface{}{"server": "github", "tool": tool, "arguments": map[string]interface{}{}})
		params, _ := json.Marshal(ToolsCallParams{Name: "invoke_tool", Arguments: args})
		_, err := h.HandleRequest(context.Background(), &Request{JSONRPC: JSONRPCVersion, Method: MethodToolsCall, Params: params, ID: float64(1)})
		require.NoError(t, err)
	}
	plain := func(name string) {
		params, _ := json.Marshal(ToolsCallParams{Name: name})
		_, err := h.HandleRequest(context.Background(), &Request{JSONRPC: JSONRPCVersion, Method: MethodToolsCall, Params: params, ID: float64(1)})
		require.NoError(t, err)
	}
	invoke("get_file_contents")
	invoke("made_up_tool_1")
	invoke("made_up_tool_2")
	plain("no_such_tool_at_all")
	plain("search_tools")

	names := map[string]int{}
	for _, s := range exp.GetSpans() {
		if s.SpanKind.String() != "server" {
			continue
		}
		for _, a := range s.Attributes {
			if string(a.Key) == "mcp.tool.name" {
				names[a.Value.AsString()]++
				assert.Equal(t, MethodToolsCall+" "+a.Value.AsString(), s.Name)
			}
		}
	}
	assert.Equal(t, map[string]int{"get_file_contents": 1, unknownToolLabel: 3, "search_tools": 1}, names)
}

// The dedup index of a session forgets the results the store no longer
// holds, and never exceeds its cap.
func TestGovernorDedupIndexIsPruned(t *testing.T) {
	g := NewGovernor(dedupCfg())
	t.Cleanup(g.Close)
	own := new(int)
	size := func() int {
		g.dedupMu.Lock()
		defer g.dedupMu.Unlock()
		return len(g.dedupIdx[own])
	}
	hash := func(i int) (h [32]byte) {
		h[0], h[1], h[2] = byte(i), byte(i>>8), byte(i>>16)
		return h
	}
	now := time.Now()
	expired := now.Add(-g.store.TTL() - time.Minute)

	// Results stored longer ago than the TTL are gone from the store.
	for i := 0; i < 1000; i++ {
		g.dedupRemember(own, hash(i), dedupEntry{ID: "old", At: expired})
	}
	for i := 1000; i < 1000+dedupPruneEvery; i++ {
		g.dedupRemember(own, hash(i), dedupEntry{ID: "new", At: now})
	}
	assert.LessOrEqual(t, size(), 2*dedupPruneEvery, "expired entries must be pruned")
	_, ok := g.dedupLookup(own, hash(1000+dedupPruneEvery-1))
	assert.True(t, ok, "a live entry survives the pruning")

	// And whatever the TTL, the index is capped, the oldest going first.
	for i := 2000; i < 2000+2*dedupMaxEntries; i++ {
		g.dedupRemember(own, hash(i), dedupEntry{ID: "new", At: now.Add(time.Duration(i) * time.Millisecond)})
	}
	assert.LessOrEqual(t, size(), dedupMaxEntries+dedupPruneEvery)
	_, ok = g.dedupLookup(own, hash(2000+2*dedupMaxEntries-1))
	assert.True(t, ok, "the newest entry is kept")
	_, ok = g.dedupLookup(own, hash(2000))
	assert.False(t, ok, "the oldest entry went first")

	// An entry found to point at nothing is forgotten on the spot.
	g.dedupForget(own, hash(2000+2*dedupMaxEntries-1))
	_, ok = g.dedupLookup(own, hash(2000+2*dedupMaxEntries-1))
	assert.False(t, ok)
}

// An upstream error message goes to the log redacted and cut to a bounded
// length: it is the server's own text and can quote the call's arguments.
func TestInvokeToolUpstreamErrorIsLoggedRedactedAndBounded(t *testing.T) {
	secret := "ghp_" + strings.Repeat("a1B2", 9)
	mp := newMockPool()
	mp.servers["fs"] = string(pool.StateIdle)
	mp.sendRequestFunc = func(_ context.Context, _, method string, _ json.RawMessage, _ time.Duration) (*pool.Response, error) {
		if method == MethodToolsCall {
			return &pool.Response{Error: &lperrors.JSONRPCError{Code: -32000, Message: "auth failed for token " + secret + " " + strings.Repeat("x", 20000)}}, nil
		}
		return &pool.Response{Result: json.RawMessage(`{"tools":[]}`)}, nil
	}
	var buf bytes.Buffer
	var mu sync.Mutex
	h := NewHandler(mp, slog.New(slog.NewTextHandler(&lockedWriter{w: &buf, mu: &mu}, nil)))

	args, _ := json.Marshal(map[string]interface{}{"server": "fs", "tool": "read", "arguments": map[string]interface{}{}})
	params, _ := json.Marshal(ToolsCallParams{Name: "invoke_tool", Arguments: args})
	resp, err := h.HandleRequest(context.Background(), &Request{JSONRPC: JSONRPCVersion, Method: MethodToolsCall, Params: params, ID: float64(1)})
	require.NoError(t, err)
	require.NotNil(t, resp)

	mu.Lock()
	logged := buf.String()
	mu.Unlock()
	require.Contains(t, logged, "invoke_tool: upstream error")
	assert.NotContains(t, logged, secret, "the upstream's message reached the log unredacted")
	for _, line := range strings.Split(logged, "\n") {
		if strings.Contains(line, "invoke_tool: upstream error") {
			assert.Less(t, len(line), 2000, "the logged message is not bounded")
		}
	}
}

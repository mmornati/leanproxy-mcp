package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mmornati/leanproxy-mcp/pkg/mcp/governor"
	"github.com/mmornati/leanproxy-mcp/pkg/mcp/responsecache"
	"github.com/mmornati/leanproxy-mcp/pkg/policy"
)

func fullPipeline(t *testing.T) (*Handler, Pipeline) {
	t.Helper()
	p := newLifecyclePool("github")
	p.setTools("github", "get_file")
	h := NewHandler(p, nil)
	gov := NewGovernor(&governor.Config{Enabled: true})
	t.Cleanup(gov.Close)
	return h, Pipeline{
		CallLog:  NewCallLog(0),
		Governor: gov,
		Pins:     NewToolPins(nil),
		Policy:   NewPolicy(policy.MustCompile(nil)),
		Cache:    NewResponseCache(&responsecache.Config{}),
		Firewall: NewFirewall(nil, nil),
	}
}

// TestPipelineOrder pins the order of the stages. Each constraint is
// explained in Pipeline.stages: do not reorder this list to make a change
// pass without checking them.
func TestPipelineOrder(t *testing.T) {
	h, p := fullPipeline(t)
	stages := p.stages(h)
	names := make([]string, 0, len(stages))
	for _, s := range stages {
		names = append(names, s.name)
	}
	assert.Equal(t, []string{
		"exposure", "call_log", "telemetry", "governor", "tool_pinning",
		"policy", "cache", "redact_response", "redact_request", "injection",
	}, names)
	assert.Len(t, p.Middlewares(h), len(names))
}

// The stages a request really crosses, read from the nesting of their
// spans: the names above are attached to the right middlewares and the
// upstream call is innermost.
func TestPipelineOrder_AsRun(t *testing.T) {
	exp := withInMemoryTracer(t)
	h, p := fullPipeline(t)
	h.Use(p.Middlewares(h)...)
	require.NoError(t, h.RefreshServerTools(context.Background(), "github"))
	exp.Reset()

	resp, err := h.HandleRequest(context.Background(), toolsCall("github.get_file", `{}`))
	require.NoError(t, err)
	require.Nil(t, resp.Error)

	parents := map[string]string{} // span name -> parent span name
	ids := map[string]string{}
	for _, s := range exp.GetSpans() {
		ids[s.SpanContext.SpanID().String()] = s.Name
	}
	child := map[string]string{}
	for _, s := range exp.GetSpans() {
		parents[s.Name] = ids[s.Parent.SpanID().String()]
		child[parents[s.Name]] = s.Name
	}
	order := make([]string, 0, len(child))
	for name := child[""]; name != ""; name = child[name] {
		order = append(order, strings.TrimPrefix(name, "mcp.middleware."))
	}
	require.Len(t, order, 9, "%v", order)
	assert.Equal(t, []string{
		"governor", "tool_pinning", "policy", "cache",
		"redact_response", "redact_request", "injection",
	}, order[1:8], "between the SERVER span and the upstream CLIENT span")

	// Call log: outermost but one, it recorded the call.
	calls := p.CallLog.Recent(10, "")
	require.Len(t, calls, 1)
	assert.Equal(t, "get_file", calls[0].Tool)
}

// A stage that is off is left out; the others keep their order.
func TestPipelineOrder_OptionalStages(t *testing.T) {
	h, _ := fullPipeline(t)
	stages := Pipeline{Firewall: NewFirewall(nil, nil)}.stages(h)
	names := make([]string, 0, len(stages))
	for _, s := range stages {
		names = append(names, s.name)
	}
	assert.Equal(t, []string{"exposure", "call_log", "telemetry", "redact_response", "redact_request", "injection"}, names)
}

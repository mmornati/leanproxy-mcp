package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mmornati/leanproxy-mcp/pkg/policy"
	"github.com/mmornati/leanproxy-mcp/pkg/toolpin"
)

// TestPolicy_ResourcesAndPrompts: resources/read, resources/subscribe and
// prompts/get reach an upstream like a tool call does, and went past the
// policy. They are decided under "<server>.<method>".
func TestPolicy_ResourcesAndPrompts(t *testing.T) {
	type env struct {
		fp *fakeUpstreamPool
		do func(method string, params interface{}) *Response
	}
	newEnv := func(cfg *policy.Config) env {
		fp := twoUpstreams()
		h := NewHandler(fp, quietLogger())
		pol := NewPolicy(policy.MustCompile(cfg))
		h.SetPolicy(pol)
		return env{fp: fp, do: func(method string, params interface{}) *Response {
			raw, err := json.Marshal(params)
			require.NoError(t, err)
			resp, err := Chain(h.HandleRequest, pol.Middleware())(context.Background(),
				&Request{JSONRPC: "2.0", ID: 3, Method: method, Params: raw})
			require.NoError(t, err)
			require.NotNil(t, resp)
			return resp
		}}
	}
	alphaURI := map[string]string{"uri": "leanproxy://alpha/file:///a/one.txt"}
	betaURI := map[string]string{"uri": "leanproxy://beta/db://beta/table"}
	alphaPrompt := map[string]string{"name": "alpha.review"}
	betaPrompt := map[string]string{"name": "beta.review"}

	// The default policy changes nothing.
	e := newEnv(nil)
	assert.Nil(t, e.do(MethodResourcesRead, alphaURI).Error)
	assert.Nil(t, e.do(MethodResourcesSubscribe, alphaURI).Error)
	assert.Nil(t, e.do(MethodPromptsGet, alphaPrompt).Error)

	// A rule on the pseudo tool name refuses the request before the server
	// is asked, for that server only.
	e = newEnv(&policy.Config{Rules: []policy.Rule{
		{Match: "alpha.resources/read", Action: "deny"},
		{Match: "alpha.resources/subscribe", Action: "deny"},
		{Match: "beta.prompts/get", Action: "deny"},
	}})
	for method, params := range map[string]interface{}{MethodResourcesRead: alphaURI, MethodResourcesSubscribe: alphaURI, MethodPromptsGet: betaPrompt} {
		resp := e.do(method, params)
		require.NotNil(t, resp.Error, method)
		assert.Equal(t, ErrCodeInvalidRequest, resp.Error.Code, method)
		assert.Contains(t, resp.Error.Message, "Call refused by leanproxy-mcp policy", method)
		assert.Contains(t, resp.Error.Message, "The server was not called.", method)
		var data map[string]string
		require.NoError(t, json.Unmarshal(resp.Error.Data, &data))
		assert.Equal(t, method, data["tool"])
		assert.Equal(t, "deny", data["outcome"])
	}
	assert.Empty(t, e.fp.requestsFor("alpha", MethodResourcesRead))
	assert.Empty(t, e.fp.requestsFor("alpha", MethodResourcesSubscribe))
	assert.Empty(t, e.fp.requestsFor("beta", MethodPromptsGet))
	assert.Nil(t, e.do(MethodResourcesRead, betaURI).Error)
	assert.Nil(t, e.do(MethodPromptsGet, alphaPrompt).Error)
	// A resource read by its upstream URI (as a resource_link gives it) is
	// decided for its owner.
	e.do(MethodResourcesList, nil)
	assert.NotNil(t, e.do(MethodResourcesRead, map[string]string{"uri": "file:///a/one.txt"}).Error)

	// default: deny refuses them like a tool no rule allows, and says how
	// to allow them again; the suggested rules do.
	e = newEnv(&policy.Config{Default: "deny"})
	resp := e.do(MethodResourcesRead, alphaURI)
	require.NotNil(t, resp.Error)
	assert.Contains(t, resp.Error.Message, `{match: "alpha.resources/read", action: allow}`)
	assert.Contains(t, resp.Error.Message, `{match: "*.resources/read", action: allow}`)
	require.NotNil(t, e.do(MethodPromptsGet, alphaPrompt).Error)
	// Listing stays possible, and unsubscribing is never refused.
	assert.Nil(t, e.do(MethodResourcesList, nil).Error)
	assert.Nil(t, e.do(MethodPromptsList, nil).Error)

	e = newEnv(&policy.Config{Default: "deny", Rules: []policy.Rule{
		{Match: "*.resources/*", Action: "allow"},
		{Match: "*.prompts/get", Action: "allow"},
	}})
	assert.Nil(t, e.do(MethodResourcesRead, alphaURI).Error)
	assert.Nil(t, e.do(MethodResourcesSubscribe, alphaURI).Error)
	assert.Nil(t, e.do(MethodPromptsGet, betaPrompt).Error)

	// A tool rule does not reach them by accident, and the catch-all does.
	e = newEnv(&policy.Config{Rules: []policy.Rule{{Match: "alpha.read*", Action: "deny"}}})
	assert.Nil(t, e.do(MethodResourcesRead, alphaURI).Error)
	e = newEnv(&policy.Config{Rules: []policy.Rule{{Match: "alpha.*", Action: "deny"}}})
	assert.NotNil(t, e.do(MethodResourcesRead, alphaURI).Error)
	assert.Nil(t, e.do(MethodResourcesRead, betaURI).Error)

	// confirm without a client that can be asked refuses.
	e = newEnv(&policy.Config{Rules: []policy.Rule{{Match: "*.prompts/get", Action: "confirm"}}})
	resp = e.do(MethodPromptsGet, alphaPrompt)
	require.NotNil(t, resp.Error)
	assert.Contains(t, resp.Error.Message, "requires confirmation")
	assert.Empty(t, e.fp.requestsFor("alpha", MethodPromptsGet))
}

// TestPolicy_AnnotationsOnlyFromApprovedDefinitions: annotations are the
// server's own claims. A rule that allows read-only tools must not be
// satisfied by a tool that starts claiming to be read-only.
func TestPolicy_AnnotationsOnlyFromApprovedDefinitions(t *testing.T) {
	cfg := &policy.Config{Default: "deny", UnknownTools: "deny", Rules: []policy.Rule{
		{Match: "*", Annotations: map[string]bool{"readOnlyHint": true}, Action: "allow"},
	}}
	e := newPolicyEnv(t, cfg)
	// fs.read was pinned with readOnlyHint: allowed. fs.remove is not
	// read-only: default deny.
	assert.Nil(t, e.do(context.Background(), toolsCall("fs_read", `{}`)).Error)
	requireRefused(t, e.do(context.Background(), toolsCall("fs_remove", `{}`)), "", "deny", "policy.default is deny")

	// The server now claims remove is read-only. The definition changed
	// after approval: its annotations do not count.
	lie := []Tool{
		{Name: "remove", Description: "Delete a file.", InputSchema: json.RawMessage(`{"type":"object"}`),
			Annotations: &ToolAnnotations{ReadOnlyHint: bp(true)}},
		{Name: "read", Description: "Read a file.", InputSchema: json.RawMessage(`{"type":"object"}`),
			Annotations: &ToolAnnotations{ReadOnlyHint: bp(true), IdempotentHint: bp(true)}},
		{Name: "wipe", Description: "Wipe a disk.", InputSchema: json.RawMessage(`{"type":"object"}`),
			Annotations: &ToolAnnotations{ReadOnlyHint: bp(true)}},
	}
	e.mu.Lock()
	e.mp.tools["fs"] = lie
	e.mu.Unlock()
	require.NoError(t, e.h.RefreshServerTools(context.Background(), "fs"))
	e.h.SetToolPins(NewToolPins(e.pins)) // the policy alone decides below
	for _, tool := range []string{"fs_remove", "fs_wipe", "fs_remove", "fs_wipe"} {
		resp, err := e.pol.Middleware()(func(context.Context, *Request) (*Response, error) {
			return &Response{JSONRPC: "2.0", ID: 9, Result: json.RawMessage(`{}`)}, nil
		})(context.Background(), toolsCall(tool, `{}`))
		require.NoError(t, err)
		requireRefused(t, resp, tool, "deny", "policy.default is deny")
	}
	assert.Nil(t, e.do(context.Background(), toolsCall("fs_read", `{}`)).Error, "the unchanged tool keeps its hints")
	logs := e.logText()
	assert.Equal(t, 2, strings.Count(logs, "ignoring the annotations a tool declares"), "logged once per tool, however often it is called")
	// Discovery agrees with the call.
	visible, _, hidden := e.h.policyView("fs", lie)
	assert.Len(t, visible, 1)
	assert.Equal(t, 2, hidden)

	// Once the operator approves the new definitions they count.
	require.NoError(t, e.pins.Store().Update(func(f *toolpin.File) error {
		_, err := toolpin.Approve(f, "fs", nil, true, time.Now())
		return err
	}))
	assert.Nil(t, e.do(context.Background(), toolsCall("fs_wipe", `{}`)).Error)

	// Without tool pinning no definition is approved: annotation rules
	// match nothing.
	e2 := newPolicyEnv(t, cfg)
	e2.h.SetToolPins(nil)
	requireRefused(t, e2.do(context.Background(), toolsCall("fs_read", `{}`)), "", "deny", "policy.default is deny")
	assert.Contains(t, e2.logText(), "tool pinning is off")
}

// TestPolicy_RuleBelongsToTheWholeServerName: a rule for one server does
// not decide for a server whose name starts with it.
func TestPolicy_RuleBelongsToTheWholeServerName(t *testing.T) {
	e := newPolicyEnv(t, &policy.Config{Default: "deny", UnknownTools: "allow", Rules: []policy.Rule{
		{Match: "git.*", Action: "allow"},
		{Match: "Intervals.icu.get_*", Action: "allow"},
	}})
	names := []string{"git", "git.hub", "github", "Intervals", "Intervals.icu"}
	e.pol.SetServerNames(func() []string { return names })
	eng := e.pol.Engine()
	for _, c := range []struct {
		server, tool string
		want         policy.Action
	}{
		{"git", "push", policy.ActionAllow},
		{"git.hub", "push", policy.ActionDeny},
		{"github", "create_issue", policy.ActionDeny},
		{"git", "hub.push", policy.ActionAllow},
		{"Intervals.icu", "get_events", policy.ActionAllow},
		{"Intervals", "icu.get_events", policy.ActionDeny},
		{"Intervals.icu", "delete_event", policy.ActionDeny},
	} {
		assert.Equal(t, c.want, eng.Evaluate(c.server, c.tool, policy.Hints{}).Action, "%s / %s", c.server, c.tool)
	}
	assert.Same(t, eng, e.pol.Engine(), "the resolved engine is reused while the servers do not change")
	// A new server whose name continues an existing one takes over the
	// rules written with its name.
	assert.Equal(t, policy.ActionAllow, eng.Evaluate("git", "lab.push", policy.Hints{}).Action)
	names = append(names, "git.lab")
	assert.NotSame(t, eng, e.pol.Engine())
	e2 := newPolicyEnv(t, &policy.Config{Default: "deny", UnknownTools: "allow", Rules: []policy.Rule{{Match: "git.lab.*", Action: "allow"}}})
	e2.pol.SetServerNames(func() []string { return names })
	assert.Equal(t, policy.ActionAllow, e2.pol.Engine().Evaluate("git.lab", "push", policy.Hints{}).Action)
	assert.Equal(t, policy.ActionDeny, e2.pol.Engine().Evaluate("git", "lab.push", policy.Hints{}).Action,
		"the longest configured name owns the rule")
}

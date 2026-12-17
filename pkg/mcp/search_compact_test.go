package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// verboseTool is a tool whose schema is as wordy as a real one (GitHub's
// list_issues is about 2,300 bytes): descriptions on every property, enums
// and nested items.
func verboseTool(name string) json.RawMessage {
	props := map[string]interface{}{
		"owner": map[string]interface{}{"type": "string", "description": "Repository owner (username or organization). " + strings.Repeat("Use the login, not the display name. ", 4)},
		"repo":  map[string]interface{}{"type": "string", "description": "Repository name. " + strings.Repeat("Without the owner prefix. ", 4)},
		"state": map[string]interface{}{"type": "string", "enum": []string{"OPEN", "CLOSED"}, "description": "Filter by state. " + strings.Repeat("Defaults to both when omitted. ", 4)},
		"labels": map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"},
			"description": "Filter by labels. " + strings.Repeat("Every label must match. ", 4)},
		"orderBy": map[string]interface{}{"type": "string", "enum": []string{"CREATED_AT", "UPDATED_AT", "COMMENTS"},
			"description": "Order by field. " + strings.Repeat("Requires direction as well. ", 4)},
		"perPage": map[string]interface{}{"type": "number", "minimum": 1, "maximum": 100, "description": "Results per page for pagination (min 1, max 100). " + strings.Repeat("Prefer small pages. ", 4)},
		"after":   map[string]interface{}{"type": "string", "description": "Cursor for pagination. " + strings.Repeat("Use the endCursor of the previous page. ", 4)},
	}
	tool, _ := json.Marshal(map[string]interface{}{
		"name":        name,
		"description": "List issues in a GitHub repository. " + strings.Repeat("For pagination, use the endCursor of the previous page. ", 3),
		"inputSchema": map[string]interface{}{"type": "object", "properties": props, "required": []string{"owner", "repo"}},
		"annotations": map[string]interface{}{"readOnlyHint": true, "title": "List issues"},
	})
	return tool
}

// TestSearchTools_DefaultIsCompact guards the cost of a search: a client
// puts the whole result in the model's context, as new text on every run.
// The default result must be a fraction of the full tool objects that
// detail=full still returns.
func TestSearchTools_DefaultIsCompact(t *testing.T) {
	tools := make([]json.RawMessage, 0, 8)
	for i := 0; i < 8; i++ {
		tools = append(tools, verboseTool(fmt.Sprintf("list_issues_%d", i)))
	}
	fp := newFakeUpstreamPool(map[string]*fakeUpstream{"github": {caps: `{"tools":{}}`, tools: tools}})
	h := NewHandler(fp, quietLogger())
	h.PopulateToolCache(context.Background())
	s, closeSession := h.OpenSession(nil)
	defer closeSession()
	initialize(t, h, s, "2025-06-18")

	search := func(detail string) []byte {
		args := map[string]string{"query": "list issues in a repository"}
		if detail != "" {
			args["detail"] = detail
		}
		resp := call(t, h, s, MethodToolsCall, map[string]interface{}{"name": "search_tools", "arguments": args})
		require.Nil(t, resp.Error)
		return resp.Result
	}

	summary, full := search(""), search("full")
	t.Logf("search_tools result for 5 hits: %d bytes by default, %d bytes with detail=full", len(summary), len(full))

	assert.NotContains(t, string(summary), "structuredContent")
	assert.NotContains(t, string(summary), "schema:")
	assert.Contains(t, string(full), "structuredContent")
	assert.Less(t, len(summary)*5, len(full), "the default result must be at most a fifth of the full one")
	assert.Less(t, len(summary), 5*450, "about one short line per hit")

	// The line alone is enough to call the tool: names, allowed values
	// and item types.
	var res ToolsCallResult
	require.NoError(t, json.Unmarshal(summary, &res))
	require.Len(t, res.Content, 1)
	line := strings.SplitN(res.Content[0].Text, "\n", 2)[0]
	assert.Contains(t, line, "[owner: string, repo: string]")
	assert.Contains(t, line, "state: OPEN|CLOSED")
	assert.Contains(t, line, "labels: array<string>")
	assert.Contains(t, line, "orderBy: CREATED_AT|UPDATED_AT|COMMENTS")
	assert.Contains(t, line, "perPage: number")
}

func TestParamTypeHint(t *testing.T) {
	cases := []struct {
		name, schema, want string
	}{
		{"plain type", `{"type":"string"}`, "string"},
		{"short enum", `{"type":"string","enum":["asc","desc"]}`, "asc|desc"},
		{"array of strings", `{"type":"array","items":{"type":"string"}}`, "array<string>"},
		{"array of enum", `{"type":"array","items":{"type":"string","enum":["a","b"]}}`, "array<a|b>"},
		{"array without items", `{"type":"array"}`, "array"},
		{"numeric enum is not shown", `{"type":"number","enum":[1,2]}`, "number"},
		{"long enum is not shown", `{"type":"string","enum":["a","b","c","d","e","f","g","h","i"]}`, "string"},
		{"values that could be misread are not shown", `{"type":"string","enum":["a b","c"]}`, "string"},
		{"wide enum is not shown", `{"type":"string","enum":["` + strings.Repeat("x", 50) + `","` + strings.Repeat("y", 50) + `"]}`, "string"},
		{"no type", `{}`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var prop map[string]interface{}
			require.NoError(t, json.Unmarshal([]byte(c.schema), &prop))
			assert.Equal(t, c.want, paramTypeHint(prop))
		})
	}
}

// TestInvokeTool_ParameterHintOnError: a call the upstream answers with
// isError gets the tool's parameters, so the model can fix its arguments
// without another search; a successful result is relayed untouched.
func TestInvokeTool_ParameterHintOnError(t *testing.T) {
	tool := json.RawMessage(`{"name":"list_issues","description":"List issues","inputSchema":{"type":"object","properties":{"owner":{"type":"string"},"state":{"type":"string","enum":["OPEN","CLOSED"]}},"required":["owner"]}}`)
	noParams := json.RawMessage(`{"name":"ping","description":"Ping","inputSchema":{"type":"object"}}`)
	failed := json.RawMessage(`{"content":[{"type":"text","text":"missing required parameter: owner"}],"isError":true}`)
	ok := json.RawMessage(`{"content":[{"type":"text","text":"[]"}],"isError":false}`)

	invoke := func(t *testing.T, result json.RawMessage, toolName string) ToolsCallResult {
		t.Helper()
		fp := newFakeUpstreamPool(map[string]*fakeUpstream{"github": {caps: `{"tools":{}}`, tools: []json.RawMessage{tool, noParams},
			results: map[string]json.RawMessage{MethodToolsCall: result}}})
		h := NewHandler(fp, quietLogger())
		h.PopulateToolCache(context.Background())
		resp := call(t, h, nil, MethodToolsCall, map[string]interface{}{"name": "invoke_tool",
			"arguments": map[string]interface{}{"server": "github", "tool": toolName, "arguments": map[string]string{}}})
		require.Nil(t, resp.Error)
		var res ToolsCallResult
		require.NoError(t, json.Unmarshal(resp.Result, &res))
		return res
	}

	res := invoke(t, failed, "list_issues")
	require.Len(t, res.Content, 2)
	assert.Equal(t, "missing required parameter: owner", res.Content[0].Text)
	assert.Contains(t, res.Content[1].Text, "list_issues: [required] {optional} [owner: string] {state: OPEN|CLOSED}")
	assert.True(t, res.IsError)

	res = invoke(t, ok, "list_issues")
	require.Len(t, res.Content, 1, "a successful result is not touched")

	res = invoke(t, failed, "ping")
	require.Len(t, res.Content, 1, "nothing to hint for a tool without parameters")
}

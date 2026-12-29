package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/mmornati/leanproxy-mcp/pkg/toolpin"
)

// Tool pinning (issue #310).
//
// ToolPins connects a toolpin.Pinner to the pipeline and the handler:
//
//   - every tools/list answer the background refresh fetches is handed to
//     the pinner (Handler.observePins) before it reaches the tool cache, so
//     drift is detected on startup, tools/list_changed and restarts;
//   - list_tools and search_tools hide the tools the policy blocks and
//     carry a one-line warning about the ones awaiting approval;
//   - its Middleware refuses calls to blocked tools in both front ends,
//     whatever form the call takes: tools/call with a namespaced name,
//     invoke_tool (stdio's gateway tool or serve's method) and serve's
//     namespaced "server.tool" methods.
//
// What is blocked depends on the mode (toolpin.Pinner.Check): in warn
// mode, the default, a tool whose definition changed after approval and a
// tool with a high-severity scanner finding; in block mode every pending
// tool; in audit mode nothing.
//
// Invisible and bidi characters are stripped from tool metadata before it
// reaches a client in every mode (sanitizeTools), pinning on or off.
type ToolPins struct {
	pinner  atomic.Pointer[toolpin.Pinner]
	servers atomic.Pointer[func() []string]
	// refresh, set by Handler.SetToolPins, refreshes one server's tools
	// and waits for the result.
	refresh atomic.Pointer[func(ctx context.Context, server string)]
}

// NewToolPins wraps p (nil: pinning disabled) and counts its events in the
// telemetry.
func NewToolPins(p *toolpin.Pinner) *ToolPins {
	g := &ToolPins{}
	g.Set(p)
	return g
}

// Set installs p (nil disables pinning).
func (g *ToolPins) Set(p *toolpin.Pinner) {
	if g == nil {
		return
	}
	p.OnEvent(func(ev toolpin.Event) {
		RecordToolPinEvent(context.Background(), string(ev.Kind), ev.Server)
	})
	g.pinner.Store(p)
}

// Pinner returns the installed pinner (nil when disabled).
func (g *ToolPins) Pinner() *toolpin.Pinner {
	if g == nil {
		return nil
	}
	return g.pinner.Load()
}

// Enabled reports whether a pinner is installed.
func (g *ToolPins) Enabled() bool { return g.Pinner() != nil }

// SetServerNames tells the middleware which servers exist, to split
// namespaced tool names ("server_tool"). Without it the pinned servers are
// used.
func (g *ToolPins) SetServerNames(fn func() []string) {
	if g == nil || fn == nil {
		return
	}
	g.servers.Store(&fn)
}

func (g *ToolPins) serverNames(p *toolpin.Pinner) []string {
	names := p.Servers()
	if fn := g.servers.Load(); fn != nil {
		names = append(names, (*fn)()...)
	}
	return names
}

// Summary is the one-line startup status.
func (g *ToolPins) Summary() string {
	p := g.Pinner()
	if p == nil {
		return "tool pinning disabled"
	}
	return fmt.Sprintf("tool pinning: mode %s, pins in %s", p.Mode(), p.Store().Path())
}

// Middleware refuses calls to the tools the pinning policy blocks (see
// toolpin.Pinner.Check), with a JSON-RPC error that says why and names the
// commands that review and approve the tool. The upstream is not called.
func (g *ToolPins) Middleware() Middleware {
	return func(next Next) Next {
		return func(ctx context.Context, req *Request) (*Response, error) {
			p := g.Pinner()
			if !p.Enforcing() || req == nil {
				return next(ctx, req)
			}
			server, tool, ok := g.target(p, req)
			if !ok {
				return next(ctx, req)
			}
			if !p.Observed(server) {
				// Right after startup the tool cache (and the pins) may
				// predate what the upstream serves now: compare first.
				if fn := g.refresh.Load(); fn != nil {
					(*fn)(ctx, server)
				}
			}
			status, blocked := p.Check(server, tool)
			if !blocked {
				return next(ctx, req)
			}
			identity := p.Mode() == toolpin.ModeBlock && p.IdentityPending(server)
			RecordToolPinEvent(ctx, "call_blocked", server)
			if telemetryActive.Load() {
				trace.SpanFromContext(ctx).SetAttributes(
					attribute.String("leanproxy.tool_pin.status", string(status)),
					attribute.Bool("leanproxy.tool_pin.blocked", true))
			}
			approveTool := tool
			if identity {
				approveTool = "" // approve the server (--all)
			}
			resp := errorResponse(req, ErrCodeInvalidRequest, p.Refusal(server, tool))
			data := map[string]string{
				"reason":  "tool_pinning",
				"server":  server,
				"tool":    tool,
				"status":  string(status),
				"approve": toolpin.ApproveCommand(server, approveTool),
			}
			if !toolpin.PrintableName(tool) {
				// An unapproved name is not repeated to the model.
				delete(data, "tool")
				data["approve"] = "leanproxy-mcp tools pins approve " + server + " <tool>"
			}
			resp.Error.Data, _ = json.Marshal(data)
			return resp, nil
		}
	}
}

// target resolves the upstream server and tool a request would call.
func (g *ToolPins) target(p *toolpin.Pinner, req *Request) (server, tool string, ok bool) {
	server, tool, _, invoke, ok := callTarget(req, func() []string { return g.serverNames(p) })
	if ok && invoke {
		// invoke_tool; it tolerates a repeated server prefix
		// ("github_create_issue" on server "github").
		if st, _ := p.Check(server, tool); st == toolpin.StatusUnknown {
			if rest, cut := strings.CutPrefix(tool, server+"_"); cut && rest != "" {
				tool = rest
			}
		}
	}
	return server, tool, ok
}

// SetToolPins installs the tool pinning state the handler consults (nil:
// disabled). The handler's configured servers are used to split
// namespaced tool names.
func (h *Handler) SetToolPins(g *ToolPins) {
	if g != nil {
		if g.servers.Load() == nil {
			g.SetServerNames(h.pool.ListServers)
		}
		refresh := func(ctx context.Context, server string) { h.awaitPinned(ctx, []string{server}) }
		g.refresh.Store(&refresh)
	}
	h.pins.Store(g)
}

// awaitPinned makes sure, when the mode can block, that servers' current tool lists
// were compared with the pins by this process before a decision is made
// from them: it refreshes the servers not compared yet, in parallel, waiting
// at most searchColdWait. A server that cannot be reached keeps the pin
// file's verdict.
func (h *Handler) awaitPinned(ctx context.Context, servers []string) {
	p := h.pinner()
	if !p.Enforcing() {
		return
	}
	var pending []string
	for _, s := range servers {
		if !p.Observed(s) && h.knownServer(s) && !h.refreshFailed(s) {
			pending = append(pending, s)
		}
	}
	if len(pending) == 0 {
		return
	}
	wctx, cancel := context.WithTimeout(ctx, searchColdWait)
	defer cancel()
	var wg sync.WaitGroup
	for _, s := range pending {
		wg.Add(1)
		go func(s string) {
			defer wg.Done()
			_ = h.RefreshServerTools(wctx, s)
		}(s)
	}
	wg.Wait()
}

func (h *Handler) pinner() *toolpin.Pinner {
	return h.pins.Load().Pinner()
}

// observePins hands a server's freshly listed tools to the pinner.
func (h *Handler) observePins(server string, tools []Tool) {
	p := h.pinner()
	if p == nil {
		return
	}
	var info *toolpin.ServerInfo
	if res := h.serverInitializeResult(server); res != nil && res.ServerInfo.Name != "" {
		info = &toolpin.ServerInfo{Name: res.ServerInfo.Name, Version: res.ServerInfo.Version}
	}
	defs := make([]toolpin.Definition, len(tools))
	for i, t := range tools {
		defs[i] = pinDefinition(t)
	}
	p.Observe(server, info, defs)
}

// pinDefinition is the pinned part of a tool (see toolpin.Hash).
func pinDefinition(t Tool) toolpin.Definition {
	d := toolpin.Definition{
		Name:         t.Name,
		Title:        t.Title,
		Description:  t.Description,
		InputSchema:  t.InputSchema,
		OutputSchema: t.OutputSchema,
	}
	if t.Annotations != nil {
		d.Annotations, _ = json.Marshal(t.Annotations)
	}
	return d
}

// sanitizeTools strips invisible and bidi characters (toolpin.IsInvisible)
// from the metadata a client sees: title, description, every string value
// of inputSchema and outputSchema, and the annotations' title. Tools
// without any are returned as they are.
func sanitizeTools(tools []Tool) []Tool {
	var out []Tool
	for i, t := range tools {
		changed := false
		var c bool
		t.Title, c = toolpin.StripInvisible(t.Title)
		changed = changed || c
		t.Description, c = toolpin.StripInvisible(t.Description)
		changed = changed || c
		t.InputSchema, c = toolpin.StripInvisibleJSON(t.InputSchema)
		changed = changed || c
		t.OutputSchema, c = toolpin.StripInvisibleJSON(t.OutputSchema)
		changed = changed || c
		if t.Annotations != nil && t.Annotations.Title != "" {
			if title, c := toolpin.StripInvisible(t.Annotations.Title); c {
				a := *t.Annotations
				a.Title = title
				t.Annotations = &a
				changed = true
			}
		}
		if !changed {
			continue
		}
		if out == nil {
			out = make([]Tool, len(tools))
			copy(out, tools)
		}
		out[i] = t
	}
	if out == nil {
		return tools
	}
	return out
}

// pinView applies the pinning policy to server's tools for discovery: the
// tools the mode blocks are removed, and the returned notice says which
// were hidden and which others still await approval ("" when none).
func (h *Handler) pinView(server string, tools []Tool) ([]Tool, string) {
	p := h.pinner()
	if p == nil {
		return tools, ""
	}
	pending, identity := p.Unapproved(server)
	if len(pending) == 0 && !identity {
		return tools, ""
	}
	visible := tools
	var hidden []string
	if p.Enforcing() {
		visible = make([]Tool, 0, len(tools))
		for _, t := range tools {
			if _, blocked := p.Check(server, t.Name); blocked {
				hidden = append(hidden, t.Name)
				continue
			}
			visible = append(visible, t)
		}
		if len(hidden) == 0 {
			visible = tools
		}
	}
	var notices []string
	if len(hidden) > 0 {
		reason := "changed since approval, or flagged by the scanner"
		switch {
		case p.Mode() == toolpin.ModeBlock && identity:
			reason = "the server's identity changed since approval"
		case p.Mode() == toolpin.ModeBlock:
			reason = "new or changed since approval"
		}
		notices = append(notices, fmt.Sprintf("Tool pinning: %d tool(s) of %s hidden until approved (%s)%s. Review with `leanproxy-mcp tools pins diff %s`, approve with `leanproxy-mcp tools pins approve %s <tool>|--all`.",
			len(hidden), server, reason, printableList(hidden), server, server))
	}
	if p.Mode() != toolpin.ModeBlock {
		// The tools that stay visible while awaiting approval.
		isHidden := make(map[string]bool, len(hidden))
		for _, n := range hidden {
			isHidden[n] = true
		}
		rest := pending[:0:0]
		for _, u := range pending {
			if !isHidden[u.Tool] {
				rest = append(rest, u)
			}
		}
		if len(rest) > 0 || identity {
			notices = append(notices, pinWarning(server, rest, identity))
		}
	}
	return visible, strings.Join(notices, "\n")
}

// printableList renders the names of withheld tools for a notice: ": a, b"
// for the names that can be shown (toolpin.PrintableName), and a count for
// the others. These names come from the upstream and are not approved, and
// the notice is read by the model.
func printableList(names []string) string {
	shown := make([]string, 0, len(names))
	for _, n := range names {
		if toolpin.PrintableName(n) {
			shown = append(shown, n)
		}
	}
	rest := len(names) - len(shown)
	switch {
	case len(shown) == 0:
		return " (names not shown)"
	case rest > 0:
		return fmt.Sprintf(": %s and %d other(s) whose names are not shown", strings.Join(shown, ", "), rest)
	}
	return ": " + strings.Join(shown, ", ")
}

// pinWarning is the one-line warning about a server's tools that await
// approval and are still usable.
func pinWarning(server string, pending []toolpin.Unapproved, identity bool) string {
	parts := make([]string, 0, len(pending)+1)
	if identity {
		parts = append(parts, "server identity changed")
	}
	unnamed := 0
	for _, u := range pending {
		if !toolpin.PrintableName(u.Tool) {
			unnamed++
			continue
		}
		part := u.Tool + " (" + string(u.Status)
		if u.Severity.AtLeast(toolpin.SeverityMedium) {
			part += ", " + string(u.Severity) + "-severity scanner finding"
		}
		parts = append(parts, part+")")
	}
	if unnamed > 0 {
		parts = append(parts, fmt.Sprintf("%d tool(s) whose names are not shown", unnamed))
	}
	return fmt.Sprintf("WARNING (tool pinning): %s changed since approval: %s. Review with `leanproxy-mcp tools pins diff %s`, approve with `leanproxy-mcp tools pins approve %s <tool>|--all`.",
		server, strings.Join(parts, ", "), server, server)
}

// pinExclude returns the search filter that drops blocked tools (nil when
// nothing is blocked).
func (h *Handler) pinExclude() func(server, name string) bool {
	p := h.pinner()
	if !p.Enforcing() || !p.HasPending() {
		return nil
	}
	return func(server, name string) bool {
		_, blocked := p.Check(server, name)
		return blocked
	}
}

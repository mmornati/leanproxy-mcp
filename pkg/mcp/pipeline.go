package mcp

// Pipeline holds the stages of the request pipeline. Its Middlewares
// method is the only place that orders them, so both front ends of `server run` (stdio
// and HTTP) run the same chain. A nil or disabled stage is left out.
type Pipeline struct {
	CallLog  *CallLog
	Governor *Governor
	Pins     *ToolPins
	Policy   *Policy
	Cache    *ResponseCache
	Firewall *Firewall
}

// pipelineStage is one middleware and its name in the pipeline.
type pipelineStage struct {
	name string
	mw   Middleware
}

// Middlewares returns the pipeline of h, outermost first, ready for
// Handler.Use. The stages between the telemetry span and the dispatch each
// get their own child span (issue #317). Code mode, when built in, is
// installed after these: innermost, so that execute_code and every tool
// call its program makes pass every stage.
func (p Pipeline) Middlewares(h *Handler) []Middleware {
	stages := p.stages(h)
	mws := make([]Middleware, len(stages))
	for i, s := range stages {
		mws[i] = s.mw
	}
	return mws
}

func (p Pipeline) stages(h *Handler) []pipelineStage {
	var out []pipelineStage
	add := func(name string, mw Middleware) {
		out = append(out, pipelineStage{name, mw})
	}
	traced := func(name string, mw Middleware) { add(name, Traced(name, mw)) }

	// Exposure (#322) rewrites "<server>__<tool>" to "<server>.<tool>".
	// First, or a passthrough name would reach pinning and policy in a form
	// they do not decide on.
	add("exposure", h.ExposureMiddleware())
	// The call log sees the real names, and stays outside response redaction
	// so the error text it keeps is already redacted.
	add("call_log", h.CallLogMiddleware(p.CallLog))
	add("telemetry", TelemetryMiddleware())
	// The governor (#319) is outside redaction, injection scanning and the
	// cache: it only shortens and spills text that was already redacted and
	// scanned, and the cache keeps the full response.
	if p.Governor.Enabled() {
		traced("governor", p.Governor.Middleware())
	}
	// Pinning (#310) and policy (#314) are outside the cache: a tool blocked
	// or denied since its answer was cached is refused, not answered. Policy
	// is also outside injection, whose action a rule may override.
	if p.Pins != nil {
		traced("tool_pinning", p.Pins.Middleware())
	}
	if p.Policy != nil {
		traced("policy", p.Policy.Middleware())
	}
	// The cache (#299) is outside the firewall: it stores responses that
	// were redacted and scanned, never raw ones.
	if p.Cache != nil {
		traced("cache", p.Cache.Middleware())
	}
	return append(out, p.Firewall.stages()...)
}

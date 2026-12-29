package mcp

import (
	"fmt"

	"github.com/mmornati/leanproxy-mcp/pkg/bouncer"
	"github.com/mmornati/leanproxy-mcp/pkg/bouncer/injection"
)

// Firewall is the "Token Firewall": the security middlewares every front end
// (`server run --stdio` and `--http`) installs, built from one config.
type Firewall struct {
	Redaction *Redaction
	Injection *InjectionGuard
}

// NewFirewall builds the firewall from the `bouncer:` and `injection:` config
// blocks. Redaction is on by default (built-in patterns when bouncerCfg is
// nil); injection classification runs only when an `injection:` block
// enables it.
func NewFirewall(bouncerCfg *bouncer.Config, injectionCfg *injection.Config) *Firewall {
	return &Firewall{
		Redaction: NewRedaction(bouncerCfg),
		Injection: NewInjectionGuard(injectionCfg),
	}
}

// Middlewares returns the firewall stages in pipeline order, outermost
// first:
//
//	client → RedactResponse( RedactRequest → Injection( next ) ) → client
//
// The injection stage classifies the (already redacted) request before next
// and the response next returns before it is redacted and written; a
// warning or block notice it adds therefore also passes the response
// redactor.
//
// The response redactor is outermost so it also covers responses produced
// by the other stages (e.g. a quarantine notice) and by any middleware added
// after the firewall. Request redaction runs before the injection classifier
// so a quarantined payload never lands on disk with a secret in it.
func (f *Firewall) Middlewares() []Middleware {
	if f == nil {
		return nil
	}
	return []Middleware{
		f.Redaction.ResponseMiddleware(),
		f.Redaction.RequestMiddleware(),
		f.Injection.Middleware(),
	}
}

// stages returns Middlewares, in the same order, named and traced.
func (f *Firewall) stages() []pipelineStage {
	names := [...]string{"redact_response", "redact_request", "injection"}
	out := make([]pipelineStage, 0, len(names))
	for i, mw := range f.Middlewares() {
		out = append(out, pipelineStage{names[i], Traced(names[i], mw)})
	}
	return out
}

// Summary is the one-line startup status of the firewall, e.g.
// "redaction enabled, 42 patterns; injection disabled" or
// "... ; injection enabled (requests and responses)".
func (f *Firewall) Summary() string {
	var red *Redaction
	var inj *InjectionGuard
	if f != nil {
		red, inj = f.Redaction, f.Injection
	}
	redaction := "redaction disabled"
	if red.Enabled() {
		redaction = fmt.Sprintf("redaction enabled, %d patterns", red.PatternCount())
	}
	inject := "injection disabled"
	if inj.Enabled() {
		inject = "injection enabled (requests only)"
		if inj.ScansResponses() {
			inject = "injection enabled (requests and responses)"
		}
	}
	return redaction + "; " + inject
}

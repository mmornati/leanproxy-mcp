package logx

import (
	"regexp"
	"strings"
	"testing"

	"github.com/mmornati/leanproxy-mcp/pkg/bouncer"
)

// TestPayloadUsesConfiguredRedactor: a custom bouncer pattern must apply to
// logged payloads once the configured redactor is installed, and removing
// it restores the built-in default rather than disabling redaction.
func TestPayloadUsesConfiguredRedactor(t *testing.T) {
	t.Cleanup(func() { SetRedactor(nil) })
	const custom = "ACME-internal-7731-zz"
	payload := []byte(`{"note":"ticket ` + custom + ` is open"}`)

	SetRedactor(nil)
	if got := Payload("p", payload).Value.Resolve().String(); !strings.Contains(got, custom) {
		t.Fatalf("precondition: the built-in set should not know the custom shape, got %q", got)
	}

	pats := append(bouncer.PatternsToRegexps(bouncer.BuiltInPatterns), regexp.MustCompile(`ACME-internal-\d{4}-[a-z]{2}`))
	SetRedactor(bouncer.NewRedactor(pats))
	got := Payload("p", payload).Value.Resolve().String()
	if strings.Contains(got, custom) {
		t.Errorf("custom pattern not applied to the logged payload: %q", got)
	}
	if !strings.Contains(got, bouncer.SecretRedacted) {
		t.Errorf("no redaction marker in %q", got)
	}

	// Back to the default: built-in redaction still happens.
	SetRedactor(nil)
	got = Payload("p", []byte(`{"password":"hunter2hunter2"}`)).Value.Resolve().String()
	if strings.Contains(got, "hunter2") {
		t.Errorf("default redactor not used after SetRedactor(nil): %q", got)
	}
}

package pool

import (
	"testing"

	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
)

// TestExpanderUsesTheSharedPattern: the install-time approval of
// "${NAME}" references (pkg/migrate) is only meaningful if the expander
// substitutes exactly the references that were shown.
func TestExpanderUsesTheSharedPattern(t *testing.T) {
	if envVarRefPattern != migrate.EnvRefPattern {
		t.Fatal("the child environment expander must use migrate.EnvRefPattern")
	}
	parent := map[string]string{"A": "a-value", "B": "b-value"}
	for _, value := range []string{"${A:-${B}}", "${A${B}}", "x${B}y$A", "${${B}}"} {
		expanded, _, ok := expandEnvValue(value, parent)
		if !ok {
			t.Fatalf("expandEnvValue(%q) failed", value)
		}
		names, _ := migrate.EnvReferences(value)
		reported := map[string]bool{}
		for _, n := range names {
			reported[n] = true
		}
		for name, v := range parent {
			if contains(expanded, v) && !reported[name] {
				t.Errorf("%q expands %s, which EnvReferences does not report (got %v)", value, name, names)
			}
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

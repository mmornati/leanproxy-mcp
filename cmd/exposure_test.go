package cmd

import (
	"strings"
	"testing"

	"github.com/mmornati/leanproxy-mcp/pkg/mcp/exposure"
	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
)

func TestNewExposureResolver(t *testing.T) {
	r, err := newExposureResolver(nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := r.ModeFor("claude-code"); m != exposure.ModePassthrough {
		t.Fatalf("default claude-code = %q", m)
	}
	if m, _ := r.ModeFor("unknown"); m != exposure.ModeRouter {
		t.Fatalf("default unknown = %q", m)
	}

	r, err = newExposureResolver(&migrate.Config{Exposure: &exposure.Config{Mode: exposure.ModeHybrid}}, "router")
	if err != nil {
		t.Fatal(err)
	}
	if m, why := r.ModeFor("claude-code"); m != exposure.ModeRouter || why != "--exposure" {
		t.Fatalf("--exposure router: %q (%s)", m, why)
	}

	if _, err := newExposureResolver(nil, "everything"); err == nil || !strings.Contains(err.Error(), "--exposure") {
		t.Fatalf("invalid flag: %v", err)
	}
}

func TestRunFlagsDeclareExposure(t *testing.T) {
	f := runCmd.Flags().Lookup("exposure")
	if f == nil || !strings.Contains(f.Usage, "auto, router, passthrough or hybrid") {
		t.Fatalf("server run --exposure: %+v", f)
	}
}

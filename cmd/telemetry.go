package cmd

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/mmornati/leanproxy-mcp/pkg/mcp"
	"github.com/mmornati/leanproxy-mcp/pkg/mcp/exposure"
	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
	"github.com/mmornati/leanproxy-mcp/pkg/telemetry"
)

// initTelemetry resolves the `telemetry:` config block (plus the standard
// OTEL_EXPORTER_OTLP_* env vars, which win) and starts the OTLP/HTTP
// exporters when enabled. It is called once, early in `server run`'s
// startup, before the middleware pipeline is built,
// so every request's span reaches a real exporter from the first one on.
//
// telemetry is off by default: a nil cfg or an unset endpoint returns a
// disabled *telemetry.Provider whose Shutdown is a no-op, and Init never
// touches the global otel providers in that case.
func initTelemetry(ctx context.Context, cfg *migrate.Config) *telemetry.Provider {
	var tcfg *telemetry.Config
	if cfg != nil {
		tcfg = cfg.Telemetry
	}
	resolved, err := telemetry.Resolve(tcfg)
	if err != nil {
		slog.Warn("telemetry: invalid configuration, disabling", "error", err)
		mcp.SetTelemetryActive(false)
		return &telemetry.Provider{}
	}
	provider, err := telemetry.Init(ctx, resolved, slog.Default())
	if err != nil {
		slog.Warn("telemetry: failed to start OTLP exporters, disabling", "error", err)
		mcp.SetTelemetryActive(false)
		return &telemetry.Provider{}
	}
	mcp.SetTelemetryActive(provider.Enabled())
	return provider
}

// newExposureResolver builds the exposure resolver (#322) from the
// `exposure:` config block and the --exposure flag ("" when unset), and
// logs the effective settings.
func newExposureResolver(cfg *migrate.Config, flag string) (*exposure.Resolver, error) {
	var forced exposure.Mode
	if flag != "" {
		m, err := exposure.ParseMode(flag)
		if err != nil {
			return nil, fmt.Errorf("--exposure: %w", err)
		}
		forced = m
	}
	var ecfg *exposure.Config
	if cfg != nil {
		ecfg = cfg.Exposure
	}
	r, err := exposure.NewResolver(ecfg, forced)
	if err != nil {
		return nil, err
	}
	if forced != "" {
		slog.Info("exposure: mode forced for every client", "mode", string(forced))
	} else {
		fallback, _ := r.ModeFor("")
		slog.Info("exposure: per-client modes", "unknown_clients", string(fallback), "lists_upstream_tools_for_some_clients", r.MayListUpstreamTools())
	}
	return r, nil
}

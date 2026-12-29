package pool

import (
	"context"
	"fmt"
	"log/slog"
	"math/bits"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/mmornati/leanproxy-mcp/pkg/httpsec"
	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
)

// What the HTTP and SSE pools share about the connection to an upstream:
// what may be logged about it, and how its listening stream is retried.

const (
	// maxLoggedValueBytes bounds one string or error value in a log line of
	// the remote pools. An upstream answering with an HTML error page would
	// otherwise put the whole page in the log, on every attempt.
	maxLoggedValueBytes = 300

	// listenRetryInitial and listenRetryMax bound the pause between two
	// attempts to reopen an upstream's listening (GET) stream: it doubles
	// from the first to the second while the attempts keep failing.
	listenRetryInitial = 2 * time.Second
	listenRetryMax     = 5 * time.Minute

	// listenFailureMessage is what mcp-go logs for each failed attempt to
	// open the listening stream.
	listenFailureMessage = "failed to listen to server"
)

// logValue is s as it may appear in a log line: URLs without credentials,
// query string or fragment, on one line, and cut to a bounded excerpt.
func logValue(s string) string {
	s = ScrubURLs(s)
	if len(s) <= maxLoggedValueBytes {
		return s
	}
	cut := maxLoggedValueBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return fmt.Sprintf("%s… (%d more bytes)", strings.TrimSpace(s[:cut]), len(s)-cut)
}

// logURL is a configured upstream URL as it may be logged.
func logURL(raw string) string { return logValue(raw) }

// upstreamLogHandler is the slog.Handler of everything the remote pools,
// and mcp-go's transports on their behalf, log: every string and error
// value goes through logValue.
type upstreamLogHandler struct {
	next slog.Handler
	// listen, when set, thins out the repeated listening-stream failures.
	listen *listenFailures
}

// listenFailures counts the consecutive failures to open one server's
// listening stream.
type listenFailures struct{ n atomic.Uint64 }

func (l *listenFailures) reset() {
	if l != nil {
		l.n.Store(0)
	}
}

// upstreamLogger wraps logger so that what it logs is scrubbed and bounded.
// Wrapping twice has no effect.
func upstreamLogger(logger *slog.Logger) *slog.Logger {
	if logger == nil {
		logger = slog.Default()
	}
	if _, ok := logger.Handler().(*upstreamLogHandler); ok {
		return logger
	}
	return slog.New(&upstreamLogHandler{next: logger.Handler()})
}

// transportLogger is the logger handed to mcp-go's transport of one server.
// Its listening-stream failures are logged the 1st, 2nd, 4th, 8th, ... time
// in a row only, as a warning carrying the count: a server that never
// offers the stream must not fill the log.
func transportLogger(logger *slog.Logger, server string, failures *listenFailures) *slog.Logger {
	next := upstreamLogger(logger).Handler().(*upstreamLogHandler).next
	return slog.New(&upstreamLogHandler{next: next, listen: failures}).With("server", server)
}

func (h *upstreamLogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *upstreamLogHandler) Handle(ctx context.Context, r slog.Record) error {
	level := r.Level
	var extra []slog.Attr
	if h.listen != nil && r.Message == listenFailureMessage {
		n := h.listen.n.Add(1)
		if bits.OnesCount64(n) != 1 {
			return nil
		}
		level = slog.LevelWarn
		extra = append(extra, slog.Uint64("consecutive_failures", n))
		if !h.next.Enabled(ctx, level) {
			return nil
		}
	}
	out := slog.NewRecord(r.Time, level, logValue(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(sanitizeAttr(a))
		return true
	})
	out.AddAttrs(extra...)
	return h.next.Handle(ctx, out)
}

func (h *upstreamLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clean := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		clean[i] = sanitizeAttr(a)
	}
	return &upstreamLogHandler{next: h.next.WithAttrs(clean), listen: h.listen}
}

func (h *upstreamLogHandler) WithGroup(name string) slog.Handler {
	return &upstreamLogHandler{next: h.next.WithGroup(name), listen: h.listen}
}

func sanitizeAttr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, logValue(v.String()))
	case slog.KindGroup:
		group := v.Group()
		clean := make([]slog.Attr, len(group))
		for i, g := range group {
			clean[i] = sanitizeAttr(g)
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(clean...)}
	case slog.KindAny:
		switch x := v.Any().(type) {
		case error:
			return slog.String(a.Key, logValue(x.Error()))
		case fmt.Stringer:
			return slog.String(a.Key, logValue(x.String()))
		}
	}
	return slog.Attr{Key: a.Key, Value: v}
}

// newUpstreamTransport returns the http.Transport of one remote server. It
// is built once per server and reused across reconnections, and closes its
// idle connections after IdleConnTimeout: a new transport per reconnection
// would leave the keep-alive connections of every previous one open.
//
// The TCP connect and the TLS handshake are bounded; no overall timeout is
// set, which would also end the long-lived streams.
func newUpstreamTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

// credentialsInCleartext reports which credentials of config would travel
// unencrypted: any configured for a plain http:// URL that is not on this
// machine. The names never include a value.
func credentialsInCleartext(config *migrate.ServerConfig) []string {
	if config == nil || config.HTTP == nil {
		return nil
	}
	u, err := url.Parse(config.HTTP.URL)
	if err != nil || !strings.EqualFold(u.Scheme, "http") || httpsec.IsLoopbackHost(u.Hostname()) {
		return nil
	}
	var what []string
	if auth := config.HTTP.Auth; auth != nil && strings.TrimSpace(auth.Type) != "" {
		what = append(what, "auth ("+strings.ToLower(strings.TrimSpace(auth.Type))+")")
	}
	if len(config.HTTP.Headers) > 0 {
		what = append(what, fmt.Sprintf("%d custom header(s)", len(config.HTTP.Headers)))
	}
	if u.User != nil {
		what = append(what, "credentials in the URL")
	}
	return what
}

// warnCleartextCredentials logs, when a server starts, that its
// credentials are sent over plain HTTP to another machine.
func warnCleartextCredentials(logger *slog.Logger, prefix string, config *migrate.ServerConfig) {
	if what := credentialsInCleartext(config); len(what) > 0 {
		logger.Warn(prefix+": credentials are configured for a plain http:// URL on another machine and will be sent unencrypted; use https",
			"name", config.Name, "url", logURL(config.HTTP.URL), "sent_in_cleartext", strings.Join(what, ", "))
	}
}

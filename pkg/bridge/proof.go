package bridge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/mmornati/leanproxy-mcp/pkg/streamhttp"
)

// The gateway's address is a loopback port that is free most of the time
// (the gateway stops when idle). Any other program of the machine (another
// user's, a sandboxed tool, a container sharing the host's network) can
// bind it, and a bridge that sent "Authorization: Bearer <token>" to
// whatever answers there would hand it the token and the client's
// messages.
//
// So, before anything else is written on a new connection to a loopback
// gateway, the bridge sends a random nonce to the gateway's challenge
// endpoint on that very connection, and the listener must answer the HMAC
// of the connection's address and the nonce under the token
// (streamhttp.Proof). The token is only ever sent on a connection that
// passed: there is no window between the check and the use, and no second
// name resolution.
//
// A listener without that endpoint is a gateway of an older release, one
// running without authentication, or one set up behind a proxy.
// Options.Unproven then decides from the gateway's status file; without it
// the connection is refused.

// proofTimeout bounds the challenge on a new connection.
const proofTimeout = 5 * time.Second

// errTokenPolicy is returned by a dial that found out the token must (or
// must no longer) be kept back: the request that caused the dial was
// built under the other assumption and is sent again.
var errTokenPolicy = errors.New("the gateway's authentication changed")

// UnprovenError says why a listener was not trusted. Nothing but the
// nonce was sent to it.
type UnprovenError struct {
	Addr string
	Err  error
}

func (e *UnprovenError) Error() string {
	return fmt.Sprintf("the program listening at %s is not trusted as the LeanProxy gateway: %v; the token was not sent", e.Addr, e.Err)
}
func (e *UnprovenError) Unwrap() error { return e.Err }

// loopbackHTTP reports whether raw is on a loopback host, and plain http.
func loopbackHTTP(raw string) (loopback, plainHTTP bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return false, false
	}
	host := strings.TrimSuffix(u.Hostname(), ".")
	if strings.EqualFold(host, "localhost") {
		loopback = true
	} else if addr, err := netip.ParseAddr(host); err == nil {
		loopback = addr.Unmap().IsLoopback()
	}
	return loopback, u.Scheme == "http"
}

// NeedsProof reports whether connections to endpoint must prove they
// reach the gateway: a token to protect, on plain http to this machine.
// Over https the server's certificate does that; on another machine the
// address is not one any local program can take.
func NeedsProof(endpoint, token string) bool {
	loopback, plain := loopbackHTTP(endpoint)
	return token != "" && loopback && plain
}

// TokenInCleartext reports whether the token would travel unencrypted
// over a network: plain http to another machine.
func TokenInCleartext(endpoint, token string) bool {
	loopback, plain := loopbackHTTP(endpoint)
	return token != "" && plain && !loopback
}

// newTransport is the bridge's own transport. To a loopback gateway it
// uses no proxy, and each connection is proven before it is used.
func (b *Bridge) newTransport() *http.Transport {
	t := &http.Transport{
		DialContext:         b.dial,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	if loopback, _ := loopbackHTTP(b.opts.URL); !loopback {
		t.Proxy = http.ProxyFromEnvironment
	}
	return t
}

// dial connects and, when the bridge must have proof, returns only a
// connection whose listener gave it.
func (b *Bridge) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	// A listener may close the connection after the challenge; try a
	// fresh one, a few times.
	for attempt := 0; ; attempt++ {
		conn, err := d.DialContext(ctx, network, addr)
		if err != nil || !b.prove {
			return conn, err
		}
		reusable, err := b.proveConn(ctx, conn)
		if err == nil && reusable {
			return conn, nil
		}
		_ = conn.Close()
		if err != nil {
			return nil, err
		}
		if attempt >= 2 {
			return nil, &UnprovenError{Addr: addr, Err: errors.New("it closes every connection after the challenge")}
		}
	}
}

// proveConn runs the challenge on conn. reusable is false when the
// connection cannot carry another request.
func (b *Bridge) proveConn(ctx context.Context, conn net.Conn) (reusable bool, err error) {
	addr, loopback, ok := streamhttp.CanonicalAddr(conn.RemoteAddr())
	if !ok || !loopback {
		return false, &UnprovenError{Addr: conn.RemoteAddr().String(), Err: errors.New("not a loopback address")}
	}
	fail := func(cause error) (bool, error) { return false, &UnprovenError{Addr: addr, Err: cause} }

	nonce := make([]byte, streamhttp.ChallengeNonceBytes)
	if _, err := rand.Read(nonce); err != nil {
		return fail(err)
	}
	body, _ := json.Marshal(struct {
		Nonce string `json:"nonce"`
	}{base64.RawURLEncoding.EncodeToString(nonce)})
	host := addr
	if u, err := url.Parse(b.opts.URL); err == nil && u.Host != "" {
		host = u.Host
	}
	req, err := http.NewRequest(http.MethodPost, "http://"+host+streamhttp.ChallengePath, bytes.NewReader(body))
	if err != nil {
		return fail(err)
	}
	req.Header.Set("Content-Type", "application/json")

	deadline := time.Now().Add(proofTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	defer func() { _ = conn.SetDeadline(time.Time{}) }()
	if err := req.Write(conn); err != nil {
		return fail(fmt.Errorf("it did not take the challenge: %w", err))
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, req)
	if err != nil {
		return fail(fmt.Errorf("it did not answer the challenge: %w", err))
	}
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if err != nil {
		return fail(fmt.Errorf("it did not answer the challenge: %w", err))
	}
	// Anything left over would be read as the answer to the next request.
	reusable = !resp.Close && reader.Buffered() == 0 && len(answer) < 4096

	if resp.StatusCode != http.StatusOK {
		// No challenge here: an older gateway (401), or one without
		// authentication or behind a proxy (404).
		if b.opts.Unproven == nil {
			return fail(fmt.Errorf("it cannot prove that it knows the gateway token (challenge answered %s)", resp.Status))
		}
		sendToken, err := b.opts.Unproven(ctx, addr)
		if err != nil {
			return fail(err)
		}
		return b.setTokenPolicy(reusable, !sendToken)
	}
	var parsed struct {
		Proof string `json:"proof"`
	}
	_ = json.Unmarshal(answer, &parsed)
	got, err := hex.DecodeString(parsed.Proof)
	if err != nil || len(got) == 0 || !hmac.Equal(got, streamhttp.Proof(b.opts.Token, addr, nonce)) {
		return fail(errors.New("it does not know the gateway token. Either another program took the gateway's address, or the token here (~/.config/leanproxy/serve.token or $LEANPROXY_SERVE_TOKEN) is not the gateway's"))
	}
	return b.setTokenPolicy(reusable, false)
}

// setTokenPolicy records whether the token is kept back on this gateway.
// When that changes, the request being sent was built for the other case:
// the dial fails with errTokenPolicy and the request is built again.
func (b *Bridge) setTokenPolicy(reusable, noToken bool) (bool, error) {
	if b.noToken.Swap(noToken) != noToken {
		return false, errTokenPolicy
	}
	return reusable, nil
}

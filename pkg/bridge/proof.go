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
// So, before anything else is written on a new connection to this
// machine, the bridge sends a random nonce to the gateway's challenge
// endpoint on that very connection, and the listener must answer the HMAC
// of the connection's address and the nonce under the token
// (streamhttp.Proof). The token is only ever sent on a connection that
// passed: there is no window between the check and the use, and no second
// name resolution. Whether a connection is "to this machine" is read from
// the address it actually reached, never from the text of the URL: a name
// may resolve to anything.
//
// A listener without that endpoint may be a gateway of an older release.
// Options.Unproven then decides from the gateway's status file; without it
// the connection is refused. Not answering the challenge is not a way to
// be treated as an older gateway: a gateway of this release says in its
// status file that it answers.

// proofTimeout bounds the challenge on a new connection.
const proofTimeout = 5 * time.Second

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

// needsProof reports whether connections for endpoint are candidates for
// the proof: a token to protect, on plain http (over https the server's
// certificate does that), dialed directly. Through a proxy of the
// environment the bridge's connection is to the proxy, which is trusted
// with the token as it is with everything else; the bridge never uses a
// proxy for a host written as this machine.
func needsProof(endpoint, token string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || token == "" || u.Scheme != "http" {
		return false
	}
	proxy, err := proxyFor(&http.Request{URL: u})
	return err != nil || proxy == nil
}

// proxyFor is the transport's proxy choice: none to this machine.
func proxyFor(r *http.Request) (*url.URL, error) {
	if thisMachineByName(r.URL.Hostname()) {
		return nil, nil
	}
	return http.ProxyFromEnvironment(r)
}

// thisMachineByName reports whether host, as written, can only be this
// machine: localhost, a loopback address, or the unspecified address. It
// is a hint for messages and for the proxy choice, never the security
// decision, which reads the connection.
func thisMachineByName(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.WithZone("").Unmap()
	return addr.IsLoopback() || addr.IsUnspecified()
}

// TokenInCleartext reports whether the token would travel unencrypted
// over a network: plain http, to a host that is not written as this
// machine. It is for a warning: a name that resolves to this machine is
// reported too.
func TokenInCleartext(endpoint, token string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && token != "" && u.Scheme == "http" && !thisMachineByName(u.Hostname())
}

// newTransport is the bridge's own transport. To this machine it uses no
// proxy, and each connection is proven before it is used.
func (b *Bridge) newTransport() *http.Transport {
	return &http.Transport{
		DialContext:         b.dial,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		Proxy:               proxyFor,
	}
}

// loopbackFor returns addr with an unspecified host (0.0.0.0, ::) replaced
// by the loopback address of the same family. Connecting to the
// unspecified address reaches this machine on most systems, but which
// listener answers is not something to leave to the system.
func loopbackFor(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.WithZone("").Unmap().IsUnspecified() {
		return addr
	}
	if ip.Unmap().Is4() {
		return net.JoinHostPort("127.0.0.1", port)
	}
	return net.JoinHostPort("::1", port)
}

// onThisMachine reports whether ip is a loopback address or an address of
// one of this machine's interfaces: a port there can be taken by any
// local program.
func onThisMachine(ip netip.Addr) bool {
	if ip.IsLoopback() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return true // cannot tell: ask for the proof
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			if local, ok := netip.AddrFromSlice(n.IP); ok && local.Unmap() == ip {
				return true
			}
		}
	}
	return false
}

// dial connects and, when the connection reached this machine and a token
// is at stake, returns it only once its listener gave the proof.
func (b *Bridge) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	if !b.prove {
		return d.DialContext(ctx, network, addr)
	}
	addr = loopbackFor(addr)
	// A listener may close the connection after the challenge; try a
	// fresh one, a few times.
	for attempt := 0; ; attempt++ {
		conn, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		peer, _, ok := streamhttp.CanonicalAddr(conn.RemoteAddr())
		if !ok {
			_ = conn.Close()
			return nil, &UnprovenError{Addr: addr, Err: errors.New("its address cannot be read")}
		}
		if ap, err := netip.ParseAddrPort(peer); err == nil && !onThisMachine(ap.Addr()) {
			// Another machine: no local program can take its address.
			return conn, nil
		}
		reusable, err := b.proveConn(ctx, conn, peer)
		if err == nil && reusable {
			return conn, nil
		}
		_ = conn.Close()
		if err != nil {
			return nil, err
		}
		if attempt >= 2 {
			return nil, &UnprovenError{Addr: peer, Err: errors.New("it closes every connection after the challenge")}
		}
	}
}

// proveConn runs the challenge on conn, whose peer is addr (canonical
// "ip:port"). reusable is false when the connection cannot carry another
// request.
func (b *Bridge) proveConn(ctx context.Context, conn net.Conn, addr string) (reusable bool, err error) {
	fail := func(cause error) (bool, error) { return false, &UnprovenError{Addr: addr, Err: cause} }

	nonce := make([]byte, streamhttp.ChallengeNonceBytes)
	if _, err := rand.Read(nonce); err != nil {
		return fail(err)
	}
	body, _ := json.Marshal(struct {
		Nonce string `json:"nonce"`
	}{base64.RawURLEncoding.EncodeToString(nonce)})
	// Host is the address connected to, not the URL's text.
	req, err := http.NewRequest(http.MethodPost, "http://"+addr+streamhttp.ChallengePath, bytes.NewReader(body))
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
		// No challenge here. Only other evidence can make this listener
		// the gateway.
		if b.opts.Unproven == nil {
			return fail(fmt.Errorf("it cannot prove that it knows the gateway token (challenge answered %s)", resp.Status))
		}
		if err := b.opts.Unproven(ctx, addr); err != nil {
			return fail(err)
		}
		return reusable, nil
	}
	var parsed struct {
		Proof string `json:"proof"`
	}
	_ = json.Unmarshal(answer, &parsed)
	got, err := hex.DecodeString(parsed.Proof)
	if err != nil || len(got) == 0 || !hmac.Equal(got, streamhttp.Proof(b.opts.Token, addr, nonce)) {
		return fail(errors.New("it does not know the gateway token. Either another program took the gateway's address, or the token here (~/.config/leanproxy/serve.token or $LEANPROXY_SERVE_TOKEN) is not the gateway's"))
	}
	return reusable, nil
}

// Package bridge connects an MCP client that only speaks stdio to a
// Streamable HTTP MCP endpoint, the shared LeanProxy gateway in practice.
//
// Some clients (Claude Desktop's config file, older IDE plugins) can only
// start a local command. Pointing them at `server run --stdio` gives each
// of them its own proxy and its own copy of every upstream server. The
// bridge is that local command instead: a thin process that owns no
// upstream server and relays JSON-RPC between the client's stdin/stdout
// and the gateway.
//
// It relays messages verbatim. It never interprets tool calls or results:
// every check (redaction, policy, pinning, ...) happens in the gateway.
package bridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	headerSession  = "Mcp-Session-Id"
	headerProtocol = "MCP-Protocol-Version"

	methodInitialize  = "initialize"
	methodInitialized = "notifications/initialized"

	// maxLineBytes bounds one message read from the client or from an SSE
	// event of the gateway.
	maxLineBytes = 64 << 20

	// oversizePrefix is how much of a line longer than the cap is kept, to
	// find the id of the request it carried.
	oversizePrefix = 64 << 10

	// listenRetryMin and listenRetryMax bound the pause between two
	// attempts to open the stream of server-initiated messages: it doubles
	// after each failure and starts over after a stream that opened.
	listenRetryMin = time.Second
	listenRetryMax = time.Minute

	// initAttempts is how many times an initialize is sent when the
	// gateway is stopping or starting (503, connection refused or reset),
	// with initRetryPause times the attempt number in between: about
	// seven seconds in all, on top of what Wake itself waits.
	initAttempts   = 8
	initRetryPause = 250 * time.Millisecond

	// stopGrace is how long Run lets the calls in flight answer once the
	// client closed its side; writeGrace is how long it then waits for
	// the error answers of those it cancels.
	stopGrace  = 2 * time.Second
	writeGrace = time.Second
)

// Time allowed for the gateway's response headers. Only where the protocol
// bounds it:
//
//   - a notification, or the client's answer to a server request, is
//     acknowledged with 202 as soon as it is handled;
//   - initialize is answered by the gateway itself, without waiting for a
//     tool;
//   - the stream of server-initiated messages (GET) opens at once.
//
// A request (tools/call, ...) has no such bound: the gateway sends the
// response headers together with the answer, or with the first progress
// message, so a call that legitimately runs for an hour looks exactly like
// a gateway that hangs. Those are bounded by the client's own request
// timeout and cancellation, which the bridge relays.
const (
	defaultNotifyTimeout = 60 * time.Second
	defaultInitTimeout   = 120 * time.Second
	defaultListenTimeout = 30 * time.Second
)

// Options configure a bridge.
type Options struct {
	// URL is the gateway's MCP endpoint, e.g. http://127.0.0.1:8765/mcp.
	URL string
	// Token is the gateway's bearer token; empty for a --no-auth gateway.
	Token string
	// Client is the HTTP client to use; nil means a client with no overall
	// timeout (responses may be long-lived streams) that never follows a
	// redirect and, for a loopback http URL with a Token, makes every
	// connection prove that it reaches the gateway before the token is
	// sent on it (see proof.go). A Client given here is used as it is,
	// without that proof: it is for tests.
	Client *http.Client
	Logger *slog.Logger
	// Wake, when set, is called when the gateway cannot be reached at
	// all (nothing listens at URL). It starts the gateway and returns
	// once it accepts connections; the message is then sent again. It
	// may be called from several goroutines at once.
	Wake func(ctx context.Context) error
	// Unproven is called when the listener at addr ("ip:port") did not
	// prove that it knows the token because it has no challenge endpoint:
	// a gateway of an older release, one running without authentication,
	// or one set up behind a proxy. It decides from other evidence (the
	// gateway's status file) whether to go on, and whether the token may
	// be sent. Nil refuses every such listener.
	Unproven func(ctx context.Context, addr string) (sendToken bool, err error)
}

// Bridge relays one stdio client to the gateway.
type Bridge struct {
	opts   Options
	client *http.Client
	log    *slog.Logger

	outMu sync.Mutex
	out   io.Writer

	mu sync.Mutex
	// session and protocol are the gateway session of this client.
	session  string
	protocol string
	// initLine and initializedLine are the client's own handshake, kept to
	// replay it when the gateway forgot the session (it restarted).
	initLine        []byte
	initializedLine []byte
	// listening is true once the stream of server-initiated messages was
	// started for the current session.
	listening bool
	// reinit serializes re-initializations.
	reinit sync.Mutex

	// prove is true when every connection must prove it reaches the
	// gateway (see proof.go); noToken is set when the gateway was found
	// to run without authentication, and the token is then kept back.
	prove   bool
	noToken atomic.Bool

	// Limits, replaced in tests.
	maxLine       int
	notifyTimeout time.Duration
	initTimeout   time.Duration
	listenTimeout time.Duration
	listenMin     time.Duration
	initPause     time.Duration
}

// New returns a bridge that writes the gateway's messages to out.
func New(opts Options, out io.Writer) *Bridge {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	b := &Bridge{
		opts: opts, log: logger, out: out,
		maxLine:       maxLineBytes,
		notifyTimeout: defaultNotifyTimeout,
		initTimeout:   defaultInitTimeout,
		listenTimeout: defaultListenTimeout,
		listenMin:     listenRetryMin,
		initPause:     initRetryPause,
	}
	b.client = opts.Client
	if b.client == nil {
		b.prove = NeedsProof(opts.URL, opts.Token)
		b.client = &http.Client{Transport: b.newTransport(), CheckRedirect: refuseRedirect}
	} else if b.client.CheckRedirect == nil {
		// A copy: the caller's client is not ours to change.
		c := *b.client
		c.CheckRedirect = refuseRedirect
		b.client = &c
	}
	return b
}

// refuseRedirect is the client's redirect policy: the gateway never
// redirects, and following one would carry the token and the client's
// messages to wherever it points.
func refuseRedirect(req *http.Request, _ []*http.Request) error {
	return fmt.Errorf("refusing to follow a redirect to %s://%s: the LeanProxy gateway does not redirect", req.URL.Scheme, req.URL.Host)
}

// envelope is what the bridge needs to know about a message.
type envelope struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
}

func (e envelope) isRequest() bool { return e.Method != "" && len(e.ID) > 0 && string(e.ID) != "null" }

// inLine is one line read from the client.
type inLine struct {
	msg []byte
	// tooLong marks a line longer than the cap: msg is then only its
	// beginning.
	tooLong bool
}

// Run relays messages until in ends or ctx is canceled, then ends the
// gateway session. Each line of in is one JSON-RPC message.
//
// It returns promptly when ctx is canceled, even though a read of in may
// never return (a terminal, a pipe the client keeps open): the reading is
// done by a goroutine that Run does not wait for. Every request still in
// flight is then answered with an error.
func (b *Bridge) Run(ctx context.Context, in io.Reader) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	lines := make(chan inLine)
	go b.readLines(ctx, in, lines)

	var wg sync.WaitGroup
	eof := false
	for !eof && ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case line, ok := <-lines:
			if !ok {
				eof = true
				break
			}
			b.dispatch(ctx, &wg, line)
		}
	}

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	if eof {
		// The client closed its side: let the calls in flight answer,
		// briefly.
		select {
		case <-done:
		case <-time.After(stopGrace):
		case <-ctx.Done():
		}
	}
	// Whatever is still in flight is canceled and answers an error.
	cancel()
	select {
	case <-done:
	case <-time.After(writeGrace):
	}
	// End the session so the gateway frees it at once (endSession has a
	// context of its own: ctx is over).
	b.endSession()
	return nil
}

// readLines sends each line of in to lines, which it closes when in ends.
func (b *Bridge) readLines(ctx context.Context, in io.Reader, lines chan<- inLine) {
	defer close(lines)
	reader := bufio.NewReaderSize(in, 64<<10)
	for {
		line, tooLong, err := readLine(reader, b.maxLine)
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			select {
			case lines <- inLine{msg: append([]byte(nil), trimmed...), tooLong: tooLong}:
			case <-ctx.Done():
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// dispatch handles one line of the client.
func (b *Bridge) dispatch(ctx context.Context, wg *sync.WaitGroup, line inLine) {
	if line.tooLong {
		// The rest of the line was skipped: the stream is in step again
		// at the next message. Tell the client, when the beginning of the
		// line shows which request it was.
		id, isRequest := topLevelID(line.msg)
		b.log.Warn("bridge: dropping a message larger than the limit", "limit_bytes", b.maxLine)
		if isRequest {
			b.writeError(id, fmt.Errorf("message larger than %d bytes: not sent to the LeanProxy gateway", b.maxLine))
		}
		return
	}
	var env envelope
	if json.Unmarshal(line.msg, &env) != nil {
		b.log.Warn("bridge: dropping a line that is not JSON")
		return
	}
	if env.Method == methodInitialize || env.Method == methodInitialized {
		// The handshake goes first and in order: everything after it
		// needs the session it creates.
		b.forward(ctx, line.msg, env)
		return
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		b.forward(ctx, line.msg, env)
	}()
}

// readLine reads one line. A line longer than max is reported as tooLong:
// its first oversizePrefix bytes are returned and the rest is read and
// dropped up to the end of the line, so the caller can go on with the
// next one.
func readLine(r *bufio.Reader, max int) (line []byte, tooLong bool, err error) {
	for {
		chunk, err := r.ReadSlice('\n')
		if !tooLong {
			line = append(line, chunk...)
			if len(line) > max {
				tooLong = true
				line = line[:min(len(line), oversizePrefix)]
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return line, tooLong, err
	}
}

// topLevelID looks, in the beginning of a JSON-RPC message that was cut
// short, for the "id" member of the top-level object, and reports whether
// a "method" member was seen too (the message is then a request). Members
// of nested objects are ignored: a tool argument named "id" is not the
// request's.
func topLevelID(b []byte) (id json.RawMessage, isRequest bool) {
	stringEnd := func(i int) int { // b[i] == '"'; index after the closing quote
		for j := i + 1; j < len(b); j++ {
			switch b[j] {
			case '\\':
				j++
			case '"':
				return j + 1
			}
		}
		return -1
	}
	skipSpace := func(i int) int {
		for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r' || b[i] == '\n') {
			i++
		}
		return i
	}
	hasMethod := false
	depth := 0
	for i := 0; i < len(b); {
		switch c := b[i]; {
		case c == '"':
			end := stringEnd(i)
			if end < 0 {
				return id, hasMethod && id != nil
			}
			key := string(b[i:end])
			colon := skipSpace(end)
			if depth == 1 && colon < len(b) && b[colon] == ':' {
				switch key {
				case `"method"`:
					hasMethod = true
				case `"id"`:
					v := skipSpace(colon + 1)
					if v < len(b) && b[v] == '"' {
						if e := stringEnd(v); e > 0 {
							id = append(json.RawMessage(nil), b[v:e]...)
						}
						break
					}
					e := v
					for e < len(b) && strings.IndexByte("+-0123456789.eE", b[e]) >= 0 {
						e++
					}
					// e < len(b): the number was not cut by the prefix.
					if e > v && e < len(b) && json.Valid(b[v:e]) {
						id = append(json.RawMessage(nil), b[v:e]...)
					}
				}
			}
			i = end
			continue
		case c == '{' || c == '[':
			depth++
		case c == '}' || c == ']':
			depth--
		}
		i++
	}
	return id, hasMethod && id != nil
}

// forward sends one client message to the gateway and writes what comes
// back. A request that cannot be delivered is answered with a JSON-RPC
// error, so the client never waits forever: also when the bridge itself
// is stopping.
func (b *Bridge) forward(ctx context.Context, msg []byte, env envelope) {
	err := b.post(ctx, msg, env, true)
	if err == nil {
		return
	}
	if ctx.Err() != nil {
		err = errors.New("the LeanProxy bridge is stopping: the request was not completed")
	} else {
		b.log.Warn("bridge: gateway request failed", "method", env.Method, "error", err)
	}
	if env.isRequest() {
		b.writeError(env.ID, err)
	}
}

// post sends msg. retry allows one transparent re-initialization when the
// gateway no longer knows the session.
func (b *Bridge) post(ctx context.Context, msg []byte, env envelope, retry bool) error {
	isInit := env.Method == methodInitialize
	req, resp, err := b.deliver(ctx, msg, env)
	if err != nil {
		if !isNetworkError(err) {
			return err
		}
		return fmt.Errorf("cannot reach the LeanProxy gateway at %s: %w (is it running? try `leanproxy-mcp daemon status`)", b.opts.URL, err)
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusNotFound && !isInit && retry:
		// The gateway restarted and forgot the session: redo the client's
		// handshake, then send the message again.
		_, _ = io.Copy(io.Discard, resp.Body)
		if err := b.reinitialize(ctx, req.Header.Get(headerSession)); err != nil {
			return err
		}
		return b.post(ctx, msg, env, false)
	case resp.StatusCode == http.StatusUnauthorized:
		return errors.New("the LeanProxy gateway refused the token: check ~/.config/leanproxy/serve.token or $LEANPROXY_SERVE_TOKEN")
	case resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent:
		_, _ = io.Copy(io.Discard, resp.Body)
	case resp.StatusCode >= 300:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("the LeanProxy gateway answered %s: %s", resp.Status, strings.TrimSpace(string(body)))
	default:
		if isInit {
			b.rememberSession(resp.Header.Get(headerSession), msg)
		}
		if err := b.relayBody(resp, isInit); err != nil {
			return err
		}
	}

	if env.Method == methodInitialized {
		b.mu.Lock()
		b.initializedLine = msg
		b.mu.Unlock()
		b.startListening(ctx)
	}
	return nil
}

// deliver sends msg and returns the gateway's response, starting the
// gateway (Wake) when it is not there:
//
//   - nothing listens: the message was not delivered, so sending it again
//     after Wake cannot run anything twice. Any message, once.
//   - an initialize is also sent again when the gateway answers 503 or
//     drops the connection: it is stopping (its idle exit refuses new
//     sessions from the instant it decides to stop) or still starting. An
//     initialize that was received twice only opens a session nobody
//     uses, which expires.
func (b *Bridge) deliver(ctx context.Context, msg []byte, env envelope) (*http.Request, *http.Response, error) {
	isInit := env.Method == methodInitialize
	limit := time.Duration(0)
	switch {
	case isInit:
		limit = b.initTimeout
	case !env.isRequest():
		limit = b.notifyTimeout
	}
	attempts := 2
	if isInit {
		attempts = initAttempts
	}
	var wakeErr error
	wakeFailures := 0
	for attempt := 1; ; attempt++ {
		req, resp, err := b.send(ctx, msg, isInit, limit)
		stopping := isInit && ((err != nil && !isDialError(err) && isConnectionLost(err)) || (err == nil && resp.StatusCode == http.StatusServiceUnavailable))
		again := stopping || (err != nil && isDialError(err))
		if !again || b.opts.Wake == nil || attempt >= attempts || ctx.Err() != nil {
			if err != nil && wakeErr != nil {
				// Why the gateway could not be started says more than
				// "connection refused".
				return nil, nil, wakeErr
			}
			return req, resp, err
		}
		if resp != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
		}
		if stopping {
			// The listener is still there for a moment: Wake would find
			// it reachable and start nothing.
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * b.initPause):
			}
		}
		if wakeErr = b.opts.Wake(ctx); wakeErr != nil {
			// A gateway that is still stopping can keep the new one from
			// starting (it holds the dashboard's port until it is done):
			// for an initialize, try once more after a pause.
			if wakeFailures++; !isInit || wakeFailures > 1 {
				return nil, nil, wakeErr
			}
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-time.After(4 * b.initPause):
			}
		}
	}
}

// send posts one message to the gateway. limit, when not zero, bounds the
// wait for the response headers.
func (b *Bridge) send(ctx context.Context, msg []byte, isInit bool, limit time.Duration) (*http.Request, *http.Response, error) {
	var req *http.Request
	resp, err := b.do(ctx, limit, func(ctx context.Context) (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, b.opts.URL, bytes.NewReader(msg))
		if err != nil {
			return nil, err
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		b.setHeaders(r, !isInit)
		req = r
		return r, nil
	})
	return req, resp, err
}

// do sends the request build returns and waits at most limit (when not
// zero) for the response headers; the body may then take as long as it
// needs. It sends again, once, when the connection it was given changed
// whether the token may be sent (see errTokenPolicy).
func (b *Bridge) do(ctx context.Context, limit time.Duration, build func(context.Context) (*http.Request, error)) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		rctx, cancel := context.WithCancel(ctx)
		req, err := build(rctx)
		if err != nil {
			cancel()
			return nil, err
		}
		var timedOut atomic.Bool
		var timer *time.Timer
		if limit > 0 {
			timer = time.AfterFunc(limit, func() { timedOut.Store(true); cancel() })
		}
		resp, err := b.client.Do(req)
		if timer != nil {
			timer.Stop()
		}
		if err == nil {
			// The context lives as long as the body is read.
			resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
			return resp, nil
		}
		cancel()
		switch {
		case timedOut.Load() && ctx.Err() == nil:
			return nil, &headerTimeoutError{limit: limit}
		case errors.Is(err, errTokenPolicy) && attempt == 0:
			continue
		}
		return nil, err
	}
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// headerTimeoutError reports a gateway that accepted a request and then
// said nothing.
type headerTimeoutError struct{ limit time.Duration }

func (e *headerTimeoutError) Error() string {
	return fmt.Sprintf("the LeanProxy gateway did not answer within %s (is it frozen? try `leanproxy-mcp daemon restart`)", e.limit)
}

func isHeaderTimeout(err error) bool {
	var timeout *headerTimeoutError
	return errors.As(err, &timeout)
}

// isDialError reports whether err is a failure to connect, as opposed to
// one that happened after the request may have reached the gateway.
func isDialError(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// isConnectionLost reports whether err is a connection the gateway closed
// or reset before answering.
func isConnectionLost(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, net.ErrClosed)
}

// isNetworkError reports whether err came from the network, as opposed to
// one of the bridge's own findings, which say everything already.
func isNetworkError(err error) bool {
	var unproven *UnprovenError
	return !isHeaderTimeout(err) && !errors.As(err, &unproven)
}

func (b *Bridge) setHeaders(req *http.Request, withSession bool) {
	if b.opts.Token != "" && !b.noToken.Load() {
		req.Header.Set("Authorization", "Bearer "+b.opts.Token)
	}
	if !withSession {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.session != "" {
		req.Header.Set(headerSession, b.session)
	}
	if b.protocol != "" {
		req.Header.Set(headerProtocol, b.protocol)
	}
}

func (b *Bridge) rememberSession(id string, initLine []byte) {
	b.mu.Lock()
	b.session = id
	b.protocol = ""
	b.initLine = initLine
	b.listening = false
	b.mu.Unlock()
}

// relayBody writes the response to the client: one JSON document, or
// every data event of an SSE stream. For the handshake it also notes the
// negotiated protocol revision.
func (b *Bridge) relayBody(resp *http.Response, isInit bool) error {
	deliver := func(data []byte) {
		if isInit {
			b.noteProtocol(data)
		}
		b.write(data)
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return readSSE(resp.Body, deliver)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLineBytes))
	if err != nil {
		return err
	}
	if body = bytes.TrimSpace(body); len(body) > 0 {
		deliver(body)
	}
	return nil
}

func (b *Bridge) noteProtocol(data []byte) {
	var res struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"result"`
	}
	if json.Unmarshal(data, &res) == nil && res.Result.ProtocolVersion != "" {
		b.mu.Lock()
		b.protocol = res.Result.ProtocolVersion
		b.mu.Unlock()
	}
}

// readSSE calls deliver with the data of each event of an SSE stream.
func readSSE(body io.Reader, deliver func([]byte)) error {
	r := bufio.NewReaderSize(body, 64<<10)
	var data []byte
	flush := func() {
		if len(bytes.TrimSpace(data)) > 0 {
			deliver(bytes.TrimSpace(data))
		}
		data = nil
	}
	for {
		line, tooLong, err := readLine(r, maxLineBytes)
		if tooLong {
			return fmt.Errorf("bridge: event larger than %d bytes", maxLineBytes)
		}
		trimmed := bytes.TrimRight(line, "\r\n")
		switch {
		case len(trimmed) == 0:
			flush()
		case bytes.HasPrefix(trimmed, []byte("data:")):
			chunk := bytes.TrimPrefix(bytes.TrimPrefix(trimmed, []byte("data:")), []byte(" "))
			if len(data) > 0 {
				data = append(data, '\n')
			}
			data = append(data, chunk...)
		}
		if err != nil {
			flush()
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// reinitialize replays the client's handshake after the gateway lost the
// session. stale is the session id the failed request carried: when
// another goroutine already replaced it, there is nothing left to do.
func (b *Bridge) reinitialize(ctx context.Context, stale string) error {
	b.reinit.Lock()
	defer b.reinit.Unlock()

	b.mu.Lock()
	current, initLine, initialized := b.session, b.initLine, b.initializedLine
	b.mu.Unlock()
	if current != stale {
		return nil
	}
	if initLine == nil {
		return errors.New("the LeanProxy gateway does not know this session and the client never initialized")
	}
	b.log.Info("bridge: the gateway forgot the session, initializing again")

	_, resp, err := b.deliver(ctx, initLine, envelope{Method: methodInitialize, ID: json.RawMessage("0")})
	if err != nil {
		if !isNetworkError(err) {
			return err
		}
		return fmt.Errorf("cannot reach the LeanProxy gateway at %s: %w", b.opts.URL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("the LeanProxy gateway refused to initialize again: %s", resp.Status)
	}
	b.rememberSession(resp.Header.Get(headerSession), initLine)
	// The client already has its initialize result: read this one for the
	// protocol revision only.
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		_ = readSSE(resp.Body, b.noteProtocol)
	} else if body, err := io.ReadAll(io.LimitReader(resp.Body, maxLineBytes)); err == nil {
		b.noteProtocol(body)
	}
	if initialized != nil {
		if err := b.post(ctx, initialized, envelope{Method: methodInitialized}, false); err != nil {
			return err
		}
	}
	return nil
}

// startListening opens, once per session, the stream on which the gateway
// sends what it initiates (requests to the client, notifications).
func (b *Bridge) startListening(ctx context.Context) {
	b.mu.Lock()
	if b.listening || b.session == "" {
		b.mu.Unlock()
		return
	}
	b.listening = true
	session := b.session
	b.mu.Unlock()
	go b.listen(ctx, session)
}

// listen keeps the session's stream of server-initiated messages open. It
// ends with the session: when the gateway no longer knows it (the next
// request re-initializes and starts a new listener), refuses the token, or
// is gone. It never starts the gateway: a stream must not keep alive, or
// bring back, a gateway nobody is calling.
func (b *Bridge) listen(ctx context.Context, session string) {
	pause := b.listenMin
	for ctx.Err() == nil {
		b.mu.Lock()
		current := b.session
		b.mu.Unlock()
		if current != session {
			return // a new session has its own listener
		}
		resp, err := b.do(ctx, b.listenTimeout, func(ctx context.Context) (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.opts.URL, nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("Accept", "text/event-stream")
			b.setHeaders(req, true)
			return req, nil
		})
		var unproven *UnprovenError
		switch {
		case err != nil && ctx.Err() != nil:
			return
		case err != nil && (isDialError(err) || errors.As(err, &unproven)):
			b.log.Debug("bridge: the gateway is gone, the stream of server messages ends with it", "error", err)
			return
		case err != nil:
			b.log.Debug("bridge: cannot open the stream of server messages", "error", err)
		default:
			status := resp.StatusCode
			if status == http.StatusOK {
				_ = readSSE(resp.Body, b.write)
				// It worked: a stream that ends is reopened soon.
				pause = b.listenMin
			}
			_ = resp.Body.Close()
			switch status {
			case http.StatusOK:
			case http.StatusMethodNotAllowed, http.StatusNotFound:
				// No such stream, or the session is gone.
				return
			case http.StatusUnauthorized, http.StatusForbidden:
				b.log.Warn("bridge: the gateway refused the stream of server messages", "status", status)
				return
			default:
				// 409 (the previous stream is not closed yet), 5xx, ...
				b.log.Debug("bridge: the stream of server messages was not opened", "status", status)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
		pause = min(pause*2, listenRetryMax)
	}
}

// endSession tells the gateway the client is gone.
func (b *Bridge) endSession() {
	b.mu.Lock()
	session := b.session
	b.mu.Unlock()
	if session == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, b.opts.URL, nil)
	if err != nil {
		return
	}
	b.setHeaders(req, true)
	if resp, err := b.client.Do(req); err == nil {
		resp.Body.Close()
	}
}

// write sends one message to the client, as one line.
func (b *Bridge) write(data []byte) {
	// A JSON document may be pretty-printed; the stdio transport is one
	// message per line.
	var compact bytes.Buffer
	if json.Compact(&compact, data) == nil {
		data = compact.Bytes()
	}
	b.outMu.Lock()
	defer b.outMu.Unlock()
	_, _ = b.out.Write(append(data, '\n'))
}

func (b *Bridge) writeError(id json.RawMessage, cause error) {
	resp := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}{JSONRPC: "2.0", ID: id}
	resp.Error.Code = -32000
	resp.Error.Message = cause.Error()
	if data, err := json.Marshal(resp); err == nil {
		b.write(data)
	}
}

package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mmornati/leanproxy-mcp/internal/logx"
	"github.com/mmornati/leanproxy-mcp/pkg/mcp"
	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
)

// methodCancelled is the MCP notification a client sends to abandon one of
// its in-flight requests (params.requestId).
const methodCancelled = "notifications/cancelled" //nolint:misspell // MCP protocol method name

// defaultStdioShutdownGrace is how long shutdown/EOF waits for in-flight
// requests to finish before canceling them.
const defaultStdioShutdownGrace = 5 * time.Second

// stdioCancelWait bounds how long the front end waits, after canceling the
// requests still running at the end of the grace period, for them to return.
// A handler that ignores its context must not hang the shutdown forever.
const stdioCancelWait = 2 * time.Second

// requestHandler is the part of *mcp.Handler the stdio front end needs.
type requestHandler interface {
	HandleRequest(ctx context.Context, req *mcp.Request) (*mcp.Response, error)
}

// sessionOpener is implemented by handlers that keep per-client MCP session
// state (negotiated protocol version) and send notifications to clients
// (*mcp.Handler). The front end opens one session for its client.
type sessionOpener interface {
	OpenSession(notify mcp.NotifyFunc) (*mcp.ClientSession, func())
}

// jsonRPCNotification is a server-to-client notification.
type jsonRPCNotification struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// jsonRPCServerRequest is a server-to-client request (issue #308).
type jsonRPCServerRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      string          `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// marshalServerRequest encodes a server-to-client request.
func marshalServerRequest(id, method string, params json.RawMessage) ([]byte, error) {
	return json.Marshal(jsonRPCServerRequest{JSONRPC: mcp.JSONRPCVersion, ID: id, Method: method, Params: params})
}

// isClientResponse reports whether a decoded message is the client's
// answer to a server-to-client request: an id, no method, and a result or
// an error.
func isClientResponse(method string, id, result json.RawMessage, rpcErr *mcp.Error) bool {
	return method == "" && len(id) > 0 && (len(result) > 0 || rpcErr != nil)
}

// stdioFrontendOptions configures serveStdio. Zero values mean defaults.
type stdioFrontendOptions struct {
	// MaxConcurrent caps the requests handled in parallel
	// (server.max_concurrent_requests).
	MaxConcurrent int
	// ShutdownGrace is how long shutdown/EOF waits for in-flight requests.
	ShutdownGrace time.Duration
	// MaxLineBytes caps one incoming message (server.max_line_bytes). An
	// oversized line is rejected with a JSON-RPC error (id null) and
	// discarded up to its next newline; the connection stays open.
	MaxLineBytes int
	Logger       *slog.Logger
}

// stdioEnvelope decodes one incoming JSON-RPC message. ID is kept raw so an
// absent id (a notification) can be told apart from an explicit "id": null
// (a request, which gets a response with id null).
type stdioEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
	ID      json.RawMessage `json:"id"`
	// Result and Error are set on the client's answers to server-to-client
	// requests (issue #308).
	Result json.RawMessage `json:"result,omitempty"`
	Error  *mcp.Error      `json:"error,omitempty"`
}

// inflightRequest is one request being handled.
type inflightRequest struct {
	cancel context.CancelFunc
	// canceledByClient is set when a cancel notification named this
	// request; its response is then dropped, as the MCP spec says the
	// receiver should not answer a canceled request.
	canceledByClient atomic.Bool
}

// queuedRequest is a request read from stdin, waiting for (or holding) a
// concurrency slot.
type queuedRequest struct {
	req    *mcp.Request
	ctx    context.Context
	cancel context.CancelFunc
	entry  *inflightRequest
	key    string
	keyed  bool
}

// stdioFrontend is the concurrent JSON-RPC loop behind `server run --stdio`:
// one reader, a FIFO dispatcher that starts one goroutine per request
// (bounded by a semaphore), and a single mutex-protected writer that
// flushes after every message.
//
// The reader never waits for a concurrency slot: it hands requests to the
// dispatcher through queue, so it keeps reading — and handling
// cancel notifications — while every slot is busy.
type stdioFrontend struct {
	handler      requestHandler
	logger       *slog.Logger
	grace        time.Duration
	maxLineBytes int

	writeMu sync.Mutex
	w       *bufio.Writer

	sem   chan struct{}
	queue chan *queuedRequest
	wg    sync.WaitGroup

	mu       sync.Mutex
	inflight map[string]*inflightRequest

	// notifications holds the client's notifications (other than
	// cancellations and `initialized`, handled by the reader itself) for
	// the one goroutine that passes them to the handler, in order. The
	// reader never waits for the handler: a notification that takes long
	// (it may be relayed to upstream servers) must not delay the
	// cancellation that follows it.
	notifications chan *mcp.Request

	// session is the client's MCP session (nil when the handler keeps
	// none); it receives the client's answers to server-to-client
	// requests.
	session *mcp.ClientSession
}

// serveStdio reads newline-delimited JSON-RPC messages from r and writes
// responses to w, handling requests concurrently. It returns after EOF or a
// `shutdown` request, once in-flight requests have drained (or been
// canceled after the grace period). It does not close any pool: the caller
// does that after serveStdio returns.
func serveStdio(ctx context.Context, r io.Reader, w io.Writer, handler requestHandler, opts stdioFrontendOptions) error {
	maxConc := opts.MaxConcurrent
	if maxConc <= 0 {
		maxConc = migrate.DefaultMaxConcurrentRequests
	}
	grace := opts.ShutdownGrace
	if grace <= 0 {
		grace = defaultStdioShutdownGrace
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	maxLineBytes := opts.MaxLineBytes
	if maxLineBytes <= 0 {
		maxLineBytes = migrate.DefaultMaxLineBytes
	}
	f := &stdioFrontend{
		handler:      handler,
		logger:       logger,
		grace:        grace,
		maxLineBytes: maxLineBytes,
		w:            bufio.NewWriter(w),
		sem:          make(chan struct{}, maxConc),
		queue:        make(chan *queuedRequest, stdioQueueSize(maxConc)),
		inflight:     make(map[string]*inflightRequest),

		notifications: make(chan *mcp.Request, stdioNotificationQueueSize),
	}

	// One MCP session for the lifetime of this client: every request
	// carries it (negotiated protocol version), and the handler writes its
	// notifications through the same serialized writer as the responses.
	closeSession := func() {}
	if opener, ok := handler.(sessionOpener); ok {
		var session *mcp.ClientSession
		session, closeSession = opener.OpenSession(f.writeNotification)
		defer closeSession()
		// stdio is bidirectional: the relay may send this client
		// server-to-client requests (sampling, elicitation, roots).
		session.EnableRequests(f.writeRequest)
		f.session = session
		ctx = mcp.WithClientSession(ctx, session)
	}

	// Every request context derives from reqCtx so the end of the grace
	// period can cancel whatever is still running in one call.
	reqCtx, cancelAll := context.WithCancel(ctx)
	defer cancelAll()

	dispatcherDone := make(chan struct{})
	go func() {
		defer close(dispatcherDone)
		f.dispatchLoop()
	}()

	go f.notificationLoop(reqCtx)

	shutdownReq, readErr := f.readLoop(reqCtx, bufio.NewReader(r))
	close(f.queue)
	close(f.notifications)
	// Nothing more is read from the client: a server-to-client request
	// still waiting for its answer never gets one, so fail it now rather
	// than make the call that triggered it wait for the grace period.
	closeSession()

	f.drain(cancelAll)
	select {
	case <-dispatcherDone:
	case <-time.After(stdioCancelWait):
	}

	if shutdownReq != nil {
		// Answered only after the drain, so the client knows every earlier
		// request is done; the caller closes the pools after serveStdio
		// returns (the handler never does).
		f.dispatch(context.WithoutCancel(ctx), shutdownReq, nil)
	}
	return readErr
}

// readLoop reads and dispatches messages until EOF, a read error, a
// `shutdown` request (returned, not yet handled) or ctx ends.
func (f *stdioFrontend) readLoop(ctx context.Context, reader *bufio.Reader) (*mcp.Request, error) {
	for {
		line, tooLong, err := readLineCapped(reader, f.maxLineBytes)
		if tooLong {
			f.logger.Warn("stdin message exceeds server.max_line_bytes, discarding", "max_line_bytes", f.maxLineBytes)
			f.write(&mcp.Response{
				JSONRPC: mcp.JSONRPCVersion,
				Error:   mcp.NewError(mcp.ErrCodeParseError, "request exceeds maximum message size"),
				ID:      nil,
			})
		}
		if len(line) > 0 {
			if req := f.handleLine(ctx, line); req != nil {
				return req, nil
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				f.logger.Info("stdin closed, shutting down")
				return nil, nil
			}
			f.logger.Error("failed to read stdin", "error", err)
			return nil, err
		}
		if ctx.Err() != nil {
			return nil, nil
		}
	}
}

// readLineCapped reads one newline-delimited line from r. It always
// consumes through the next newline (or EOF), even when the line exceeds
// maxBytes, so the reader resynchronizes on the following message instead
// of misreading its tail as more of the oversized one. When tooLong is
// true, line is nil: the oversized content is discarded rather than
// buffered in full.
func readLineCapped(r *bufio.Reader, maxBytes int) (line []byte, tooLong bool, err error) {
	var total int
	for {
		frag, ferr := r.ReadSlice('\n')
		total += len(frag)
		if total > maxBytes {
			tooLong = true
		}
		if !tooLong {
			line = append(line, frag...)
		}
		if ferr == nil {
			return line, tooLong, nil
		}
		if !errors.Is(ferr, bufio.ErrBufferFull) {
			return nil, tooLong, ferr
		}
	}
}

// handleLine parses one line and starts handling it. It returns the request
// when it is a `shutdown` request, which the caller handles after draining.
func (f *stdioFrontend) handleLine(ctx context.Context, line []byte) *mcp.Request {
	line = trimStdioNewline(line)
	if len(bytes.TrimSpace(line)) == 0 {
		return nil
	}

	var env stdioEnvelope
	if err := json.Unmarshal(line, &env); err != nil {
		// Never log the raw line: it can carry secrets (tool arguments,
		// tokens). The length is enough to correlate.
		f.logger.Warn("failed to parse JSON-RPC request", "error", err, "bytes", len(line))
		f.write(&mcp.Response{
			JSONRPC: mcp.JSONRPCVersion,
			Error:   mcp.NewError(mcp.ErrCodeParseError, "invalid JSON-RPC request"),
			ID:      nil,
		})
		return nil
	}

	if isClientResponse(env.Method, env.ID, env.Result, env.Error) {
		// Handled inline, never queued: the request it answers may be
		// what the busy concurrency slots are waiting for.
		if !f.session.DeliverResponse(env.ID, env.Result, env.Error) {
			f.logger.Debug("dropping a response to an unknown or canceled server-to-client request")
		}
		return nil
	}

	isNotification := len(env.ID) == 0
	req := &mcp.Request{JSONRPC: env.JSONRPC, Method: env.Method, Params: env.Params}
	if !isNotification {
		var id interface{}
		if err := json.Unmarshal(env.ID, &id); err == nil {
			req.ID = id
		}
	}

	if isNotification {
		f.handleNotification(ctx, req)
		return nil
	}
	if req.Method == mcp.MethodShutdown {
		f.logger.Info("shutdown request received")
		return req
	}

	rctx, cancel := context.WithCancel(ctx)
	q := &queuedRequest{req: req, ctx: rctx, cancel: cancel, entry: &inflightRequest{cancel: cancel}}
	// Registered now, not when the request starts, so a cancel
	// notification also reaches a request still waiting for a slot.
	q.key, q.keyed = requestIDKey(req.ID)
	if q.keyed {
		f.mu.Lock()
		f.inflight[q.key] = q.entry
		f.mu.Unlock()
	}

	f.wg.Add(1)
	select {
	case f.queue <- q:
	case <-ctx.Done():
		f.finish(q)
		f.writeShuttingDown(req)
	}
	return nil
}

// stdioQueueSize bounds the requests read ahead of the concurrency cap. The
// reader only blocks when this many requests are already waiting.
func stdioQueueSize(maxConc int) int {
	return max(4*maxConc, 256)
}

// dispatchLoop starts queued requests in order, each as soon as a
// concurrency slot is free. It returns when the queue is closed and empty.
func (f *stdioFrontend) dispatchLoop() {
	for q := range f.queue {
		if q.ctx.Err() == nil {
			select {
			case f.sem <- struct{}{}:
				go f.run(q)
				continue
			case <-q.ctx.Done():
			}
		}
		// Canceled before it started: by the client (no response, per the
		// spec) or by the shutdown.
		f.finish(q)
		if !q.entry.canceledByClient.Load() {
			f.writeShuttingDown(q.req)
		} else {
			f.logger.Debug("dropping request canceled by the client before it started", "id", q.req.ID)
		}
	}
}

// run handles one request holding a concurrency slot.
func (f *stdioFrontend) run(q *queuedRequest) {
	defer func() { <-f.sem }()
	defer f.finish(q)
	// A panic while handling one request (a client message or an upstream
	// answer this proxy cannot digest) fails that request, not the
	// process and every other request with it.
	defer logx.Recover(f.logger, "stdio request "+q.req.Method, func(any) {
		f.write(&mcp.Response{
			JSONRPC: mcp.JSONRPCVersion,
			Error:   mcp.NewError(mcp.ErrCodeInternalError, "internal error"),
			ID:      q.req.ID,
		})
	})
	f.dispatch(q.ctx, q.req, q.entry)
}

// finish releases a request's bookkeeping (in-flight entry, context,
// wait group). It is called exactly once per queued request.
func (f *stdioFrontend) finish(q *queuedRequest) {
	q.cancel()
	if q.keyed {
		f.mu.Lock()
		if f.inflight[q.key] == q.entry {
			delete(f.inflight, q.key)
		}
		f.mu.Unlock()
	}
	f.wg.Done()
}

func (f *stdioFrontend) writeShuttingDown(req *mcp.Request) {
	f.write(&mcp.Response{
		JSONRPC: mcp.JSONRPCVersion,
		Error:   mcp.NewError(mcp.ErrCodeInternalError, "server is shutting down"),
		ID:      req.ID,
	})
}

// stdioNotificationQueueSize bounds the notifications waiting for the
// handler. Beyond it they are dropped: a client sending them faster than
// they are handled must not hold up the reader, nor grow memory.
const stdioNotificationQueueSize = 256

// handleNotification processes a message without an id. It never writes a
// response. A cancel notification is handled here, at once. So is
// `notifications/initialized`, which only touches the session and must be
// in effect before the request that follows it. Any other notification is
// queued for notificationLoop and its result, if any, is discarded.
func (f *stdioFrontend) handleNotification(ctx context.Context, req *mcp.Request) {
	switch req.Method {
	case methodCancelled:
		f.cancelRequest(req.Params)
	case mcp.MethodInitialized:
		f.notify(ctx, req)
	default:
		select {
		case f.notifications <- req:
		default:
			f.logger.Warn("dropping a client notification: too many are waiting to be handled", "method", req.Method, "waiting", stdioNotificationQueueSize)
		}
	}
}

// notificationLoop passes the queued notifications to the handler, one at
// a time and in order, until the queue is closed.
func (f *stdioFrontend) notificationLoop(ctx context.Context) {
	for req := range f.notifications {
		f.notify(ctx, req)
	}
}

func (f *stdioFrontend) notify(ctx context.Context, req *mcp.Request) {
	defer logx.Recover(f.logger, "stdio notification "+req.Method)
	if _, err := f.handler.HandleRequest(ctx, req); err != nil {
		f.logger.Debug("notification handler error", "method", req.Method, "error", err)
	}
}

// cancelRequest cancels the in-flight request named by params.requestId.
func (f *stdioFrontend) cancelRequest(params json.RawMessage) {
	var p struct {
		RequestID json.RawMessage `json:"requestId"`
	}
	if len(params) == 0 || json.Unmarshal(params, &p) != nil || len(p.RequestID) == 0 {
		f.logger.Debug("ignoring cancel notification without a requestId")
		return
	}
	var id interface{}
	if json.Unmarshal(p.RequestID, &id) != nil {
		return
	}
	key, ok := requestIDKey(id)
	if !ok {
		return
	}
	f.mu.Lock()
	entry := f.inflight[key]
	f.mu.Unlock()
	if entry == nil {
		// Already finished (or never existed): nothing to do, per spec.
		f.logger.Debug("cancel notification for an unknown or finished request", "id", id)
		return
	}
	f.logger.Info("canceling in-flight request", "id", id)
	entry.canceledByClient.Store(true)
	entry.cancel()
}

// dispatch runs one request through the handler and writes its response.
// entry is nil for requests that cannot be canceled by the client.
func (f *stdioFrontend) dispatch(ctx context.Context, req *mcp.Request, entry *inflightRequest) {
	resp, err := f.handler.HandleRequest(ctx, req)
	if err != nil {
		f.logger.Error("handler error", "error", err, "method", req.Method)
	}
	if entry != nil && entry.canceledByClient.Load() {
		f.logger.Debug("dropping response to a request the client canceled", "id", req.ID)
		return
	}
	if resp == nil {
		// Every request must be answered.
		resp = &mcp.Response{
			JSONRPC: mcp.JSONRPCVersion,
			Error:   mcp.NewError(mcp.ErrCodeInternalError, "internal error: no response"),
			ID:      req.ID,
		}
	}
	f.write(resp)
}

// drain waits up to the grace period for in-flight requests, then cancels
// the rest and waits (bounded) for them to return.
func (f *stdioFrontend) drain(cancelAll context.CancelFunc) {
	done := make(chan struct{})
	go func() {
		f.wg.Wait()
		close(done)
	}()

	timer := time.NewTimer(f.grace)
	defer timer.Stop()
	select {
	case <-done:
		return
	case <-timer.C:
	}

	f.mu.Lock()
	remaining := len(f.inflight)
	f.mu.Unlock()
	f.logger.Warn("shutdown grace period elapsed, canceling in-flight requests", "grace", f.grace, "remaining", remaining)
	cancelAll()

	wait := time.NewTimer(stdioCancelWait)
	defer wait.Stop()
	select {
	case <-done:
	case <-wait.C:
		f.logger.Warn("in-flight requests did not return after cancellation")
	}
}

// write marshals resp and writes it as one line, flushed, under the writer
// mutex so concurrent responses never interleave.
func (f *stdioFrontend) write(resp *mcp.Response) {
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	writeStdioResponse(f.w, resp)
}

// writeJSONLine writes data followed by a newline, without the string(data)
// copy fmt.Fprintln would make. A write error is logged, not returned: the
// caller already committed to answering and there is nothing more useful
// to do with it here.
func writeJSONLine(writer *bufio.Writer, data []byte) {
	if _, err := writer.Write(data); err != nil {
		slog.Warn("failed to write response", "error", err)
		return
	}
	if err := writer.WriteByte('\n'); err != nil {
		slog.Warn("failed to write response", "error", err)
	}
}

// writeNotification writes one server-to-client notification, serialized
// with the responses.
func (f *stdioFrontend) writeNotification(method string, params json.RawMessage) {
	data, err := json.Marshal(jsonRPCNotification{JSONRPC: mcp.JSONRPCVersion, Method: method, Params: params})
	if err != nil {
		f.logger.Error("failed to marshal notification", "method", method, "error", err)
		return
	}
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	writeJSONLine(f.w, data)
	if err := f.w.Flush(); err != nil {
		f.logger.Debug("failed to flush notification", "method", method, "error", err)
	}
}

// writeRequest writes one server-to-client request, serialized with the
// responses and notifications.
func (f *stdioFrontend) writeRequest(id, method string, params json.RawMessage) error {
	data, err := marshalServerRequest(id, method, params)
	if err != nil {
		return err
	}
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	writeJSONLine(f.w, data)
	return f.w.Flush()
}

// requestIDKey normalizes a decoded JSON-RPC id (a JSON number decodes as
// float64, a string as string) into a map key. Numbers and strings get
// distinct prefixes: 1 and "1" are different ids.
func requestIDKey(id interface{}) (string, bool) {
	switch v := id.(type) {
	case string:
		return "s:" + v, true
	case float64:
		return "n:" + strconv.FormatFloat(v, 'g', -1, 64), true
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return "n:" + v.String(), true
		}
		return "n:" + strconv.FormatFloat(f, 'g', -1, 64), true
	default:
		return "", false
	}
}

// Package stdioserver is the newline-delimited JSON-RPC loop shared by the
// standalone stdio MCP servers under servers/ (filesystem, github, postgres,
// redis). Each of them used to carry its own copy of the same loop; this
// package owns it once, together with the two guards the copies lacked:
//
//   - every tools/call runs under a deadline (LEANPROXY_TOOL_TIMEOUT), and
//   - a request line is capped in size (LEANPROXY_MAX_REQUEST_BYTES), with the
//     excess discarded as it is read rather than buffered.
package stdioserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/mmornati/leanproxy-mcp/pkg/mcp"
)

const (
	// ProtocolVersion is the MCP protocol revision the built-in servers speak.
	ProtocolVersion = "2024-11-05"

	// EnvToolTimeout names the environment variable, shared by the four
	// built-in servers, that bounds a single tools/call. It is a Go duration
	// ("45s", "2m"); "0" disables the deadline.
	EnvToolTimeout = "LEANPROXY_TOOL_TIMEOUT"
	// DefaultToolTimeout applies when EnvToolTimeout is unset or invalid.
	DefaultToolTimeout = 60 * time.Second

	// EnvMaxRequestBytes names the environment variable, shared by the four
	// built-in servers, that caps the size of one JSON-RPC request line.
	EnvMaxRequestBytes = "LEANPROXY_MAX_REQUEST_BYTES"
	// DefaultMaxRequestBytes applies when EnvMaxRequestBytes is unset or
	// invalid.
	DefaultMaxRequestBytes = 8 << 20

	// abandonGrace is how long a tools/call that has passed its deadline is
	// still waited for, so a handler that honors its context can report its
	// own (more precise) error before the loop gives up on it.
	abandonGrace = 500 * time.Millisecond

	readBufferSize = 64 << 10
)

// Options configures a Server. Name, Version, ListTools and CallTool are
// required; everything else has a default.
type Options struct {
	// Name and Version are reported in the initialize result.
	Name    string
	Version string

	Logger *slog.Logger

	// ListTools returns the tools advertised by tools/list.
	ListTools func() []mcp.Tool
	// CallTool executes one tool. Its result is JSON-encoded into a single
	// text content block.
	CallTool func(ctx context.Context, name string, args json.RawMessage) (interface{}, error)
	// MapError optionally turns a CallTool error into a JSON-RPC error. A nil
	// function, or a nil return value, yields an internal error carrying
	// err.Error().
	MapError func(err error) *mcp.Error

	// ToolTimeout bounds one tools/call. Zero means no deadline.
	ToolTimeout time.Duration
	// MaxRequestBytes caps one request line. Zero or negative means
	// DefaultMaxRequestBytes.
	MaxRequestBytes int
}

// Server is one stdio JSON-RPC session. It is not safe for concurrent use:
// requests are served strictly one at a time, in the order they are read.
type Server struct {
	opts        Options
	logger      *slog.Logger
	initialized bool
	shutdown    bool
}

// New builds a Server from opts.
func New(opts Options) *Server {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.MaxRequestBytes <= 0 {
		opts.MaxRequestBytes = DefaultMaxRequestBytes
	}
	if opts.ToolTimeout < 0 {
		opts.ToolTimeout = 0
	}
	return &Server{opts: opts, logger: opts.Logger}
}

// ToolTimeoutFromEnv reads EnvToolTimeout. An unset, unparsable or negative
// value yields DefaultToolTimeout; "0" yields 0, which disables the deadline.
func ToolTimeoutFromEnv(logger *slog.Logger) time.Duration {
	raw := os.Getenv(EnvToolTimeout)
	if raw == "" {
		return DefaultToolTimeout
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		if logger != nil {
			logger.Warn("ignoring invalid tool timeout", "env", EnvToolTimeout, "value", raw, "default", DefaultToolTimeout)
		}
		return DefaultToolTimeout
	}
	return d
}

// MaxRequestBytesFromEnv reads EnvMaxRequestBytes. An unset, unparsable or
// non-positive value yields DefaultMaxRequestBytes.
func MaxRequestBytesFromEnv(logger *slog.Logger) int {
	raw := os.Getenv(EnvMaxRequestBytes)
	if raw == "" {
		return DefaultMaxRequestBytes
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		if logger != nil {
			logger.Warn("ignoring invalid request size cap", "env", EnvMaxRequestBytes, "value", raw, "default", DefaultMaxRequestBytes)
		}
		return DefaultMaxRequestBytes
	}
	return n
}

// Initialized reports whether the client has sent initialize or the
// notifications/initialized notification.
func (s *Server) Initialized() bool { return s.initialized }

// ShutdownRequested reports whether a shutdown request has been received.
func (s *Server) ShutdownRequested() bool { return s.shutdown }

// Run serves os.Stdin/os.Stdout until stdin closes or a shutdown request
// arrives, and exits the process with status 0 on SIGINT/SIGTERM. label names
// the server in the shutdown log line.
func (s *Server) Run(label string) {
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigChan
		s.logger.Info("shutting down " + label + " server")
		os.Exit(0)
	}()

	if err := s.Serve(context.Background(), os.Stdin, os.Stdout); err != nil {
		s.logger.Error("read error", "error", err)
	}
}

// Serve reads newline-delimited JSON-RPC requests from in and writes
// responses to out until in is exhausted, ctx is canceled or a shutdown
// request arrives. It returns nil on EOF and on shutdown.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	reader := bufio.NewReaderSize(in, readBufferSize)
	writer := bufio.NewWriter(out)

	for {
		if ctx.Err() != nil {
			return nil
		}

		line, tooLong, err := readLine(reader, s.opts.MaxRequestBytes)
		if tooLong {
			s.logger.Warn("request line exceeds size cap", "max_bytes", s.opts.MaxRequestBytes)
			s.write(writer, &mcp.Response{
				JSONRPC: mcp.JSONRPCVersion,
				Error: mcp.NewError(mcp.ErrCodeInvalidRequest,
					fmt.Sprintf("request exceeds the maximum size of %d bytes (%s)", s.opts.MaxRequestBytes, EnvMaxRequestBytes)),
				ID: nil,
			})
		} else if line = TrimNewline(line); len(line) > 0 {
			s.handleLine(ctx, writer, line)
			if s.shutdown {
				return nil
			}
		}

		if err != nil {
			if errors.Is(err, io.EOF) {
				s.logger.Info("stdin closed, shutting down")
				return nil
			}
			return err
		}
	}
}

func (s *Server) handleLine(ctx context.Context, writer *bufio.Writer, line []byte) {
	var req mcp.Request
	if err := json.Unmarshal(line, &req); err != nil {
		s.logger.Warn("invalid JSON-RPC", "error", err)
		s.write(writer, &mcp.Response{
			JSONRPC: mcp.JSONRPCVersion,
			Error:   mcp.NewError(mcp.ErrCodeParseError, "invalid JSON-RPC request"),
			ID:      nil,
		})
		return
	}

	if resp := s.HandleRequest(ctx, &req); resp != nil {
		s.write(writer, resp)
	}
}

// readLine returns the next line of r, including its trailing newline when
// there is one. A line longer than limit bytes is reported with tooLong set
// and no content: its remainder is consumed and discarded chunk by chunk, so
// an oversize request never occupies more than the reader's buffer.
func readLine(r *bufio.Reader, limit int) (line []byte, tooLong bool, err error) {
	for {
		chunk, readErr := r.ReadSlice('\n')
		if !tooLong {
			if len(line)+len(chunk) > limit+2 { // +2: the "\r\n" terminator is not payload
				tooLong = true
				line = nil
			} else {
				line = append(line, chunk...)
			}
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		if tooLong {
			return nil, true, readErr
		}
		if len(TrimNewline(line)) > limit {
			return nil, true, readErr
		}
		return line, false, readErr
	}
}

// HandleRequest dispatches one decoded request and returns its response, or
// nil when none is due (the initialized notification, shutdown).
func (s *Server) HandleRequest(ctx context.Context, req *mcp.Request) *mcp.Response {
	switch req.Method {
	case "initialize":
		return s.handleInitialize(req)
	case "notifications/initialized":
		s.initialized = true
		s.logger.Info("client initialized")
		return nil
	case "tools/list":
		return s.handleToolsList(req)
	case "tools/call":
		return s.handleToolsCall(ctx, req)
	case "ping":
		return result(req, map[string]string{"status": "ok"})
	case "shutdown":
		s.logger.Info("shutdown requested")
		s.shutdown = true
		return nil
	default:
		return failure(req, mcp.NewError(mcp.ErrCodeMethodNotFound, fmt.Sprintf("method not found: %s", req.Method)))
	}
}

func (s *Server) handleInitialize(req *mcp.Request) *mcp.Response {
	s.initialized = true
	return result(req, mcp.InitializeResult{
		ProtocolVersion: ProtocolVersion,
		Capabilities: mcp.ServerCapabilities{
			Tools: &mcp.ToolsCapability{ListChanged: false},
		},
		ServerInfo: mcp.ServerInfo{
			Name:    s.opts.Name,
			Version: s.opts.Version,
		},
	})
}

func (s *Server) handleToolsList(req *mcp.Request) *mcp.Response {
	tools := s.opts.ListTools()
	if tools == nil {
		tools = []mcp.Tool{}
	}
	return result(req, mcp.ToolsListResult{Tools: tools})
}

func (s *Server) handleToolsCall(ctx context.Context, req *mcp.Request) *mcp.Response {
	var params mcp.ToolsCallParams
	if req.Params != nil {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return failure(req, mcp.NewError(mcp.ErrCodeInvalidParams, fmt.Sprintf("invalid params: %v", err)))
		}
	}
	if params.Name == "" {
		return failure(req, mcp.NewError(mcp.ErrCodeInvalidParams, "tool name is required"))
	}

	value, err := s.callWithDeadline(ctx, params.Name, params.Arguments)
	if err != nil {
		var rpcErr *mcp.Error
		if s.opts.MapError != nil {
			rpcErr = s.opts.MapError(err)
		}
		if rpcErr == nil {
			rpcErr = mcp.NewError(mcp.ErrCodeInternalError, err.Error())
		}
		return failure(req, rpcErr)
	}

	resultBytes, err := json.Marshal(value)
	if err != nil {
		return failure(req, mcp.NewError(mcp.ErrCodeInternalError, fmt.Sprintf("marshal result: %v", err)))
	}

	return result(req, mcp.ToolsCallResult{
		Content: []mcp.ContentBlock{
			{Type: "text", Text: string(resultBytes)},
		},
	})
}

// ErrToolTimeout is returned (wrapped) for a tools/call that was abandoned
// because it did not return after its deadline.
var ErrToolTimeout = errors.New("tool call timed out")

type callOutcome struct {
	value interface{}
	err   error
}

// callWithDeadline runs the tool under the configured deadline. The deadline
// is handed to the tool through its context; a tool that ignores the context
// (a blocking syscall, say) is abandoned after a short grace period so the
// loop can answer and keep serving. An abandoned call keeps its goroutine
// until the tool itself returns.
func (s *Server) callWithDeadline(parent context.Context, name string, args json.RawMessage) (interface{}, error) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := parent, context.CancelFunc(func() {})
	if s.opts.ToolTimeout > 0 {
		ctx, cancel = context.WithTimeout(parent, s.opts.ToolTimeout)
	}
	defer cancel()

	done := make(chan callOutcome, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				s.logger.Error("tool panicked", "tool", name, "panic", r)
				done <- callOutcome{err: fmt.Errorf("tool %q failed unexpectedly", name)}
			}
		}()
		value, err := s.opts.CallTool(ctx, name, args)
		done <- callOutcome{value: value, err: err}
	}()

	select {
	case out := <-done:
		return out.value, out.err
	case <-ctx.Done():
	}

	grace := time.NewTimer(abandonGrace)
	defer grace.Stop()
	select {
	case out := <-done:
		return out.value, out.err
	case <-grace.C:
	}

	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		s.logger.Warn("tool call abandoned after deadline", "tool", name, "timeout", s.opts.ToolTimeout)
		return nil, fmt.Errorf("%w after %s (%s)", ErrToolTimeout, s.opts.ToolTimeout, EnvToolTimeout)
	}
	return nil, ctx.Err()
}

func (s *Server) write(writer *bufio.Writer, resp *mcp.Response) {
	data, err := json.Marshal(resp)
	if err != nil {
		s.logger.Error("marshal response", "error", err)
		return
	}
	if _, err := writer.Write(append(data, '\n')); err != nil {
		s.logger.Error("write response", "error", err)
		return
	}
	if err := writer.Flush(); err != nil {
		s.logger.Error("flush response", "error", err)
	}
}

func result(req *mcp.Request, value interface{}) *mcp.Response {
	data, err := json.Marshal(value)
	if err != nil {
		return failure(req, mcp.NewError(mcp.ErrCodeInternalError, fmt.Sprintf("marshal result: %v", err)))
	}
	return &mcp.Response{JSONRPC: mcp.JSONRPCVersion, Result: data, ID: req.ID}
}

func failure(req *mcp.Request, rpcErr *mcp.Error) *mcp.Response {
	return &mcp.Response{JSONRPC: mcp.JSONRPCVersion, Error: rpcErr, ID: req.ID}
}

// TrimNewline strips one trailing "\n" or "\r\n".
func TrimNewline(data []byte) []byte {
	if len(data) > 0 && data[len(data)-1] == '\n' {
		data = data[:len(data)-1]
	}
	if len(data) > 0 && data[len(data)-1] == '\r' {
		data = data[:len(data)-1]
	}
	return data
}

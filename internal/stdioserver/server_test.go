package stdioserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mmornati/leanproxy-mcp/pkg/mcp"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func echoServer(mutate func(*Options)) *Server {
	opts := Options{
		Name:    "test-server",
		Version: "9.9.9",
		Logger:  quietLogger(),
		ListTools: func() []mcp.Tool {
			return []mcp.Tool{{Name: "echo", Description: "echo", InputSchema: json.RawMessage(`{"type":"object"}`)}}
		},
		CallTool: func(_ context.Context, name string, args json.RawMessage) (interface{}, error) {
			return map[string]interface{}{"tool": name, "args": json.RawMessage(args)}, nil
		},
	}
	if mutate != nil {
		mutate(&opts)
	}
	return New(opts)
}

// serve runs input through a fresh loop and returns the decoded responses.
func serve(t *testing.T, s *Server, input string) []mcp.Response {
	t.Helper()
	var out bytes.Buffer
	if err := s.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	responses := make([]mcp.Response, 0, 8)
	scanner := bufio.NewScanner(&out)
	scanner.Buffer(make([]byte, 0, 64<<10), 64<<20)
	for scanner.Scan() {
		var resp mcp.Response
		if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
			t.Fatalf("response is not JSON: %v: %q", err, scanner.Text())
		}
		responses = append(responses, resp)
	}
	return responses
}

func TestServe_InitializeListCallPing(t *testing.T) {
	s := echoServer(nil)
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize"}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		``,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"echo","arguments":{"a":1}}}` + "\r",
		`{"jsonrpc":"2.0","id":4,"method":"ping"}`,
	}, "\n") // deliberately no trailing newline: the last line must still be served

	responses := serve(t, s, input)
	if len(responses) != 4 {
		t.Fatalf("got %d responses, want 4 (the notification and the blank line get none)", len(responses))
	}
	if !s.Initialized() {
		t.Error("expected the session to be initialized")
	}

	var init mcp.InitializeResult
	if err := json.Unmarshal(responses[0].Result, &init); err != nil {
		t.Fatalf("initialize result: %v", err)
	}
	if init.ServerInfo.Name != "test-server" || init.ServerInfo.Version != "9.9.9" || init.ProtocolVersion != ProtocolVersion {
		t.Errorf("unexpected initialize result: %+v", init)
	}

	var list mcp.ToolsListResult
	if err := json.Unmarshal(responses[1].Result, &list); err != nil {
		t.Fatalf("tools/list result: %v", err)
	}
	if len(list.Tools) != 1 || list.Tools[0].Name != "echo" {
		t.Errorf("unexpected tools: %+v", list.Tools)
	}

	var call mcp.ToolsCallResult
	if err := json.Unmarshal(responses[2].Result, &call); err != nil {
		t.Fatalf("tools/call result: %v", err)
	}
	if len(call.Content) != 1 || call.Content[0].Type != "text" || call.Content[0].Text != `{"args":{"a":1},"tool":"echo"}` {
		t.Errorf("unexpected tools/call content: %+v", call.Content)
	}
	if responses[2].ID != float64(3) {
		t.Errorf("id = %v, want 3", responses[2].ID)
	}

	if string(responses[3].Result) != `{"status":"ok"}` {
		t.Errorf("ping result = %s", responses[3].Result)
	}
}

func TestServe_WireErrors(t *testing.T) {
	s := echoServer(func(o *Options) {
		o.CallTool = func(context.Context, string, json.RawMessage) (interface{}, error) {
			return nil, errors.New("boom")
		}
	})
	input := strings.Join([]string{
		`not json`,
		`{"jsonrpc":"2.0","id":1,"method":"nope"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":""}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":"oops"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"x"}}`,
	}, "\n") + "\n"

	responses := serve(t, s, input)
	want := []struct {
		code int
		msg  string
		id   interface{}
	}{
		{mcp.ErrCodeParseError, "invalid JSON-RPC request", nil},
		{mcp.ErrCodeMethodNotFound, "method not found: nope", float64(1)},
		{mcp.ErrCodeInvalidParams, "tool name is required", float64(2)},
		{mcp.ErrCodeInvalidParams, "invalid params:", float64(3)},
		{mcp.ErrCodeInternalError, "boom", float64(4)},
	}
	if len(responses) != len(want) {
		t.Fatalf("got %d responses, want %d", len(responses), len(want))
	}
	for i, w := range want {
		got := responses[i]
		if got.Error == nil {
			t.Fatalf("response %d: expected an error", i)
		}
		if got.Error.Code != w.code || !strings.Contains(got.Error.Message, w.msg) || got.ID != w.id {
			t.Errorf("response %d = code %d %q id %v, want code %d %q id %v",
				i, got.Error.Code, got.Error.Message, got.ID, w.code, w.msg, w.id)
		}
	}
}

func TestServe_MapError(t *testing.T) {
	sentinel := errors.New("rate limited")
	s := echoServer(func(o *Options) {
		o.CallTool = func(_ context.Context, name string, _ json.RawMessage) (interface{}, error) {
			if name == "limited" {
				return nil, sentinel
			}
			return nil, errors.New("plain")
		}
		o.MapError = func(err error) *mcp.Error {
			if errors.Is(err, sentinel) {
				return mcp.NewError(mcp.ErrCodeServerError, "mapped: "+err.Error())
			}
			return nil
		}
	})
	responses := serve(t, s,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"limited"}}`+"\n"+
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"other"}}`+"\n")
	if len(responses) != 2 {
		t.Fatalf("got %d responses, want 2", len(responses))
	}
	if responses[0].Error.Code != mcp.ErrCodeServerError || responses[0].Error.Message != "mapped: rate limited" {
		t.Errorf("mapped error = %+v", responses[0].Error)
	}
	if responses[1].Error.Code != mcp.ErrCodeInternalError || responses[1].Error.Message != "plain" {
		t.Errorf("unmapped error = %+v", responses[1].Error)
	}
}

func TestServe_ShutdownStopsTheLoop(t *testing.T) {
	s := echoServer(nil)
	responses := serve(t, s,
		`{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n"+
			`{"jsonrpc":"2.0","id":2,"method":"shutdown"}`+"\n"+
			`{"jsonrpc":"2.0","id":3,"method":"ping"}`+"\n")
	if len(responses) != 1 {
		t.Fatalf("got %d responses, want only the ping before shutdown", len(responses))
	}
	if !s.ShutdownRequested() {
		t.Error("expected ShutdownRequested to be true")
	}
}

// oversizeReader produces `remaining` bytes without a newline, then tail,
// without ever holding the oversize line in memory itself.
type oversizeReader struct {
	remaining int
	tail      string
}

func (r *oversizeReader) Read(p []byte) (int, error) {
	if r.remaining > 0 {
		n := len(p)
		if n > r.remaining {
			n = r.remaining
		}
		for i := 0; i < n; i++ {
			p[i] = 'x'
		}
		r.remaining -= n
		return n, nil
	}
	if r.tail == "" {
		return 0, io.EOF
	}
	n := copy(p, r.tail)
	r.tail = r.tail[n:]
	return n, nil
}

func TestServe_OversizeLineIsRejectedAndLoopKeepsServing(t *testing.T) {
	const limit = 1024
	s := echoServer(func(o *Options) { o.MaxRequestBytes = limit })

	exact := `{"jsonrpc":"2.0","id":7,"method":"ping","params":{"pad":"` // padded to exactly limit bytes below
	exact += strings.Repeat("p", limit-len(exact)-3) + `"}}`
	if len(exact) != limit {
		t.Fatalf("test bug: exact line is %d bytes, want %d", len(exact), limit)
	}

	in := &oversizeReader{
		remaining: 32 << 20, // 32 MiB without a newline
		tail:      "\n" + exact + "\r\n" + exact + "x\n" + `{"jsonrpc":"2.0","id":8,"method":"ping"}` + "\n",
	}
	var out bytes.Buffer
	if err := s.Serve(context.Background(), in, &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("got %d responses, want 4: %q", len(lines), out.String())
	}
	var responses [4]mcp.Response
	for i, l := range lines {
		if err := json.Unmarshal([]byte(l), &responses[i]); err != nil {
			t.Fatalf("response %d is not JSON: %v", i, err)
		}
	}

	for _, i := range []int{0, 2} { // the 32 MiB line, and the limit+1 line
		if responses[i].Error == nil || responses[i].Error.Code != mcp.ErrCodeInvalidRequest {
			t.Fatalf("response %d: want an invalid-request error, got %+v", i, responses[i])
		}
		if !strings.Contains(responses[i].Error.Message, "maximum size of 1024 bytes") {
			t.Errorf("response %d message = %q", i, responses[i].Error.Message)
		}
		if responses[i].ID != nil {
			t.Errorf("response %d id = %v, want null", i, responses[i].ID)
		}
	}
	if responses[1].Error != nil || responses[1].ID != float64(7) {
		t.Errorf("a line of exactly the limit must be served, got %+v", responses[1])
	}
	if responses[3].Error != nil || responses[3].ID != float64(8) {
		t.Errorf("the loop must keep serving after an oversize line, got %+v", responses[3])
	}
}

func TestReadLine_DoesNotBufferOversizeLine(t *testing.T) {
	const limit = 4096
	r := bufio.NewReaderSize(&oversizeReader{remaining: 8 << 20, tail: "\nnext\n"}, readBufferSize)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	line, tooLong, err := readLine(r, limit)
	runtime.ReadMemStats(&after)
	if !tooLong || line != nil || err != nil {
		t.Fatalf("readLine = (%d bytes, tooLong=%v, err=%v), want (nil, true, nil)", len(line), tooLong, err)
	}
	// Buffering the 8 MiB line would allocate at least 8 MiB; discarding it
	// allocates no more than the few slices that grow up to the limit.
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
		t.Errorf("readLine allocated %d bytes for an oversize line; it should discard, not buffer", allocated)
	}

	line, tooLong, err = readLine(r, limit)
	if tooLong || err != nil || string(line) != "next\n" {
		t.Errorf("after an oversize line: (%q, %v, %v), want the following line intact", line, tooLong, err)
	}
}

func TestToolsCall_DeadlineReachesTheTool(t *testing.T) {
	s := echoServer(func(o *Options) {
		o.ToolTimeout = 30 * time.Millisecond
		o.CallTool = func(ctx context.Context, _ string, _ json.RawMessage) (interface{}, error) {
			if _, ok := ctx.Deadline(); !ok {
				return nil, errors.New("no deadline on the tool context")
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
	})
	start := time.Now()
	resp := s.HandleRequest(context.Background(), &mcp.Request{
		JSONRPC: "2.0", Method: "tools/call", ID: float64(1),
		Params: json.RawMessage(`{"name":"slow"}`),
	})
	if resp == nil || resp.Error == nil {
		t.Fatalf("expected an error response, got %+v", resp)
	}
	if !strings.Contains(resp.Error.Message, "deadline exceeded") {
		t.Errorf("message = %q, want the tool's own deadline error", resp.Error.Message)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("call took %v", elapsed)
	}
}

func TestToolsCall_ToolIgnoringContextIsAbandoned(t *testing.T) {
	release := make(chan struct{})
	defer close(release)

	s := echoServer(func(o *Options) {
		o.ToolTimeout = 30 * time.Millisecond
		o.CallTool = func(_ context.Context, name string, _ json.RawMessage) (interface{}, error) {
			if name == "stuck" {
				<-release // ignores its context, like a blocking syscall
			}
			return "ok", nil
		}
	})

	input := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"stuck"}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"fine"}}` + "\n"

	done := make(chan []mcp.Response, 1)
	go func() { done <- serve(t, s, input) }()

	select {
	case responses := <-done:
		if len(responses) != 2 {
			t.Fatalf("got %d responses, want 2", len(responses))
		}
		if responses[0].Error == nil || !strings.Contains(responses[0].Error.Message, "tool call timed out after 30ms") {
			t.Errorf("stuck call = %+v, want a timeout error", responses[0])
		}
		if responses[1].Error != nil {
			t.Errorf("the call after a stuck one must succeed, got %+v", responses[1].Error)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the loop hung behind a tool that ignores its context")
	}
}

func TestToolsCall_NoDeadlineWhenTimeoutIsZero(t *testing.T) {
	s := echoServer(func(o *Options) {
		o.ToolTimeout = 0
		o.CallTool = func(ctx context.Context, _ string, _ json.RawMessage) (interface{}, error) {
			_, has := ctx.Deadline()
			return has, nil
		}
	})
	// A nil parent context is what the per-server tests historically passed.
	resp := s.HandleRequest(nil, &mcp.Request{ //nolint:staticcheck // nil context on purpose
		JSONRPC: "2.0", Method: "tools/call", ID: float64(1), Params: json.RawMessage(`{"name":"x"}`),
	})
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	if !strings.Contains(string(resp.Result), `"text":"false"`) {
		t.Errorf("result = %s, want no deadline", resp.Result)
	}
}

func TestToolsCall_PanicBecomesAnError(t *testing.T) {
	s := echoServer(func(o *Options) {
		o.CallTool = func(context.Context, string, json.RawMessage) (interface{}, error) {
			panic("secret internal detail")
		}
	})
	resp := s.HandleRequest(context.Background(), &mcp.Request{
		JSONRPC: "2.0", Method: "tools/call", ID: float64(1), Params: json.RawMessage(`{"name":"x"}`),
	})
	if resp == nil || resp.Error == nil {
		t.Fatalf("expected an error response, got %+v", resp)
	}
	if strings.Contains(resp.Error.Message, "secret internal detail") {
		t.Errorf("panic value leaked to the client: %q", resp.Error.Message)
	}
}

func TestToolTimeoutFromEnv(t *testing.T) {
	cases := []struct {
		value string
		want  time.Duration
	}{
		{"", DefaultToolTimeout},
		{"45s", 45 * time.Second},
		{"0", 0},
		{"-5s", DefaultToolTimeout},
		{"soon", DefaultToolTimeout},
		{"30", DefaultToolTimeout}, // a bare number is not a Go duration
	}
	for _, tc := range cases {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv(EnvToolTimeout, tc.value)
			if got := ToolTimeoutFromEnv(quietLogger()); got != tc.want {
				t.Errorf("ToolTimeoutFromEnv(%q) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}

func TestMaxRequestBytesFromEnv(t *testing.T) {
	cases := []struct {
		value string
		want  int
	}{
		{"", DefaultMaxRequestBytes},
		{"1048576", 1 << 20},
		{"0", DefaultMaxRequestBytes},
		{"-1", DefaultMaxRequestBytes},
		{"big", DefaultMaxRequestBytes},
	}
	for _, tc := range cases {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv(EnvMaxRequestBytes, tc.value)
			if got := MaxRequestBytesFromEnv(quietLogger()); got != tc.want {
				t.Errorf("MaxRequestBytesFromEnv(%q) = %d, want %d", tc.value, got, tc.want)
			}
		})
	}
}

func TestTrimNewline(t *testing.T) {
	tests := []struct{ input, want string }{
		{"hello\n", "hello"},
		{"hello\r\n", "hello"},
		{"hello", "hello"},
		{"", ""},
		{"\n", ""},
	}
	for _, tt := range tests {
		if got := string(TrimNewline([]byte(tt.input))); got != tt.want {
			t.Errorf("TrimNewline(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

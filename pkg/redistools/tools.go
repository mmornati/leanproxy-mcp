package redistools

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	toolGet    = "redis_get"
	toolSet    = "redis_set"
	toolDelete = "redis_delete"
	toolKeys   = "redis_keys"
	toolExists = "redis_exists"

	DefaultPoolSize = 10

	// DefaultDialTimeout bounds the initial TCP connect (and the AUTH/SELECT
	// handshake that follows it) when opening or re-opening a connection.
	DefaultDialTimeout = 5 * time.Second
	// DefaultCommandTimeout is the read/write deadline applied to every
	// command sent over a pooled connection, so a server that stops
	// responding cannot hang a caller (or a pool slot) forever.
	DefaultCommandTimeout = 5 * time.Second
	// DefaultMaxBulkLen caps how large a single RESP bulk string ($n) the
	// client will allocate for. A server (or a man-in-the-middle without
	// TLS) advertising a bigger length gets an error instead of an
	// unbounded allocation.
	DefaultMaxBulkLen = 16 * 1024 * 1024
	// DefaultMaxArrayLen caps how many elements a single RESP array (*n)
	// the client will allocate for, for the same reason.
	DefaultMaxArrayLen = 1_000_000
	// maxLineLen bounds a single-line RESP reply (+, -, :, the length
	// prefix of $ and *) so a server that never sends "\n" cannot make the
	// client grow an unbounded buffer one byte at a time.
	maxLineLen = 64 * 1024

	// DefaultMaxKeys is the hard cap on how many keys one redis_keys call
	// returns. A result cut short by it carries "truncated": true.
	DefaultMaxKeys = 10000
	// scanCount is the COUNT hint sent with every SCAN: how many keyspace
	// slots Redis examines per round trip. It bounds how long a single SCAN
	// can occupy the server, which is the whole point of not using KEYS.
	scanCount = 1000
	// maxScanIterations bounds the number of SCAN round trips one redis_keys
	// call makes (scanCount * maxScanIterations keyspace slots at most), so a
	// selective pattern over a huge keyspace cannot loop for minutes.
	maxScanIterations = 1000
	// scanBudget bounds the wall-clock time of one redis_keys call.
	scanBudget = 10 * time.Second
)

type ToolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type ToolHandler func(ctx context.Context, args json.RawMessage) (interface{}, error)

type Config struct {
	Address  string `json:"address"`
	Password string `json:"password"`
	PoolSize int    `json:"pool_size"`
	DB       int    `json:"db"`
	UseTLS   bool   `json:"use_tls"`

	// DialTimeout bounds a (re)connect, including the AUTH/SELECT handshake.
	DialTimeout time.Duration `json:"dial_timeout"`
	// CommandTimeout is the read/write deadline applied to every command.
	CommandTimeout time.Duration `json:"command_timeout"`
	// MaxBulkLen caps the size the client will allocate for a RESP bulk
	// string reply. 0 uses DefaultMaxBulkLen; a negative value disables
	// the cap (not recommended).
	MaxBulkLen int64 `json:"max_bulk_len"`
	// MaxArrayLen caps the number of elements the client will allocate for
	// a RESP array reply. 0 uses DefaultMaxArrayLen; a negative value
	// disables the cap (not recommended).
	MaxArrayLen int64 `json:"max_array_len"`
	// MaxKeys caps how many keys redis_keys returns. 0 or negative uses
	// DefaultMaxKeys.
	MaxKeys int `json:"max_keys"`
	// ReadOnly disables the tools that mutate data (redis_set, redis_delete):
	// they are neither advertised nor callable. Defaults to true: the server
	// only becomes able to write when an operator explicitly opts out via
	// LEANPROXY_REDIS_READ_ONLY=false.
	ReadOnly bool `json:"read_only"`
}

func DefaultConfig() Config {
	return Config{
		Address:        "127.0.0.1:6379",
		PoolSize:       DefaultPoolSize,
		DB:             0,
		DialTimeout:    DefaultDialTimeout,
		CommandTimeout: DefaultCommandTimeout,
		MaxBulkLen:     DefaultMaxBulkLen,
		MaxArrayLen:    DefaultMaxArrayLen,
		MaxKeys:        DefaultMaxKeys,
		ReadOnly:       true,
	}
}

type pooledConn struct {
	conn net.Conn
	mu   sync.Mutex
}

type RedisClient struct {
	config Config
	logger *slog.Logger
	pool   chan *pooledConn
	tools  map[string]ToolHandler
	// mu is held exclusively only while closing the pool channel (Close),
	// and with a read lock while returning a connection to it (release).
	// That ordering is what makes it safe to send on c.pool from many
	// goroutines while Close concurrently closes it: release always
	// observes `closed` and the channel-closed state consistently. It is
	// never held while receiving from c.pool (that would let a caller
	// waiting for a free connection block Close and every other caller
	// behind it, which is the deadlock this replaces).
	mu     sync.RWMutex
	closed atomic.Bool
}

func NewRedisClient(logger *slog.Logger, cfg Config) (*RedisClient, error) {
	if cfg.Address == "" {
		cfg.Address = "127.0.0.1:6379"
	}
	if cfg.PoolSize <= 0 {
		cfg.PoolSize = DefaultPoolSize
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = DefaultDialTimeout
	}
	if cfg.CommandTimeout <= 0 {
		cfg.CommandTimeout = DefaultCommandTimeout
	}
	if cfg.MaxBulkLen == 0 {
		cfg.MaxBulkLen = DefaultMaxBulkLen
	}
	if cfg.MaxArrayLen == 0 {
		cfg.MaxArrayLen = DefaultMaxArrayLen
	}
	if cfg.MaxKeys <= 0 {
		cfg.MaxKeys = DefaultMaxKeys
	}

	client := &RedisClient{
		config: cfg,
		logger: logger,
		pool:   make(chan *pooledConn, cfg.PoolSize),
	}

	for i := 0; i < cfg.PoolSize; i++ {
		conn, err := client.dial()
		if err != nil {
			client.Close()
			return nil, fmt.Errorf("dial redis (conn %d/%d): %w", i+1, cfg.PoolSize, err)
		}
		client.pool <- &pooledConn{conn: conn}
	}

	client.registerTools()

	logger.Info("redis client initialized",
		"address", cfg.Address,
		"pool_size", cfg.PoolSize,
		"db", cfg.DB,
		"read_only", cfg.ReadOnly,
	)
	return client, nil
}

// registerTools builds the callable tool set. The write tools are registered
// only when the client is not read-only, so in read-only mode calling them
// fails exactly like calling a tool that does not exist.
func (c *RedisClient) registerTools() {
	c.tools = map[string]ToolHandler{
		toolGet:    c.handleGet,
		toolKeys:   c.handleKeys,
		toolExists: c.handleExists,
	}
	if !c.config.ReadOnly {
		c.tools[toolSet] = c.handleSet
		c.tools[toolDelete] = c.handleDelete
	}
}

// IsReadOnly reports whether the write tools are disabled.
func (c *RedisClient) IsReadOnly() bool {
	return c.config.ReadOnly
}

func (c *RedisClient) dial() (net.Conn, error) {
	dialer := &net.Dialer{Timeout: c.config.DialTimeout}
	var conn net.Conn
	var err error
	if c.config.UseTLS {
		conn, err = tls.DialWithDialer(dialer, "tcp", c.config.Address, &tls.Config{
			InsecureSkipVerify: false,
			MinVersion:         tls.VersionTLS12,
		})
	} else {
		conn, err = dialer.Dial("tcp", c.config.Address)
	}
	if err != nil {
		return nil, err
	}

	// Bound the AUTH/SELECT handshake too: without a deadline a server that
	// accepts the TCP connection but never replies would hang here forever.
	if err := conn.SetDeadline(time.Now().Add(c.config.DialTimeout)); err != nil {
		conn.Close()
		return nil, fmt.Errorf("set handshake deadline: %w", err)
	}

	if c.config.Password != "" {
		if err := c.writeCommand(conn, "AUTH", c.config.Password); err != nil {
			conn.Close()
			return nil, fmt.Errorf("auth: %w", err)
		}
		if _, err := c.readResponse(conn); err != nil {
			conn.Close()
			return nil, fmt.Errorf("auth response: %w", err)
		}
	}

	if c.config.DB != 0 {
		if err := c.writeCommand(conn, "SELECT", strconv.Itoa(c.config.DB)); err != nil {
			conn.Close()
			return nil, fmt.Errorf("select db: %w", err)
		}
		if _, err := c.readResponse(conn); err != nil {
			conn.Close()
			return nil, fmt.Errorf("select db response: %w", err)
		}
	}

	// Clear the handshake deadline; withConn sets a fresh one per command.
	if err := conn.SetDeadline(time.Time{}); err != nil {
		conn.Close()
		return nil, fmt.Errorf("clear handshake deadline: %w", err)
	}

	return conn, nil
}

func (c *RedisClient) Close() {
	c.mu.Lock()
	if !c.closed.CompareAndSwap(false, true) {
		c.mu.Unlock()
		return
	}
	close(c.pool)
	c.mu.Unlock()

	for pc := range c.pool {
		pc.mu.Lock()
		if pc.conn != nil {
			pc.conn.Close()
		}
		pc.mu.Unlock()
	}
}

func (c *RedisClient) GetTools() []ToolDefinition {
	tools := []ToolDefinition{
		{
			Name:        toolGet,
			Description: "Get the value of a Redis key.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"key": {"type": "string", "description": "Redis key name"}
				},
				"required": ["key"]
			}`),
		},
	}

	if !c.config.ReadOnly {
		tools = append(tools,
			ToolDefinition{
				Name:        toolSet,
				Description: "Set a Redis key to a value with optional TTL.",
				InputSchema: json.RawMessage(`{
					"type": "object",
					"properties": {
						"key": {"type": "string", "description": "Redis key name"},
						"value": {"type": "string", "description": "Value to set"},
						"ttl_seconds": {"type": "integer", "description": "Optional TTL in seconds"}
					},
					"required": ["key", "value"]
				}`),
			},
			ToolDefinition{
				Name:        toolDelete,
				Description: "Delete one or more Redis keys.",
				InputSchema: json.RawMessage(`{
					"type": "object",
					"properties": {
						"keys": {
							"type": "array",
							"items": {"type": "string"},
							"description": "Keys to delete"
						}
					},
					"required": ["keys"]
				}`),
			},
		)
	}

	tools = append(tools,
		ToolDefinition{
			Name:        toolKeys,
			Description: "Find keys matching a glob pattern. Iterates with SCAN and returns a bounded number of keys; \"truncated\" is true when the listing was cut short.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"pattern": {"type": "string", "description": "Glob pattern (e.g. user:*)"}
				},
				"required": ["pattern"]
			}`),
		},
		ToolDefinition{
			Name:        toolExists,
			Description: "Check if one or more keys exist in Redis.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"keys": {
						"type": "array",
						"items": {"type": "string"},
						"description": "Keys to check"
					}
				},
				"required": ["keys"]
			}`),
		},
	)

	return tools
}

func (c *RedisClient) CallTool(ctx context.Context, name string, args json.RawMessage) (interface{}, error) {
	handler, ok := c.tools[name]
	if !ok {
		return nil, fmt.Errorf("unknown tool: %s", name)
	}
	return handler(ctx, args)
}

// withConn borrows a pooled connection, runs fn on it and always returns a
// slot to the pool afterwards — including when fn fails and re-dialing to
// replace the broken connection also fails. That "always return the slot" is
// what stops the pool from draining under repeated failures: every borrow is
// matched by exactly one release, on every path, so Close can always collect
// every slot back and return promptly instead of blocking forever.
//
// It never holds c.mu while receiving from c.pool. Holding it there is what
// used to deadlock: a caller blocked on <-c.pool while holding c.mu, and
// Close (which needs c.mu to close the pool channel) could then never run,
// so nothing already in flight could finish releasing its slot either.
func (c *RedisClient) withConn(ctx context.Context, fn func(conn net.Conn) error) error {
	if c.closed.Load() {
		return fmt.Errorf("client is closed")
	}

	pc, ok := <-c.pool
	if !ok {
		return fmt.Errorf("client is closed")
	}

	pc.mu.Lock()
	err := c.runOnConn(ctx, pc, fn)
	pc.mu.Unlock()

	c.release(pc)
	return err
}

// runOnConn must be called with pc.mu held. It (re)dials a missing
// connection, applies the command deadline, runs fn, and on any failure
// closes the connection and tries once to replace it so the next borrower
// gets a fresh attempt rather than a permanently broken slot.
func (c *RedisClient) runOnConn(ctx context.Context, pc *pooledConn, fn func(conn net.Conn) error) error {
	if pc.conn == nil {
		newConn, dialErr := c.dial()
		if dialErr != nil {
			return fmt.Errorf("re-dial failed: %w", dialErr)
		}
		pc.conn = newConn
	}

	deadline := time.Now().Add(c.config.CommandTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	if err := pc.conn.SetDeadline(deadline); err != nil {
		pc.conn.Close()
		pc.conn = nil
		return fmt.Errorf("set command deadline: %w", err)
	}

	err := fn(pc.conn)
	if err != nil {
		pc.conn.Close()
		pc.conn = nil
		newConn, dialErr := c.dial()
		if dialErr != nil {
			return fmt.Errorf("operation failed and re-dial failed: %w (dial: %v)", err, dialErr)
		}
		pc.conn = newConn
	}
	return err
}

// release returns pc to the pool, or closes its connection if the client is
// already closed. Taking a read lock here — while Close takes a write lock
// only around closing the channel — is what makes "send on closed channel"
// impossible: a release in flight when Close runs either finishes its send
// before the channel closes, or observes `closed` already true and never
// sends at all.
func (c *RedisClient) release(pc *pooledConn) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.closed.Load() {
		pc.mu.Lock()
		if pc.conn != nil {
			pc.conn.Close()
		}
		pc.mu.Unlock()
		return
	}
	c.pool <- pc
}

func (c *RedisClient) writeCommand(conn net.Conn, args ...string) error {
	var buf strings.Builder
	buf.WriteString(fmt.Sprintf("*%d\r\n", len(args)))
	for _, arg := range args {
		buf.WriteString(fmt.Sprintf("$%d\r\n%s\r\n", len(arg), arg))
	}
	_, err := conn.Write([]byte(buf.String()))
	return err
}

func (c *RedisClient) readResponse(conn net.Conn) (interface{}, error) {
	return c.readResponseInternal(conn, 0)
}

func (c *RedisClient) readResponseInternal(conn net.Conn, depth int) (interface{}, error) {
	if depth > 10 {
		return nil, fmt.Errorf("response nesting too deep")
	}

	line, err := readLine(conn)
	if err != nil {
		return nil, err
	}
	if len(line) == 0 {
		return nil, fmt.Errorf("empty response from server")
	}

	switch line[0] {
	case '+':
		return string(line[1:]), nil
	case '-':
		return nil, fmt.Errorf("redis error: %s", string(line[1:]))
	case ':':
		n, err := strconv.ParseInt(string(line[1:]), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse integer: %w", err)
		}
		return n, nil
	case '$':
		n, err := strconv.ParseInt(string(line[1:]), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse bulk string length: %w", err)
		}
		if n < 0 {
			return nil, nil
		}
		if c.config.MaxBulkLen >= 0 && n > c.config.MaxBulkLen {
			return nil, fmt.Errorf("bulk string length %d exceeds limit %d", n, c.config.MaxBulkLen)
		}
		buf := make([]byte, n+2)
		if _, err := readFull(conn, buf); err != nil {
			return nil, fmt.Errorf("read bulk string: %w", err)
		}
		return string(buf[:n]), nil
	case '*':
		n, err := strconv.ParseInt(string(line[1:]), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse array length: %w", err)
		}
		if n < 0 {
			return nil, nil
		}
		if c.config.MaxArrayLen >= 0 && n > c.config.MaxArrayLen {
			return nil, fmt.Errorf("array length %d exceeds limit %d", n, c.config.MaxArrayLen)
		}
		result := make([]interface{}, n)
		for i := 0; i < int(n); i++ {
			result[i], err = c.readResponseInternal(conn, depth+1)
			if err != nil {
				return nil, err
			}
		}
		return result, nil
	default:
		return nil, fmt.Errorf("unknown response type: %c", line[0])
	}
}

func readLine(conn net.Conn) ([]byte, error) {
	buf := make([]byte, 0, 128)
	tmp := make([]byte, 1)
	for {
		_, err := conn.Read(tmp)
		if err != nil {
			return nil, err
		}
		if tmp[0] == '\n' {
			if len(buf) > 0 && buf[len(buf)-1] == '\r' {
				return buf[:len(buf)-1], nil
			}
			return buf, nil
		}
		if len(buf) >= maxLineLen {
			return nil, fmt.Errorf("response line exceeds %d bytes without a terminator", maxLineLen)
		}
		buf = append(buf, tmp[0])
	}
}

func readFull(conn net.Conn, buf []byte) (int, error) {
	return io.ReadFull(conn, buf)
}

type GetResult struct {
	Key   string  `json:"key"`
	Value *string `json:"value,omitempty"`
	Found bool    `json:"found"`
}

func (c *RedisClient) handleGet(ctx context.Context, args json.RawMessage) (interface{}, error) {
	var params struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if params.Key == "" {
		return nil, fmt.Errorf("'key' is required")
	}

	var result GetResult
	result.Key = params.Key

	err := c.withConn(ctx, func(conn net.Conn) error {
		if err := c.writeCommand(conn, "GET", params.Key); err != nil {
			return err
		}
		val, err := c.readResponse(conn)
		if err != nil {
			return err
		}
		if val == nil {
			result.Found = false
		} else {
			s, ok := val.(string)
			if !ok {
				return fmt.Errorf("unexpected type for GET result: %T", val)
			}
			result.Found = true
			result.Value = &s
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

type SetResult struct {
	Key    string `json:"key"`
	Status string `json:"status"`
}

func (c *RedisClient) handleSet(ctx context.Context, args json.RawMessage) (interface{}, error) {
	var params struct {
		Key        string `json:"key"`
		Value      string `json:"value"`
		TTLSeconds *int   `json:"ttl_seconds,omitempty"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if params.Key == "" {
		return nil, fmt.Errorf("'key' is required")
	}

	var result SetResult
	result.Key = params.Key

	err := c.withConn(ctx, func(conn net.Conn) error {
		var cmdArgs []string
		if params.TTLSeconds != nil && *params.TTLSeconds > 0 {
			cmdArgs = []string{"SET", params.Key, params.Value, "EX", strconv.Itoa(*params.TTLSeconds)}
		} else {
			cmdArgs = []string{"SET", params.Key, params.Value}
		}
		if err := c.writeCommand(conn, cmdArgs...); err != nil {
			return err
		}
		val, err := c.readResponse(conn)
		if err != nil {
			return err
		}
		result.Status = fmt.Sprintf("%v", val)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

type DeleteResult struct {
	Deleted int64    `json:"deleted"`
	Keys    []string `json:"keys"`
}

func (c *RedisClient) handleDelete(ctx context.Context, args json.RawMessage) (interface{}, error) {
	var params struct {
		Keys []string `json:"keys"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if len(params.Keys) == 0 {
		return nil, fmt.Errorf("'keys' is required and must be a non-empty array")
	}

	var result DeleteResult
	result.Keys = params.Keys

	err := c.withConn(ctx, func(conn net.Conn) error {
		cmdArgs := append([]string{"DEL"}, params.Keys...)
		if err := c.writeCommand(conn, cmdArgs...); err != nil {
			return err
		}
		val, err := c.readResponse(conn)
		if err != nil {
			return err
		}
		n, ok := val.(int64)
		if !ok {
			return fmt.Errorf("unexpected type for DEL result: %T", val)
		}
		result.Deleted = n
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

type KeysResult struct {
	Pattern string   `json:"pattern"`
	Keys    []string `json:"keys"`
	Count   int      `json:"count"`
	// Truncated is true when the listing stopped before the whole keyspace
	// had been scanned: the key cap, the iteration cap, the time budget or
	// the caller's deadline was reached. More matching keys may exist.
	Truncated bool `json:"truncated"`
}

// handleKeys lists keys matching a glob pattern.
//
// It iterates with SCAN rather than KEYS. KEYS walks the entire keyspace in
// one command and blocks the (single-threaded) server for as long as that
// takes; on a large production instance a single call is an outage. SCAN
// examines scanCount slots per round trip, so other clients are served in
// between. Each round trip borrows a pooled connection afresh, which also
// gives every step its own command deadline.
//
// The result is bounded three ways (keys returned, round trips, wall-clock
// time); hitting any bound sets Truncated instead of failing, because a
// partial listing is still useful to the caller.
func (c *RedisClient) handleKeys(ctx context.Context, args json.RawMessage) (interface{}, error) {
	var params struct {
		Pattern string `json:"pattern"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if params.Pattern == "" {
		return nil, fmt.Errorf("'pattern' is required")
	}

	maxKeys := c.config.MaxKeys
	if maxKeys <= 0 {
		maxKeys = DefaultMaxKeys
	}

	result := KeysResult{Pattern: params.Pattern, Keys: []string{}}
	seen := make(map[string]struct{})
	deadline := time.Now().Add(scanBudget)
	cursor := "0"

scan:
	for iteration := 0; ; iteration++ {
		if iteration >= maxScanIterations || time.Now().After(deadline) || ctx.Err() != nil {
			result.Truncated = true
			break
		}

		next, batch, err := c.scanOnce(ctx, cursor, params.Pattern)
		if err != nil {
			return nil, err
		}

		// SCAN may return the same key more than once across iterations.
		for _, key := range batch {
			if _, dup := seen[key]; dup {
				continue
			}
			if len(result.Keys) >= maxKeys {
				result.Truncated = true
				break scan
			}
			seen[key] = struct{}{}
			result.Keys = append(result.Keys, key)
		}

		if next == "0" {
			break
		}
		cursor = next
	}

	result.Count = len(result.Keys)
	return result, nil
}

// scanOnce performs one SCAN round trip and returns the next cursor and the
// keys of this batch.
func (c *RedisClient) scanOnce(ctx context.Context, cursor, pattern string) (string, []string, error) {
	var next string
	var keys []string

	err := c.withConn(ctx, func(conn net.Conn) error {
		if err := c.writeCommand(conn, "SCAN", cursor, "MATCH", pattern, "COUNT", strconv.Itoa(scanCount)); err != nil {
			return err
		}
		val, err := c.readResponse(conn)
		if err != nil {
			return err
		}
		reply, ok := val.([]interface{})
		if !ok || len(reply) != 2 {
			return fmt.Errorf("unexpected SCAN reply: %T", val)
		}
		next, ok = reply[0].(string)
		if !ok {
			return fmt.Errorf("unexpected type for SCAN cursor: %T", reply[0])
		}
		if _, err := strconv.ParseUint(next, 10, 64); err != nil {
			return fmt.Errorf("invalid SCAN cursor %q", next)
		}
		items, ok := reply[1].([]interface{})
		if !ok && reply[1] != nil {
			return fmt.Errorf("unexpected type for SCAN keys: %T", reply[1])
		}
		keys = make([]string, 0, len(items))
		for _, item := range items {
			s, ok := item.(string)
			if !ok {
				return fmt.Errorf("unexpected type in SCAN result: %T", item)
			}
			keys = append(keys, s)
		}
		return nil
	})
	if err != nil {
		return "", nil, err
	}
	return next, keys, nil
}

type ExistsResult struct {
	Keys   []string `json:"keys"`
	Exists int64    `json:"exists"`
}

func (c *RedisClient) handleExists(ctx context.Context, args json.RawMessage) (interface{}, error) {
	var params struct {
		Keys []string `json:"keys"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if len(params.Keys) == 0 {
		return nil, fmt.Errorf("'keys' is required and must be a non-empty array")
	}

	var result ExistsResult
	result.Keys = params.Keys

	err := c.withConn(ctx, func(conn net.Conn) error {
		cmdArgs := append([]string{"EXISTS"}, params.Keys...)
		if err := c.writeCommand(conn, cmdArgs...); err != nil {
			return err
		}
		val, err := c.readResponse(conn)
		if err != nil {
			return err
		}
		n, ok := val.(int64)
		if !ok {
			return fmt.Errorf("unexpected type for EXISTS result: %T", val)
		}
		result.Exists = n
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

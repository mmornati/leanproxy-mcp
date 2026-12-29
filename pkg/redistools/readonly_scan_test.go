package redistools

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeRedis is an in-process RESP server on a loopback listener. It records
// every command it receives and implements just enough of SCAN/SET/DEL/GET
// to exercise the tools without a real Redis.
type fakeRedis struct {
	ln net.Listener

	mu       sync.Mutex
	commands [][]string
	keys     []string
	pageSize int
	// scanReply, when set, overrides the SCAN implementation.
	scanReply func(cursor string) (next string, keys []string)
}

func newFakeRedis(t *testing.T, keys []string, pageSize int) *fakeRedis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	f := &fakeRedis{ln: ln, keys: keys, pageSize: pageSize}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	return f
}

func (f *fakeRedis) client(t *testing.T, mutate func(*Config)) *RedisClient {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Address = f.ln.Addr().String()
	cfg.PoolSize = 1
	if mutate != nil {
		mutate(&cfg)
	}
	c, err := NewRedisClient(discardLogger(), cfg)
	require.NoError(t, err)
	t.Cleanup(c.Close)
	return c
}

func (f *fakeRedis) seen() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]string(nil), f.commands...)
}

func (f *fakeRedis) count(name string) int {
	n := 0
	for _, cmd := range f.seen() {
		if strings.EqualFold(cmd[0], name) {
			n++
		}
	}
	return n
}

func (f *fakeRedis) serve(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	for {
		cmd, err := readCommand(r)
		if err != nil {
			return
		}
		f.mu.Lock()
		f.commands = append(f.commands, cmd)
		f.mu.Unlock()

		var reply string
		switch strings.ToUpper(cmd[0]) {
		case "SCAN":
			next, keys := f.scan(cmd)
			var b strings.Builder
			fmt.Fprintf(&b, "*2\r\n$%d\r\n%s\r\n*%d\r\n", len(next), next, len(keys))
			for _, k := range keys {
				fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(k), k)
			}
			reply = b.String()
		case "SET":
			reply = "+OK\r\n"
		case "DEL":
			reply = fmt.Sprintf(":%d\r\n", len(cmd)-1)
		case "GET":
			reply = "$-1\r\n"
		default:
			reply = "-ERR unknown command\r\n"
		}
		if _, err := io.WriteString(conn, reply); err != nil {
			return
		}
	}
}

// scan pages through f.keys pageSize at a time; the cursor is the index of
// the next key, and "0" means the iteration is complete.
func (f *fakeRedis) scan(cmd []string) (string, []string) {
	if f.scanReply != nil {
		return f.scanReply(cmd[1])
	}
	pattern := "*"
	for i := 2; i+1 < len(cmd); i += 2 {
		if strings.EqualFold(cmd[i], "MATCH") {
			pattern = cmd[i+1]
		}
	}
	start, _ := strconv.Atoi(cmd[1])
	end := start + f.pageSize
	next := strconv.Itoa(end)
	if end >= len(f.keys) {
		end = len(f.keys)
		next = "0"
	}
	var out []string
	for _, k := range f.keys[start:end] {
		if ok, _ := path.Match(pattern, k); ok {
			out = append(out, k)
		}
	}
	return next, out
}

func readCommand(r *bufio.Reader) ([]string, error) {
	header, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(header, "*")))
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, n)
	for i := 0; i < n; i++ {
		lenLine, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		size, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(lenLine, "$")))
		if err != nil {
			return nil, err
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:size]))
	}
	return args, nil
}

func numberedKeys(prefix string, n int) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("%s%04d", prefix, i)
	}
	return keys
}

func keysCall(t *testing.T, c *RedisClient, ctx context.Context, pattern string) KeysResult {
	t.Helper()
	args, _ := json.Marshal(map[string]string{"pattern": pattern})
	out, err := c.CallTool(ctx, toolKeys, args)
	require.NoError(t, err)
	res, ok := out.(KeysResult)
	require.True(t, ok, "unexpected result type %T", out)
	return res
}

func toolNames(c *RedisClient) map[string]bool {
	names := make(map[string]bool)
	for _, tool := range c.GetTools() {
		names[tool.Name] = true
	}
	return names
}

func TestDefaultConfig_IsReadOnly(t *testing.T) {
	assert.True(t, DefaultConfig().ReadOnly, "read-only mode must default to true")
	assert.Equal(t, DefaultMaxKeys, DefaultConfig().MaxKeys)
}

func TestReadOnly_WriteToolsAreNotRegistered(t *testing.T) {
	srv := newFakeRedis(t, nil, 10)
	c := srv.client(t, nil) // DefaultConfig: read-only
	require.True(t, c.IsReadOnly())

	names := toolNames(c)
	assert.Len(t, names, 3)
	assert.True(t, names[toolGet])
	assert.True(t, names[toolKeys])
	assert.True(t, names[toolExists])
	assert.False(t, names[toolSet], "redis_set must not be advertised in read-only mode")
	assert.False(t, names[toolDelete], "redis_delete must not be advertised in read-only mode")

	setArgs, _ := json.Marshal(map[string]string{"key": "k", "value": "v"})
	_, err := c.CallTool(context.Background(), toolSet, setArgs)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown tool")

	delArgs, _ := json.Marshal(map[string][]string{"keys": {"k"}})
	_, err = c.CallTool(context.Background(), toolDelete, delArgs)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown tool")

	// A read still works, and nothing mutating ever went over the wire.
	getArgs, _ := json.Marshal(map[string]string{"key": "k"})
	_, err = c.CallTool(context.Background(), toolGet, getArgs)
	require.NoError(t, err)
	assert.Zero(t, srv.count("SET"))
	assert.Zero(t, srv.count("DEL"))
	assert.Equal(t, 1, srv.count("GET"))
}

func TestReadOnlyFalse_WriteToolsWork(t *testing.T) {
	srv := newFakeRedis(t, nil, 10)
	c := srv.client(t, func(cfg *Config) { cfg.ReadOnly = false })
	require.False(t, c.IsReadOnly())

	names := toolNames(c)
	assert.Len(t, names, 5)
	assert.True(t, names[toolSet])
	assert.True(t, names[toolDelete])

	setArgs, _ := json.Marshal(map[string]string{"key": "k", "value": "v"})
	_, err := c.CallTool(context.Background(), toolSet, setArgs)
	require.NoError(t, err)
	delArgs, _ := json.Marshal(map[string][]string{"keys": {"k"}})
	_, err = c.CallTool(context.Background(), toolDelete, delArgs)
	require.NoError(t, err)
	assert.Equal(t, 1, srv.count("SET"))
	assert.Equal(t, 1, srv.count("DEL"))
}

func TestKeys_UsesScanNeverKeys(t *testing.T) {
	keys := append(numberedKeys("user:", 250), numberedKeys("session:", 50)...)
	srv := newFakeRedis(t, keys, 100)
	c := srv.client(t, nil)

	res := keysCall(t, c, context.Background(), "user:*")
	assert.Len(t, res.Keys, 250)
	assert.Equal(t, 250, res.Count)
	assert.False(t, res.Truncated)
	assert.Equal(t, "user:*", res.Pattern)

	assert.Zero(t, srv.count("KEYS"), "the blocking KEYS command must never be sent")
	assert.Equal(t, 3, srv.count("SCAN"), "300 keys at 100 per page is three SCAN round trips")
	for _, cmd := range srv.seen() {
		require.Equal(t, []string{"MATCH", "user:*", "COUNT", strconv.Itoa(scanCount)}, cmd[2:], "SCAN arguments")
	}
}

func TestKeys_NoMatchesReturnsEmptyArray(t *testing.T) {
	srv := newFakeRedis(t, numberedKeys("a:", 5), 100)
	c := srv.client(t, nil)

	res := keysCall(t, c, context.Background(), "zzz:*")
	encoded, err := json.Marshal(res)
	require.NoError(t, err)
	assert.JSONEq(t, `{"pattern":"zzz:*","keys":[],"count":0,"truncated":false}`, string(encoded))
}

func TestKeys_HardCapSetsTruncated(t *testing.T) {
	srv := newFakeRedis(t, numberedKeys("k:", 1000), 10)
	c := srv.client(t, func(cfg *Config) { cfg.MaxKeys = 25 })

	res := keysCall(t, c, context.Background(), "*")
	assert.Len(t, res.Keys, 25)
	assert.Equal(t, 25, res.Count)
	assert.True(t, res.Truncated)
	assert.Equal(t, 3, srv.count("SCAN"), "the scan must stop as soon as the cap is exceeded, not walk all 100 pages")
}

func TestKeys_ExactlyAtCapIsNotTruncated(t *testing.T) {
	srv := newFakeRedis(t, numberedKeys("k:", 30), 10)
	c := srv.client(t, func(cfg *Config) { cfg.MaxKeys = 30 })

	res := keysCall(t, c, context.Background(), "*")
	assert.Len(t, res.Keys, 30)
	assert.False(t, res.Truncated, "a keyspace that fits exactly is complete, not truncated")
}

func TestKeys_DuplicatesFromScanAreCollapsed(t *testing.T) {
	srv := newFakeRedis(t, nil, 0)
	srv.scanReply = func(cursor string) (string, []string) {
		if cursor == "0" {
			return "7", []string{"a", "b"}
		}
		return "0", []string{"b", "c"}
	}
	c := srv.client(t, nil)

	res := keysCall(t, c, context.Background(), "*")
	assert.Equal(t, []string{"a", "b", "c"}, res.Keys)
	assert.False(t, res.Truncated)
}

func TestKeys_NeverEndingCursorIsBounded(t *testing.T) {
	srv := newFakeRedis(t, nil, 0)
	srv.scanReply = func(string) (string, []string) { return "42", nil }
	c := srv.client(t, nil)

	res := keysCall(t, c, context.Background(), "nothing-matches:*")
	assert.Empty(t, res.Keys)
	assert.True(t, res.Truncated)
	assert.Equal(t, maxScanIterations, srv.count("SCAN"))
}

func TestKeys_CanceledContextStopsTheScan(t *testing.T) {
	srv := newFakeRedis(t, nil, 0)
	ctx, cancel := context.WithCancel(context.Background())
	srv.scanReply = func(string) (string, []string) {
		cancel() // the caller gives up during the first round trip
		return "42", []string{"partial"}
	}
	c := srv.client(t, nil)

	res := keysCall(t, c, ctx, "*")
	assert.Equal(t, []string{"partial"}, res.Keys)
	assert.True(t, res.Truncated)
	assert.Equal(t, 1, srv.count("SCAN"))
}

func TestKeys_InvalidCursorIsAnError(t *testing.T) {
	srv := newFakeRedis(t, nil, 0)
	srv.scanReply = func(string) (string, []string) { return "not-a-cursor", nil }
	c := srv.client(t, nil)

	args, _ := json.Marshal(map[string]string{"pattern": "*"})
	_, err := c.CallTool(context.Background(), toolKeys, args)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid SCAN cursor")
}

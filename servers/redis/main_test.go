package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/mmornati/leanproxy-mcp/pkg/mcp"
	"github.com/mmornati/leanproxy-mcp/pkg/redistools"
)

func TestGetConfig_Defaults(t *testing.T) {
	os.Unsetenv("LEANPROXY_REDIS_ADDRESS")
	os.Unsetenv("LEANPROXY_REDIS_PASSWORD")
	os.Unsetenv("LEANPROXY_REDIS_POOL_SIZE")
	os.Unsetenv("LEANPROXY_REDIS_TLS")
	os.Unsetenv("LEANPROXY_REDIS_DIAL_TIMEOUT")
	os.Unsetenv("LEANPROXY_REDIS_COMMAND_TIMEOUT")
	os.Unsetenv("LEANPROXY_REDIS_MAX_BULK_LEN")
	os.Unsetenv("LEANPROXY_REDIS_MAX_ARRAY_LEN")
	os.Unsetenv("LEANPROXY_REDIS_MAX_KEYS")
	os.Unsetenv("LEANPROXY_REDIS_READ_ONLY")

	cfg := getConfig()
	if !cfg.ReadOnly {
		t.Error("expected read-only mode to default to true")
	}
	if cfg.MaxKeys != redistools.DefaultMaxKeys {
		t.Errorf("max keys = %d, want %d", cfg.MaxKeys, redistools.DefaultMaxKeys)
	}
	if cfg.Address != "127.0.0.1:6379" {
		t.Errorf("expected default address 127.0.0.1:6379, got %q", cfg.Address)
	}
	if cfg.PoolSize != redistools.DefaultPoolSize {
		t.Errorf("expected pool size %d, got %d", redistools.DefaultPoolSize, cfg.PoolSize)
	}
	if cfg.Password != "" {
		t.Errorf("expected empty password, got %q", cfg.Password)
	}
	if cfg.UseTLS {
		t.Error("expected TLS disabled")
	}
	if cfg.DialTimeout != redistools.DefaultDialTimeout {
		t.Errorf("dial timeout = %v, want %v", cfg.DialTimeout, redistools.DefaultDialTimeout)
	}
	if cfg.CommandTimeout != redistools.DefaultCommandTimeout {
		t.Errorf("command timeout = %v, want %v", cfg.CommandTimeout, redistools.DefaultCommandTimeout)
	}
	if cfg.MaxBulkLen != redistools.DefaultMaxBulkLen {
		t.Errorf("max bulk len = %d, want %d", cfg.MaxBulkLen, redistools.DefaultMaxBulkLen)
	}
	if cfg.MaxArrayLen != redistools.DefaultMaxArrayLen {
		t.Errorf("max array len = %d, want %d", cfg.MaxArrayLen, redistools.DefaultMaxArrayLen)
	}
}

func TestGetConfig_FromEnv(t *testing.T) {
	t.Setenv("LEANPROXY_REDIS_ADDRESS", "10.0.0.1:6380")
	t.Setenv("LEANPROXY_REDIS_PASSWORD", "secret")
	t.Setenv("LEANPROXY_REDIS_POOL_SIZE", "20")
	t.Setenv("LEANPROXY_REDIS_TLS", "true")
	t.Setenv("LEANPROXY_REDIS_DIAL_TIMEOUT", "2s")
	t.Setenv("LEANPROXY_REDIS_COMMAND_TIMEOUT", "3s")
	t.Setenv("LEANPROXY_REDIS_MAX_BULK_LEN", "1024")
	t.Setenv("LEANPROXY_REDIS_MAX_ARRAY_LEN", "10")
	t.Setenv("LEANPROXY_REDIS_MAX_KEYS", "500")
	t.Setenv("LEANPROXY_REDIS_READ_ONLY", "false")

	cfg := getConfig()
	if cfg.ReadOnly {
		t.Error("expected read-only mode to be false when LEANPROXY_REDIS_READ_ONLY=false")
	}
	if cfg.MaxKeys != 500 {
		t.Errorf("max keys = %d, want 500", cfg.MaxKeys)
	}
	if cfg.Address != "10.0.0.1:6380" {
		t.Errorf("address = %q, want 10.0.0.1:6380", cfg.Address)
	}
	if cfg.Password != "secret" {
		t.Errorf("password = %q, want secret", cfg.Password)
	}
	if cfg.PoolSize != 20 {
		t.Errorf("pool size = %d, want 20", cfg.PoolSize)
	}
	if !cfg.UseTLS {
		t.Error("expected TLS enabled")
	}
	if cfg.DialTimeout != 2*time.Second {
		t.Errorf("dial timeout = %v, want 2s", cfg.DialTimeout)
	}
	if cfg.CommandTimeout != 3*time.Second {
		t.Errorf("command timeout = %v, want 3s", cfg.CommandTimeout)
	}
	if cfg.MaxBulkLen != 1024 {
		t.Errorf("max bulk len = %d, want 1024", cfg.MaxBulkLen)
	}
	if cfg.MaxArrayLen != 10 {
		t.Errorf("max array len = %d, want 10", cfg.MaxArrayLen)
	}
}

func TestGetConfig_ReadOnlyInvalidValueKeepsDefault(t *testing.T) {
	for _, value := range []string{"not-a-bool", "no", "off", "disabled"} {
		t.Setenv("LEANPROXY_REDIS_READ_ONLY", value)
		if cfg := getConfig(); !cfg.ReadOnly {
			t.Errorf("LEANPROXY_REDIS_READ_ONLY=%q must keep the safe default (true)", value)
		}
	}
}

func TestParseInt(t *testing.T) {
	tests := []struct {
		input string
		want  int
		err   bool
	}{
		{"10", 10, false},
		{"0", 0, false},
		{"abc", 0, true},
		{"", 0, true},
		{"-1", 0, true},
	}
	for _, tt := range tests {
		got, err := parseInt(tt.input)
		if tt.err && err == nil {
			t.Errorf("parseInt(%q) expected error", tt.input)
		}
		if !tt.err && err != nil {
			t.Errorf("parseInt(%q) unexpected error: %v", tt.input, err)
		}
		if got != tt.want {
			t.Errorf("parseInt(%q) = %d, want %d", tt.input, got, tt.want)
		}
	}
}

func TestHandleInitialize(t *testing.T) {
	req := &mcp.Request{
		JSONRPC: "2.0",
		Method:  "initialize",
		ID:      float64(1),
	}
	srv := newServer(slog.Default(), nil)
	resp := srv.HandleRequest(context.Background(), req)

	if !srv.Initialized() {
		t.Error("expected initialized to be true")
	}
	if resp == nil {
		t.Fatal("expected non-nil response")
	}
	if resp.Error != nil {
		t.Fatalf("unexpected error: %v", resp.Error)
	}

	var result mcp.InitializeResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if result.ServerInfo.Name != serverName {
		t.Errorf("server name = %q, want %q", result.ServerInfo.Name, serverName)
	}
	if result.ServerInfo.Version != serverVersion {
		t.Errorf("server version = %q, want %q", result.ServerInfo.Version, serverVersion)
	}
}

func TestHandlePing(t *testing.T) {
	req := &mcp.Request{
		JSONRPC: "2.0",
		Method:  "ping",
		ID:      float64(1),
	}
	resp := newServer(slog.Default(), nil).HandleRequest(context.Background(), req)
	if resp == nil {
		t.Fatal("expected non-nil response")
	}

	var result map[string]string
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if result["status"] != "ok" {
		t.Errorf("status = %q, want %q", result["status"], "ok")
	}
}

func TestHandleRequest_UnknownMethod(t *testing.T) {
	logger := slog.Default()

	req := &mcp.Request{
		JSONRPC: "2.0",
		Method:  "unknown_method",
		ID:      float64(1),
	}
	srv := newServer(logger, nil)
	resp := srv.HandleRequest(context.Background(), req)
	if resp == nil {
		t.Fatal("expected non-nil response")
	}
	if resp.Error == nil {
		t.Fatal("expected error for unknown method")
	}
	if resp.Error.Code != mcp.ErrCodeMethodNotFound {
		t.Errorf("error code = %d, want %d", resp.Error.Code, mcp.ErrCodeMethodNotFound)
	}
}

func TestHandleRequest_Initialized(t *testing.T) {
	logger := slog.Default()

	req := &mcp.Request{
		JSONRPC: "2.0",
		Method:  "notifications/initialized",
	}
	srv := newServer(logger, nil)
	resp := srv.HandleRequest(context.Background(), req)
	if resp != nil {
		t.Fatal("expected nil response for notification")
	}
	if !srv.Initialized() {
		t.Error("expected initialized to be true")
	}
}

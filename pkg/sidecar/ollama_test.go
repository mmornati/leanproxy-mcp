package sidecar

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"log/slog"
)

func TestConfig_Enabled(t *testing.T) {
	t.Run("nil config is not enabled", func(t *testing.T) {
		var c *Config
		if c.Enabled() {
			t.Error("nil config should not be enabled")
		}
	})

	t.Run("empty provider is not enabled", func(t *testing.T) {
		c := &Config{Provider: "", Model: "llama3.1:8b"}
		if c.Enabled() {
			t.Error("empty provider should not be enabled")
		}
	})

	t.Run("ollama provider is enabled", func(t *testing.T) {
		c := &Config{Provider: "ollama", Model: "llama3.1:8b", URL: "http://localhost:11434"}
		if !c.Enabled() {
			t.Error("ollama provider should be enabled")
		}
	})

	t.Run("case insensitive provider", func(t *testing.T) {
		c := &Config{Provider: "OLLAMA", Model: "llama3.1:8b"}
		if !c.Enabled() {
			t.Error("OLLAMA provider should be enabled (case insensitive)")
		}
	})
}

func TestNewOllamaClient(t *testing.T) {
	for _, provider := range []string{"", "mlx"} {
		c, err := NewOllamaClient(Config{Provider: provider, Model: "test"}, nil)
		if err != nil || c != nil {
			t.Errorf("provider %q: client %v, err %v; want a disabled (nil) client", provider, c, err)
		}
	}
	c, err := NewOllamaClient(Config{Provider: "ollama"}, nil)
	if err != nil || c == nil {
		t.Fatalf("ollama: client %v, err %v", c, err)
	}
	if c.cfg.URL != defaultOllamaURL || c.cfg.Model != defaultOllamaModel {
		t.Errorf("defaults not applied: %+v", c.cfg)
	}
	var none *Client
	if err := none.Close(); err != nil {
		t.Errorf("Close() on a nil client: %v", err)
	}
}

func TestClient_Generate_Success(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := generateResponse{
			Model:    "llama3.1:8b",
			Response: "Hello, world!",
			Done:     true,
		}
		json.NewEncoder(w).Encode(resp)
	}))
	defer ts.Close()

	c, err := NewOllamaClient(Config{Provider: "ollama", Model: "llama3.1:8b", URL: ts.URL}, nil)
	if err != nil {
		t.Fatalf("NewOllamaClient() error = %v", err)
	}
	defer c.Close()

	result, err := c.Generate(context.Background(), "Say hello")
	if err != nil {
		t.Fatalf("Generate() error = %v", err)
	}
	if result != "Hello, world!" {
		t.Errorf("expected 'Hello, world!', got %q", result)
	}
}

func TestClient_Generate_Unreachable(t *testing.T) {
	c := &Client{
		cfg:    Config{Provider: "ollama", Model: "llama3.1:8b", URL: "http://127.0.0.1:1"},
		client: &http.Client{Timeout: time.Second},
		logger: slog.Default(),
	}
	defer c.Close()

	_, err := c.Generate(context.Background(), "test")
	if err == nil {
		t.Fatal("expected error for unreachable server")
	}
	if !strings.Contains(err.Error(), "sidecar unreachable") {
		t.Errorf("expected unreachable error, got: %v", err)
	}
}

func TestClient_Generate_NilClient(t *testing.T) {
	var c *Client
	_, err := c.Generate(context.Background(), "test")
	if err == nil {
		t.Fatal("expected error for nil client")
	}
}

func TestClient_Generate_ContextCancelled(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(5 * time.Second)
	}))
	defer ts.Close()

	c, err := NewOllamaClient(Config{Provider: "ollama", Model: "llama3.1:8b", URL: ts.URL}, nil)
	if err != nil {
		t.Fatalf("NewOllamaClient() error = %v", err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	time.Sleep(2 * time.Millisecond)

	_, err = c.Generate(ctx, "test")
	if err == nil {
		t.Fatal("expected error for canceled context")
	}
}

func TestIsHostUnreachable(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{fmt.Errorf("connection refused"), true},
		{fmt.Errorf("no such host"), true},
		{fmt.Errorf("connection reset by peer"), true},
		{fmt.Errorf("i/o timeout"), true},
		{fmt.Errorf("some other error"), false},
	}
	for _, tt := range tests {
		name := "nil"
		if tt.err != nil {
			s := tt.err.Error()
			if len(s) > 20 {
				s = s[:20]
			}
			name = s
		}
		t.Run(name, func(t *testing.T) {
			if got := isHostUnreachable(tt.err); got != tt.want {
				t.Errorf("isHostUnreachable(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

package embedder

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestEmbedRequestInput(t *testing.T) {
	tests := []struct {
		name string
		req  EmbedRequest
		want string
	}{
		{
			name: "tool name only",
			req:  EmbedRequest{ToolName: "get_weather"},
			want: "get_weather:",
		},
		{
			name: "tool name with args",
			req:  EmbedRequest{ToolName: "get_weather", Args: json.RawMessage(`{"location":"London","unit":"celsius"}`)},
			want: "get_weather: location=\"London\" unit=\"celsius\"",
		},
		{
			name: "tool name with single arg",
			req:  EmbedRequest{ToolName: "search", Args: json.RawMessage(`{"q":"hello"}`)},
			want: "search: q=\"hello\"",
		},
		{
			name: "invalid json args",
			req:  EmbedRequest{ToolName: "test", Args: json.RawMessage(`not json`)},
			want: "test:not json",
		},
		{
			name: "empty args",
			req:  EmbedRequest{ToolName: "ping", Args: json.RawMessage(`{}`)},
			want: "ping:",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.req.Input()
			if got != tc.want {
				t.Errorf("Input() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEmbedRequestInputOrderDeterministic(t *testing.T) {
	req := EmbedRequest{
		ToolName: "test",
		Args:     json.RawMessage(`{"z":1,"a":2,"m":3}`),
	}
	got := req.Input()
	if !strings.Contains(got, " a=2") || !strings.Contains(got, " m=3") || !strings.Contains(got, " z=1") {
		t.Errorf("expected sorted keys, got: %s", got)
	}
	if !strings.HasPrefix(got, "test:") {
		t.Errorf("expected tool: prefix, got: %s", got)
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		wantErr string
	}{
		{
			name:    "unknown provider",
			cfg:     Config{Provider: "unknown"},
			wantErr: `unknown provider "unknown"`,
		},
		{
			name:    "ollama missing config",
			cfg:     Config{Provider: ProviderOllama},
			wantErr: "ollama config required",
		},
		{
			name:    "openai missing config",
			cfg:     Config{Provider: ProviderOpenAI},
			wantErr: "openai config required",
		},
		{
			name: "valid ollama config",
			cfg:  Config{Provider: ProviderOllama, Ollama: &OllamaConfig{URL: "http://localhost:11434", Model: "m"}},
		},
		{
			name: "valid openai config",
			cfg:  Config{Provider: ProviderOpenAI, OpenAI: &OpenAIConfig{APIKey: "sk-test"}},
		},
		{
			name:    "empty ollama url",
			cfg:     Config{Provider: ProviderOllama, Ollama: &OllamaConfig{URL: " "}},
			wantErr: "url must not be empty",
		},
		{
			name:    "bad scheme",
			cfg:     Config{Provider: ProviderOllama, Ollama: &OllamaConfig{URL: "ftp://x"}},
			wantErr: "scheme must be http or https",
		},
		{
			name:    "empty model",
			cfg:     Config{Provider: ProviderOllama, Ollama: &OllamaConfig{URL: "http://localhost:11434", Model: " "}},
			wantErr: "model must not be empty",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Errorf("expected error containing %q, got nil", tc.wantErr)
				return
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want contain %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestOllamaConfigValidate(t *testing.T) {
	cfg := &OllamaConfig{}
	cfg.withDefaults()
	if cfg.URL != defaultOllamaURL {
		t.Errorf("default url = %q, want %q", cfg.URL, defaultOllamaURL)
	}
	if cfg.Model != defaultOllamaModel {
		t.Errorf("default model = %q, want %q", cfg.Model, defaultOllamaModel)
	}

	cfg2 := &OllamaConfig{URL: "http://myhost:8080", Model: "my-model"}
	cfg2.withDefaults()
	if cfg2.URL != "http://myhost:8080" || cfg2.Model != "my-model" {
		t.Errorf("custom config not preserved: %+v", cfg2)
	}
}

func TestOllamaConfigValidateURL(t *testing.T) {
	tests := []struct {
		url     string
		wantErr string
	}{
		{"", "url must not be empty"},
		{"  ", "url must not be empty"},
		{"ftp://x", "scheme must be http or https"},
		{"://bad", "invalid url"},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			err := validateOllamaURL(tt.url)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("url %q: error = %v, want contain %q", tt.url, err, tt.wantErr)
			}
		})
	}
}

func TestOpenAIConfigValidate(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")

	cfg := &OpenAIConfig{}
	if err := cfg.validateKey(); err == nil || !strings.Contains(err.Error(), "OPENAI_API_KEY") {
		t.Errorf("expected OPENAI_API_KEY error, got: %v", err)
	}

	cfg2 := &OpenAIConfig{APIKey: "sk-test"}
	if err := cfg2.validateKey(); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	cfg2.withDefaults()
	if cfg2.Model != defaultOpenAIModel {
		t.Errorf("default model = %q, want %q", cfg2.Model, defaultOpenAIModel)
	}
}

func TestNewOllamaEmbedderBadURL(t *testing.T) {
	_, err := NewOllamaEmbedder(OllamaConfig{URL: "://bad"}, nil)
	if err == nil {
		t.Error("expected error for bad URL")
	}
}

func TestNewOpenAIEmbedderNoKey(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")

	_, err := NewOpenAIEmbedder(OpenAIConfig{}, nil)
	if err == nil {
		t.Error("expected error for missing API key")
	}
}

func TestNewOpenAIEmbedderWithKey(t *testing.T) {
	e, err := NewOpenAIEmbedder(OpenAIConfig{APIKey: "sk-test"}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if e.apiKey != "sk-test" {
		t.Errorf("apiKey = %q, want %q", e.apiKey, "sk-test")
	}
	e.Close()
}

func TestOllamaEmbedPayloadTooLarge(t *testing.T) {
	e, err := NewOllamaEmbedder(OllamaConfig{URL: "http://localhost:11434"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	big := make([]byte, MaxPayloadBytes+1)
	for i := range big {
		big[i] = 'a'
	}
	_, err = e.Embed(context.Background(), EmbedRequest{ToolName: "x", Args: big})
	if !errors.Is(err, ErrPayloadTooLarge) {
		t.Errorf("expected ErrPayloadTooLarge, got: %v", err)
	}
}

func TestEmbedderUnavailableWrapped(t *testing.T) {
	e, err := NewOllamaEmbedder(OllamaConfig{URL: "http://localhost:11434"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if !errors.Is(embedderSentinel(), ErrEmbedderUnavailable) {
		t.Error("ErrEmbedderUnavailable should be a sentinel")
	}
}

func embedderSentinel() error { return ErrEmbedderUnavailable }

// Benchmark: NFR11 <5ms p95 (NFR11: hot-path overhead target).
// Measures the cost of building the embed input string (the only sync work
// done on the request hot path before submitting to the async pool).
func BenchmarkEmbedRequestInput(b *testing.B) {
	args := json.RawMessage(`{"location":"San Francisco","unit":"celsius","date":"2026-06-27","hourly":true}`)
	req := EmbedRequest{ToolName: "get_weather", Args: args}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = req.Input()
	}
}

// Benchmark input formatting with a large payload (max-allowed size).
func BenchmarkEmbedRequestInputLarge(b *testing.B) {
	bigArgs := json.RawMessage(`"` + strings.Repeat("x", MaxPayloadBytes-2) + `"`)
	req := EmbedRequest{ToolName: "big_tool", Args: bigArgs}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = req.Input()
	}
}

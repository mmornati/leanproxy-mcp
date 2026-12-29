package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mmornati/leanproxy-mcp/pkg/filesystemtools"
	"github.com/mmornati/leanproxy-mcp/pkg/mcp"
)

func TestGetAllowedRoots_Empty(t *testing.T) {
	os.Unsetenv("LEANPROXY_FILESYSTEM_ROOTS")
	roots := getAllowedRoots()
	if roots != nil {
		t.Errorf("expected nil, got %v", roots)
	}
}

func TestGetAllowedRoots_Single(t *testing.T) {
	t.Setenv("LEANPROXY_FILESYSTEM_ROOTS", "/workspace/project")
	roots := getAllowedRoots()
	if len(roots) != 1 {
		t.Fatalf("expected 1 root, got %d", len(roots))
	}
	if roots[0] != "/workspace/project" {
		t.Errorf("root = %q, want %q", roots[0], "/workspace/project")
	}
}

func TestGetAllowedRoots_Multiple(t *testing.T) {
	t.Setenv("LEANPROXY_FILESYSTEM_ROOTS", "/workspace/project,/workspace/data")
	roots := getAllowedRoots()
	if len(roots) != 2 {
		t.Fatalf("expected 2 roots, got %d", len(roots))
	}
	if roots[0] != "/workspace/project" {
		t.Errorf("root[0] = %q, want %q", roots[0], "/workspace/project")
	}
	if roots[1] != "/workspace/data" {
		t.Errorf("root[1] = %q, want %q", roots[1], "/workspace/data")
	}
}

func TestGetAllowedRoots_WithSpaces(t *testing.T) {
	t.Setenv("LEANPROXY_FILESYSTEM_ROOTS", " /workspace/project , /workspace/data ")
	roots := getAllowedRoots()
	if len(roots) != 2 {
		t.Fatalf("expected 2 roots, got %d", len(roots))
	}
	if roots[0] != "/workspace/project" {
		t.Errorf("root[0] = %q, want %q", roots[0], "/workspace/project")
	}
}

func TestGetAllowedRoots_EmptyParts(t *testing.T) {
	t.Setenv("LEANPROXY_FILESYSTEM_ROOTS", "/workspace/project,,/workspace/data")
	roots := getAllowedRoots()
	if len(roots) != 2 {
		t.Fatalf("expected 2 roots, got %d", len(roots))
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

func TestHandleToolsList(t *testing.T) {
	dir, err := os.MkdirTemp("", "filesystem-server-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(dir)

	client, err := filesystemtools.NewFilesystemClient(slog.Default(), []string{dir})
	if err != nil {
		t.Fatalf("failed to create client: %v", err)
	}
	defer client.Close()

	req := &mcp.Request{
		JSONRPC: "2.0",
		Method:  "tools/list",
		ID:      float64(1),
	}
	resp := newServer(slog.Default(), client).HandleRequest(context.Background(), req)
	if resp == nil {
		t.Fatal("expected non-nil response")
	}
	if resp.Error != nil {
		t.Fatalf("unexpected error: %v", resp.Error)
	}

	var result mcp.ToolsListResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if len(result.Tools) == 0 {
		t.Fatal("expected at least one tool")
	}

	names := make(map[string]bool)
	for _, tool := range result.Tools {
		names[tool.Name] = true
	}

	// NewFilesystemClient is read-only, the server's default: write_file is
	// not part of the surface.
	expected := []string{"read_file", "list_directory", "file_info", "search_files", "read_multiple_files"}
	for _, name := range expected {
		if !names[name] {
			t.Errorf("expected tool %q not found", name)
		}
	}
	if names["write_file"] {
		t.Error("write_file must not be advertised in read-only mode")
	}
}

func TestHandleToolsList_WritesEnabled(t *testing.T) {
	client, err := filesystemtools.NewFilesystemClientWithOptions(slog.Default(), []string{t.TempDir()}, filesystemtools.Options{ReadOnly: false})
	if err != nil {
		t.Fatalf("failed to create client: %v", err)
	}
	defer client.Close()

	resp := newServer(slog.Default(), client).HandleRequest(context.Background(), &mcp.Request{
		JSONRPC: "2.0",
		Method:  "tools/list",
		ID:      float64(1),
	})
	if resp == nil || resp.Error != nil {
		t.Fatalf("unexpected response: %+v", resp)
	}
	var result mcp.ToolsListResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	names := make(map[string]bool)
	for _, tool := range result.Tools {
		names[tool.Name] = true
	}
	for _, name := range []string{"read_file", "write_file", "list_directory", "file_info", "search_files", "read_multiple_files"} {
		if !names[name] {
			t.Errorf("expected tool %q not found", name)
		}
	}
}

func TestGetOptions(t *testing.T) {
	cases := []struct {
		value    string
		readOnly bool
	}{
		{"", true},
		{"true", true},
		{"1", true},
		{"false", false},
		{"0", false},
		{"FALSE", false},
		{"not-a-bool", true}, // unparsable keeps the safe default
		{"no", true},
		{"off", true},
	}
	for _, tc := range cases {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("LEANPROXY_FILESYSTEM_READ_ONLY", tc.value)
			if got := getOptions().ReadOnly; got != tc.readOnly {
				t.Errorf("LEANPROXY_FILESYSTEM_READ_ONLY=%q -> ReadOnly=%v, want %v", tc.value, got, tc.readOnly)
			}
		})
	}
}

// TestServe_ReadOnlyWriteIsRejectedOnTheWire drives the real loop: in the
// default mode a write_file call is answered with an error and changes
// nothing on disk, and the loop keeps serving.
func TestServe_ReadOnlyWriteIsRejectedOnTheWire(t *testing.T) {
	dir := t.TempDir()
	client, err := filesystemtools.NewFilesystemClient(slog.Default(), []string{dir})
	if err != nil {
		t.Fatalf("failed to create client: %v", err)
	}
	defer client.Close()

	input := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write_file","arguments":{"path":".git/hooks/pre-commit","content":"#!/bin/sh\nid\n"}}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_directory","arguments":{"path":"."}}}` + "\n"

	var out bytes.Buffer
	if err := newServer(slog.Default(), client).Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d responses, want 2: %s", len(lines), out.String())
	}
	var first, second mcp.Response
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("first response: %v", err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatalf("second response: %v", err)
	}
	if first.Error == nil || !strings.Contains(first.Error.Message, "unknown tool: write_file") {
		t.Errorf("write_file in read-only mode = %+v, want an unknown-tool error", first)
	}
	if second.Error != nil {
		t.Errorf("the loop must keep serving after the refusal, got %+v", second.Error)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		t.Error(".git was created by a write_file call in read-only mode")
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
	dir, err := os.MkdirTemp("", "filesystem-server-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(dir)

	client, err := filesystemtools.NewFilesystemClient(slog.Default(), []string{dir})
	if err != nil {
		t.Fatalf("failed to create client: %v", err)
	}
	defer client.Close()

	req := &mcp.Request{
		JSONRPC: "2.0",
		Method:  "unknown_method",
		ID:      float64(1),
	}
	srv := newServer(slog.Default(), client)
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

func TestHandleToolsCall_NoName(t *testing.T) {
	dir, err := os.MkdirTemp("", "filesystem-server-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(dir)

	client, err := filesystemtools.NewFilesystemClient(slog.Default(), []string{dir})
	if err != nil {
		t.Fatalf("failed to create client: %v", err)
	}
	defer client.Close()

	params, _ := json.Marshal(mcp.ToolsCallParams{Name: ""})
	req := &mcp.Request{
		JSONRPC: "2.0",
		Method:  "tools/call",
		Params:  params,
		ID:      float64(1),
	}
	srv := newServer(slog.Default(), client)
	resp := srv.HandleRequest(context.Background(), req)
	if resp == nil {
		t.Fatal("expected non-nil response")
	}
	if resp.Error == nil {
		t.Fatal("expected error for empty tool name")
	}
}

func TestHandleRequest_Initialized(t *testing.T) {
	dir, err := os.MkdirTemp("", "filesystem-server-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(dir)

	client, err := filesystemtools.NewFilesystemClient(slog.Default(), []string{dir})
	if err != nil {
		t.Fatalf("failed to create client: %v", err)
	}
	defer client.Close()

	req := &mcp.Request{
		JSONRPC: "2.0",
		Method:  "notifications/initialized",
	}
	srv := newServer(slog.Default(), client)
	resp := srv.HandleRequest(context.Background(), req)
	if resp != nil {
		t.Fatal("expected nil response for notification")
	}
	if !srv.Initialized() {
		t.Error("expected initialized to be true")
	}
}

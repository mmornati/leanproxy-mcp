package logx

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestRecoverLogsAndRunsOnPanic(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError}))

	var got any
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer Recover(logger, "test goroutine", func(r any) { got = r })
		var m map[string]int
		m["boom"] = 1 // nil map write
	}()
	<-done

	if got == nil {
		t.Fatal("onPanic was not called")
	}
	out := buf.String()
	for _, want := range []string{"recovered from panic", "test goroutine", "nil map", "recover_test.go"} {
		if !strings.Contains(out, want) {
			t.Errorf("log is missing %q:\n%s", want, out)
		}
	}
}

func TestRecoverWithoutPanicDoesNothing(t *testing.T) {
	var buf bytes.Buffer
	called := false
	func() {
		defer Recover(slog.New(slog.NewTextHandler(&buf, nil)), "nothing", func(any) { called = true })
	}()
	if called || buf.Len() != 0 {
		t.Errorf("Recover acted without a panic: called=%v log=%q", called, buf.String())
	}
}

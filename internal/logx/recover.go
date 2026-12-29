package logx

import (
	"fmt"
	"log/slog"
	"runtime/debug"
)

// maxPanicStackBytes bounds the stack logged with a recovered panic.
const maxPanicStackBytes = 16 * 1024

// Recover is deferred at the top of a goroutine that processes input the
// proxy does not control (a message from an upstream server, a client
// notification, a tool list): a panic there is logged at Error level with
// its stack and ends that goroutine instead of the whole process, which
// would take every client's session and every upstream server with it.
//
// It only contains the panic. The caller is responsible for moving
// whatever the goroutine was serving (a request, a connection, a server)
// to its error state, usually in onPanic or in a deferred call that runs
// after this one. onPanic functions run after the panic was logged; a
// panic in one of them is not recovered.
//
// Usage:
//
//	defer logx.Recover(logger, "stdout reader", func(any) { conn.fail(err) })
func Recover(logger *slog.Logger, what string, onPanic ...func(recovered any)) {
	r := recover()
	if r == nil {
		return
	}
	LogPanic(logger, what, r)
	for _, fn := range onPanic {
		if fn != nil {
			fn(r)
		}
	}
}

// LogPanic logs a recovered panic value with the current stack. Recover
// calls it; code that needs its own recover() (to turn the panic into an
// error value, say) calls it directly.
func LogPanic(logger *slog.Logger, what string, recovered any) {
	if logger == nil {
		logger = slog.Default()
	}
	stack := debug.Stack()
	if len(stack) > maxPanicStackBytes {
		stack = stack[:maxPanicStackBytes]
	}
	logger.Error("recovered from panic", "in", what, "panic", fmt.Sprint(recovered), "stack", string(stack))
}

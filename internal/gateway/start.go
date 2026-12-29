// Package gateway is what `connect` knows about the shared HTTP gateway of
// this user: how to start it once, and whether what answers at its address
// is really it.
package gateway

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// On-demand gateway: `connect` starts the shared gateway when nothing
// listens at its address, instead of a service manager keeping it up from
// login. The gateway it starts runs with --idle-exit, so it stops by
// itself some time after its last client left.
//
// There is still one gateway per machine: every `connect` (one per client
// session) relays to the same address, a lock on a file lets only one of
// them start the gateway when several open at once, and a second gateway
// could not bind the address anyway.

const (
	// StartTimeout bounds the wait for a started gateway to
	// accept connections.
	StartTimeout = 20 * time.Second
	// StartPoll is how often the wait looks.
	StartPoll = 100 * time.Millisecond
	// LockName is the file, next to the tokens, that serializes starts.
	LockName = "gateway.start.lock"
)

// Starter makes sure a gateway listens at addr.
type Starter struct {
	Addr     string
	LockPath string
	LogFile  string
	Timeout  time.Duration
	Poll     time.Duration
	// Reachable reports whether something accepts connections at addr.
	Reachable func(addr string) bool
	// Spawn starts the gateway, detached, and returns a channel that
	// receives its exit (so a gateway that dies while starting is not
	// waited for until the timeout).
	Spawn func() (<-chan error, error)

	mu sync.Mutex
}

// TCPReachable reports whether a TCP connection to addr succeeds.
func TCPReachable(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// Ensure returns once a gateway accepts connections at addr, starting one
// if needed. It is the bridge's Wake hook: calls in this process are
// serialized, and the lock file serializes the processes.
func (g *Starter) Ensure(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	deadline := time.Now().Add(g.Timeout)
	for {
		if g.Reachable(g.Addr) {
			return nil
		}
		release, err := g.tryLock()
		if err != nil {
			return err
		}
		if release != nil {
			defer release()
			// Another `connect` may have finished starting it between
			// the check above and the lock.
			if g.Reachable(g.Addr) {
				return nil
			}
			return g.start(ctx, deadline)
		}
		// Another `connect` is starting the gateway: wait for it.
		if err := g.sleep(ctx, deadline); err != nil {
			return err
		}
	}
}

// start spawns the gateway and waits until it accepts connections.
func (g *Starter) start(ctx context.Context, deadline time.Time) error {
	exited, err := g.Spawn()
	if err != nil {
		return fmt.Errorf("cannot start the LeanProxy gateway: %w", err)
	}
	for {
		if g.Reachable(g.Addr) {
			return nil
		}
		select {
		case exitErr := <-exited:
			// It may have lost the address to a gateway started another
			// way (the service, a terminal): that one serves us too.
			if g.Reachable(g.Addr) {
				return nil
			}
			return fmt.Errorf("the LeanProxy gateway stopped while starting (%v): check %s and %s.stderr", exitErr, g.LogFile, g.LogFile)
		default:
		}
		if err := g.sleep(ctx, deadline); err != nil {
			return err
		}
	}
}

func (g *Starter) sleep(ctx context.Context, deadline time.Time) error {
	if time.Now().After(deadline) {
		return fmt.Errorf("the LeanProxy gateway did not come up at %s within %s: check %s", g.Addr, g.Timeout, g.LogFile)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(g.Poll):
		return nil
	}
}

// tryLock takes the start lock (see lockStart, per platform). It
// returns a nil release when another process holds it.
func (g *Starter) tryLock() (release func(), err error) {
	if err := os.MkdirAll(filepath.Dir(g.LockPath), 0o700); err != nil {
		return nil, fmt.Errorf("create the gateway lock directory: %w", err)
	}
	release, err = lockStart(g.LockPath)
	if err != nil {
		return nil, fmt.Errorf("take the gateway start lock: %w", err)
	}
	return release, nil
}

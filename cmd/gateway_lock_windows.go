//go:build windows

package cmd

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"
)

// gatewayLockStale is the age past which a start lock is taken to be left
// over from a `connect` that died while starting the gateway.
const gatewayLockStale = gatewayStartTimeout + 10*time.Second

// lockGatewayStart takes the gateway start lock. Without flock(2), the
// lock is the existence of the file: created exclusively, removed on
// release, and taken over when older than gatewayLockStale (its owner
// died). It returns a nil release when another process holds it.
func lockGatewayStart(path string) (release func(), err error) {
	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- a fixed name under the user's own config directory
		if err == nil {
			_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
			_ = f.Close()
			return func() { _ = os.Remove(path) }, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		info, statErr := os.Stat(path)
		if statErr != nil || time.Since(info.ModTime()) < gatewayLockStale {
			return nil, nil
		}
		_ = os.Remove(path)
	}
	return nil, nil
}

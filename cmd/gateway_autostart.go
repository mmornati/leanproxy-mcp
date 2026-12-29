package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// defaultGatewayIdleExit is how long an on-demand gateway (see
// internal/gateway) outlives its last client.
const defaultGatewayIdleExit = 10 * time.Minute

// spawnGateway starts the gateway described by spec as a process of its
// own session, so it outlives the `connect` (and the MCP client) that
// started it. extraEnv adds to the environment it inherits.
func spawnGateway(spec daemonSpec, idleExit time.Duration, extraEnv []string) (<-chan error, error) {
	if err := os.MkdirAll(filepath.Dir(spec.LogFile), 0o700); err != nil {
		return nil, err
	}
	if spec.DashAddr != "" {
		if _, err := loadOrCreateServeToken(spec.DashTokenFile); err != nil {
			return nil, err
		}
	}
	args := append(spec.args(), "--idle-exit", idleExit.String())
	if spec.DashAddr == defaultDaemonDash {
		// Nobody asked for this dashboard: another process holding its
		// port must not keep the MCP gateway from starting.
		args = append(args, "--dashboard-optional")
	}
	cmd := exec.Command(spec.Executable, args...) // #nosec G204 -- our own executable and arguments built here
	cmd.Dir = spec.Home
	cmd.Env = append(os.Environ(), extraEnv...)
	cmd.SysProcAttr = detachedProcAttr()
	// What the gateway prints before its log file is open (a flag or
	// config error) lands next to the log, like under launchd.
	stderr, err := os.OpenFile(spec.LogFile+".stderr", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) // #nosec G304 -- under the user's own log directory
	if err != nil {
		return nil, err
	}
	defer stderr.Close()
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	return exited, nil
}

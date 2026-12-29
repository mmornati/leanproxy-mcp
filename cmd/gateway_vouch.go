package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/mmornati/leanproxy-mcp/internal/paths"
	"github.com/mmornati/leanproxy-mcp/internal/procinfo"
	"github.com/mmornati/leanproxy-mcp/pkg/statusfile"
)

// What a gateway records about its listener proof in its status file.
const (
	challengeOn  = "on"
	challengeOff = "off"
)

func challengeState(serves bool) string {
	if serves {
		return challengeOn
	}
	return challengeOff
}

// ownGateways returns the status of every HTTP gateway of this user that
// is running, read strictly, because `connect` decides from it whether a
// listener may be given the token:
//
//   - the status directory and the file belong to this user, and nobody
//     else can write them;
//   - the process is one this user can signal: a pid that exists but
//     belongs to someone else (EPERM) is not our gateway, the pid of a
//     gateway that died was reused;
//   - the process is the one that wrote the file (same start time), when
//     the file says which.
//
// Another program on the machine cannot produce such a file, and a file
// left by a dead gateway does not count.
func ownGateways(home string) []statusfile.StatusInfo {
	dir := gatewayStatusDir(home)
	if dir == "" {
		return nil
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() || !ownedOnlyByUs(info) {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := make([]statusfile.StatusInfo, 0, len(entries))
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || !ownedOnlyByUs(info) {
			continue
		}
		data, err := os.ReadFile(path) // #nosec G304 -- a file of the user's own status directory
		if err != nil {
			continue
		}
		var status statusfile.StatusInfo
		if json.Unmarshal(data, &status) != nil || status.HTTP == nil || status.PID <= 0 || !ownLiveProcess(status.PID) {
			continue
		}
		// A live process of ours with that pid is not enough: the pid of a
		// gateway that died may now be any other program of this user,
		// which could listen on the dead gateway's port. The file names
		// the very process that wrote it (pid and start time); files of
		// releases before that record carry no start time and are judged
		// on the pid alone, as before.
		if status.ProcStart != "" {
			if same, unknown := procinfo.Same(status.PID, status.ProcStart); !same && !unknown {
				continue
			}
		}
		out = append(out, status)
	}
	return out
}

// gatewayStatusDir is the directory the gateways of this user write their
// status files to: the one LEANPROXY_STATUS_DIR names when it is set (a
// gateway started by this connect inherits it), else the default one under
// home.
func gatewayStatusDir(home string) string {
	if os.Getenv(statusfile.DirEnv) != "" {
		dir, err := statusfile.Dir()
		if err != nil {
			return ""
		}
		return dir
	}
	if home == "" {
		return ""
	}
	return paths.ConfigDir(home, "status")
}

// gatewayAt returns the gateway among all whose URL is the "ip:port" a
// connection reached.
func gatewayAt(all []statusfile.StatusInfo, addr string) *statusfile.StatusInfo {
	for i := range all {
		if all[i].HTTP != nil && sameListenAddr(all[i].HTTP.URL, addr) {
			return &all[i]
		}
	}
	return nil
}

// gatewayWithoutAuth reports whether the running gateway that endpoint
// names needs no token. `connect` then sends none at all.
func gatewayWithoutAuth(all []statusfile.StatusInfo, endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" {
		return false
	}
	for i := range all {
		h := all[i].HTTP
		if h == nil || h.Auth {
			continue
		}
		g, err := url.Parse(h.URL)
		if err != nil || g.Port() == "" || g.Port() != u.Port() {
			continue
		}
		gh, uh := strings.TrimSuffix(g.Hostname(), "."), strings.TrimSuffix(u.Hostname(), ".")
		if strings.EqualFold(gh, uh) || (loopbackName(gh) && loopbackName(uh)) {
			return true
		}
	}
	return false
}

func loopbackName(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

// gatewayVoucher is the bridge's answer to a listener on this machine that
// did not prove that it knows the token (bridge.Options.Unproven).
//
// Only a gateway of a release before the proof is excused: one whose own
// status file, read strictly (ownGateways), shows it running at that very
// address and says nothing about the proof. A gateway of this release
// always says "on" or "off", so a program that took the gateway's address
// and merely refuses the challenge is never taken for an old gateway:
//
//   - no gateway recorded at that address: refused;
//   - recorded with the proof on: the listener should have answered, so
//     it is not that gateway: refused;
//   - recorded with the proof off (behind a proxy, not on loopback,
//     without authentication): refused, with what to do instead.
func gatewayVoucher(own func() []statusfile.StatusInfo) func(ctx context.Context, addr string) error {
	var warned sync.Once
	return func(_ context.Context, addr string) error {
		g := gatewayAt(own(), addr)
		switch {
		case g == nil:
			return fmt.Errorf("it cannot prove that it knows the gateway token, and no running LeanProxy gateway of yours is recorded at %s (see `leanproxy-mcp daemon status`). If another program uses that port, stop it or move the gateway; if a gateway is running there, restart it", addr)
		case g.HTTP.Challenge == "":
			warned.Do(func() {
				slog.Warn("the gateway is of an older release and cannot prove that it knows the token; it is trusted because its status file shows it running. Restart it with this version: `leanproxy-mcp daemon restart`, or stop it and let connect start it again",
					"addr", addr, "pid", g.PID)
			})
			return nil
		case g.HTTP.Challenge == challengeOn:
			return fmt.Errorf("your gateway (pid %d) is recorded at %s and proves itself, but what answers there does not: another program is answering at that address. Check what listens on that port", g.PID, addr)
		case !g.HTTP.Auth:
			return errors.New("your gateway now runs without authentication, and this connect was started with a token. Restart the MCP client, so that connect stops sending it")
		case len(g.HTTP.AllowedHosts) > 0:
			return errors.New("your gateway is set up to be reached through a proxy (--http-allowed-hosts), so it does not prove itself on its own address. Point connect at the proxy instead (`leanproxy-mcp connect --url https://...`), or run the gateway without allowed hosts")
		default:
			return fmt.Errorf("your gateway listens on %s, which is not a loopback address, so it does not prove itself there. Reach it on a loopback address (listen on 127.0.0.1, or on 0.0.0.0 and connect to 127.0.0.1), or through an https proxy", addr)
		}
	}
}

// sameListenAddr reports whether the gateway URL of a status file is the
// "ip:port" a connection reached. "localhost" in the URL stands for any
// loopback address, and an unspecified address for any address.
func sameListenAddr(gatewayURL, addr string) bool {
	u, err := url.Parse(gatewayURL)
	if err != nil || u.Port() == "" {
		return false
	}
	ap, err := netip.ParseAddrPort(addr)
	if err != nil || u.Port() != strconv.Itoa(int(ap.Port())) {
		return false
	}
	ip := ap.Addr().Unmap()
	if strings.EqualFold(u.Hostname(), "localhost") {
		return ip.IsLoopback()
	}
	host, err := netip.ParseAddr(u.Hostname())
	if err != nil {
		return false
	}
	host = host.WithZone("").Unmap()
	return host == ip || host.IsUnspecified()
}

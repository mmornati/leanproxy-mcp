package pool

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mmornati/leanproxy-mcp/internal/procinfo"
)

// A proxy that is killed (SIGKILL, a panic, the OOM killer) cannot stop its
// upstream servers: each runs in its own process group, which outlives it.
// So every proxy keeps a small file listing the process groups (and sandbox
// containers) it started, and the next proxy to start removes what a dead
// one left behind (SweepOrphans).

const (
	childRegistryPrefix = "children-"
	childRegistrySuffix = ".json"
	// orphanTermGrace is how long SweepOrphans gives an orphaned process
	// group to exit on SIGTERM before SIGKILL.
	orphanTermGrace = 2 * time.Second
)

// childRecord is one process generation started by a proxy.
type childRecord struct {
	Server string `json:"server"`
	// PGID is the child's process group, which is also the child's pid: it
	// is started as the leader of a new group (configureProcAttr).
	PGID int `json:"pgid,omitempty"`
	// Start is procinfo.StartToken of the child, taken while the proxy
	// still held it. A pid alone may name another process later.
	Start string `json:"start,omitempty"`
	// SandboxRuntime ("docker", "podman") and SandboxContainer name the
	// container of a sandboxed server.
	SandboxRuntime   string `json:"sandbox_runtime,omitempty"`
	SandboxContainer string `json:"sandbox_container,omitempty"`
}

// childRegistryFile is the on-disk form: the proxy that owns the children
// (pid and start token) and the children.
type childRegistryFile struct {
	PID       int           `json:"pid"`
	ProcStart string        `json:"proc_start"`
	Children  []childRecord `json:"children"`
}

// childRegistry maintains this process's file. All methods are safe for
// concurrent use and are no-ops on a nil registry.
type childRegistry struct {
	path   string
	logger *slog.Logger

	mu       sync.Mutex
	children map[string]childRecord
}

// newChildRegistry returns the registry writing dir/children-<pid>.json.
func newChildRegistry(dir string, logger *slog.Logger) *childRegistry {
	return &childRegistry{
		path:     filepath.Join(dir, fmt.Sprintf("%s%d%s", childRegistryPrefix, os.Getpid(), childRegistrySuffix)),
		logger:   logger,
		children: make(map[string]childRecord),
	}
}

func (r *childRegistry) add(key string, rec childRecord) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.children[key] = rec
	r.writeLocked()
}

func (r *childRegistry) remove(key string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.children[key]; !ok {
		return
	}
	delete(r.children, key)
	r.writeLocked()
}

// writeLocked replaces the file atomically; with no child left it removes
// it.
func (r *childRegistry) writeLocked() {
	if len(r.children) == 0 {
		_ = os.Remove(r.path)
		return
	}
	token, _ := procinfo.StartToken(os.Getpid())
	file := childRegistryFile{PID: os.Getpid(), ProcStart: token, Children: make([]childRecord, 0, len(r.children))}
	for _, rec := range r.children {
		file.Children = append(file.Children, rec)
	}
	sort.Slice(file.Children, func(i, j int) bool { return file.Children[i].PGID < file.Children[j].PGID })
	data, err := json.Marshal(file)
	if err != nil {
		return
	}
	tmp := r.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err == nil {
		err = os.Rename(tmp, r.path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		r.logger.Debug("failed to record child processes", "path", r.path, "error", err)
	}
}

// SweepResult is what SweepOrphans found and did.
type SweepResult struct {
	// Groups is the number of orphaned process groups signaled,
	// Containers the number of leftover sandbox containers removed.
	Groups     int
	Containers int
	// Skipped counts recorded children left alone because they could not
	// be verified to still be the process that was recorded.
	Skipped int
}

// containerNamePattern is what a container name recorded by this package
// looks like (sandboxContainerName).
var containerNamePattern = regexp.MustCompile(`^leanproxy-[A-Za-z0-9_.-]+$`)

// SweepOrphans stops the upstream servers that a previous proxy left
// running because it died without stopping them. dir is the directory the
// proxies keep their child registries in (StdioPool.EnableChildRegistry).
//
// It is deliberately narrow. A process group is signaled only when all of
// this holds:
//
//   - it is listed in a registry file of dir, written by a proxy;
//   - that proxy is verifiably gone: its pid no longer exists, or belongs
//     to a process with another start time;
//   - the group's leader (pid == pgid) still exists AND has the start time
//     recorded when the proxy spawned it. That process is then the very
//     child the dead proxy started, and a group can only carry its
//     leader's pid as id while that pid is not given to anyone else: what
//     is signaled is that child and its descendants.
//
// Anything it cannot verify (a platform without process start times, a
// leader that is gone, a pid that now belongs to someone else) is left
// alone and counted in Skipped. A sandbox container is removed by name,
// and only a name of the form this package generates.
func SweepOrphans(dir string, logger *slog.Logger) SweepResult {
	var res SweepResult
	if logger == nil {
		logger = slog.Default()
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return res
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, childRegistryPrefix) || !strings.HasSuffix(name, childRegistrySuffix) {
			continue
		}
		path := filepath.Join(dir, name)
		data, err := os.ReadFile(path) // #nosec G304 -- a children-<pid>.json file of the proxy's own status directory
		if err != nil {
			continue
		}
		var file childRegistryFile
		if json.Unmarshal(data, &file) != nil || file.PID <= 0 {
			continue
		}
		// Only a proxy that is verifiably gone has orphans. One that is
		// alive, or that cannot be told apart from another process, keeps
		// its file.
		if file.PID == os.Getpid() {
			continue
		}
		if same, unknown := procinfo.Same(file.PID, file.ProcStart); same || unknown {
			continue
		}
		for _, child := range file.Children {
			sweepChild(child, file.PID, logger, &res)
		}
		_ = os.Remove(path)
	}
	if res.Groups > 0 || res.Containers > 0 || res.Skipped > 0 {
		logger.Warn("cleaned up upstream servers left by a proxy that did not stop them",
			"process_groups", res.Groups, "containers", res.Containers, "unverified_skipped", res.Skipped)
	}
	return res
}

func sweepChild(child childRecord, owner int, logger *slog.Logger, res *SweepResult) {
	if child.PGID > 1 && processGroupAlive(child.PGID) {
		if same, _ := procinfo.Same(child.PGID, child.Start); same {
			logger.Info("stopping orphaned upstream server", "server", child.Server, "pgid", child.PGID, "dead_proxy_pid", owner)
			_ = terminateProcessTree(nil, child.PGID)
			deadline := time.Now().Add(orphanTermGrace)
			for processGroupAlive(child.PGID) && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			// Signaled again only while the verified leader is still
			// there: once it is gone its pid is free to be reused.
			if same, _ := procinfo.Same(child.PGID, child.Start); same {
				killProcessTree(nil, child.PGID)
			}
			res.Groups++
		} else {
			logger.Debug("not signaling a recorded process group whose leader is gone or was replaced", "server", child.Server, "pgid", child.PGID)
			res.Skipped++
		}
	}
	if child.SandboxContainer != "" && containerNamePattern.MatchString(child.SandboxContainer) {
		// The runtime is resolved again by name: a path is never taken
		// from the file.
		if runtimePath, err := resolveSandboxRuntime(child.SandboxRuntime); err == nil {
			sandboxCleanup(runtimePath, child.SandboxContainer, logger)
			res.Containers++
		}
	}
}

// EnableChildRegistry makes the pool record the process groups and sandbox
// containers it starts in dir (the proxy's status directory), for
// SweepOrphans to clean up should this process die without stopping them.
// Call it before starting servers.
func (p *StdioPool) EnableChildRegistry(dir string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.registry = newChildRegistry(dir, p.logger)
}

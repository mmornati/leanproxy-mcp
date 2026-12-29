package statusfile

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"sync"
	"time"

	"github.com/mmornati/leanproxy-mcp/internal/procinfo"
)

type ServerStatus struct {
	Name         string    `json:"name"`
	Status       string    `json:"status"`
	RequestCount int64     `json:"request_count"`
	ErrorCount   int64     `json:"error_count"`
	RestartCount int       `json:"restart_count"`
	Uptime       string    `json:"uptime"`
	ToolCount    int       `json:"tool_count"`
	LastActivity time.Time `json:"last_activity"`
	// Added with the per-server snapshot (see pool.ServerSnapshot).
	Transport    string  `json:"transport,omitempty"`
	State        string  `json:"state,omitempty"`
	Summary      string  `json:"summary,omitempty"`
	LastError    string  `json:"last_error,omitempty"`
	AvgLatencyMs float64 `json:"avg_latency_ms,omitempty"`
	InFlight     int     `json:"in_flight,omitempty"`
	PID          int     `json:"pid,omitempty"`
}

type CostTracking struct {
	ByTool   map[string]int64 `json:"by_tool"`
	ByServer map[string]int64 `json:"by_server"`
	Total    int64            `json:"total"`
	Enabled  bool             `json:"enabled"`
}

type StatusInfo struct {
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`
	// ProcStart identifies the process that wrote the file beyond its pid
	// (procinfo.StartToken): a file left behind by a process that was
	// killed is not mistaken for a live proxy once its pid is reused.
	// Empty in files written by older versions, which are judged on the
	// pid alone as before.
	ProcStart    string         `json:"proc_start,omitempty"`
	ListenAddr   string         `json:"listen_addr"`
	Servers      []ServerStatus `json:"servers"`
	CostTracking *CostTracking  `json:"cost_tracking,omitempty"`
	// HTTP describes the exposure of a running Streamable HTTP front end
	// (`server run --http`, issue #309), for `doctor security`.
	HTTP *HTTPFrontendStatus `json:"http,omitempty"`
	// Clients is how many MCP clients are connected to this process.
	Clients int `json:"clients"`
	// Dashboard is the URL of this process's dashboard, when it has one.
	Dashboard string `json:"dashboard,omitempty"`
}

// HTTPFrontendStatus is the exposure of a Streamable HTTP front end. It
// never holds the token itself.
type HTTPFrontendStatus struct {
	URL            string   `json:"url"`
	Loopback       bool     `json:"loopback"`
	Auth           bool     `json:"auth"`
	AllowedHosts   []string `json:"allowed_hosts,omitempty"`
	AllowedOrigins []string `json:"allowed_origins,omitempty"`
	MaxSessions    int      `json:"max_sessions"`
	// Challenge is "on" when the front end proves to local clients that it
	// knows the token (streamhttp.ChallengePath), "off" when it does not,
	// and empty in the file of a release that had no such proof.
	Challenge string `json:"challenge,omitempty"`
}

// homeDir is the directory the status file lives under: $HOME when set
// (os.UserHomeDir), like the tool cache, so a sandboxed HOME — the
// benchmark harness, tests — never touches the real one; otherwise the
// account's home from the user database.
func homeDir() (string, error) {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return home, nil
	}
	usr, err := user.Current()
	if err != nil {
		return "", fmt.Errorf("statusfile: get user home dir: %w", err)
	}
	return usr.HomeDir, nil
}

type FileStatusStore struct {
	statusFile string
	logger     *slog.Logger
	mu         sync.RWMutex
	info       StatusInfo
	// removed is set by RemoveFile: nothing writes the file again, so a
	// periodic update racing the shutdown cannot bring it back.
	removed bool
}

// DirEnv overrides the directory the status files live in, like
// LEANPROXY_TOOLCACHE_DIR does for the tool cache. Tests set it; when
// unset they live in $HOME/.config/leanproxy/status.
const DirEnv = "LEANPROXY_STATUS_DIR"

// Dir returns the status directory: LEANPROXY_STATUS_DIR when set,
// otherwise $HOME/.config/leanproxy/status. It does not create it.
func Dir() (string, error) {
	if dir := os.Getenv(DirEnv); dir != "" {
		return filepath.Clean(dir), nil
	}
	home, err := homeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "leanproxy", "status"), nil
}

// EnsureDir creates the status directory (see Dir) for the owner only and
// returns it. A directory an older version left group- or world-readable is
// tightened: the files in it name the user's servers and their errors.
func EnsureDir() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	if err := ensurePrivateDir(dir); err != nil {
		return "", err
	}
	return dir, nil
}

func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("statusfile: create status dir: %w", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("statusfile: stat status dir: %w", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0700); err != nil { // #nosec G302 -- a directory: 0700 is owner-only
			return fmt.Errorf("statusfile: restrict status dir: %w", err)
		}
	}
	return nil
}

// newStatusInfo is the StatusInfo of this process.
func newStatusInfo(listenAddr string) StatusInfo {
	token, _ := procinfo.StartToken(os.Getpid())
	return StatusInfo{
		PID:        os.Getpid(),
		StartedAt:  time.Now(),
		ProcStart:  token,
		ListenAddr: listenAddr,
		Servers:    []ServerStatus{},
	}
}

func NewFileStatusStore(listenAddr string, logger *slog.Logger) (*FileStatusStore, error) {
	if logger == nil {
		logger = slog.Default()
	}

	statusDir, err := EnsureDir()
	if err != nil {
		return nil, err
	}

	store := &FileStatusStore{
		// One file per process (see instances.go).
		statusFile: filepath.Join(statusDir, instanceFileName(os.Getpid())),
		logger:     logger,
		info:       newStatusInfo(listenAddr),
	}

	return store, nil
}

func NewFileStatusStoreFromConfigDir(listenAddr string, logger *slog.Logger, configDir string) (*FileStatusStore, error) {
	if logger == nil {
		logger = slog.Default()
	}

	statusDir := filepath.Join(configDir, "status")
	if err := ensurePrivateDir(statusDir); err != nil {
		return nil, err
	}

	store := &FileStatusStore{
		statusFile: filepath.Join(statusDir, "current.json"),
		logger:     logger,
		info:       newStatusInfo(listenAddr),
	}

	return store, nil
}

func (s *FileStatusStore) UpdateServers(servers []ServerStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.info.Servers = servers
	s.writeLocked()
}

func (s *FileStatusStore) UpdateCostTracking(costTracking *CostTracking) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.info.CostTracking = costTracking
	s.writeLocked()
}

// SetHTTPFrontend records the exposure of the Streamable HTTP front end.
func (s *FileStatusStore) SetHTTPFrontend(h *HTTPFrontendStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.info.HTTP = h
	s.writeLocked()
}

func (s *FileStatusStore) GetCostTracking() *CostTracking {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.info.CostTracking
}

func (s *FileStatusStore) GetFilePath() string {
	return s.statusFile
}

// RemoveFile removes the status file for good: an update that arrives
// afterwards (the periodic publisher losing a race with the shutdown) does
// not write it again.
func (s *FileStatusStore) RemoveFile() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removed = true
	_ = os.Remove(s.statusFile)
}

// writeLocked replaces the status file atomically (temporary file, then
// rename): a reader sees the previous complete file or the new one, never a
// truncated one.
func (s *FileStatusStore) writeLocked() {
	if s.removed {
		return
	}
	data, err := json.MarshalIndent(s.info, "", "  ")
	if err != nil {
		s.logger.Warn("failed to marshal status", "error", err)
		return
	}
	if err := writeFileAtomic(s.statusFile, data); err != nil {
		s.logger.Warn("failed to write status file", "error", err)
	}
}

// writeFileAtomic writes data to path through a temporary file of the same
// directory, mode 0600. The temporary name is this process's own, so two
// processes never write the same one.
func writeFileAtomic(path string, data []byte) error {
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// ReadCurrentStatus returns the status of the running proxy: the shared
// HTTP gateway when there is one, else the most recently started process.
// It returns nil when none is running. See ReadAllStatus for all of them.
func ReadCurrentStatus() (*StatusInfo, error) {
	all, err := ReadAllStatus()
	if err != nil || len(all) == 0 {
		return nil, err
	}
	return &all[0], nil
}

func ReadCurrentStatusFromConfigDir(configDir string) (*StatusInfo, error) {
	statusFile := filepath.Join(configDir, "status", "current.json")
	data, err := os.ReadFile(statusFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("statusfile: read status file: %w", err)
	}

	var info StatusInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, fmt.Errorf("statusfile: unmarshal status: %w", err)
	}

	return &info, nil
}

func ListStatusFiles() ([]string, error) {
	statusDir, err := Dir()
	if err != nil {
		return nil, err
	}

	entries, err := os.ReadDir(statusDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("statusfile: read status dir: %w", err)
	}

	var files []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		files = append(files, entry.Name())
	}
	return files, nil
}

func ListStatusFilesFromConfigDir(configDir string) ([]string, error) {
	statusDir := filepath.Join(configDir, "status")
	entries, err := os.ReadDir(statusDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("statusfile: read status dir: %w", err)
	}

	var files []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		files = append(files, entry.Name())
	}
	return files, nil
}

func newFileStatusStoreWithDir(logger *slog.Logger, dir string) (*FileStatusStore, error) {
	if logger == nil {
		logger = slog.Default()
	}

	statusDir := filepath.Join(dir, "status")
	if err := ensurePrivateDir(statusDir); err != nil {
		return nil, err
	}

	store := &FileStatusStore{
		statusFile: filepath.Join(statusDir, "current.json"),
		logger:     logger,
		info:       newStatusInfo("test"),
	}

	return store, nil
}

func readCurrentStatusFromDir(dir string) (*StatusInfo, error) {
	statusFile := filepath.Join(dir, "status", "current.json")
	data, err := os.ReadFile(statusFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("statusfile: read status file: %w", err)
	}

	var info StatusInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, fmt.Errorf("statusfile: unmarshal status: %w", err)
	}

	return &info, nil
}

func listStatusFilesFromDir(dir string) ([]string, error) {
	statusDir := filepath.Join(dir, "status")
	entries, err := os.ReadDir(statusDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("statusfile: read status dir: %w", err)
	}

	var files []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		files = append(files, entry.Name())
	}
	return files, nil
}

func readCurrentStatusFromFile(filePath string) (*StatusInfo, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("statusfile: read status file: %w", err)
	}

	var info StatusInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, fmt.Errorf("statusfile: unmarshal status: %w", err)
	}

	return &info, nil
}

// SetClients records how many MCP clients are connected.
func (s *FileStatusStore) SetClients(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.info.Clients = n
}

// SetDashboard records the dashboard URL.
func (s *FileStatusStore) SetDashboard(url string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.info.Dashboard = url
	s.writeLocked()
}

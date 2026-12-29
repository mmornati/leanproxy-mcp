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
	PID          int            `json:"pid"`
	StartedAt    time.Time      `json:"started_at"`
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
}

func NewFileStatusStore(listenAddr string, logger *slog.Logger) (*FileStatusStore, error) {
	if logger == nil {
		logger = slog.Default()
	}

	home, err := homeDir()
	if err != nil {
		return nil, err
	}

	statusDir := filepath.Join(home, ".config", "leanproxy", "status")
	if err := os.MkdirAll(statusDir, 0700); err != nil {
		return nil, fmt.Errorf("statusfile: create status dir: %w", err)
	}

	store := &FileStatusStore{
		// One file per process (see instances.go).
		statusFile: filepath.Join(statusDir, instanceFileName(os.Getpid())),
		logger:     logger,
		info: StatusInfo{
			PID:        os.Getpid(),
			StartedAt:  time.Now(),
			ListenAddr: listenAddr,
			Servers:    []ServerStatus{},
		},
	}

	return store, nil
}

func NewFileStatusStoreFromConfigDir(listenAddr string, logger *slog.Logger, configDir string) (*FileStatusStore, error) {
	if logger == nil {
		logger = slog.Default()
	}

	statusDir := filepath.Join(configDir, "status")
	if err := os.MkdirAll(statusDir, 0700); err != nil {
		return nil, fmt.Errorf("statusfile: create status dir: %w", err)
	}

	store := &FileStatusStore{
		statusFile: filepath.Join(statusDir, "current.json"),
		logger:     logger,
		info: StatusInfo{
			PID:        os.Getpid(),
			StartedAt:  time.Now(),
			ListenAddr: listenAddr,
			Servers:    []ServerStatus{},
		},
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

func (s *FileStatusStore) RemoveFile() {
	os.Remove(s.statusFile)
}

func (s *FileStatusStore) writeLocked() {
	data, err := json.MarshalIndent(s.info, "", "  ")
	if err != nil {
		s.logger.Warn("failed to marshal status", "error", err)
		return
	}

	if err := os.WriteFile(s.statusFile, data, 0600); err != nil {
		s.logger.Warn("failed to write status file", "error", err)
	}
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
	home, err := homeDir()
	if err != nil {
		return nil, err
	}

	statusDir := filepath.Join(home, ".config", "leanproxy", "status")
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
	if err := os.MkdirAll(statusDir, 0700); err != nil {
		return nil, fmt.Errorf("statusfile: create status dir: %w", err)
	}

	store := &FileStatusStore{
		statusFile: filepath.Join(statusDir, "current.json"),
		logger:     logger,
		info: StatusInfo{
			PID:        os.Getpid(),
			StartedAt:  time.Now(),
			ListenAddr: "test",
			Servers:    []ServerStatus{},
		},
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

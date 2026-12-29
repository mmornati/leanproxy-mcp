package filesystemtools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	toolReadFile     = "read_file"
	toolWriteFile    = "write_file"
	toolListDir      = "list_directory"
	toolFileInfo     = "file_info"
	toolSearchFiles  = "search_files"
	toolReadMultiple = "read_multiple_files"
)

const (
	// maxInlineFileSize is how much of one file a read returns; a larger
	// file is cut there and reported with "truncated": true.
	maxInlineFileSize = 1 << 20

	// MaxReadMultiplePaths caps how many paths one read_multiple_files call
	// accepts. A longer list is rejected outright rather than silently cut.
	MaxReadMultiplePaths = 50
	// maxReadMultipleBytes caps the total content one read_multiple_files
	// call returns; files past the budget are reported in "errors".
	maxReadMultipleBytes = 8 << 20

	// MaxSearchMatches, MaxSearchEntries and searchBudget bound one
	// search_files call by matches returned, directory entries visited and
	// wall-clock time. Hitting any of them sets "truncated": true.
	MaxSearchMatches = 1000
	MaxSearchEntries = 100000
	searchBudget     = 10 * time.Second
)

// writeTools are the tools that mutate the filesystem. They are neither
// advertised nor callable while the client is read-only.
var writeTools = map[string]bool{
	toolWriteFile: true,
}

type ToolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type ToolHandler func(ctx context.Context, args json.RawMessage, root *os.Root) (interface{}, error)

var filesystemTools = make(map[string]ToolHandler)

func init() {
	filesystemTools[toolReadFile] = handleReadFile
	filesystemTools[toolWriteFile] = handleWriteFile
	filesystemTools[toolListDir] = handleListDir
	filesystemTools[toolFileInfo] = handleFileInfo
	filesystemTools[toolSearchFiles] = handleSearchFiles
	filesystemTools[toolReadMultiple] = handleReadMultiple
}

type FilesystemClient struct {
	logger   *slog.Logger
	root     *os.Root
	roots    []string
	readOnly bool
}

// Options tunes a FilesystemClient.
type Options struct {
	// ReadOnly disables every tool that mutates the filesystem (write_file):
	// such tools are neither advertised nor callable. Defaults to true: the
	// server only becomes able to write when an operator explicitly opts out
	// via LEANPROXY_FILESYSTEM_READ_ONLY=false.
	ReadOnly bool
}

// DefaultOptions returns the safe defaults: read-only.
func DefaultOptions() Options {
	return Options{ReadOnly: true}
}

// NewFilesystemClient builds a client with DefaultOptions, i.e. read-only.
func NewFilesystemClient(logger *slog.Logger, allowedRoots []string) (*FilesystemClient, error) {
	return NewFilesystemClientWithOptions(logger, allowedRoots, DefaultOptions())
}

// NewFilesystemClientWithOptions builds a client rooted at the first allowed
// root.
func NewFilesystemClientWithOptions(logger *slog.Logger, allowedRoots []string, opts Options) (*FilesystemClient, error) {
	if len(allowedRoots) == 0 {
		return nil, fmt.Errorf("filesystem.allowed_roots is required — set at least one allowed root directory in config")
	}

	roots := make([]string, 0, len(allowedRoots))
	for _, r := range allowedRoots {
		cleaned := filepath.Clean(r)
		abs, err := filepath.Abs(cleaned)
		if err != nil {
			return nil, fmt.Errorf("invalid allowed_root %q: %w", r, err)
		}
		roots = append(roots, abs)
	}

	rootDir := roots[0]
	r, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, fmt.Errorf("failed to open root %q: %w", rootDir, err)
	}

	logger.Info("filesystem client initialized",
		"allowed_roots", roots,
		"primary_root", rootDir,
		"read_only", opts.ReadOnly,
	)

	return &FilesystemClient{
		logger:   logger,
		root:     r,
		roots:    roots,
		readOnly: opts.ReadOnly,
	}, nil
}

// IsReadOnly reports whether the write tools are disabled.
func (c *FilesystemClient) IsReadOnly() bool {
	return c.readOnly
}

func (c *FilesystemClient) AllowedRoots() []string {
	return c.roots
}

func (c *FilesystemClient) Close() error {
	return c.root.Close()
}

func (c *FilesystemClient) GetTools() []ToolDefinition {
	all := allTools()
	if !c.readOnly {
		return all
	}
	tools := make([]ToolDefinition, 0, len(all))
	for _, tool := range all {
		if !writeTools[tool.Name] {
			tools = append(tools, tool)
		}
	}
	return tools
}

func allTools() []ToolDefinition {
	return []ToolDefinition{
		{
			Name:        toolReadFile,
			Description: "Read the contents of a regular file. Only the first 1MB is returned; a larger file is reported with truncated: true. Path is resolved relative to the allowed roots.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"path": {"type": "string", "description": "Path to the file (relative to the allowed root)"}
				},
				"required": ["path"]
			}`),
		},
		{
			Name:        toolWriteFile,
			Description: "Write content to a regular file. Creates parent directories if they don't exist. Path is resolved relative to the allowed roots. Paths inside a .git directory, paths through symbolic links and non-regular files are refused.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"path": {"type": "string", "description": "Path to the file (relative to the allowed root)"},
					"content": {"type": "string", "description": "Content to write to the file"}
				},
				"required": ["path", "content"]
			}`),
		},
		{
			Name:        toolListDir,
			Description: "List the contents of a directory. Returns file names, sizes, and whether each entry is a directory.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"path": {"type": "string", "description": "Directory path (relative to the allowed root)"}
				},
				"required": ["path"]
			}`),
		},
		{
			Name:        toolFileInfo,
			Description: "Get detailed information about a file or directory.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"path": {"type": "string", "description": "Path to the file or directory (relative to the allowed root)"}
				},
				"required": ["path"]
			}`),
		},
		{
			Name:        toolSearchFiles,
			Description: "Search for files matching a glob pattern within the allowed root. Returns at most 1000 matches; truncated: true means the search stopped early.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"pattern": {"type": "string", "description": "Glob pattern for the whole path relative to the allowed root (e.g. '*.go', 'src/*.go'). * and ? do not match '/', and ** is not supported"},
					"root": {"type": "string", "description": "Root subdirectory to search from (default: '.')"}
				},
				"required": ["pattern"]
			}`),
		},
		{
			Name:        toolReadMultiple,
			Description: "Read multiple regular files in a single call (at most 50 paths). All paths are resolved relative to the allowed roots.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"paths": {
						"type": "array",
						"items": {"type": "string"},
						"description": "Array of file paths to read"
					}
				},
				"required": ["paths"]
			}`),
		},
	}
}

func (c *FilesystemClient) CallTool(ctx context.Context, name string, args json.RawMessage) (interface{}, error) {
	handler, ok := filesystemTools[name]
	if !ok || (c.readOnly && writeTools[name]) {
		// A write tool in read-only mode is reported exactly like a tool
		// that does not exist: it is not part of this server's surface.
		return nil, fmt.Errorf("unknown tool: %s", name)
	}
	return handler(ctx, args, c.root)
}

// resolvePathWithinRoots checks if the given path is within any allowed root
// and returns the clean path relative to the primary root for os.Root access.
func resolvePathWithinRoots(cleanPath string) (string, error) {
	if cleanPath == "" {
		return "", fmt.Errorf("path must not be empty")
	}

	cleaned := filepath.Clean(cleanPath)
	if cleaned == "" || cleaned == "." {
		return ".", nil
	}

	if filepath.IsAbs(cleaned) {
		return "", fmt.Errorf("absolute paths are not allowed: %q", cleanPath)
	}

	if strings.HasPrefix(cleaned, "..") {
		return "", fmt.Errorf("path %q attempts to escape the allowed root (path traversal not permitted)", cleanPath)
	}

	for _, component := range strings.Split(cleaned, string(filepath.Separator)) {
		if component == ".." {
			return "", fmt.Errorf("path %q contains '..' which escapes the allowed root", cleanPath)
		}
	}

	return cleaned, nil
}

type ReadFileResult struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	Size      int64  `json:"size"`
	Truncated bool   `json:"truncated,omitempty"`
}

// openRegularFile opens cleanPath for reading only if it is a regular file.
//
// Opening a FIFO for reading blocks until a writer appears, a device node
// can block or have side effects, and a socket cannot be opened at all, so
// the type is checked with a stat before the open. The open itself is
// non-blocking where the platform supports it and the type is checked again
// on the open descriptor, which closes the window in which the path could be
// swapped for a FIFO between the two.
func openRegularFile(root *os.Root, cleanPath, displayPath string) (*os.File, fs.FileInfo, error) {
	info, err := root.Stat(cleanPath)
	if err != nil {
		return nil, nil, fmt.Errorf("open file: %w", err)
	}
	if err := requireRegular(info, displayPath); err != nil {
		return nil, nil, err
	}

	// #nosec G304 -- the path is confined to the allowed root by os.Root
	f, err := root.OpenFile(cleanPath, os.O_RDONLY|openNonblock, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open file: %w", err)
	}
	info, err = f.Stat()
	if err == nil {
		err = requireRegular(info, displayPath)
	} else {
		err = fmt.Errorf("stat file: %w", err)
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func requireRegular(info fs.FileInfo, displayPath string) error {
	if info.IsDir() {
		return fmt.Errorf("%q is a directory, not a file", displayPath)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%q is not a regular file (%s); only regular files can be read or written", displayPath, describeMode(info.Mode()))
	}
	return nil
}

func describeMode(mode fs.FileMode) string {
	switch {
	case mode&fs.ModeNamedPipe != 0:
		return "named pipe"
	case mode&fs.ModeSocket != 0:
		return "socket"
	case mode&fs.ModeCharDevice != 0:
		return "character device"
	case mode&fs.ModeDevice != 0:
		return "block device"
	case mode&fs.ModeSymlink != 0:
		return "symbolic link"
	case mode.IsDir():
		return "directory"
	default:
		return "special file"
	}
}

// readRegularFile returns at most limit bytes of a regular file.
func readRegularFile(root *os.Root, cleanPath, displayPath string, limit int64) (ReadFileResult, error) {
	f, info, err := openRegularFile(root, cleanPath, displayPath)
	if err != nil {
		return ReadFileResult{}, err
	}
	defer func() { _ = f.Close() }()

	// Read limit+1 bytes: the size reported by stat can be stale (or zero,
	// for generated files), so whether the content was cut is decided by
	// what was actually read.
	buf, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return ReadFileResult{}, fmt.Errorf("read file: %w", err)
	}
	truncated := int64(len(buf)) > limit
	if truncated {
		buf = buf[:limit]
	}

	return ReadFileResult{
		Path:      cleanPath,
		Content:   string(buf),
		Size:      info.Size(),
		Truncated: truncated,
	}, nil
}

func handleReadFile(_ context.Context, args json.RawMessage, root *os.Root) (interface{}, error) {
	var params struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if params.Path == "" {
		return nil, fmt.Errorf("'path' is required")
	}

	cleanPath, err := resolvePathWithinRoots(params.Path)
	if err != nil {
		return nil, err
	}

	result, err := readRegularFile(root, cleanPath, params.Path, maxInlineFileSize)
	if err != nil {
		return nil, err
	}
	return result, nil
}

type WriteFileResult struct {
	Path         string `json:"path"`
	BytesWritten int64  `json:"bytes_written"`
}

// isGitDirName reports whether one path component names a git directory (or
// the ".git" file of a worktree or submodule) on any filesystem this can run
// on: macOS and Windows compare names case-insensitively, Windows also drops
// trailing dots and spaces, exposes the 8.3 alias "GIT~1" and accepts
// ".git::$INDEX_ALLOCATION" as a spelling of the same directory.
func isGitDirName(component string) bool {
	name := strings.ToLower(component)
	if i := strings.IndexByte(name, ':'); i >= 0 {
		name = name[:i]
	}
	name = strings.TrimRight(name, ". ")
	return name == ".git" || name == "git~1"
}

// checkWritable decides whether write_file may create or replace cleanPath.
//
// Even with writes enabled, three things are refused:
//
//   - anything inside a ".git" directory. A file there (hooks/pre-commit,
//     config with core.fsmonitor or core.sshCommand, ...) is executed by the
//     user's next git command, so writing it is code execution;
//   - a path that goes through a symbolic link, at any depth. os.Root already
//     keeps links from leaving the root, but a link inside the root could
//     still alias the path into ".git" (or anywhere else the textual checks
//     here cannot see);
//   - an existing target that is not a regular file (FIFO, device, socket,
//     directory).
//
// The ".git" test is textual first, then repeated against the filesystem:
// each existing component is compared (same device and inode) with a ".git"
// entry in its own parent, which catches spellings only the filesystem
// treats as equal, such as Unicode-ignorable characters on HFS+.
func checkWritable(root *os.Root, cleanPath, displayPath string) error {
	if cleanPath == "." {
		return fmt.Errorf("%q is a directory, not a file", displayPath)
	}

	components := strings.Split(cleanPath, string(filepath.Separator))
	for _, component := range components {
		if isGitDirName(component) {
			return fmt.Errorf("refusing to write %q: paths inside a .git directory are never writable", displayPath)
		}
	}

	for i := range components {
		prefix := filepath.Join(components[:i+1]...)
		info, err := root.Lstat(prefix)
		if errors.Is(err, fs.ErrNotExist) {
			// Nothing below this point exists yet: it will be created as
			// plain directories and a plain file, with names checked above.
			return nil
		}
		if err != nil {
			return fmt.Errorf("check path: %w", err)
		}

		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("refusing to write %q: %q is a symbolic link, and writes never go through symbolic links", displayPath, prefix)
		}
		if gitInfo, gitErr := root.Lstat(filepath.Join(filepath.Dir(prefix), ".git")); gitErr == nil && os.SameFile(info, gitInfo) {
			return fmt.Errorf("refusing to write %q: paths inside a .git directory are never writable", displayPath)
		}

		last := i == len(components)-1
		switch {
		case !last && !info.IsDir():
			return fmt.Errorf("refusing to write %q: %q is not a directory", displayPath, prefix)
		case last:
			if err := requireRegular(info, displayPath); err != nil {
				return err
			}
		}
	}
	return nil
}

func handleWriteFile(_ context.Context, args json.RawMessage, root *os.Root) (interface{}, error) {
	var params struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if params.Path == "" {
		return nil, fmt.Errorf("'path' is required")
	}

	cleanPath, err := resolvePathWithinRoots(params.Path)
	if err != nil {
		return nil, err
	}

	if err := checkWritable(root, cleanPath, params.Path); err != nil {
		return nil, err
	}

	dir := filepath.Dir(cleanPath)
	if dir != "." {
		if err := root.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("create parent directories: %w", err)
		}
	}

	// Non-blocking for the same reason as reads: should the target have been
	// replaced by a FIFO since checkWritable looked, the open fails or
	// returns at once instead of waiting for a reader.
	// #nosec G302 G304 -- same mode os.Create uses (the umask applies); the path is confined by os.Root and vetted by checkWritable
	f, err := root.OpenFile(cleanPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|openNonblock, 0o666)
	if err != nil {
		return nil, fmt.Errorf("create file: %w", err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat file: %w", err)
	}
	if err := requireRegular(info, params.Path); err != nil {
		return nil, err
	}

	n, err := f.WriteString(params.Content)
	if err != nil {
		return nil, fmt.Errorf("write file: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("write file: %w", err)
	}

	return WriteFileResult{
		Path:         cleanPath,
		BytesWritten: int64(n),
	}, nil
}

type DirEntryResult struct {
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	IsDir bool   `json:"is_dir"`
	Mode  string `json:"mode"`
}

type ListDirResult struct {
	Path    string           `json:"path"`
	Entries []DirEntryResult `json:"entries"`
}

func handleListDir(_ context.Context, args json.RawMessage, root *os.Root) (interface{}, error) {
	var params struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}

	dirPath := params.Path
	if dirPath == "" {
		dirPath = "."
	}

	cleanPath, err := resolvePathWithinRoots(dirPath)
	if err != nil {
		return nil, err
	}

	info, err := root.Stat(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("stat directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%q is not a directory", dirPath)
	}

	entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(cleanPath))
	if err != nil {
		return nil, fmt.Errorf("read directory: %w", err)
	}

	result := make([]DirEntryResult, 0, len(entries))
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			slog.Warn("failed to get file info", "name", e.Name(), "error", err)
			continue
		}
		result = append(result, DirEntryResult{
			Name:  e.Name(),
			Size:  fi.Size(),
			IsDir: e.IsDir(),
			Mode:  fi.Mode().String(),
		})
	}

	return ListDirResult{
		Path:    cleanPath,
		Entries: result,
	}, nil
}

type FileInfoResult struct {
	Path    string `json:"path"`
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	IsDir   bool   `json:"is_dir"`
	Mode    string `json:"mode"`
	ModTime string `json:"mod_time"`
}

func handleFileInfo(_ context.Context, args json.RawMessage, root *os.Root) (interface{}, error) {
	var params struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if params.Path == "" {
		return nil, fmt.Errorf("'path' is required")
	}

	cleanPath, err := resolvePathWithinRoots(params.Path)
	if err != nil {
		return nil, err
	}

	// Stat, not open-then-fstat: opening a FIFO just to describe it would
	// block until a writer appeared.
	info, err := root.Stat(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("stat: %w", err)
	}

	return FileInfoResult{
		Path:    cleanPath,
		Name:    info.Name(),
		Size:    info.Size(),
		IsDir:   info.IsDir(),
		Mode:    info.Mode().String(),
		ModTime: info.ModTime().UTC().Format("2006-01-02T15:04:05Z"),
	}, nil
}

type SearchFilesResult struct {
	Pattern string   `json:"pattern"`
	Files   []string `json:"files"`
	// Truncated is true when the walk stopped before covering the whole
	// tree: the match cap, the entry cap, the time budget or the caller's
	// deadline was reached. More matching files may exist.
	Truncated bool `json:"truncated"`
}

func handleSearchFiles(ctx context.Context, args json.RawMessage, root *os.Root) (interface{}, error) {
	var params struct {
		Pattern string `json:"pattern"`
		Root    string `json:"root"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if params.Pattern == "" {
		return nil, fmt.Errorf("'pattern' is required")
	}

	searchRoot := params.Root
	if searchRoot == "" {
		searchRoot = "."
	}

	cleanRoot, err := resolvePathWithinRoots(searchRoot)
	if err != nil {
		return nil, err
	}

	result, err := searchFiles(ctx, root, cleanRoot, params.Pattern, searchLimits{
		matches:  MaxSearchMatches,
		entries:  MaxSearchEntries,
		deadline: time.Now().Add(searchBudget),
	})
	if err != nil {
		return nil, fmt.Errorf("search files: %w", err)
	}
	return result, nil
}

type searchLimits struct {
	matches  int
	entries  int
	deadline time.Time
}

// searchFiles walks the tree under cleanRoot and collects the files whose
// path matches pattern. The walk never follows symbolic links (WalkDir does
// not descend into them, and os.Root would refuse one that leaves the root)
// and stops, setting Truncated, as soon as one of the limits is reached, so
// a search over a huge tree costs a bounded amount of time and memory.
func searchFiles(ctx context.Context, root *os.Root, cleanRoot, pattern string, limits searchLimits) (SearchFilesResult, error) {
	result := SearchFilesResult{Pattern: pattern, Files: []string{}}
	walkRoot := filepath.ToSlash(cleanRoot)
	visited := 0

	err := fs.WalkDir(root.FS(), walkRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if path == walkRoot {
				return walkErr
			}
			// An unreadable subdirectory hides its own contents; it does
			// not invalidate what the rest of the tree has to offer.
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}

		visited++
		if visited > limits.entries || ctx.Err() != nil || time.Now().After(limits.deadline) {
			result.Truncated = true
			return fs.SkipAll
		}

		if d.IsDir() {
			return nil
		}
		matched, matchErr := filepath.Match(pattern, path)
		if matchErr != nil || !matched {
			return nil
		}
		if len(result.Files) >= limits.matches {
			result.Truncated = true
			return fs.SkipAll
		}
		result.Files = append(result.Files, path)
		return nil
	})
	if err != nil {
		return SearchFilesResult{}, err
	}
	return result, nil
}

type ReadMultipleResult struct {
	Files  []ReadFileResult `json:"files"`
	Errors []FileError      `json:"errors,omitempty"`
}

type FileError struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

func handleReadMultiple(ctx context.Context, args json.RawMessage, root *os.Root) (interface{}, error) {
	var params struct {
		Paths []string `json:"paths"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if len(params.Paths) == 0 {
		return nil, fmt.Errorf("'paths' is required and must be a non-empty array")
	}
	if len(params.Paths) > MaxReadMultiplePaths {
		return nil, fmt.Errorf("too many paths: %d given, at most %d per call", len(params.Paths), MaxReadMultiplePaths)
	}

	files := make([]ReadFileResult, 0, len(params.Paths))
	var fileErrors []FileError
	remaining := int64(maxReadMultipleBytes)

	for _, p := range params.Paths {
		if err := ctx.Err(); err != nil {
			fileErrors = append(fileErrors, FileError{Path: p, Error: fmt.Sprintf("not read: %v", err)})
			continue
		}
		if remaining <= 0 {
			fileErrors = append(fileErrors, FileError{Path: p, Error: fmt.Sprintf("not read: the %d byte budget of one call is used up", maxReadMultipleBytes)})
			continue
		}

		cleanPath, err := resolvePathWithinRoots(p)
		if err != nil {
			fileErrors = append(fileErrors, FileError{Path: p, Error: err.Error()})
			continue
		}

		limit := int64(maxInlineFileSize)
		if remaining < limit {
			limit = remaining
		}
		file, err := readRegularFile(root, cleanPath, p, limit)
		if err != nil {
			fileErrors = append(fileErrors, FileError{Path: p, Error: err.Error()})
			continue
		}
		remaining -= int64(len(file.Content))
		files = append(files, file)
	}

	result := ReadMultipleResult{
		Files: files,
	}
	if len(fileErrors) > 0 {
		result.Errors = fileErrors
	}
	return result, nil
}

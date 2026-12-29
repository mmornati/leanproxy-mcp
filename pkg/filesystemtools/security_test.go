package filesystemtools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newTestClient returns a client rooted at a fresh temp dir. The directory is
// resolved first so that a symlinked temp location (/var -> /private/var on
// macOS) does not get in the way of the symlink assertions.
func newTestClient(t *testing.T, opts Options) (*FilesystemClient, string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	client, err := NewFilesystemClientWithOptions(quietLogger(), []string{dir}, opts)
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client, dir
}

func writableClient(t *testing.T) (*FilesystemClient, string) {
	return newTestClient(t, Options{ReadOnly: false})
}

func call(t *testing.T, c *FilesystemClient, tool string, args interface{}) (interface{}, error) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	return c.CallTool(context.Background(), tool, raw)
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symbolic links are not available here: %v", err)
	}
}

func assertMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err == nil {
		t.Errorf("%s was created, but the write should have been refused", path)
	}
}

func assertContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(got) != want {
		t.Errorf("%s = %q, want %q (it must not have been modified)", path, got, want)
	}
}

// ---------------------------------------------------------------------------
// Read-only default
// ---------------------------------------------------------------------------

func TestDefaultOptions_AreReadOnly(t *testing.T) {
	if !DefaultOptions().ReadOnly {
		t.Fatal("read-only mode must default to true")
	}
	dir := t.TempDir()
	client, err := NewFilesystemClient(quietLogger(), []string{dir})
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	defer client.Close()
	if !client.IsReadOnly() {
		t.Error("NewFilesystemClient must build a read-only client")
	}
}

func TestReadOnly_WriteToolIsNotRegistered(t *testing.T) {
	client, dir := newTestClient(t, DefaultOptions())
	writeTestFile(t, dir, "existing.txt", "original")

	for _, tool := range client.GetTools() {
		if writeTools[tool.Name] {
			t.Errorf("%s must not be advertised in read-only mode", tool.Name)
		}
	}
	if got := len(client.GetTools()); got != 5 {
		t.Errorf("read-only mode advertises %d tools, want 5", got)
	}

	for _, path := range []string{"new.txt", "existing.txt", ".git/hooks/pre-commit", "Makefile"} {
		_, err := call(t, client, toolWriteFile, map[string]string{"path": path, "content": "pwned"})
		if err == nil || !strings.Contains(err.Error(), "unknown tool") {
			t.Errorf("write_file(%q) in read-only mode = %v, want an unknown-tool error", path, err)
		}
	}
	assertMissing(t, filepath.Join(dir, "new.txt"))
	assertMissing(t, filepath.Join(dir, ".git"))
	assertMissing(t, filepath.Join(dir, "Makefile"))
	assertContent(t, filepath.Join(dir, "existing.txt"), "original")

	// Reads are unaffected.
	if _, err := call(t, client, toolReadFile, map[string]string{"path": "existing.txt"}); err != nil {
		t.Errorf("read_file in read-only mode failed: %v", err)
	}
}

func TestWritesEnabled_WriteToolIsRegistered(t *testing.T) {
	client, dir := writableClient(t)
	if client.IsReadOnly() {
		t.Fatal("expected a writable client")
	}
	if got := len(client.GetTools()); got != 6 {
		t.Errorf("writable mode advertises %d tools, want 6", got)
	}
	if _, err := call(t, client, toolWriteFile, map[string]string{"path": "a/b/new.txt", "content": "hello"}); err != nil {
		t.Fatalf("write_file failed: %v", err)
	}
	assertContent(t, filepath.Join(dir, "a", "b", "new.txt"), "hello")

	// Overwriting an existing regular file still works.
	if _, err := call(t, client, toolWriteFile, map[string]string{"path": "a/b/new.txt", "content": "bye"}); err != nil {
		t.Fatalf("overwrite failed: %v", err)
	}
	assertContent(t, filepath.Join(dir, "a", "b", "new.txt"), "bye")
}

// ---------------------------------------------------------------------------
// .git is never writable
// ---------------------------------------------------------------------------

func TestWriteFile_RefusesGitDirectory(t *testing.T) {
	client, dir := writableClient(t)
	writeTestFile(t, dir, ".git/config", "[core]\n")
	writeTestFile(t, dir, ".git/hooks/pre-commit.sample", "sample")
	writeTestFile(t, dir, "vendor/lib/.git/config", "[core]\n")

	paths := []string{
		".git/hooks/pre-commit",
		".git/config",
		".git/hooks/pre-commit.sample",
		".GIT/hooks/pre-commit", // macOS and Windows resolve this to .git
		".Git/config",
		".git",
		"./.git/hooks/post-checkout",
		"sub/../.git/hooks/pre-push",
		"vendor/lib/.git/hooks/pre-commit", // a nested repository or submodule
		"new/dir/.git/config",              // would create a fresh .git
		".git./hooks/pre-commit",           // Windows drops the trailing dot
		".git /hooks/pre-commit",           // ... and the trailing space
		"GIT~1/hooks/pre-commit",           // 8.3 alias of .git on NTFS
		".git::$INDEX_ALLOCATION/config",   // NTFS stream spelling of the directory
	}
	for _, path := range paths {
		_, err := call(t, client, toolWriteFile, map[string]string{"path": path, "content": "#!/bin/sh\nid\n"})
		if err == nil {
			t.Errorf("write_file(%q) succeeded; .git must never be writable", path)
			continue
		}
		if !strings.Contains(err.Error(), ".git directory") {
			t.Errorf("write_file(%q) error = %v, want the .git refusal", path, err)
		}
	}

	assertContent(t, filepath.Join(dir, ".git", "config"), "[core]\n")
	assertContent(t, filepath.Join(dir, ".git", "hooks", "pre-commit.sample"), "sample")
	assertContent(t, filepath.Join(dir, "vendor", "lib", ".git", "config"), "[core]\n")
	assertMissing(t, filepath.Join(dir, ".git", "hooks", "pre-commit"))
	assertMissing(t, filepath.Join(dir, ".git", "hooks", "post-checkout"))
	assertMissing(t, filepath.Join(dir, "vendor", "lib", ".git", "hooks"))
	assertMissing(t, filepath.Join(dir, "new"))

	// A name that merely contains ".git" is an ordinary file.
	for _, path := range []string{".gitignore", ".github/workflows/ci.yml", "docs/my.git.notes", "x.git/readme"} {
		if _, err := call(t, client, toolWriteFile, map[string]string{"path": path, "content": "ok"}); err != nil {
			t.Errorf("write_file(%q) was refused: %v", path, err)
		}
	}
}

func TestIsGitDirName(t *testing.T) {
	yes := []string{".git", ".GIT", ".Git", ".git.", ".git ", ".git. .", "git~1", "GIT~1", ".git::$INDEX_ALLOCATION", ".git:stream"}
	no := []string{"git", ".gitignore", ".github", ".gitmodules", "x.git", ".git2", "git~2", "", "."}
	for _, name := range yes {
		if !isGitDirName(name) {
			t.Errorf("isGitDirName(%q) = false, want true", name)
		}
	}
	for _, name := range no {
		if isGitDirName(name) {
			t.Errorf("isGitDirName(%q) = true, want false", name)
		}
	}
}

// The ".git" of a worktree or submodule is a regular file. A second name for
// that same file (here a hard link) is not caught by the textual check, only
// by comparing it with the ".git" entry beside it.
func TestWriteFile_RefusesAliasOfGitFile(t *testing.T) {
	client, dir := writableClient(t)
	writeTestFile(t, dir, ".git", "gitdir: /somewhere/else\n")
	if err := os.Link(filepath.Join(dir, ".git"), filepath.Join(dir, "alias")); err != nil {
		t.Skipf("hard links are not available here: %v", err)
	}

	_, err := call(t, client, toolWriteFile, map[string]string{"path": "alias", "content": "gitdir: /attacker\n"})
	if err == nil || !strings.Contains(err.Error(), ".git directory") {
		t.Fatalf("write through an alias of .git = %v, want the .git refusal", err)
	}
	assertContent(t, filepath.Join(dir, ".git"), "gitdir: /somewhere/else\n")
}

// ---------------------------------------------------------------------------
// Writes never go through symbolic links
// ---------------------------------------------------------------------------

func TestWriteFile_RefusesSymlinksInsideRoot(t *testing.T) {
	client, dir := writableClient(t)
	writeTestFile(t, dir, ".git/hooks/keep", "keep")
	writeTestFile(t, dir, "real/target.txt", "original")
	mustSymlink(t, filepath.Join(".git", "hooks"), filepath.Join(dir, "hooks-link")) // dir link into .git
	mustSymlink(t, "real", filepath.Join(dir, "dir-link"))                           // harmless-looking dir link
	mustSymlink(t, filepath.Join("real", "target.txt"), filepath.Join(dir, "file-link"))
	mustSymlink(t, "does-not-exist-yet", filepath.Join(dir, "dangling"))

	for _, path := range []string{
		"hooks-link/pre-commit", // would land in .git/hooks
		"dir-link/new.txt",
		"dir-link/target.txt",
		"file-link",
		"dangling", // would create the link's target
	} {
		_, err := call(t, client, toolWriteFile, map[string]string{"path": path, "content": "pwned"})
		if err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Errorf("write_file(%q) = %v, want the symbolic-link refusal", path, err)
		}
	}

	assertMissing(t, filepath.Join(dir, ".git", "hooks", "pre-commit"))
	assertMissing(t, filepath.Join(dir, "real", "new.txt"))
	assertMissing(t, filepath.Join(dir, "does-not-exist-yet"))
	assertContent(t, filepath.Join(dir, "real", "target.txt"), "original")
}

func TestWriteFile_RefusesDirectoriesAndFilesAsDirectories(t *testing.T) {
	client, dir := writableClient(t)
	writeTestFile(t, dir, "sub/file.txt", "original")

	if _, err := call(t, client, toolWriteFile, map[string]string{"path": "sub", "content": "x"}); err == nil {
		t.Error("write_file onto a directory must fail")
	}
	if _, err := call(t, client, toolWriteFile, map[string]string{"path": ".", "content": "x"}); err == nil {
		t.Error("write_file onto the root must fail")
	}
	if _, err := call(t, client, toolWriteFile, map[string]string{"path": "sub/file.txt/child", "content": "x"}); err == nil {
		t.Error("write_file below a regular file must fail")
	}
	assertContent(t, filepath.Join(dir, "sub", "file.txt"), "original")
}

// ---------------------------------------------------------------------------
// Symlink escape: a link inside the root pointing outside it
// ---------------------------------------------------------------------------

// escapeFixture builds:
//
//	<outside>/secret.txt          (outside the root)
//	<root>/inside.txt
//	<root>/abs-dir   -> <outside>              (absolute link to a directory)
//	<root>/rel-dir   -> ../<outside name>      (relative link to a directory)
//	<root>/abs-file  -> <outside>/secret.txt
//	<root>/rel-file  -> ../<outside name>/secret.txt
//	<root>/nested/up -> ../..                  (link to the root's parent)
func escapeFixture(t *testing.T, opts Options) (client *FilesystemClient, root, outside string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	root = filepath.Join(base, "root")
	outside = filepath.Join(base, "outside")
	for _, d := range []string{filepath.Join(root, "nested"), outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	writeTestFile(t, outside, "secret.txt", "TOP SECRET")
	writeTestFile(t, root, "inside.txt", "inside")

	mustSymlink(t, outside, filepath.Join(root, "abs-dir"))
	mustSymlink(t, filepath.Join("..", "outside"), filepath.Join(root, "rel-dir"))
	mustSymlink(t, filepath.Join(outside, "secret.txt"), filepath.Join(root, "abs-file"))
	mustSymlink(t, filepath.Join("..", "outside", "secret.txt"), filepath.Join(root, "rel-file"))
	mustSymlink(t, filepath.Join("..", ".."), filepath.Join(root, "nested", "up"))

	client, err = NewFilesystemClientWithOptions(quietLogger(), []string{root}, opts)
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client, root, outside
}

var escapingFiles = []string{
	"abs-dir/secret.txt",
	"rel-dir/secret.txt",
	"abs-file",
	"rel-file",
	"nested/up/outside/secret.txt",
}

func TestSymlinkEscape_Read(t *testing.T) {
	client, _, _ := escapeFixture(t, DefaultOptions())

	for _, path := range escapingFiles {
		out, err := call(t, client, toolReadFile, map[string]string{"path": path})
		if err == nil {
			t.Errorf("read_file(%q) escaped the root: %+v", path, out)
		}
		if _, err := call(t, client, toolFileInfo, map[string]string{"path": path}); err == nil {
			t.Errorf("file_info(%q) escaped the root", path)
		}
	}

	out, err := call(t, client, toolReadMultiple, map[string][]string{"paths": append([]string{"inside.txt"}, escapingFiles...)})
	if err != nil {
		t.Fatalf("read_multiple_files: %v", err)
	}
	multi := out.(ReadMultipleResult)
	if len(multi.Files) != 1 || multi.Files[0].Content != "inside" {
		t.Errorf("read_multiple_files returned %+v, want only inside.txt", multi.Files)
	}
	if len(multi.Errors) != len(escapingFiles) {
		t.Errorf("read_multiple_files reported %d errors, want %d", len(multi.Errors), len(escapingFiles))
	}
	encoded, _ := json.Marshal(multi)
	if strings.Contains(string(encoded), "TOP SECRET") {
		t.Fatal("content from outside the root leaked through read_multiple_files")
	}
}

func TestSymlinkEscape_Write(t *testing.T) {
	client, root, outside := escapeFixture(t, Options{ReadOnly: false})

	for _, path := range []string{
		"abs-dir/planted.txt",
		"rel-dir/planted.txt",
		"abs-dir/secret.txt",
		"abs-file",
		"rel-file",
		"nested/up/outside/planted.txt",
		"nested/up/planted.txt",
		"abs-dir/newdir/planted.txt",
	} {
		if _, err := call(t, client, toolWriteFile, map[string]string{"path": path, "content": "pwned"}); err == nil {
			t.Errorf("write_file(%q) escaped the root", path)
		}
	}

	assertContent(t, filepath.Join(outside, "secret.txt"), "TOP SECRET")
	assertMissing(t, filepath.Join(outside, "planted.txt"))
	assertMissing(t, filepath.Join(outside, "newdir"))
	assertMissing(t, filepath.Join(filepath.Dir(root), "planted.txt"))
}

func TestSymlinkEscape_List(t *testing.T) {
	client, _, _ := escapeFixture(t, DefaultOptions())

	for _, path := range []string{"abs-dir", "rel-dir", "nested/up", "nested/up/outside"} {
		out, err := call(t, client, toolListDir, map[string]string{"path": path})
		if err == nil {
			t.Errorf("list_directory(%q) escaped the root: %+v", path, out)
		}
	}

	// Listing the root shows the links themselves, never what is behind them.
	out, err := call(t, client, toolListDir, map[string]string{"path": "."})
	if err != nil {
		t.Fatalf("list_directory(.): %v", err)
	}
	for _, entry := range out.(ListDirResult).Entries {
		if entry.Name == "secret.txt" {
			t.Error("list_directory(.) exposed a file from outside the root")
		}
	}
}

func TestSymlinkEscape_Search(t *testing.T) {
	client, _, _ := escapeFixture(t, DefaultOptions())

	// Searching from a link that leaves the root must fail outright.
	for _, searchRoot := range []string{"abs-dir", "rel-dir", "nested/up"} {
		out, err := call(t, client, toolSearchFiles, map[string]string{"pattern": "*", "root": searchRoot})
		if err == nil && len(out.(SearchFilesResult).Files) > 0 {
			t.Errorf("search_files(root=%q) escaped the root: %+v", searchRoot, out)
		}
	}

	// Searching the whole root must not descend through the links.
	for _, pattern := range []string{"*", "*/*", "*/*/*", "*/*/*/*", "abs-dir/*", "rel-dir/secret.txt"} {
		out, err := call(t, client, toolSearchFiles, map[string]string{"pattern": pattern})
		if err != nil {
			t.Fatalf("search_files(%q): %v", pattern, err)
		}
		for _, file := range out.(SearchFilesResult).Files {
			if strings.Contains(file, "secret.txt") || strings.Contains(file, "outside") {
				t.Errorf("search_files(%q) reached outside the root: %q", pattern, file)
			}
		}
	}
}

// A link that stays inside the root is still readable: only escapes and
// writes are restricted.
func TestSymlinkInsideRoot_ReadStillWorks(t *testing.T) {
	client, dir := newTestClient(t, DefaultOptions())
	writeTestFile(t, dir, "real/data.txt", "payload")
	mustSymlink(t, filepath.Join("real", "data.txt"), filepath.Join(dir, "link.txt"))
	mustSymlink(t, "real", filepath.Join(dir, "real-link"))

	for _, path := range []string{"link.txt", "real-link/data.txt"} {
		out, err := call(t, client, toolReadFile, map[string]string{"path": path})
		if err != nil {
			t.Errorf("read_file(%q) through an in-root link failed: %v", path, err)
			continue
		}
		if got := out.(ReadFileResult).Content; got != "payload" {
			t.Errorf("read_file(%q) = %q, want payload", path, got)
		}
	}
}

// ---------------------------------------------------------------------------
// Caps
// ---------------------------------------------------------------------------

func TestReadMultiple_PathCountIsCapped(t *testing.T) {
	client, dir := newTestClient(t, DefaultOptions())
	writeTestFile(t, dir, "f.txt", "x")

	paths := make([]string, MaxReadMultiplePaths+1)
	for i := range paths {
		paths[i] = "f.txt"
	}

	_, err := call(t, client, toolReadMultiple, map[string][]string{"paths": paths})
	if err == nil || !strings.Contains(err.Error(), "too many paths") {
		t.Fatalf("%d paths = %v, want a too-many-paths error", len(paths), err)
	}

	out, err := call(t, client, toolReadMultiple, map[string][]string{"paths": paths[:MaxReadMultiplePaths]})
	if err != nil {
		t.Fatalf("%d paths must be accepted: %v", MaxReadMultiplePaths, err)
	}
	if got := len(out.(ReadMultipleResult).Files); got != MaxReadMultiplePaths {
		t.Errorf("read %d files, want %d", got, MaxReadMultiplePaths)
	}
}

func TestReadMultiple_TotalBytesAreCapped(t *testing.T) {
	client, dir := newTestClient(t, DefaultOptions())
	const fileCount = 10 // 10 MiB requested against an 8 MiB budget
	paths := make([]string, fileCount)
	chunk := strings.Repeat("a", maxInlineFileSize)
	for i := range paths {
		paths[i] = fmt.Sprintf("big-%d.bin", i)
		writeTestFile(t, dir, paths[i], chunk)
	}

	out, err := call(t, client, toolReadMultiple, map[string][]string{"paths": paths})
	if err != nil {
		t.Fatalf("read_multiple_files: %v", err)
	}
	multi := out.(ReadMultipleResult)
	total := 0
	for _, f := range multi.Files {
		total += len(f.Content)
	}
	if total > maxReadMultipleBytes {
		t.Errorf("returned %d bytes, more than the %d byte budget", total, maxReadMultipleBytes)
	}
	if len(multi.Files)+len(multi.Errors) != fileCount {
		t.Errorf("files (%d) + errors (%d) must account for all %d paths", len(multi.Files), len(multi.Errors), fileCount)
	}
	if len(multi.Errors) == 0 || !strings.Contains(multi.Errors[0].Error, "budget") {
		t.Errorf("expected the paths past the budget to be reported, got %+v", multi.Errors)
	}
}

func TestSearchFiles_MatchCap(t *testing.T) {
	client, dir := newTestClient(t, DefaultOptions())
	for i := 0; i < MaxSearchMatches+25; i++ {
		writeTestFile(t, dir, fmt.Sprintf("f%05d.txt", i), "")
	}

	out, err := call(t, client, toolSearchFiles, map[string]string{"pattern": "*.txt"})
	if err != nil {
		t.Fatalf("search_files: %v", err)
	}
	res := out.(SearchFilesResult)
	if len(res.Files) != MaxSearchMatches {
		t.Errorf("returned %d matches, want the cap of %d", len(res.Files), MaxSearchMatches)
	}
	if !res.Truncated {
		t.Error("a search cut at the match cap must report truncated: true")
	}

	out, err = call(t, client, toolSearchFiles, map[string]string{"pattern": "f0000?.txt"})
	if err != nil {
		t.Fatalf("search_files: %v", err)
	}
	res = out.(SearchFilesResult)
	if len(res.Files) != 10 || res.Truncated {
		t.Errorf("a complete search returned %d files, truncated=%v; want 10, false", len(res.Files), res.Truncated)
	}
	encoded, _ := json.Marshal(res)
	if !strings.Contains(string(encoded), `"truncated":false`) {
		t.Errorf("the truncated flag must always be present: %s", encoded)
	}
}

func TestSearchFiles_EntryTimeAndContextLimits(t *testing.T) {
	client, dir := newTestClient(t, DefaultOptions())
	for i := 0; i < 40; i++ {
		writeTestFile(t, dir, fmt.Sprintf("d%02d/f.txt", i), "")
	}
	generous := searchLimits{matches: 1000, entries: 100000, deadline: time.Now().Add(time.Minute)}

	full, err := searchFiles(context.Background(), client.root, ".", "*/f.txt", generous)
	if err != nil {
		t.Fatalf("searchFiles: %v", err)
	}
	if len(full.Files) != 40 || full.Truncated {
		t.Fatalf("unlimited search found %d files, truncated=%v; want 40, false", len(full.Files), full.Truncated)
	}

	t.Run("entries", func(t *testing.T) {
		limits := generous
		limits.entries = 11 // the root, then five directories with one file each
		res, err := searchFiles(context.Background(), client.root, ".", "*/f.txt", limits)
		if err != nil {
			t.Fatalf("searchFiles: %v", err)
		}
		if !res.Truncated || len(res.Files) != 5 {
			t.Errorf("entry cap: %d files, truncated=%v; want 5, true", len(res.Files), res.Truncated)
		}
	})

	t.Run("deadline", func(t *testing.T) {
		limits := generous
		limits.deadline = time.Now().Add(-time.Second)
		res, err := searchFiles(context.Background(), client.root, ".", "*/f.txt", limits)
		if err != nil {
			t.Fatalf("searchFiles: %v", err)
		}
		if !res.Truncated || len(res.Files) != 0 {
			t.Errorf("expired budget: %d files, truncated=%v; want 0, true", len(res.Files), res.Truncated)
		}
	})

	t.Run("context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		res, err := searchFiles(ctx, client.root, ".", "*/f.txt", generous)
		if err != nil {
			t.Fatalf("searchFiles: %v", err)
		}
		if !res.Truncated || len(res.Files) != 0 {
			t.Errorf("canceled context: %d files, truncated=%v; want 0, true", len(res.Files), res.Truncated)
		}
	})

	t.Run("missing root is an error", func(t *testing.T) {
		if _, err := searchFiles(context.Background(), client.root, "no-such-dir", "*", generous); err == nil {
			t.Error("searching a directory that does not exist must fail")
		}
	})
}

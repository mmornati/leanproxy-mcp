//go:build unix

package filesystemtools

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// within fails the test if fn has not returned after a few seconds. Every
// operation below used to (or could) block forever on a FIFO with no peer.
func within(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s blocked on a FIFO", what)
	}
}

func fifoFixture(t *testing.T, opts Options) (*FilesystemClient, string) {
	t.Helper()
	client, dir := newTestClient(t, opts)
	writeTestFile(t, dir, "regular.txt", "regular")
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600); err != nil {
		t.Skipf("cannot create a FIFO here: %v", err)
	}
	mustSymlink(t, "pipe", filepath.Join(dir, "pipe-link"))
	return client, dir
}

func TestReadFile_RefusesFIFOWithoutBlocking(t *testing.T) {
	client, _ := fifoFixture(t, DefaultOptions())

	for _, path := range []string{"pipe", "pipe-link"} {
		within(t, "read_file("+path+")", func() {
			_, err := call(t, client, toolReadFile, map[string]string{"path": path})
			if err == nil || !strings.Contains(err.Error(), "not a regular file (named pipe)") {
				t.Errorf("read_file(%q) = %v, want the non-regular refusal", path, err)
			}
		})
	}

	within(t, "read_multiple_files", func() {
		out, err := call(t, client, toolReadMultiple, map[string][]string{"paths": {"pipe", "regular.txt", "pipe-link"}})
		if err != nil {
			t.Fatalf("read_multiple_files: %v", err)
		}
		multi := out.(ReadMultipleResult)
		if len(multi.Files) != 1 || multi.Files[0].Content != "regular" {
			t.Errorf("files = %+v, want only regular.txt", multi.Files)
		}
		if len(multi.Errors) != 2 {
			t.Errorf("errors = %+v, want one per FIFO path", multi.Errors)
		}
	})
}

func TestFileInfoListAndSearch_DoNotOpenFIFOs(t *testing.T) {
	client, _ := fifoFixture(t, DefaultOptions())

	within(t, "file_info", func() {
		out, err := call(t, client, toolFileInfo, map[string]string{"path": "pipe"})
		if err != nil {
			t.Fatalf("file_info on a FIFO must describe it, got %v", err)
		}
		if mode := out.(FileInfoResult).Mode; !strings.HasPrefix(mode, "p") {
			t.Errorf("mode = %q, want a named pipe", mode)
		}
	})
	within(t, "list_directory", func() {
		out, err := call(t, client, toolListDir, map[string]string{"path": "."})
		if err != nil {
			t.Fatalf("list_directory: %v", err)
		}
		if got := len(out.(ListDirResult).Entries); got != 3 {
			t.Errorf("listed %d entries, want 3", got)
		}
	})
	within(t, "search_files", func() {
		out, err := call(t, client, toolSearchFiles, map[string]string{"pattern": "pipe*"})
		if err != nil {
			t.Fatalf("search_files: %v", err)
		}
		if got := len(out.(SearchFilesResult).Files); got != 2 {
			t.Errorf("found %d entries, want 2", got)
		}
	})
}

func TestWriteFile_RefusesFIFOWithoutBlocking(t *testing.T) {
	client, dir := fifoFixture(t, Options{ReadOnly: false})

	within(t, "write_file", func() {
		_, err := call(t, client, toolWriteFile, map[string]string{"path": "pipe", "content": "x"})
		if err == nil || !strings.Contains(err.Error(), "not a regular file (named pipe)") {
			t.Errorf("write_file onto a FIFO = %v, want the non-regular refusal", err)
		}
	})

	info, err := os.Lstat(filepath.Join(dir, "pipe"))
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		t.Errorf("the FIFO must be left in place, got %v (err %v)", info, err)
	}
}

// openRegularFile is the second line of defense: even when the stat is
// bypassed (the path is swapped for a FIFO right after it), the open is
// non-blocking and the descriptor is re-checked.
func TestOpenNonblock_FIFOOpenReturnsImmediately(t *testing.T) {
	client, _ := fifoFixture(t, DefaultOptions())

	within(t, "a non-blocking open", func() {
		f, err := client.root.OpenFile("pipe", os.O_RDONLY|openNonblock, 0)
		if err != nil {
			return // refusing is as good as returning
		}
		defer f.Close()
		info, statErr := f.Stat()
		if statErr != nil {
			t.Fatalf("stat: %v", statErr)
		}
		if err := requireRegular(info, "pipe"); err == nil {
			t.Error("requireRegular accepted a FIFO descriptor")
		}
	})
}

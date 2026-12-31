package toolbelt

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/go/core/filesafe"
)

// TestCatalogReaders_RefuseOversizeAndFIFO pins that the baked catalog, the
// refresh cache and an overlay are each read through one bound: a file past
// maxCatalogBytes is refused before it is read, a FIFO with no writer is
// refused without blocking, and a relative path still reads.
func TestCatalogReaders_RefuseOversizeAndFIFO(t *testing.T) {
	const doc = `{"entries":{}}`
	readers := map[string]func(path string) error{
		"catalog file": func(path string) error {
			_, err := loadCatalogFile(path)
			return err
		},
		"refresh cache": func(path string) error {
			_, _, err := readCachedCatalog(path)
			return err
		},
		"overlay": func(path string) error {
			_, err := readOverlayDoc(path)
			return err
		},
	}
	for name, read := range readers {
		t.Run(name+"/oversize", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "doc.json")
			if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(path, maxCatalogBytes+1); err != nil {
				t.Fatal(err)
			}
			if err := read(path); !errors.Is(err, filesafe.ErrFileTooLarge) {
				t.Errorf("read of a %d-byte file = %v, want ErrFileTooLarge", maxCatalogBytes+1, err)
			}
		})
		t.Run(name+"/fifo", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "doc.json")
			if err := syscall.Mkfifo(path, 0o644); err != nil {
				t.Fatalf("Setup: mkfifo: %v", err)
			}
			t.Cleanup(func() {
				// Releases a reader still blocked in open.
				if f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
					_ = f.Close()
				}
			})
			done := make(chan error, 1)
			go func() { done <- read(path) }()
			select {
			case err := <-done:
				if !errors.Is(err, filesafe.ErrNotRegular) {
					t.Errorf("read of a FIFO = %v, want ErrNotRegular", err)
				}
			case <-time.After(time.Second):
				t.Fatal("read of a FIFO has not returned after 1s")
			}
		})
		t.Run(name+"/relative path", func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "doc.json"), []byte(doc), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Chdir(dir)
			if err := read("doc.json"); err != nil {
				t.Errorf("read of a relative path = %v, want nil", err)
			}
		})
	}
}

// TestLoadCatalog_LogsNoServerPath pins that an unreadable catalog is logged
// by its base name with an error that names no directory, since filesafe's
// read errors render no path.
func TestLoadCatalog_LogsNoServerPath(t *testing.T) {
	dir := t.TempDir()
	logs := &logCapture{}
	loadCatalog(filepath.Join(dir, "missing-catalog.json"), slog.New(logs))
	if !logs.has("WARN", "tools.catalog.unavailable", "path=missing-catalog.json", "no such file or directory") {
		t.Errorf("logs = %q, want the base name and the OS reason", logs.all())
	}
	for _, line := range logs.all() {
		if strings.Contains(line, dir) {
			t.Errorf("log line carries a server path: %q", line)
		}
	}
}

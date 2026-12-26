package node

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// A conversation whose presence file another process holds locked is open: it
// is not resumed, however old its last write; released, it is free.
func TestAgyOpenByPresenceLock(t *testing.T) {
	spec := agySpec(t, "ok")
	spec.ResumeID = "conv-7"
	path := filepath.Join(agyHome(), "presence", "conv-7.lock")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path) //nolint:gosec // G304: the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if agyPresence(agyHome(), "conv-7") != nil {
		t.Fatal("an unlocked presence file counts as open")
	}
	h := windows.Handle(f.Fd())
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped)); err != nil {
		t.Fatal(err)
	}
	if !agyOccupied(agyHome(), "conv-7", time.Now(), time.Now()) {
		t.Fatal("a locked conversation counts as free")
	}
	if err := (DesktopLauncher{}).Run(t.Context(), spec, func(string) { t.Error("resumed") }); !errors.Is(err, errAgyOpen) {
		t.Fatalf("resumed an open conversation: %v", err)
	}
	if err := windows.UnlockFileEx(h, 0, 1, 0, new(windows.Overlapped)); err != nil {
		t.Fatal(err)
	}
	if agyOccupied(agyHome(), "conv-7", time.Now(), time.Now()) {
		t.Fatal("a released conversation counts as open")
	}
}

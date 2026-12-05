package media

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestWatchMarksTagTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Show S01E01.mkv")
	if err := os.WriteFile(path, []byte("video"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setxattr(path, "user.streambox.probe", []byte("1"), 0); errors.Is(err, unix.ENOTSUP) {
		t.Skipf("temporary directory refuses extended attributes: %v", err)
	}
	var marks WatchMarks
	if marks.Marked(path) {
		t.Fatal("a new file is marked")
	}
	if !marks.Mark(path) {
		t.Fatal("first Mark reported the file as marked already")
	}
	if marks.Mark(path) {
		t.Error("second Mark reported a new mark")
	}
	if len(marks.memory) != 0 {
		t.Errorf("mark kept in memory although the file accepts attributes: %v", marks.memory)
	}
	value := make([]byte, 64)
	n, err := unix.Getxattr(path, WatchedAttr, value)
	if err != nil {
		t.Fatalf("read %s: %v", WatchedAttr, err)
	}
	if _, err := time.Parse(time.RFC3339, string(value[:n])); err != nil {
		t.Errorf("attribute value %q is not an RFC 3339 time: %v", value[:n], err)
	}

	// A fresh WatchMarks stands for a restarted process.
	if !(&WatchMarks{}).Marked(path) {
		t.Error("mark lost on restart")
	}
	renamed := filepath.Join(filepath.Dir(path), "renamed.mkv")
	if err := os.Rename(path, renamed); err != nil {
		t.Fatal(err)
	}
	if !marks.Marked(renamed) {
		t.Error("mark lost on rename")
	}
	if err := os.Remove(renamed); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(renamed, []byte("new video"), 0o600); err != nil {
		t.Fatal(err)
	}
	if marks.Marked(renamed) {
		t.Error("a new file at a deleted file's path inherited its mark")
	}
}

func TestWatchMarksFallBackToMemory(t *testing.T) {
	// Setting an attribute on a missing file fails like a refusing filesystem.
	path := filepath.Join(t.TempDir(), "missing.mkv")
	var marks WatchMarks
	if !marks.Mark(path) {
		t.Fatal("Mark reported the file as marked already")
	}
	if !marks.Marked(path) {
		t.Error("mark not kept in memory")
	}
	if marks.Mark(path) {
		t.Error("second Mark reported a new mark")
	}
	if (&WatchMarks{}).Marked(path) {
		t.Error("a memory mark survived a restart")
	}
}

func TestNilWatchMarks(t *testing.T) {
	var marks *WatchMarks
	path := filepath.Join(t.TempDir(), "video.mkv")
	if marks.Mark(path) || marks.Marked(path) {
		t.Error("nil WatchMarks marked a file")
	}
}

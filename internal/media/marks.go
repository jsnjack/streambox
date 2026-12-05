package media

import (
	"log/slog"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// WatchedAttr is the extended attribute that marks a video file as watched
// to the end. Its value is the time of marking in RFC 3339 format.
const WatchedAttr = "user.streambox.watched"

// WatchMarks records which video files were watched to the end. A mark is an
// extended attribute on the file itself, so it survives restarts, stays with
// the file when it is renamed and disappears when the file is deleted,
// without a state file. Where the file refuses extended attributes (FAT,
// exFAT, some network shares, files owned by another user), the mark is kept
// in memory until the process exits. A nil *WatchMarks marks nothing.
type WatchMarks struct {
	mu     sync.Mutex
	memory map[string]bool
}

// Mark records the file at path as watched and reports whether it was
// unmarked before, so the caller can log the first mark only.
func (m *WatchMarks) Mark(path string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.memory[path] || hasWatchedAttr(path) {
		return false
	}
	value := []byte(time.Now().UTC().Format(time.RFC3339))
	if err := unix.Setxattr(path, WatchedAttr, value, 0); err != nil {
		slog.Warn("watched mark kept in memory until restart: the file does not accept extended attributes",
			"path", path, "err", err)
		if m.memory == nil {
			m.memory = make(map[string]bool)
		}
		m.memory[path] = true
	}
	return true
}

// Marked reports whether the file at path was watched to the end.
func (m *WatchMarks) Marked(path string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	inMemory := m.memory[path]
	m.mu.Unlock()
	return inMemory || hasWatchedAttr(path)
}

// hasWatchedAttr reports whether the file carries WatchedAttr. Any error,
// including a missing file or attribute, means it does not.
func hasWatchedAttr(path string) bool {
	_, err := unix.Getxattr(path, WatchedAttr, nil)
	return err == nil
}

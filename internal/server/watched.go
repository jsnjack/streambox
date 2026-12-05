package server

import (
	"fmt"
	"net/http"
	"sync"
	"time"

	"streambox/internal/media"
)

const (
	// watchThreshold is how much of a file one client must receive before the
	// file counts as watched. Samsung TVs fetch the start of files to animate
	// previews while browsing, and TVs read file indexes with HEAD requests
	// and short ranges; those stay below it.
	watchThreshold = 32 << 20

	// watchWindow is how long a client's byte count for a file survives
	// between requests, so playback split across range requests adds up.
	watchWindow = 10 * time.Minute

	// finishTailDivisor sets the end of a file that counts as finishing it:
	// the last tenth. A client finishes a file once it has received
	// finishedAfter bytes from that part, so the closing credits can be
	// skipped, while TVs reading an index at the end of a file do not count.
	finishTailDivisor = 10
)

// watchTracker counts the bytes each client receives of each file and
// reports when a file has been played far enough to record.
type watchTracker struct {
	mu     sync.Mutex
	counts map[watchKey]*watchCount
}

type watchKey struct{ client, itemID string }

type watchCount struct {
	bytes    int64
	tail     int64 // bytes received from the end of the file
	last     time.Time
	recorded bool
	finished bool
}

// add credits n bytes of a file of the given size, sent from byte offset
// offset, to a client. It reports whether the client has just played enough
// of the file to record it in the watch history (started), and whether it
// has just played the end of the file (finished). An offset of -1 means the
// position is unknown: the bytes count towards started only.
func (t *watchTracker) add(client, itemID string, size, offset, n int64, now time.Time) (started, finished bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	count := t.count(client, itemID, now)
	count.bytes += n
	if !count.recorded && count.bytes >= watchedAfter(size) {
		count.recorded, started = true, true
	}
	if offset >= 0 {
		tailStart := size - size/finishTailDivisor
		count.tail += max(0, min(offset+n, size)-max(offset, tailStart))
	}
	if !count.finished && count.tail >= finishedAfter(size) {
		count.finished, finished = true, true
	}
	return started, finished
}

// first marks a file as watched by a client that started it in the browser
// player, and reports whether this is the first time within watchWindow.
// Every seek starts a new browser session; only the first one counts.
func (t *watchTracker) first(client, itemID string, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	count := t.count(client, itemID, now)
	if count.recorded {
		return false
	}
	count.recorded = true
	return true
}

// count returns the live count for a client and file, starting a new one
// when the previous one has been idle for longer than watchWindow. The
// caller holds t.mu.
func (t *watchTracker) count(client, itemID string, now time.Time) *watchCount {
	key := watchKey{client: client, itemID: itemID}
	count := t.counts[key]
	if count == nil || now.Sub(count.last) > watchWindow {
		t.purge(now)
		if t.counts == nil {
			t.counts = make(map[watchKey]*watchCount)
		}
		count = &watchCount{}
		t.counts[key] = count
	}
	count.last = now
	return count
}

// purge drops counts that have been idle for longer than watchWindow.
func (t *watchTracker) purge(now time.Time) {
	for key, count := range t.counts {
		if now.Sub(count.last) > watchWindow {
			delete(t.counts, key)
		}
	}
}

// markWatched tags a file as watched to the end, so listings show it with a
// watched badge, and records the first mark in the audit log.
func (s *Server) markWatched(r *http.Request, item *media.Item) {
	if s.cfg.Marks.Mark(item.Path) {
		s.audit(r, activityFinished, item.Path)
	}
}

// watchedAfter returns how many bytes of a file make it watched.
func watchedAfter(size int64) int64 {
	return max(1, min(watchThreshold, size/2))
}

// finishedAfter returns how many bytes from the end of a file make it
// finished: watchThreshold, about a minute of video, or half of the end
// for a small file.
func finishedAfter(size int64) int64 {
	return max(1, min(watchThreshold, size/finishTailDivisor/2))
}

// countingWriter reports every reply body write to onWrite, with the file
// offset the written bytes start at, or -1 when it is unknown. It has no
// ReadFrom method, so file data goes through Write instead of sendfile; at
// video bitrates the extra copy costs little.
type countingWriter struct {
	http.ResponseWriter
	onWrite func(offset int64, n int)
	offset  int64
	started bool
}

func (w *countingWriter) WriteHeader(code int) {
	if !w.started {
		w.started = true
		w.offset = bodyOffset(code, w.Header())
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *countingWriter) Write(p []byte) (int, error) {
	if !w.started {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(p)
	w.onWrite(w.offset, n)
	if w.offset >= 0 {
		w.offset += int64(n)
	}
	return n, err
}

// bodyOffset returns the file offset at which a reply body starts: 0 for the
// whole file and the start of the Content-Range for a single range. It
// returns -1 for a multipart reply, whose body mixes ranges with part
// headers, and for error replies.
func bodyOffset(code int, header http.Header) int64 {
	switch code {
	case http.StatusOK:
		return 0
	case http.StatusPartialContent:
		var start int64
		if _, err := fmt.Sscanf(header.Get("Content-Range"), "bytes %d-", &start); err == nil {
			return start
		}
	}
	return -1
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *countingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

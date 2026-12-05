package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"streambox/internal/media"
)

func TestWatchTrackerAdd(t *testing.T) {
	type delivery struct {
		client       string
		offset       int64
		bytes        int64
		after        time.Duration
		want         bool // started: recorded in the watch history
		wantFinished bool
	}
	const mib = 1 << 20
	tests := []struct {
		name       string
		size       int64
		deliveries []delivery
	}{
		{
			name: "reaching the threshold records once",
			size: 4096 * mib,
			deliveries: []delivery{
				{client: "a", bytes: 16 * mib, want: false},
				{client: "a", bytes: 16 * mib, want: true},
				{client: "a", bytes: 16 * mib, want: false},
			},
		},
		{
			name: "a preview below the threshold does not record",
			size: 4096 * mib,
			deliveries: []delivery{
				{client: "a", bytes: 12 * mib, want: false},
			},
		},
		{
			name: "small files record after half is sent",
			size: 10,
			deliveries: []delivery{
				{client: "a", bytes: 4, want: false},
				{client: "a", bytes: 1, want: true},
			},
		},
		{
			name: "clients count separately",
			size: 4096 * mib,
			deliveries: []delivery{
				{client: "a", bytes: 20 * mib, want: false},
				{client: "b", bytes: 20 * mib, want: false},
			},
		},
		{
			name: "an idle gap restarts the count",
			size: 4096 * mib,
			deliveries: []delivery{
				{client: "a", bytes: 20 * mib, want: false},
				{client: "a", bytes: 20 * mib, after: watchWindow + time.Second, want: false},
			},
		},
		{
			name: "playing again after the window records again",
			size: 4096 * mib,
			deliveries: []delivery{
				{client: "a", bytes: 40 * mib, want: true},
				{client: "a", bytes: 40 * mib, after: watchWindow + time.Second, want: true},
			},
		},
		{
			name: "playing through the last tenth finishes once",
			size: 1000 * mib,
			deliveries: []delivery{
				{client: "a", offset: 0, bytes: 40 * mib, want: true},
				{client: "a", offset: 880 * mib, bytes: 30 * mib},
				{client: "a", offset: 910 * mib, bytes: 22 * mib, wantFinished: true},
				{client: "a", offset: 932 * mib, bytes: 68 * mib},
			},
		},
		{
			name: "bytes before the last tenth do not finish",
			size: 1000 * mib,
			deliveries: []delivery{
				{client: "a", offset: 0, bytes: 899 * mib, want: true},
			},
		},
		{
			name: "an index read at the end does not finish",
			size: 4096 * mib,
			deliveries: []delivery{
				{client: "a", offset: 4090 * mib, bytes: 6 * mib},
				{client: "a", offset: 0, bytes: 40 * mib, want: true},
			},
		},
		{
			name: "seeking near the end and playing a minute finishes",
			size: 4096 * mib,
			deliveries: []delivery{
				{client: "a", offset: 4000 * mib, bytes: 32 * mib, want: true, wantFinished: true},
			},
		},
		{
			name: "small files finish after half of the last tenth",
			size: 100,
			deliveries: []delivery{
				{client: "a", offset: 90, bytes: 4},
				{client: "a", offset: 94, bytes: 1, wantFinished: true},
			},
		},
		{
			name: "an unknown offset does not finish",
			size: 100,
			deliveries: []delivery{
				{client: "a", offset: -1, bytes: 100, want: true},
			},
		},
		{
			name: "clients finish separately",
			size: 1000 * mib,
			deliveries: []delivery{
				{client: "a", offset: 900 * mib, bytes: 20 * mib},
				{client: "b", offset: 920 * mib, bytes: 20 * mib},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var tracker watchTracker
			now := time.Unix(1_700_000_000, 0)
			for i, d := range test.deliveries {
				now = now.Add(d.after)
				started, finished := tracker.add(d.client, "item", test.size, d.offset, d.bytes, now)
				if started != d.want || finished != d.wantFinished {
					t.Errorf("delivery %d: started, finished = %v, %v, want %v, %v", i, started, finished, d.want, d.wantFinished)
				}
			}
		})
	}
}

func TestServeFileWatchHistory(t *testing.T) {
	type request struct{ method, rangeHeader string }
	tests := []struct {
		name     string
		requests []request
		want     int
	}{
		{name: "HEAD does not count", requests: []request{{method: "HEAD"}}, want: 0},
		{name: "a tail range does not count", requests: []request{{method: "GET", rangeHeader: "bytes=4-"}}, want: 0},
		{name: "ranges from one client add up", requests: []request{
			{method: "GET", rangeHeader: "bytes=0-0"},
			{method: "GET", rangeHeader: "bytes=1-1"},
		}, want: 1},
		{name: "a full GET counts", requests: []request{{method: "GET"}}, want: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			library := testLibrary(t)
			history := &media.WatchHistory{}
			s := newTestServer(t, Config{Library: library, History: history})
			item := library.AllItems()[0]
			for _, req := range test.requests {
				r := httptest.NewRequest(req.method, "/files/"+item.ID, nil)
				if req.rangeHeader != "" {
					r.Header.Set("Range", req.rangeHeader)
				}
				s.mux.ServeHTTP(httptest.NewRecorder(), r)
			}
			if got := len(history.List()); got != test.want {
				t.Errorf("history entries = %d, want %d", got, test.want)
			}
		})
	}
}

func TestWatchTrackerFirst(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	tests := []struct {
		name  string
		calls []struct {
			client string
			after  time.Duration
		}
		want []bool
	}{
		{
			name: "seeks in one viewing count once",
			calls: []struct {
				client string
				after  time.Duration
			}{{"192.0.2.1", 0}, {"192.0.2.1", time.Minute}, {"192.0.2.1", time.Minute}},
			want: []bool{true, false, false},
		},
		{
			name: "each device counts",
			calls: []struct {
				client string
				after  time.Duration
			}{{"192.0.2.1", 0}, {"192.0.2.2", 0}},
			want: []bool{true, true},
		},
		{
			name: "a new viewing after the window counts again",
			calls: []struct {
				client string
				after  time.Duration
			}{{"192.0.2.1", 0}, {"192.0.2.1", watchWindow + time.Second}},
			want: []bool{true, true},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var tracker watchTracker
			now := start
			for i, call := range test.calls {
				now = now.Add(call.after)
				if got := tracker.first(call.client, "item", now); got != test.want[i] {
					t.Errorf("call %d: first = %v, want %v", i, got, test.want[i])
				}
			}
		})
	}
	t.Run("file already watched over DLNA does not count again", func(t *testing.T) {
		var tracker watchTracker
		if started, _ := tracker.add("192.0.2.1", "item", 10, 0, 10, start); !started {
			t.Fatal("add did not record the file")
		}
		if tracker.first("192.0.2.1", "item", start.Add(time.Minute)) {
			t.Error("browser start counted a file the device already watched")
		}
	})
}

// testLibraryOf returns a library holding one video of the given size.
func testLibraryOf(t *testing.T, size int) *media.Library {
	t.Helper()
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "Show S01E02.mkv"), bytes.Repeat([]byte("v"), size), 0o600); err != nil {
		t.Fatalf("write test video: %v", err)
	}
	library, err := media.NewLibrary(directory, 0, 1)
	if err != nil {
		t.Fatalf("build test library: %v", err)
	}
	return library
}

func TestServeFileMarksWatched(t *testing.T) {
	type request struct{ method, rangeHeader, query string }
	tests := []struct {
		name     string
		requests []request
		want     bool
	}{
		{name: "a full GET marks", requests: []request{{method: "GET"}}, want: true},
		{name: "a range over the last tenth marks", requests: []request{{method: "GET", rangeHeader: "bytes=900-"}}, want: true},
		{name: "ranges over the last tenth add up", requests: []request{
			{method: "GET", rangeHeader: "bytes=900-929"},
			{method: "GET", rangeHeader: "bytes=930-949"},
		}, want: true},
		{name: "a short read at the end does not mark", requests: []request{{method: "GET", rangeHeader: "bytes=990-"}}, want: false},
		{name: "the start of the file does not mark", requests: []request{{method: "GET", rangeHeader: "bytes=0-899"}}, want: false},
		{name: "HEAD does not mark", requests: []request{{method: "HEAD"}}, want: false},
		{name: "a download does not mark", requests: []request{{method: "GET", query: "?download=1"}}, want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			library := testLibraryOf(t, 1000)
			marks := &media.WatchMarks{}
			s := newTestServer(t, Config{Library: library, Marks: marks})
			item := library.AllItems()[0]
			for _, req := range test.requests {
				r := httptest.NewRequest(req.method, "/files/"+item.ID+req.query, nil)
				if req.rangeHeader != "" {
					r.Header.Set("Range", req.rangeHeader)
				}
				s.mux.ServeHTTP(httptest.NewRecorder(), r)
			}
			if got := marks.Marked(item.Path); got != test.want {
				t.Errorf("marked = %v, want %v", got, test.want)
			}
			finished := 0
			for _, event := range s.activity.events {
				if event.kind == activityFinished {
					finished++
				}
			}
			if want := map[bool]int{true: 1, false: 0}[test.want]; finished != want {
				t.Errorf("finished events = %d, want %d", finished, want)
			}
		})
	}
}

func TestServePlaybackFinished(t *testing.T) {
	for _, test := range []struct {
		name, method, id string
		wantStatus       int
		wantMarked       bool
	}{
		{name: "POST marks", method: http.MethodPost, wantStatus: http.StatusNoContent, wantMarked: true},
		{name: "GET is refused", method: http.MethodGet, wantStatus: http.StatusMethodNotAllowed},
		{name: "unknown ID", method: http.MethodPost, id: "unknown", wantStatus: http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			library := testLibraryOf(t, 1000)
			marks := &media.WatchMarks{}
			s := newTestServer(t, Config{Library: library, Marks: marks})
			item := library.AllItems()[0]
			id := test.id
			if id == "" {
				id = item.ID
			}
			response := httptest.NewRecorder()
			s.mux.ServeHTTP(response, httptest.NewRequest(test.method, "/ui/playback/finished?id="+id, nil))
			if response.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d", response.Code, test.wantStatus)
			}
			if got := marks.Marked(item.Path); got != test.wantMarked {
				t.Errorf("marked = %v, want %v", got, test.wantMarked)
			}
		})
	}
}

func TestBodyOffset(t *testing.T) {
	for _, test := range []struct {
		code         int
		contentRange string
		want         int64
	}{
		{code: http.StatusOK, want: 0},
		{code: http.StatusPartialContent, contentRange: "bytes 900-999/1000", want: 900},
		{code: http.StatusPartialContent, want: -1}, // multipart: no Content-Range
		{code: http.StatusRequestedRangeNotSatisfiable, contentRange: "bytes */1000", want: -1},
		{code: http.StatusNotModified, want: -1},
	} {
		header := http.Header{}
		if test.contentRange != "" {
			header.Set("Content-Range", test.contentRange)
		}
		if got := bodyOffset(test.code, header); got != test.want {
			t.Errorf("bodyOffset(%d, %q) = %d, want %d", test.code, test.contentRange, got, test.want)
		}
	}
}

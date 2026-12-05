package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBrowserCodecCompatibility(t *testing.T) {
	for _, test := range []struct {
		name, path, video, pixel, audio, audioProfile string
		wantDirect, wantCopy                          bool
	}{
		{name: "MP4 H264 AAC plays directly", path: "film.mp4", video: "h264", pixel: "yuv420p", audio: "aac", audioProfile: "LC", wantDirect: true, wantCopy: true},
		{name: "silent MP4 plays directly", path: "film.MP4", video: "h264", pixel: "yuv420p", wantDirect: true, wantCopy: true},
		{name: "MKV copies H264 video", path: "film.mkv", video: "h264", pixel: "yuv420p", audio: "aac", audioProfile: "LC", wantCopy: true},
		{name: "AC3 only needs audio conversion", path: "film.mp4", video: "h264", pixel: "yuv420p", audio: "ac3", wantCopy: true},
		{name: "HE AAC is converted conservatively", path: "film.mp4", video: "h264", pixel: "yuv420p", audio: "aac", audioProfile: "HE-AAC", wantCopy: true},
		{name: "HEVC needs video conversion", path: "film.mp4", video: "hevc", pixel: "yuv420p", audio: "aac"},
		{name: "10 bit H264 needs video conversion", path: "film.mp4", video: "h264", pixel: "yuv420p10le"},
		{name: "VP9 WebM plays directly", path: "film.webm", video: "vp9", pixel: "yuv420p", audio: "opus", wantDirect: true},
		{name: "VP8 WebM plays directly", path: "film.webm", video: "vp8", pixel: "yuv420p", audio: "vorbis", wantDirect: true},
		{name: "QuickTime is remuxed", path: "film.mov", video: "h264", pixel: "yuv420p", wantCopy: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			info := playbackInfo{Video: videoStream{Codec: test.video, PixelFormat: test.pixel, Profile: "High", Level: 41}}
			if test.audio != "" {
				info.Audio = &videoStream{Codec: test.audio, Profile: test.audioProfile}
			}
			if got := directMediaType(test.path, info); (got != "") != test.wantDirect {
				t.Errorf("direct media type = %q, want direct %t", got, test.wantDirect)
			}
			if got := info.copyVideo(); got != test.wantCopy {
				t.Errorf("copy video = %t, want %t", got, test.wantCopy)
			}
		})
	}
}

func TestProcessLogRetainsRecentErrors(t *testing.T) {
	for _, test := range []struct {
		name   string
		chunks []string
	}{
		{name: "small output", chunks: []string{"decode ", "failed"}},
		{name: "large single write", chunks: []string{strings.Repeat("old errors\n", processLogLimit) + "encoder failed"}},
		{name: "many writes", chunks: []string{strings.Repeat("a", processLogLimit), strings.Repeat("b", processLogLimit/2), "device unavailable"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var log processLog
			for _, chunk := range test.chunks {
				n, err := log.Write([]byte(chunk))
				if err != nil || n != len(chunk) {
					t.Fatalf("write = %d, %v", n, err)
				}
			}
			want := strings.Join(test.chunks, "")
			if len(want) > processLogLimit {
				want = want[len(want)-processLogLimit:]
			}
			if got := log.String(); got != want {
				t.Error("log lost the most recent error context")
			}
		})
	}
}

func TestPlaybackCostAndResolution(t *testing.T) {
	for _, mode := range []string{"copy", "vaapi", "vaapi-upload", "software"} {
		t.Run(mode, func(t *testing.T) {
			info := playbackInfo{Video: videoStream{Index: 1}, Audio: &videoStream{Index: 2, Codec: "ac3"}}
			args := strings.Join(playbackArgs("/videos/film.mkv", "/buffer", "/dev/dri/renderD128", mode, info, 120, playbackLevels[0]), " ")
			for _, required := range []string{"-ss 120.000", "-map 0:1", "-map 0:2", "-c:a aac", "-hls_segment_type fmp4",
				"-hls_playlist_type event", "-hls_list_size 0", "-hls_flags temp_file"} {
				if !strings.Contains(args, required) {
					t.Errorf("missing %q in %s", required, args)
				}
			}
			// The encoder runs ahead of real time; pace holds it back.
			for _, forbidden := range []string{"-readrate", "delete_segments"} {
				if strings.Contains(args, forbidden) {
					t.Errorf("unexpected %q in %s", forbidden, args)
				}
			}
			if mode == "copy" {
				if !strings.Contains(args, "-c:v copy") || strings.Contains(args, "-vf") {
					t.Error("remuxing must avoid video decoding filters and encoding")
				}
			} else {
				if !strings.Contains(args, "1080") || !strings.Contains(args, "1920") || strings.Contains(args, "720") {
					t.Error("conversion must retain up to 1080p")
				}
				if mode == "vaapi" && !strings.Contains(args, "-hwaccel vaapi -hwaccel_output_format vaapi") {
					t.Error("hardware conversion must also try hardware decoding")
				}
				if mode == "software" && (!strings.Contains(args, "-preset ultrafast") || !strings.Contains(args, "-threads 2")) {
					t.Error("software fallback must limit CPU cost")
				}
			}
		})
	}
}

func cachedPlaybackServer(t *testing.T) (*Server, string) {
	t.Helper()
	library := testLibrary(t)
	s := newTestServer(t, Config{Library: library})
	t.Cleanup(s.Close)
	item := library.AllItems()[0]
	stat, err := os.Stat(item.Path)
	if err != nil {
		t.Fatal(err)
	}
	s.playback.ffprobe = "/not-used-for-cached-metadata"
	s.playback.probes[item.Path] = probedVideo{size: stat.Size(), modTime: stat.ModTime(), info: playbackInfo{
		Duration: 120, DirectType: `video/mp4; codecs="avc1.640029,mp4a.40.2"`,
		Video: videoStream{Codec: "h264", PixelFormat: "yuv420p"},
	}}
	return s, item.ID
}

func TestBrowserPlaybackRoutes(t *testing.T) {
	for _, test := range []struct {
		name, method, target, body string
		status                     int
	}{
		{name: "watch page", method: "GET", target: "/ui/watch?id=ITEM", status: 200},
		{name: "video metadata", method: "GET", target: "/ui/playback?id=ITEM", status: 200},
		{name: "unknown video", method: "GET", target: "/ui/playback?id=missing", status: 404},
		{name: "metadata method", method: "POST", target: "/ui/playback?id=ITEM", status: 405},
		{name: "start method", method: "GET", target: "/ui/playback/start", status: 405},
		{name: "malformed request", method: "POST", target: "/ui/playback/start", body: "{", status: 400},
		{name: "unknown start video", method: "POST", target: "/ui/playback/start", body: `{"id":"missing"}`, status: 404},
		{name: "negative seek", method: "POST", target: "/ui/playback/start", body: `{"id":"ITEM","start":-1}`, status: 400},
		{name: "seek past end", method: "POST", target: "/ui/playback/start", body: `{"id":"ITEM","start":120}`, status: 400},
		{name: "missing ffmpeg", method: "POST", target: "/ui/playback/start", body: `{"id":"ITEM"}`, status: 503},
		{name: "stop missing session is idempotent", method: "POST", target: "/ui/playback/stop?token=gone", status: 204},
		{name: "expired session", method: "GET", target: "/playback/gone/index.m3u8", status: 410},
		{name: "private buffer files inaccessible", method: "GET", target: "/playback/gone/ffmpeg.log", status: 404},
		{name: "nested paths inaccessible", method: "GET", target: "/playback/gone/nested/init.mp4", status: 404},
		{name: "player script", method: "GET", target: "/ui/assets/player.js", status: 200},
		{name: "player styles", method: "GET", target: "/ui/assets/player.css", status: 200},
		{name: "local HLS bundle", method: "GET", target: "/ui/assets/hls.light.min.js", status: 200},
		{name: "private asset", method: "GET", target: "/ui/assets/README.md", status: 404},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, id := cachedPlaybackServer(t)
			s.playback.ffmpeg = ""
			r := httptest.NewRequest(test.method, strings.ReplaceAll(test.target, "ITEM", id), strings.NewReader(strings.ReplaceAll(test.body, "ITEM", id)))
			w := httptest.NewRecorder()
			s.mux.ServeHTTP(w, r)
			if w.Code != test.status {
				t.Fatalf("status = %d, want %d: %s", w.Code, test.status, w.Body.String())
			}
			if test.name == "watch page" {
				for _, want := range []string{`data-id="` + id + `"`, `id="timeline"`, `id="fullscreen"`, "/ui/assets/player.js"} {
					if !strings.Contains(w.Body.String(), want) {
						t.Errorf("watch page missing %q", want)
					}
				}
				if strings.Contains(w.Body.String(), "requestFullscreen") {
					t.Error("watch page must not force fullscreen on load")
				}
			}
			if test.name == "video metadata" {
				var data struct {
					Duration   float64
					DirectURL  string
					CanConvert bool
				}
				if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil {
					t.Fatal(err)
				}
				if data.Duration != 120 || data.DirectURL != "/files/"+id || data.CanConvert {
					t.Errorf("unexpected metadata: %+v", data)
				}
			}
		})
	}
}

func TestPlaybackAdmission(t *testing.T) {
	for _, name := range []string{"negative start", "NaN start", "infinite start", "unknown duration", "already converting", "closed"} {
		t.Run(name, func(t *testing.T) {
			m := &browserPlayback{ffmpeg: "/not-executed", sessions: make(map[string]*playbackSession)}
			info, start := playbackInfo{Duration: 120}, 0.0
			switch name {
			case "negative start":
				start = -1
			case "NaN start":
				start = math.NaN()
			case "infinite start":
				start = math.Inf(1)
			case "unknown duration":
				info.Duration = 0
			case "already converting":
				m.sessions["active"] = &playbackSession{copy: false}
			case "closed":
				m.closed = true
			}
			_, err := m.start(context.Background(), "video.mp4", info, start, false, "")
			if err == nil {
				t.Fatal("expected admission failure")
			}
			if (name == "already converting" || name == "closed") && !errors.Is(err, errPlaybackBusy) {
				t.Errorf("expected busy error, got %v", err)
			}
		})
	}
}

func TestCloseBrowserPlayback(t *testing.T) {
	for _, name := range []string{"no sessions", "active buffer"} {
		t.Run(name, func(t *testing.T) {
			s := newTestServer(t, Config{})
			dir := ""
			cancelled := false
			if name == "active buffer" {
				dir = filepath.Join(t.TempDir(), "buffer")
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, playbackInitName), []byte("buffer"), 0o600); err != nil {
					t.Fatal(err)
				}
				done := make(chan struct{})
				close(done)
				s.playback.sessions["session"] = &playbackSession{dir: dir, done: done, cancel: func() { cancelled = true }}
			}
			s.Close()
			s.Close()
			if len(s.playback.sessions) != 0 || !s.playback.closed {
				t.Error("close must retire all playback sessions")
			}
			if dir != "" {
				if !cancelled {
					t.Error("close did not cancel conversion")
				}
				if _, err := os.Stat(dir); !os.IsNotExist(err) {
					t.Errorf("buffer still exists: %v", err)
				}
			}
		})
	}
}

func TestPlaybackLevels(t *testing.T) {
	info := playbackInfo{Video: videoStream{Index: 0}}
	for _, test := range []struct{ level, size, rate string }{
		{"", "min(1920,iw)", "-maxrate 8M"},
		{"original", "min(1920,iw)", "-maxrate 8M"},
		{"1080p", "min(1080,ih)", "-b:v 6M"},
		{"720p", "min(720,ih)", "-b:v 3M"},
		{"480p", "min(854,iw)", "-b:v 1200k"},
	} {
		t.Run(test.level, func(t *testing.T) {
			level, ok := findPlaybackLevel(test.level)
			if !ok {
				t.Fatal("level not found")
			}
			args := strings.Join(playbackArgs("/v.mkv", "/buffer", "/dev/dri/renderD128", "vaapi", info, 0, level), " ")
			if !strings.Contains(args, test.size) || !strings.Contains(args, test.rate) {
				t.Errorf("args for %q lack %q or %q: %s", test.level, test.size, test.rate, args)
			}
		})
	}
	if _, ok := findPlaybackLevel("4k"); ok {
		t.Error("unknown level accepted")
	}
}

func TestReadPlaylist(t *testing.T) {
	playlist := "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n#EXT-X-PLAYLIST-TYPE:EVENT\n#EXT-X-MAP:URI=\"init.mp4\"\n" +
		"#EXTINF:2.000000,\nsegment000000.m4s\n#EXTINF:1.500000,\nsegment000001.m4s\n#EXTINF:2.000000,\nsegment000002.m4s\n"
	segments, complete := readPlaylist([]byte(playlist))
	if complete || len(segments) != 3 {
		t.Fatalf("segments = %+v, complete = %v", segments, complete)
	}
	if last := segments[2]; last.number != 2 || last.start != 3.5 || last.end != 5.5 {
		t.Errorf("last segment = %+v", last)
	}
	if _, complete := readPlaylist([]byte(playlist + "#EXT-X-ENDLIST\n")); !complete {
		t.Error("end tag not seen")
	}
}

// writeSegments writes a playlist of count two-second segments of size
// bytes each into dir.
func writeSegments(t *testing.T, dir string, count, size int, complete bool) {
	t.Helper()
	var playlist strings.Builder
	playlist.WriteString("#EXTM3U\n#EXT-X-PLAYLIST-TYPE:EVENT\n")
	for i := 0; i < count; i++ {
		name := fmt.Sprintf("segment%06d.m4s", i)
		fmt.Fprintf(&playlist, "#EXTINF:2.000000,\n%s\n", name)
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if complete {
		playlist.WriteString("#EXT-X-ENDLIST\n")
	}
	if err := os.WriteFile(filepath.Join(dir, playbackPlaylistName), []byte(playlist.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPlaybackPacing(t *testing.T) {
	sleeper := func(t *testing.T) *exec.Cmd {
		t.Helper()
		cmd := exec.Command("sleep", "30")
		if err := cmd.Start(); err != nil {
			t.Skip("no sleep command:", err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		return cmd
	}
	state := func(t *testing.T, pid int) string {
		t.Helper()
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			t.Skip("no /proc:", err)
		}
		fields := strings.Fields(string(data[strings.LastIndexByte(string(data), ')')+1:]))
		return fields[0]
	}
	waitState := func(t *testing.T, pid int, want string) {
		t.Helper()
		for i := 0; i < 100; i++ {
			if state(t, pid) == want {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("process state = %s, want %s", state(t, pid), want)
	}

	t.Run("stops far ahead and resumes when the player catches up", func(t *testing.T) {
		dir := t.TempDir()
		writeSegments(t, dir, 200, 10, false) // 400 s encoded
		s := &playbackSession{dir: dir, fetched: -1, sizes: map[string]int64{}}
		cmd := sleeper(t)
		s.pace(cmd.Process)
		if !s.held {
			t.Fatal("400 s ahead of a player at 0 should stop the encoder")
		}
		waitState(t, cmd.Process.Pid, "T")
		s.noteFetched(50) // the player fetched up to 102 s: 298 s ahead, still above the minimum
		s.pace(cmd.Process)
		if !s.held {
			t.Error("resumed while more than three minutes ahead")
		}
		s.noteFetched(120) // 242 s fetched: 158 s ahead
		s.pace(cmd.Process)
		if s.held {
			t.Fatal("did not resume less than three minutes ahead")
		}
		waitState(t, cmd.Process.Pid, "S")
	})
	t.Run("deletes segments two minutes behind the player", func(t *testing.T) {
		dir := t.TempDir()
		writeSegments(t, dir, 100, 10, true)
		s := &playbackSession{dir: dir, fetched: -1, sizes: map[string]int64{}}
		if !s.heartbeat(150, false, time.Now()) {
			t.Fatal("heartbeat refused")
		}
		s.pace(nil)
		// Segments ending before 30 s (numbers 0 to 13) go.
		for i, want := range map[int]bool{0: false, 13: false, 14: true, 99: true} {
			_, err := os.Stat(filepath.Join(dir, fmt.Sprintf("segment%06d.m4s", i)))
			if exists := err == nil; exists != want {
				t.Errorf("segment %d exists = %v, want %v", i, exists, want)
			}
		}
		if buffer := s.buffer(); buffer.Kept != 28 || buffer.Encoded != 200 || !buffer.Complete {
			t.Errorf("buffer = %+v", buffer)
		}
	})
	t.Run("stops at the disk limit", func(t *testing.T) {
		dir := t.TempDir()
		writeSegments(t, dir, 3, 1, false)
		s := &playbackSession{dir: dir, fetched: -1, sizes: map[string]int64{"segment000000.m4s": playbackDiskLimit}}
		cmd := sleeper(t)
		s.pace(cmd.Process)
		if !s.held {
			t.Error("did not stop above the disk limit")
		}
	})
}

func TestPlaybackHeartbeat(t *testing.T) {
	now := time.Now()
	s := &playbackSession{fetched: -1}
	if !s.heartbeat(12, true, now) || !s.heartbeat(12, true, now.Add(playbackPausedLimit)) {
		t.Fatal("paused session expired early")
	}
	if s.heartbeat(12, true, now.Add(playbackPausedLimit+time.Second)) {
		t.Error("paused session outlived the limit")
	}
	if !s.heartbeat(13, false, now.Add(time.Hour)) || !s.heartbeat(13, true, now.Add(2*time.Hour)) {
		t.Error("playing again did not reset the pause")
	}
	if s.heartbeat(math.NaN(), false, now); s.playhead != 13 {
		t.Errorf("playhead = %v after an invalid position", s.playhead)
	}
}

func TestPausedSessionGivesUpItsSlot(t *testing.T) {
	m := &browserPlayback{sessions: make(map[string]*playbackSession)}
	done := make(chan struct{})
	close(done)
	stopped := false
	m.sessions["paused"] = &playbackSession{token: "paused", dir: t.TempDir(), done: done, cancel: func() { stopped = true }, pausedSince: time.Now()}
	if err := m.admit(&playbackSession{}); err != nil {
		t.Fatalf("admit: %v", err)
	}
	m.mu.Unlock()
	if !stopped || len(m.sessions) != 0 {
		t.Error("the paused encode kept its slot")
	}
	m.sessions["playing"] = &playbackSession{token: "playing", done: done, cancel: func() {}}
	if err := m.admit(&playbackSession{}); !errors.Is(err, errPlaybackBusy) {
		t.Errorf("admit beside a playing encode = %v", err)
	}
}

func TestPlaybackHeartbeatRoute(t *testing.T) {
	s, _ := cachedPlaybackServer(t)
	done := make(chan struct{})
	close(done)
	session := &playbackSession{token: "live", dir: t.TempDir(), done: done, cancel: func() {}, fetched: -1, kept: 4, encoded: 90}
	s.playback.sessions["live"] = session
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/ui/playback/heartbeat?token=live&at=42.5&paused=1", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"encoded":90`) {
		t.Fatalf("heartbeat = %d %s", w.Code, w.Body.String())
	}
	if session.playhead != 42.5 || session.pausedSince.IsZero() {
		t.Errorf("playhead = %v, paused since %v", session.playhead, session.pausedSince)
	}
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/ui/playback/heartbeat?token=gone", nil))
	if w.Code != http.StatusGone {
		t.Errorf("unknown session = %d", w.Code)
	}
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/playback/live/segment000007.m4s", nil))
	if session.fetched != 7 {
		t.Errorf("fetched = %d after a segment request", session.fetched)
	}
}

func TestNewBrowserPlaybackClearsOldBuffers(t *testing.T) {
	root := filepath.Join(t.TempDir(), "playback")
	old := filepath.Join(root, playbackDirPattern+"123")
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(root, "other")
	if err := os.WriteFile(keep, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	newBrowserPlayback(root)
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("old buffer remains: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("unrelated file removed: %v", err)
	}
}

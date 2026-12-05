//go:build integration

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"streambox/internal/media"
)

func playbackFixture(t *testing.T, codec, audio, extension, size, duration string) string {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatalf("FFmpeg is required for playback integration tests: %v", err)
	}
	path := filepath.Join(t.TempDir(), "video with spaces."+extension)
	args := []string{"-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=" + size + ":rate=10",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", duration,
		"-c:v", codec, "-pix_fmt", "yuv420p", "-threads", "2", "-g", "20", "-c:a", audio}
	if codec == "libx264" {
		args = append(args, "-preset", "ultrafast", "-tune", "zerolatency")
	}
	args = append(args, path)
	ctx, cancel := context.WithTimeout(context.Background(), playbackStartTimeout)
	defer cancel()
	if output, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("create playback video: %v: %s", err, output)
	}
	return path
}

func TestPlaybackConversion(t *testing.T) {
	for _, test := range []struct {
		name, codec, audio, size string
		start                    float64
		force, copy              bool
	}{
		{name: "H264 and AAC remux without encoding", codec: "libx264", audio: "aac", size: "320x180", copy: true},
		{name: "H264 and AC3 only convert audio", codec: "libx264", audio: "ac3", size: "320x180", copy: true},
		{name: "seeking preserves remux with accurate preroll", codec: "libx264", audio: "aac", size: "320x180", start: 3.25, copy: true},
		{name: "hardware failure falls back at 1080p", codec: "mpeg4", audio: "ac3", size: "2560x1440"},
		{name: "browser decode failure forces video encoding", codec: "libx264", audio: "aac", size: "320x180", force: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := playbackFixture(t, test.codec, test.audio, "mkv", test.size, "8")
			m := newBrowserPlayback("")
			m.device = "/nonexistent-render-device"
			t.Cleanup(m.close)
			info, err := m.inspect(context.Background(), path)
			if err != nil {
				t.Fatal(err)
			}
			session, err := m.start(context.Background(), path, info, test.start, test.force, "")
			if err != nil {
				t.Fatal(err)
			}
			if session.copy != test.copy {
				t.Errorf("copy video = %t, want %t", session.copy, test.copy)
			}
			if test.start > 0 && (session.start != 2 || session.start > test.start) {
				t.Errorf("keyframe position = %f, want 2", session.start)
			}
			playlist, err := os.ReadFile(filepath.Join(session.dir, playbackPlaylistName))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(playlist), `#EXT-X-MAP:URI="init.mp4"`) {
				t.Errorf("missing fMP4 initialization: %s", playlist)
			}
			init, err := os.ReadFile(filepath.Join(session.dir, playbackInitName))
			if err != nil {
				t.Fatal(err)
			}
			segment, err := os.ReadFile(filepath.Join(session.dir, "segment000000.m4s"))
			if err != nil {
				t.Fatal(err)
			}
			fragment := filepath.Join(t.TempDir(), "fragment.mp4")
			if err := os.WriteFile(fragment, append(init, segment...), 0o600); err != nil {
				t.Fatal(err)
			}
			output, err := m.inspect(context.Background(), fragment)
			if err != nil {
				t.Fatal(err)
			}
			if output.Video.Codec != "h264" || output.Audio == nil || output.Audio.Codec != "aac" {
				t.Errorf("incompatible output: %+v", output)
			}
			if test.size == "2560x1440" && (output.Video.Width != 1920 || output.Video.Height != 1080) {
				t.Errorf("output = %dx%d, want 1920x1080", output.Video.Width, output.Video.Height)
			}
			if !session.copy {
				if _, err := m.start(context.Background(), path, info, 0, true, ""); err != errPlaybackBusy {
					t.Errorf("second video encode must be rejected: %v", err)
				}
			}
			m.stop(session.token)
			if _, err := os.Stat(session.dir); !os.IsNotExist(err) {
				t.Errorf("buffer not removed: %v", err)
			}
			if _, ok := m.get(session.token); ok {
				t.Error("stopped session remains accessible")
			}
		})
	}
}

func TestPlaybackHTTPConversion(t *testing.T) {
	t.Run("start serve and stop", func(t *testing.T) {
		path := playbackFixture(t, "mpeg4", "ac3", "mkv", "320x180", "8")
		library, err := media.NewLibrary(filepath.Dir(path), 0, 1)
		if err != nil {
			t.Fatal(err)
		}
		history := &media.WatchHistory{}
		s := newTestServer(t, Config{Library: library, History: history})
		s.playback.device = ""
		t.Cleanup(s.Close)
		item := library.AllItems()[0]
		request := httptest.NewRequest(http.MethodPost, "/ui/playback/start", strings.NewReader(`{"id":"`+item.ID+`","start":0}`))
		response := httptest.NewRecorder()
		s.mux.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("start status = %d: %s", response.Code, response.Body.String())
		}
		var result struct{ Token, URL string }
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{playbackPlaylistName, playbackInitName, "segment000000.m4s"} {
			w := httptest.NewRecorder()
			s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/playback/"+result.Token+"/"+name, nil))
			if w.Code != http.StatusOK || w.Body.Len() == 0 {
				t.Errorf("%s status = %d, bytes = %d", name, w.Code, w.Body.Len())
			}
		}
		if got := len(history.List()); got != 1 {
			t.Errorf("history = %d, want 1 entry for the video", got)
		}
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/ui/playback/stop?token="+result.Token, nil))
		if w.Code != http.StatusNoContent {
			t.Errorf("stop status = %d", w.Code)
		}
		w = httptest.NewRecorder()
		s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, result.URL, nil))
		if w.Code != http.StatusGone {
			t.Errorf("stopped stream status = %d", w.Code)
		}
	})
	t.Run("cancelled startup cleans buffer", func(t *testing.T) {
		path := playbackFixture(t, "mpeg4", "ac3", "mkv", "320x180", "8")
		m := newBrowserPlayback("")
		t.Cleanup(m.close)
		info, err := m.inspect(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := m.start(ctx, path, info, 0, false, ""); err == nil {
			t.Error("cancelled startup should fail")
		}
		if len(m.sessions) != 0 {
			t.Error("cancelled startup left an active session")
		}
	})
}

// convertedFixture serves a converted stream of a short video and returns
// the reply and what ffprobe makes of it.
func convertedFixture(t *testing.T, device, seek string) (*httptest.ResponseRecorder, playbackInfo, *Server, *media.Item) {
	t.Helper()
	path := playbackFixture(t, "mpeg4", "ac3", "mkv", "320x180", "8")
	library, err := media.NewLibrary(filepath.Dir(path), 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Config{Library: library, History: &media.WatchHistory{}, Marks: &media.WatchMarks{}})
	s.playback.device = device
	t.Cleanup(s.Close)
	item := library.AllItems()[0]
	r := httptest.NewRequest(http.MethodGet, "/convert/480p/"+item.ID, nil)
	if seek != "" {
		r.Header.Set(timeSeekHeader, seek)
	}
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("convert = %d %s", w.Code, w.Body.String())
	}
	out := filepath.Join(t.TempDir(), "converted.ts")
	if err := os.WriteFile(out, w.Body.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	m := newBrowserPlayback("")
	t.Cleanup(m.close)
	info, err := m.inspect(context.Background(), out)
	if err != nil {
		t.Fatalf("probe the converted stream: %v", err)
	}
	return w, info, s, item
}

func TestConvertedStream(t *testing.T) {
	t.Run("MPEG-TS with H.264 and AAC, counted as watching", func(t *testing.T) {
		w, info, s, item := convertedFixture(t, "", "")
		body := w.Body.Bytes()
		if len(body) < 188*10 || len(body)%188 != 0 {
			t.Fatalf("stream is %d bytes, not whole 188-byte packets", len(body))
		}
		for i := 0; i < len(body); i += 188 {
			if body[i] != 0x47 {
				t.Fatalf("no MPEG-TS sync byte at %d", i)
			}
		}
		if info.Video.Codec != "h264" || info.Audio == nil || info.Audio.Codec != "aac" {
			t.Errorf("codecs = %+v, audio %+v", info.Video, info.Audio)
		}
		if info.Video.Height > 180 {
			t.Errorf("height %d: a 180p source must not be scaled up", info.Video.Height)
		}
		if info.Duration < 7 || info.Duration > 9 {
			t.Errorf("duration = %v, want about 8 s", info.Duration)
		}
		if len(s.cfg.History.List()) != 1 || !s.cfg.Marks.Marked(item.Path) {
			t.Errorf("history %d entries, watched %v: a whole converted stream counts as watching it", len(s.cfg.History.List()), s.cfg.Marks.Marked(item.Path))
		}
	})
	// VA-API when this machine's driver encodes H.264, else the software
	// fallback after its errors: either way, a playable stream.
	t.Run("this machine's render device", func(t *testing.T) {
		const device = "/dev/dri/renderD128"
		if _, err := os.Stat(device); err != nil {
			t.Skip("no VA-API render device")
		}
		_, info, _, _ := convertedFixture(t, device, "")
		if info.Video.Codec != "h264" || info.Duration < 7 {
			t.Errorf("video %+v, duration %v", info.Video, info.Duration)
		}
	})
	t.Run("time seek starts later, after a hardware failure", func(t *testing.T) {
		w, info, _, _ := convertedFixture(t, "/nonexistent-render-device", "npt=5-")
		if got := w.Header().Get(timeSeekHeader); got != "npt=5.000-8.000/8.000" {
			t.Errorf("TimeSeekRange reply = %q", got)
		}
		if info.Duration < 2 || info.Duration > 4 {
			t.Errorf("duration = %v, want about 3 s after seeking to 5 of 8", info.Duration)
		}
	})
}

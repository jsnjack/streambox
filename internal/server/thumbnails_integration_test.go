//go:build integration

package server

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"streambox/internal/media"
)

func TestExtractThumbnail(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatalf("FFmpeg is required for thumbnail integration tests: %v", err)
	}
	for _, test := range []struct {
		name     string
		size     string
		duration string
		width    int
		height   int
	}{
		{name: "short clip falls back to start", size: "320x180", duration: "1", width: 160, height: 90},
		{name: "portrait frame fits JPEG_TN", size: "240x400", duration: "6", width: 96, height: 160},
		{name: "wide frame is padded to 16:9", size: "478x200", duration: "6", width: 160, height: 90},
		{name: "4:3 frame keeps its shape", size: "320x240", duration: "6", width: 160, height: 120},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "-video with spaces.mp4")
			ctx, cancel := context.WithTimeout(context.Background(), thumbnailTimeout)
			defer cancel()
			cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error",
				"-f", "lavfi", "-i", "testsrc2=size="+test.size+":rate=10",
				"-t", test.duration, "-threads", "1", "-c:v", "mpeg4", path)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("create test video: %v: %s", err, output)
			}
			data, err := extractThumbnail(ctx, ffmpeg, path)
			if err != nil {
				t.Fatal(err)
			}
			frame, err := jpeg.Decode(bytes.NewReader(data))
			if err != nil {
				t.Fatalf("decode frame: %v", err)
			}
			if bounds := frame.Bounds(); bounds.Dx() != test.width || bounds.Dy() != test.height {
				t.Errorf("frame bounds = %v, want %dx%d", bounds, test.width, test.height)
			}
		})
	}
	t.Run("episode file gets its badges", func(t *testing.T) {
		directory := t.TempDir()
		path := filepath.Join(directory, "Show.S01E02.mp4")
		ctx, cancel := context.WithTimeout(context.Background(), thumbnailTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error",
			"-f", "lavfi", "-i", "color=c=gray:size=320x180:rate=10",
			"-t", "1", "-threads", "1", "-c:v", "mpeg4", path)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("create test video: %v: %s", err, output)
		}
		library, err := media.NewLibrary(directory, 0, 1)
		if err != nil {
			t.Fatal(err)
		}
		marks := &media.WatchMarks{}
		s := newTestServer(t, Config{Library: library, Marks: marks})
		if s.thumbnails == nil {
			t.Fatal("thumbnail cache disabled")
		}
		item := library.AllItems()[0]
		fetch := func() image.Image {
			t.Helper()
			response := httptest.NewRecorder()
			s.mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, thumbnailPath(item, marks.Marked(item.Path)), nil))
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", response.Code, response.Body.String())
			}
			frame, err := jpeg.Decode(response.Body)
			if err != nil {
				t.Fatalf("decode thumbnail: %v", err)
			}
			return frame
		}
		frame := fetch()
		if countPixels(frame, frame.Bounds(), isWhite) == 0 {
			t.Error("episode thumbnail has no badge")
		}
		if countPixels(frame, frame.Bounds(), isGreen) != 0 {
			t.Error("unwatched thumbnail has a watched badge")
		}
		marks.Mark(item.Path)
		if path := thumbnailPath(item, marks.Marked(item.Path)); path != "/thumbnails/"+item.ID+thumbnailWatchedSuffix {
			t.Errorf("watched thumbnail path = %q", path)
		}
		if frame := fetch(); countPixels(frame, frame.Bounds(), isGreen) == 0 {
			t.Error("watched thumbnail has no watched badge")
		}
	})
	for _, name := range []string{"corrupt video", "missing video", "cancelled generation"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "invalid.mp4")
			if name != "missing video" {
				if err := os.WriteFile(path, []byte("not a video"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if name == "cancelled generation" {
				cancel()
			}
			if _, err := extractThumbnail(ctx, ffmpeg, path); err == nil {
				t.Error("expected frame extraction to fail")
			}
		})
	}
}

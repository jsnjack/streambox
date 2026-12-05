package server

import (
	"context"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"streambox/internal/media"
	"streambox/internal/renderer"
)

func TestTVLibrary(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"Show S01E01.mkv", "Show S01E02.mkv", "Show S01E03.mkv"} {
		writeVideo(t, dir, name)
	}
	library, err := media.NewLibrary(dir, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Config{Library: library})
	items := library.AllItems()
	byTitle := map[string]*media.Item{}
	for _, item := range items {
		byTitle[item.Title] = item
	}
	first, second, last := byTitle["Show S01E01"], byTitle["Show S01E02"], byTitle["Show S01E03"]
	if first == nil || second == nil || last == nil {
		t.Fatalf("items = %+v", items)
	}
	lib := tvLibrary{s}
	video, err := lib.Media(context.Background(), first.ID, "http://192.168.0.23:8080", "")
	if err != nil {
		t.Fatal(err)
	}
	if video.URL != "http://192.168.0.23:8080/files/"+first.ID || video.MIMEType != "video/x-matroska" {
		t.Errorf("media = %+v", video)
	}
	var didl struct {
		Res string `xml:"item>res"`
	}
	if err := xml.Unmarshal([]byte(video.Metadata), &didl); err != nil || didl.Res != video.URL {
		t.Errorf("metadata res = %q, %v: %s", didl.Res, err, video.Metadata)
	}
	if _, err := lib.Media(context.Background(), "missing", "http://x", ""); err != renderer.ErrUnknownVideo {
		t.Errorf("missing video err = %v", err)
	}
	for id, want := range map[string]string{first.ID: second.ID, second.ID: last.ID, last.ID: "", "missing": ""} {
		if got, _ := lib.Next(context.Background(), id); got != want {
			t.Errorf("next after %s = %q, want %q", id, got, want)
		}
	}
}

func TestTVRoutes(t *testing.T) {
	s := newTestServer(t, Config{Library: testLibrary(t), History: &media.WatchHistory{}})
	for path, want := range map[string]int{"/ui/tv/status": http.StatusOK, "/ui/assets/tv.js": http.StatusOK, "/ui/assets/tv.css": http.StatusOK} {
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != want {
			t.Errorf("%s = %d", path, w.Code)
		}
	}
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ui", nil))
	if !strings.Contains(w.Body.String(), `data-tv-play="`) || !strings.Contains(w.Body.String(), "/ui/assets/tv.js") {
		t.Error("library page lacks Play on TV")
	}
}

func writeVideo(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("video"), 0o600); err != nil {
		t.Fatal(err)
	}
}

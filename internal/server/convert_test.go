package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"streambox/internal/media"
)

func TestParseTimeSeek(t *testing.T) {
	tests := []struct {
		header string
		want   float64
		ok     bool
	}{
		{"npt=0-", 0, true},
		{"npt=12.5-", 12.5, true},
		{" npt=90-120 ", 90, true},
		{"npt=1:02:03.5-", 3723.5, true},
		{"npt=0:00:10-", 10, true},
		{"npt=-5-", 0, false},
		{"npt=10", 0, false},
		{"npt=1:2-", 0, false},
		{"bytes=0-", 0, false},
		{"npt=abc-", 0, false},
	}
	for _, test := range tests {
		got, err := parseTimeSeek(test.header)
		if (err == nil) != test.ok || (test.ok && got != test.want) {
			t.Errorf("parseTimeSeek(%q) = %v, %v; want %v, ok %v", test.header, got, err, test.want, test.ok)
		}
	}
}

func TestDIDLDuration(t *testing.T) {
	for seconds, want := range map[float64]string{0: "0:00:00.000", 61.5: "0:01:01.500", 2820.25: "0:47:00.250", 3723.0004: "1:02:03.000"} {
		if got := didlDuration(seconds); got != want {
			t.Errorf("didlDuration(%v) = %q, want %q", seconds, got, want)
		}
	}
}

func TestConvertLevelFor(t *testing.T) {
	tall := func(bitrate float64, height int) playbackInfo {
		return playbackInfo{Duration: 2820, Bitrate: bitrate, Video: videoStream{Height: height}}
	}
	tests := []struct {
		name    string
		info    playbackInfo
		speed   float64
		convert bool
		level   string
	}{
		{"no speed measured", tall(8e6, 1080), 0, false, ""},
		{"bitrate unknown", tall(0, 1080), 5e6, false, ""},
		{"the original fits with headroom", tall(6e6, 1080), 8e6, false, ""},
		{"just below the headroom picks what fits in 70%", tall(6e6, 1080), 7.7e6, true, "720p"},
		{"a fast link still converts a huge file to 1080p", tall(30e6, 1080), 20e6, true, "1080p"},
		{"never taller than the source", tall(10e6, 720), 12e6, true, "720p"},
		{"a slow link gets the lowest level", tall(6e6, 1080), 1e6, true, "480p"},
		{"never larger than the original", tall(1.2e6, 480), 1e6, false, ""},
	}
	for _, test := range tests {
		level, convert := convertLevelFor(test.info, test.speed)
		if convert != test.convert || level.Name != test.level {
			t.Errorf("%s: got %q, %v; want %q, %v", test.name, level.Name, convert, test.level, test.convert)
		}
	}
}

// probed makes the server believe it has probed the library's first video,
// and that it can convert, without running FFmpeg.
func probed(t *testing.T, s *Server, item *media.Item, info playbackInfo) {
	t.Helper()
	stat, err := os.Stat(item.Path)
	if err != nil {
		t.Fatal(err)
	}
	s.playback.ffmpeg, s.playback.ffprobe = "/fake/ffmpeg", "/fake/ffprobe"
	s.playback.mu.Lock()
	if s.playback.probes == nil {
		s.playback.probes = make(map[string]probedVideo)
	}
	s.playback.probes[item.Path] = probedVideo{size: stat.Size(), modTime: stat.ModTime(), info: info}
	s.playback.mu.Unlock()
}

var slowFile = playbackInfo{Duration: 2820, Bitrate: 8e6, Video: videoStream{Height: 1080}}

func browseAll(t *testing.T, s *Server, relay, speed string) string {
	t.Helper()
	body := `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>` +
		`<u:Browse xmlns:u="urn:schemas-upnp-org:service:ContentDirectory:1"><ObjectID>1</ObjectID>` +
		`<BrowseFlag>BrowseDirectChildren</BrowseFlag><StartingIndex>0</StartingIndex><RequestedCount>0</RequestedCount></u:Browse></s:Body></s:Envelope>`
	r := httptest.NewRequest(http.MethodPost, "/contentdirectory/control", strings.NewReader(body))
	if relay != "" {
		r = relayRequest(http.MethodPost, "/contentdirectory/control", body, relay)
	}
	if speed != "" {
		r.Header.Set(linkSpeedHeader, speed)
	}
	r.Header.Set("SOAPACTION", `"urn:schemas-upnp-org:service:ContentDirectory:1#Browse"`)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("browse = %d %s", w.Code, w.Body.String())
	}
	return w.Body.String()
}

// TVs browsing through a relay get the original, however slow the link:
// the relay buffers it, and conversion is only for Play on TV on request.
func TestBrowseListsTheOriginalOnly(t *testing.T) {
	library := testLibrary(t)
	item := library.AllItems()[0]
	s, relay := pairedServer(t, Config{Library: library})
	probed(t, s, item, slowFile)
	reply := browseAll(t, s, relay, "1000000")
	if !strings.Contains(reply, "http://192.168.0.23:8080/files/"+item.ID) || strings.Contains(reply, "/convert/") {
		t.Errorf("browse on a slow relay = %s", reply)
	}
}

func TestRelayMediaQuality(t *testing.T) {
	library := testLibrary(t)
	item := library.AllItems()[0]
	s, relay := pairedServer(t, Config{Library: library})
	probed(t, s, item, slowFile)
	media := func(query, speed string) string {
		r := relayRequest(http.MethodGet, "/relay/media?id="+item.ID+"&base=http://192.168.0.23:8080"+query, "", relay)
		if speed != "" {
			r.Header.Set(linkSpeedHeader, speed)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w.Body.String()
	}

	// Play on TV gets the original and its duration, to buffer it.
	reply := media("", "5000000")
	for _, want := range []string{`"url":"http://192.168.0.23:8080/files/` + item.ID + `"`, `"quality":"original"`, `"bitrate":8000000`, `"duration":2820`} {
		if !strings.Contains(reply, want) {
			t.Errorf("Play on TV on a slow link lacks %s: %s", want, reply)
		}
	}
	if strings.Contains(reply, `"note"`) {
		t.Errorf("Play on TV has a note: %s", reply)
	}

	// Asked for a lower quality, it converts to what fits and says why.
	reply = media("&quality=lower", "5000000")
	for _, want := range []string{
		`"url":"http://192.168.0.23:8080/convert/720p/` + item.ID + `"`, `"mime":"video/mpeg"`, `"quality":"720p"`,
		`"note":"Playing at 720p: the connection carries 5.0 Mbps and the original needs 8.0 Mbps."`,
	} {
		if !strings.Contains(reply, want) {
			t.Errorf("quality=lower lacks %s: %s", want, reply)
		}
	}
	if strings.Contains(reply, "/files/") {
		t.Errorf("the converted description also offers the original: %s", reply)
	}
	if reply := media("&quality=lower", "20000000"); !strings.Contains(reply, "/files/"+item.ID) || !strings.Contains(reply, "carries the original") {
		t.Errorf("quality=lower on a fast link = %s", reply)
	}
	reply = media("&quality=480p", "")
	if !strings.Contains(reply, "/convert/480p/"+item.ID) || !strings.Contains(reply, `"quality":"480p"`) {
		t.Errorf("quality=480p = %s", reply)
	}
	if reply := media("&quality=4k", ""); !strings.Contains(reply, "unknown quality") {
		t.Errorf("quality=4k = %s", reply)
	}
	s.playback.ffmpeg = ""
	if reply := media("&quality=lower", "5000000"); !strings.Contains(reply, "/files/"+item.ID) || !strings.Contains(reply, "without FFmpeg") {
		t.Errorf("quality=lower without FFmpeg = %s", reply)
	}
}

func TestConvertedStreamHeaders(t *testing.T) {
	library := testLibrary(t)
	item := library.AllItems()[0]
	s := newTestServer(t, Config{Library: library})
	probed(t, s, item, slowFile)
	request := func(path, seek string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodHead, path, nil)
		if seek != "" {
			r.Header.Set(timeSeekHeader, seek)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}

	w := request("/convert/720p/"+item.ID, "")
	h := w.Header()
	if w.Code != http.StatusOK || h.Get("Content-Type") != "video/mpeg" || h.Get("contentFeatures.dlna.org") != convertFeatures ||
		h.Get("availableSeekRange.dlna.org") != "1 npt=0.000-2820.000" || h.Get("Accept-Ranges") != "none" {
		t.Errorf("HEAD = %d %v", w.Code, h)
	}
	w = request("/convert/720p/"+item.ID, "npt=600-")
	if got := w.Header().Get(timeSeekHeader); w.Code != http.StatusOK || got != "npt=600.000-2820.000/2820.000" {
		t.Errorf("time seek = %d %q", w.Code, got)
	}
	if w := request("/convert/720p/"+item.ID, "npt=3000-"); w.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Errorf("seek past the end = %d", w.Code)
	}
	for _, path := range []string{"/convert/original/" + item.ID, "/convert/4k/" + item.ID, "/convert/720p/missing", "/convert/720p/"} {
		if w := request(path, ""); w.Code != http.StatusNotFound {
			t.Errorf("%s = %d", path, w.Code)
		}
	}
	s.playback.ffmpeg = ""
	if w := request("/convert/720p/"+item.ID, ""); w.Code != http.StatusServiceUnavailable {
		t.Errorf("without FFmpeg = %d", w.Code)
	}
}

// Converted playback counts towards watching as if the TV had read the same
// share of the original file.
func TestConvertedPlaybackCountsAsWatching(t *testing.T) {
	library := testLibraryOf(t, 1000)
	item := library.AllItems()[0]
	marks := &media.WatchMarks{}
	s := newTestServer(t, Config{Library: library, Marks: marks})
	r := httptest.NewRequest(http.MethodGet, "/convert/720p/"+item.ID, nil)
	credit := s.convertWatchCredit(r, item, playbackInfo{Duration: 100}, 80)
	credit(5)
	if marks.Marked(item.Path) {
		t.Fatal("marked watched after 5 s of the last 20")
	}
	credit(20)
	if !marks.Marked(item.Path) {
		t.Error("not marked watched after playing the last fifth")
	}
}

func TestLibraryJSONHasBitrate(t *testing.T) {
	library := testLibrary(t)
	item := library.AllItems()[0]
	s := newTestServer(t, Config{Library: library})
	probed(t, s, item, slowFile)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ui/library.json", nil))
	if !strings.Contains(w.Body.String(), `"bitrate":8000000,"duration":2820`) {
		t.Errorf("library = %s", w.Body.String())
	}
}

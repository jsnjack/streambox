package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"streambox/internal/media"
)

const (
	phoneAgent   = "Mozilla/5.0 (Android 14; Mobile; rv:133.0) Gecko/133.0 Firefox/133.0"
	samsungAgent = "SEC_HHP_[TV] Living Room/1.0"
)

func TestActivityPage(t *testing.T) {
	library := testLibrary(t)
	item := library.AllItems()[0]
	s := newTestServer(t, Config{Library: library, History: &media.WatchHistory{}})
	s.playback.ffprobe = "" // keep formats to the container, without probing
	s.activity.arpPath = writeARP(t, "192.0.2.10 0x1 0x2 aa:bb:cc:dd:ee:10 * eth0")
	handler := s.logRequests(s.mux)
	request := func(remote, userAgent, target string) string {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, target, nil)
		r.RemoteAddr = remote + ":40000"
		r.Header.Set("User-Agent", userAgent)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, r)
		return response.Body.String()
	}
	request("192.0.2.10", phoneAgent, "/files/"+item.ID+"?download=1")
	request("192.0.2.20", samsungAgent, "/files/"+item.ID)
	request("192.0.2.30", `<script>alert(1)</script>`, "/ui")

	tests := []struct {
		name        string
		target      string
		wantShown   []string
		wantMissing []string
	}{
		{
			name:   "lists devices and what they did",
			target: "/ui/activity",
			wantShown: []string{"Firefox on Android", "Samsung TV", "192.0.2.10", "192.0.2.20",
				`kind-downloaded">Downloaded`, `kind-watched">Watched`, "A Movie.mp4",
				">1 watched<", ">1 downloaded<", "browsing only", "192.0.2.30 · 1 request<"},
		},
		{
			name:   "shows network details, data sent and formats",
			target: "/ui/activity",
			wantShown: []string{"192.0.2.10 · aa:bb:cc:dd:ee:10 · 1 request", "5 B sent, 5 B of it video",
				"MP4 · 5 B of 5 B sent", "<b>10 B</b><span>of it video"},
		},
		{
			name:        "device filter shows only that device's events",
			target:      "/ui/activity?device=192.0.2.10",
			wantShown:   []string{"Showing Firefox on Android (192.0.2.10)", `kind-downloaded">Downloaded`, `class="selected"`},
			wantMissing: []string{`kind-watched">Watched`},
		},
		{
			name:        "User-Agent text is escaped",
			target:      "/ui/activity",
			wantShown:   []string{"&lt;script&gt;alert(1)&lt;"},
			wantMissing: []string{"<script>alert(1)</script>"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			page := request("192.0.2.99", "Viewer/1.0", test.target)
			for _, want := range test.wantShown {
				if !strings.Contains(page, want) {
					t.Errorf("page does not contain %q:\n%s", want, page)
				}
			}
			for _, unwanted := range test.wantMissing {
				if strings.Contains(page, unwanted) {
					t.Errorf("page contains %q", unwanted)
				}
			}
		})
	}
}

func TestActivityLogLimits(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	t.Run("keeps the newest events", func(t *testing.T) {
		var log activityLog
		for i := 0; i <= activityLimit; i++ {
			log.add(&activityEvent{time: start.Add(time.Duration(i) * time.Second), kind: activityWatched, path: fmt.Sprint(i)})
		}
		if len(log.events) != activityLimit {
			t.Fatalf("kept %d events, want %d", len(log.events), activityLimit)
		}
		if first, last := log.events[0].path, log.events[activityLimit-1].path; first != "1" || last != fmt.Sprint(activityLimit) {
			t.Errorf("kept events %s to %s, want 1 to %d", first, last, activityLimit)
		}
	})
	t.Run("forgets the least recently seen device", func(t *testing.T) {
		var log activityLog
		for i := 0; i <= deviceLimit; i++ {
			log.seen(fmt.Sprint(i), clientUnknown, "", start.Add(time.Duration(i)*time.Second))
		}
		if len(log.devices) != deviceLimit {
			t.Fatalf("kept %d devices, want %d", len(log.devices), deviceLimit)
		}
		if _, ok := log.devices["0"]; ok {
			t.Error("kept the least recently seen device")
		}
	})
	t.Run("keeps what a device said about itself", func(t *testing.T) {
		var log activityLog
		log.seen("192.0.2.20", clientSamsung, samsungAgent, start)
		log.seen("192.0.2.20", clientUnknown, "", start.Add(time.Second))
		device := log.devices["192.0.2.20"]
		if device.userAgent != samsungAgent || device.client != clientSamsung || device.requests != 2 {
			t.Errorf("device = %+v", device)
		}
	})
}

func TestDeviceLabel(t *testing.T) {
	tests := []struct {
		name      string
		userAgent string
		client    clientKind
		want      string
	}{
		{"Samsung TV by User-Agent", samsungAgent, clientUnknown, "Samsung TV"},
		{"Samsung TV by family when the header is missing", "", clientSamsung, "Samsung TV"},
		{"User-Agent wins over the remembered family", phoneAgent, clientSamsung, "Firefox on Android"},
		{"LG TV DLNA client", "Linux/3.10 UPnP/1.0 LGE WebOS TV LGE_DLNA_SDK/1.6.0", clientUnknown, "LG TV"},
		{"LG TV browser", "Mozilla/5.0 (Web0S; Linux/SmartTV) AppleWebKit/537.36 Chrome/94.0 Safari/537.36", clientUnknown, "LG TV"},
		{"Firefox on Android", phoneAgent, clientUnknown, "Firefox on Android"},
		{"Safari on iPhone", "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 Version/18.1 Mobile/15E148 Safari/604.1", clientUnknown, "Safari on iPhone"},
		{"Edge on Windows", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/131.0 Safari/537.36 Edg/131.0", clientUnknown, "Edge on Windows"},
		{"Chrome on Linux", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 Chrome/131.0 Safari/537.36", clientUnknown, "Chrome on Linux"},
		{"media player", "VLC/3.0.20 LibVLC/3.0.20", clientUnknown, "VLC"},
		{"long name is cut", strings.Repeat("x", 40) + "/1.0", clientUnknown, strings.Repeat("x", 32) + "…"},
		{"no User-Agent", "", clientUnknown, "Unknown device"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := deviceLabel(test.userAgent, test.client); got != test.want {
				t.Errorf("deviceLabel = %q, want %q", got, test.want)
			}
		})
	}
}

func TestActivityTimes(t *testing.T) {
	now := time.Date(2026, 11, 28, 15, 30, 0, 0, time.Local)
	tests := []struct {
		name string
		got  string
		want string
	}{
		{"today shows the time", clock(now.Add(-time.Hour), now), "14:30:00"},
		{"earlier this year shows the date", clock(now.AddDate(0, -1, 0), now), "Oct 28 15:30"},
		{"another year shows the year", clock(now.AddDate(-1, 0, 0), now), "2025-11-28 15:30"},
		{"seconds ago", ago(30 * time.Second), "just now"},
		{"minutes ago", ago(5 * time.Minute), "5 min ago"},
		{"hours ago", ago(30 * time.Hour), "30 h ago"},
		{"days ago", ago(72 * time.Hour), "3 days ago"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.got != test.want {
				t.Errorf("got %q, want %q", test.got, test.want)
			}
		})
	}
}

func writeARP(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "arp")
	table := "IP address       HW type     Flags       HW address            Mask     Device\n" + strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(path, []byte(table), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadARP(t *testing.T) {
	path := writeARP(t,
		"192.0.2.10 0x1 0x2 aa:bb:cc:dd:ee:10 * eth0",
		"192.0.2.11 0x1 0x0 00:00:00:00:00:00 * eth0",
		"192.0.2.12 0x1 0x2 00:00:00:00:00:00 * eth0")
	tests := []struct {
		name   string
		path   string
		remote string
		want   string
	}{
		{"complete entry gives its MAC", path, "192.0.2.10", "aa:bb:cc:dd:ee:10"},
		{"incomplete entry is skipped", path, "192.0.2.11", ""},
		{"zero MAC is skipped", path, "192.0.2.12", ""},
		{"missing table gives nothing", filepath.Join(t.TempDir(), "none"), "192.0.2.10", ""},
		{"disabled table gives nothing", "", "192.0.2.10", ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := readARP(context.Background(), test.path)[test.remote]; got != test.want {
				t.Errorf("MAC = %q, want %q", got, test.want)
			}
		})
	}
}

func TestActivityHostname(t *testing.T) {
	var calls atomic.Int32
	log := activityLog{lookupAddr: func(_ context.Context, addr string) ([]string, error) {
		calls.Add(1)
		if addr == "192.0.2.10" {
			return []string{"phone.lan."}, nil
		}
		return nil, errors.New("no name")
	}}
	start := time.Unix(1_700_000_000, 0)
	hostname := func(remote string) string {
		log.mu.Lock()
		defer log.mu.Unlock()
		return log.devices[remote].hostname
	}
	log.seen("192.0.2.10", clientUnknown, phoneAgent, start)
	log.seen("192.0.2.20", clientUnknown, "", start)
	deadline := time.Now().Add(5 * time.Second)
	for hostname("192.0.2.10") == "" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := hostname("192.0.2.10"); got != "phone.lan" {
		t.Errorf("hostname = %q, want phone.lan without the trailing dot", got)
	}
	log.seen("192.0.2.10", clientUnknown, phoneAgent, start.Add(time.Minute))
	log.seen("192.0.2.10", clientUnknown, phoneAgent, start.Add(hostnameTTL+2*time.Minute))
	deadline = time.Now().Add(5 * time.Second)
	for calls.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := calls.Load(); got != 3 {
		t.Errorf("lookups = %d, want 3: one per new device and one after the TTL", got)
	}
	if got := hostname("192.0.2.20"); got != "" {
		t.Errorf("failed lookup set hostname %q", got)
	}
}

func TestActivityServed(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	var log activityLog
	log.seen("192.0.2.10", clientUnknown, phoneAgent, start)
	log.add(&activityEvent{time: start, kind: activityWatched, remote: "192.0.2.10", path: "/v/a.mkv"})
	log.add(&activityEvent{time: start, kind: activityDeleted, remote: "192.0.2.10", path: "/v/b.mkv"})
	log.served("192.0.2.10", "/v/a.mkv", 1000, true, false, 0)
	log.served("192.0.2.10", "/v/a.mkv", 200, false, false, 1500*time.Millisecond) // a thumbnail
	log.served("192.0.2.10", "/v/a.mkv", 64, true, true, 0)                        // a converted segment
	log.served("192.0.2.10", "/v/b.mkv", 300, true, false, 0)                      // no watched event
	log.served("192.0.2.99", "/v/a.mkv", 400, true, false, 0)                      // another device
	device := log.devices["192.0.2.10"]
	if device.sent != 1564 || device.videoSent != 1364 || device.cpu != 1500*time.Millisecond {
		t.Errorf("device sent=%d video=%d cpu=%v, want 1564, 1364, 1.5s", device.sent, device.videoSent, device.cpu)
	}
	if event := log.events[0]; event.sent != 1000 || event.converted != 64 {
		t.Errorf("watched event sent = %d, converted = %d; want 1000 and 64", event.sent, event.converted)
	}
	page := log.page(context.Background(), "", start.Add(time.Minute))
	if got := page.Devices[0].Sent; got != "1.5 KB sent, 1.3 KB of it video · 1.5 s CPU" {
		t.Errorf("device traffic = %q", got)
	}
	if got := page.Events[1].Detail; got != "1000 B sent" {
		t.Errorf("watched event detail = %q", got)
	}
	converted := eventRow(&activityEvent{kind: activityWatched, path: "/v/c.mkv", format: "MKV", size: 5000, converted: 2048}, 0, start)
	if converted.Detail != "MKV · 2.0 KB of converted video sent" {
		t.Errorf("converted event detail = %q", converted.Detail)
	}
}

func TestActivityLive(t *testing.T) {
	now := time.Now()
	var log activityLog
	log.seen("192.0.2.20", clientSamsung, samsungAgent, now)
	note := &accessNote{path: "/v/Show.S01E02.mkv"}
	rec := &recordingWriter{}
	rec.written.Store(30 << 20)
	stream := log.startStream("192.0.2.20", clientSamsung, "", note, rec, false)
	stream.started = now.Add(-time.Minute)
	session := &playbackSession{
		path: "/v/Movie.mkv", start: 90, mode: "vaapi", cpu: 30 * time.Second, sent: 50 << 20,
		started: now.Add(-time.Minute),
		source:  playbackInfo{Video: videoStream{Codec: "hevc", Width: 3840, Height: 2160}, Audio: &videoStream{Codec: "eac3"}},
	}
	log.conversions = append(log.conversions, &activityConversion{remote: "192.0.2.10", userAgent: phoneAgent, path: session.path, session: session})

	log.add(&activityEvent{time: now, kind: activityWatched, remote: "192.0.2.20", path: note.path, size: 100 << 20})
	page := log.page(context.Background(), "", now)
	if got := page.Devices[0].Sent; !strings.HasPrefix(got, "30.0 MB sent") {
		t.Errorf("device traffic %q leaves out the stream in progress", got)
	}
	if got := page.Events[0].Detail; got != "30.0 MB of 100.0 MB sent" {
		t.Errorf("watched event %q leaves out the stream in progress", got)
	}
	if !page.Refresh || len(page.Live) != 2 {
		t.Fatalf("live = %+v, refresh = %v; want two rows and a refreshing page", page.Live, page.Refresh)
	}
	for _, want := range []activityLiveRow{
		{Badge: "Direct", File: "Show.S01E02.mkv", Detail: "30.0 MB sent, 4.2 Mbit/s · original file, no conversion", Label: "Samsung TV"},
		{Badge: "GPU encode", File: "Movie.mkv", Detail: "50.0 MB sent, 7.0 Mbit/s · 30.0 s CPU (50% of one core)", Label: "Firefox on Android"},
	} {
		found := false
		for _, row := range page.Live {
			found = found || (row.Badge == want.Badge && row.File == want.File && row.Detail == want.Detail && row.Label == want.Label)
		}
		if !found {
			t.Errorf("no live row %+v in %+v", want, page.Live)
		}
	}
	conversion := page.Conversions[0]
	if conversion.Source != "MKV · HEVC 3840×2160 · E-AC-3 · from 1:30" ||
		conversion.Audio != "audio converted from E-AC-3 to AAC" ||
		conversion.Usage != "running 1:00 · 30.0 s CPU (50% of one core) · 50.0 MB sent" {
		t.Errorf("conversion = %+v", conversion)
	}

	log.endStream(stream)
	session.ended = now
	if page := log.page(context.Background(), "", now); len(page.Live) != 0 || page.Refresh {
		t.Errorf("finished work still live: %+v", page.Live)
	}
}

func TestActivityFormatting(t *testing.T) {
	tests := []struct {
		name string
		got  string
		want string
	}{
		{"CPU in milliseconds", fmtCPU(340 * time.Millisecond), "340 ms"},
		{"CPU in seconds", fmtCPU(4200 * time.Millisecond), "4.2 s"},
		{"CPU in minutes", fmtCPU(192 * time.Second), "3m12s"},
		{"no CPU", fmtCPU(0), "0 s"},
		{"elapsed minutes", fmtElapsed(725 * time.Second), "12:05"},
		{"elapsed hours", fmtElapsed(3725 * time.Second), "1:02:05"},
		{"transfer rate", fmtTransfer(10<<20, 10*time.Second), "10.0 MB sent, 8.4 Mbit/s"},
		{"transfer without a rate", fmtTransfer(512, 0), "512 B sent"},
		{"format without audio", describeFormat("a.mp4", playbackInfo{Video: videoStream{Codec: "h264", Width: 1920, Height: 1080}}), "MP4 · H.264 1920×1080 · no audio"},
		{"unknown codec is upper-cased", describeFormat("a.avi", playbackInfo{Video: videoStream{Codec: "xvid"}, Audio: &videoStream{Codec: "mp3"}}), "AVI · XVID · MP3"},
		{"AAC LC audio is copied", conversionAudio(playbackInfo{Audio: &videoStream{Codec: "aac", Profile: "LC"}}), "audio copied"},
		{"no audio stream", conversionAudio(playbackInfo{}), "no audio"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.got != test.want {
				t.Errorf("got %q, want %q", test.got, test.want)
			}
		})
	}
}

func TestProcStatCPU(t *testing.T) {
	tests := []struct {
		name string
		stat string
		want time.Duration
	}{
		{"user plus system ticks", "4242 (ffmpeg) S 1 2 3 4 5 6 7 8 9 10 250 50 0 0 20 0", 3 * time.Second},
		{"name with spaces and parentheses", "4242 (a (b) c) R 1 2 3 4 5 6 7 8 9 10 100 0 0 0", time.Second},
		{"truncated line", "4242 (ffmpeg) S 1 2 3", 0},
		{"not a number", "4242 (ffmpeg) S 1 2 3 4 5 6 7 8 9 10 x 50", 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := procStatCPU(test.stat); got != test.want {
				t.Errorf("procStatCPU = %v, want %v", got, test.want)
			}
		})
	}
}

package renderer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTV is a MediaRenderer that records commands. refuse maps a substring
// of SetAVTransportURI's metadata to the UPnP error it answers with.
type fakeTV struct {
	t            *testing.T
	manufacturer string
	mu           sync.Mutex
	refuse       map[string]int
	httpStatus   int // answered to every SOAP call when not 0
	calls        []string
	metadata     []string
	uri          string
	state        string
	position     string
	duration     string
	volume       int
	sink         string // what GetProtocolInfo lists
}

func newFakeTV(t *testing.T, manufacturer string) (*fakeTV, *httptest.Server) {
	tv := &fakeTV{t: t, manufacturer: manufacturer, state: "NO_MEDIA_PRESENT", position: "0:00:00", duration: "0:00:00", volume: 12,
		sink: "http-get:*:audio/mpeg:*,http-get:*:video/x-matroska:*"}
	server := httptest.NewServer(tv)
	t.Cleanup(server.Close)
	return tv, server
}

const fakeDescription = `<?xml version="1.0"?>
<root xmlns="urn:schemas-upnp-org:device-1-0"><device>
<deviceType>urn:schemas-upnp-org:device:Basic:1</deviceType><friendlyName>Hub</friendlyName><UDN>uuid:hub</UDN>
<deviceList><device>
<deviceType>urn:schemas-upnp-org:device:MediaRenderer:1</deviceType>
<friendlyName>[TV] Living room</friendlyName><manufacturer>%s</manufacturer><modelName>QE55</modelName>
<UDN>uuid:tv-1</UDN>
<serviceList>
<service><serviceType>urn:schemas-upnp-org:service:RenderingControl:1</serviceType><controlURL>/rc</controlURL></service>
<service><serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType><controlURL>av</controlURL></service>
<service><serviceType>urn:schemas-upnp-org:service:ConnectionManager:1</serviceType><controlURL>/cm</controlURL></service>
</serviceList></device></deviceList></device></root>`

func (tv *fakeTV) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/description.xml" {
		_, _ = fmt.Fprintf(w, fakeDescription, tv.manufacturer)
		return
	}
	body, _ := io.ReadAll(r.Body)
	action := r.Header.Get("SOAPACTION")
	action = strings.Trim(action[strings.LastIndex(action, "#")+1:], `"`)
	args := parseArgs(body, action)
	tv.mu.Lock()
	defer tv.mu.Unlock()
	tv.calls = append(tv.calls, action)
	if tv.httpStatus != 0 {
		w.WriteHeader(tv.httpStatus)
		return
	}
	fault := func(code int) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprintf(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault><detail>`+
			`<UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>%d</errorCode><errorDescription>refused</errorDescription></UPnPError>`+
			`</detail></s:Fault></s:Body></s:Envelope>`, code)
	}
	reply := func(values string) {
		_, _ = fmt.Fprintf(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:%sResponse xmlns:u="x">%s</u:%sResponse></s:Body></s:Envelope>`, action, values, action)
	}
	switch action {
	case "SetAVTransportURI":
		metadata := args["CurrentURIMetaData"]
		tv.metadata = append(tv.metadata, metadata)
		for text, code := range tv.refuse {
			if strings.Contains(metadata, text) {
				fault(code)
				return
			}
		}
		tv.uri = args["CurrentURI"]
		tv.state = "STOPPED"
		reply("")
	case "Play":
		tv.state = "PLAYING"
		reply("")
	case "Pause":
		tv.state = "PAUSED_PLAYBACK"
		reply("")
	case "Stop":
		tv.state = "STOPPED"
		reply("")
	case "Seek":
		tv.position = args["Target"]
		reply("")
	case "GetTransportInfo":
		reply("<CurrentTransportState>" + tv.state + "</CurrentTransportState><CurrentTransportStatus>OK</CurrentTransportStatus>")
	case "GetPositionInfo":
		reply("<Track>1</Track><TrackDuration>" + tv.duration + "</TrackDuration><TrackURI>" + escape(tv.uri) + "</TrackURI><RelTime>" + tv.position + "</RelTime>")
	case "GetVolume":
		reply(fmt.Sprintf("<CurrentVolume>%d</CurrentVolume>", tv.volume))
	case "SetVolume":
		_, _ = fmt.Sscan(args["DesiredVolume"], &tv.volume)
		reply("")
	case "GetProtocolInfo":
		reply("<Source></Source><Sink>" + escape(tv.sink) + "</Sink>")
	default:
		fault(401)
	}
}

func (tv *fakeTV) set(state, position, duration string) {
	tv.mu.Lock()
	defer tv.mu.Unlock()
	tv.state, tv.position, tv.duration = state, position, duration
}

func (tv *fakeTV) snapshot() (calls, metadata []string, uri string) {
	tv.mu.Lock()
	defer tv.mu.Unlock()
	return append([]string(nil), tv.calls...), append([]string(nil), tv.metadata...), tv.uri
}

func describe(t *testing.T, server *httptest.Server) Device {
	t.Helper()
	device, err := Describe(context.Background(), server.Client(), server.URL+"/description.xml")
	if err != nil {
		t.Fatal(err)
	}
	return device
}

func TestDescribe(t *testing.T) {
	_, server := newFakeTV(t, "Samsung Electronics")
	device := describe(t, server)
	if device.ID != "uuid:tv-1" || device.Name != "[TV] Living room" || !device.Samsung() {
		t.Errorf("device = %+v", device)
	}
	if device.AVTransport != server.URL+"/av" || device.RenderingControl != server.URL+"/rc" {
		t.Errorf("control URLs = %s, %s", device.AVTransport, device.RenderingControl)
	}
}

const mkvMetadata = `<DIDL-Lite><item><res protocolInfo="http-get:*:video/x-matroska:DLNA.ORG_OP=01">http://x/files/1</res></item></DIDL-Lite>`

func TestPlay(t *testing.T) {
	for _, test := range []struct {
		name         string
		refuse       map[string]int
		httpStatus   int
		wantErr      error
		wantCode     int
		wantMetadata []string
	}{
		{name: "accepted", wantMetadata: []string{"video/x-matroska"}},
		{name: "MIME type refused, x-mkv accepted", refuse: map[string]int{"video/x-matroska": 714},
			wantMetadata: []string{"video/x-matroska", "video/x-mkv"}},
		{name: "every description refused, none accepted", refuse: map[string]int{"video/x-matroska": 714, "video/x-mkv": 714},
			wantMetadata: []string{"video/x-matroska", "video/x-mkv", ""}},
		{name: "missing file is not retried", refuse: map[string]int{"video/x-matroska": 716}, wantCode: 716,
			wantMetadata: []string{"video/x-matroska"}},
		{name: "not allowed yet", httpStatus: http.StatusUnauthorized, wantErr: ErrNotAllowed},
	} {
		t.Run(test.name, func(t *testing.T) {
			tv, server := newFakeTV(t, "Samsung Electronics")
			device := describe(t, server)
			tv.refuse, tv.httpStatus = test.refuse, test.httpStatus
			control := &Controller{Client: server.Client(), Wait: time.Millisecond}
			err := control.Play(context.Background(), device, Media{URL: "http://x/files/1", MIMEType: "video/x-matroska", Metadata: mkvMetadata})
			switch {
			case test.wantErr != nil:
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("err = %v, want %v", err, test.wantErr)
				}
				return
			case test.wantCode != 0:
				if code(err) != test.wantCode {
					t.Fatalf("err = %v, want code %d", err, test.wantCode)
				}
			case err != nil:
				t.Fatal(err)
			}
			calls, metadata, uri := tv.snapshot()
			if len(metadata) != len(test.wantMetadata) {
				t.Fatalf("SetAVTransportURI metadata = %q", metadata)
			}
			for i, want := range test.wantMetadata {
				if (want == "") != (metadata[i] == "") || !strings.Contains(metadata[i], want) {
					t.Errorf("attempt %d metadata = %q, want %q", i, metadata[i], want)
				}
			}
			if test.wantCode == 0 && (uri != "http://x/files/1" || calls[len(calls)-1] != "Play") {
				t.Errorf("calls = %v, uri = %q", calls, uri)
			}
		})
	}
}

func TestStatusAndControls(t *testing.T) {
	tv, server := newFakeTV(t, "LG Electronics")
	device := describe(t, server)
	control := &Controller{Client: server.Client()}
	ctx := context.Background()
	tv.set("PLAYING", "0:17:52", "0:47:10")
	status, err := control.Status(ctx, device)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != "PLAYING" || status.Position != 17*time.Minute+52*time.Second || status.Duration != 47*time.Minute+10*time.Second {
		t.Errorf("status = %+v", status)
	}
	if err := control.Seek(ctx, device, 75*time.Minute+5*time.Second); err != nil {
		t.Fatal(err)
	}
	if tv.position != "1:15:05" {
		t.Errorf("seek target = %q", tv.position)
	}
	if err := control.SetVolume(ctx, device, 130); err != nil {
		t.Fatal(err)
	}
	if volume, err := control.Volume(ctx, device); err != nil || volume != 100 {
		t.Errorf("volume = %d, %v", volume, err)
	}
}

func TestParseClock(t *testing.T) {
	for text, want := range map[string]time.Duration{
		"0:00:10":         10 * time.Second,
		"1:02:03.500":     time.Hour + 2*time.Minute + 3500*time.Millisecond,
		"NOT_IMPLEMENTED": 0,
		"":                0,
	} {
		if got := parseClock(text); got != want {
			t.Errorf("parseClock(%q) = %v, want %v", text, got, want)
		}
	}
}

// fakeLibrary has videos 1, 2 and 3 in order.
type fakeLibrary struct{}

func (fakeLibrary) Media(_ context.Context, id, base, quality string) (Media, error) {
	if id < "1" || id > "3" {
		return Media{}, ErrUnknownVideo
	}
	if quality == QualityLower {
		return Media{URL: base + "/convert/720p/" + id, Title: "Episode " + id, MIMEType: "video/mpeg", Metadata: "<DIDL-Lite/>",
			Duration: 2820, Note: "Playing at 720p."}, nil
	}
	return Media{URL: base + "/files/" + id, Title: "Episode " + id, MIMEType: "video/mp4", Metadata: "<DIDL-Lite/>", Duration: 2820}, nil
}

func (fakeLibrary) Next(_ context.Context, id string) (string, error) {
	if id >= "3" {
		return "", nil
	}
	return string(id[0] + 1), nil
}

func newTestAPI(t *testing.T, server *httptest.Server, device Device) *API {
	t.Helper()
	finder := &Finder{}
	finder.Add(device)
	prepared := []string{}
	api := &API{Finder: finder, Control: &Controller{Client: server.Client(), Wait: time.Millisecond}, Library: fakeLibrary{}, Port: 8080,
		LocalAddr: func(string) (string, error) { return "192.168.0.23", nil }, PollInterval: 10 * time.Millisecond,
		Prepare: func(_ context.Context, id string) { prepared = append(prepared, id) }}
	return api
}

func post(t *testing.T, api *API, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	data, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	api.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data)))
	return w
}

func TestAPIPlaysTheNextEpisode(t *testing.T) {
	tv, server := newFakeTV(t, "LG Electronics")
	device := describe(t, server)
	api := newTestAPI(t, server, device)
	w := post(t, api, "/ui/tv/play", map[string]any{"tv": device.ID, "id": "1", "next": true})
	if w.Code != http.StatusOK {
		t.Fatalf("play = %d %s", w.Code, w.Body.String())
	}
	if _, _, uri := tv.snapshot(); uri != "http://192.168.0.23:8080/files/1" {
		t.Errorf("uri = %q", uri)
	}
	tv.set("PLAYING", "0:46:50", "0:47:10")
	waitFor(t, func() bool { s := api.Sessions(); return len(s) == 1 && s[0].Position > 2800 })
	// The episode ends after the start grace period.
	api.mu.Lock()
	api.sessions[device.ID].started = time.Now().Add(-time.Minute)
	api.mu.Unlock()
	tv.set("STOPPED", "0:00:00", "0:00:00")
	waitFor(t, func() bool { _, _, uri := tv.snapshot(); return uri == "http://192.168.0.23:8080/files/2" })
	waitFor(t, func() bool { s := api.Sessions(); return len(s) == 1 && s[0].ID == "2" && s[0].Title == "Episode 2" })

	// Stop ends the session.
	if w := post(t, api, "/ui/tv/control", map[string]any{"tv": device.ID, "action": "stop"}); w.Code != http.StatusOK {
		t.Fatalf("stop = %d", w.Code)
	}
	if s := api.Sessions(); len(s) != 0 {
		t.Errorf("sessions after stop = %+v", s)
	}
}

// On a slow link Play on TV buffers the original: the TV starts once the
// wait Hold gives is over, or at once when asked to.
func TestAPIBuffersBeforePlaying(t *testing.T) {
	tv, server := newFakeTV(t, "LG Electronics")
	device := describe(t, server)
	api := newTestAPI(t, server, device)
	var mu sync.Mutex
	wait := 10 * time.Minute
	api.Hold = func(_ context.Context, id string, media Media) time.Duration {
		mu.Lock()
		defer mu.Unlock()
		if media.Duration != 2820 {
			t.Errorf("Hold got %+v, without the duration", media)
		}
		return wait
	}
	setWait := func(d time.Duration) { mu.Lock(); wait = d; mu.Unlock() }

	w := post(t, api, "/ui/tv/play", map[string]any{"tv": device.ID, "id": "1", "next": true})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"startsIn":600`) {
		t.Fatalf("play = %d %s", w.Code, w.Body.String())
	}
	if _, _, uri := tv.snapshot(); uri != "" {
		t.Fatalf("the TV got %q before the buffer", uri)
	}
	if s := api.Sessions(); len(s) != 1 || s[0].State != "BUFFERING" || s[0].StartsIn < 590 || s[0].Duration != 2820 {
		t.Fatalf("sessions = %+v", s)
	}
	if w := post(t, api, "/ui/tv/control", map[string]any{"tv": device.ID, "action": "pause"}); w.Code != http.StatusConflict {
		t.Errorf("pause while buffering = %d", w.Code)
	}
	// The download goes faster than expected: the wait shrinks, then ends.
	setWait(3 * time.Minute)
	waitFor(t, func() bool { s := api.Sessions(); return len(s) == 1 && s[0].StartsIn < 200 })
	setWait(10 * time.Second)
	waitFor(t, func() bool { _, _, uri := tv.snapshot(); return uri == "http://192.168.0.23:8080/files/1" })
	waitFor(t, func() bool { s := api.Sessions(); return len(s) == 1 && s[0].State != "BUFFERING" })
	if w := post(t, api, "/ui/tv/control", map[string]any{"tv": device.ID, "action": "lower"}); w.Code != http.StatusConflict {
		t.Errorf("lower after the start = %d", w.Code)
	}

	// Lower quality now ends a wait with a converted stream.
	setWait(10 * time.Minute)
	if w := post(t, api, "/ui/tv/play", map[string]any{"tv": device.ID, "id": "2"}); w.Code != http.StatusOK {
		t.Fatalf("play 2 = %d", w.Code)
	}
	w = post(t, api, "/ui/tv/control", map[string]any{"tv": device.ID, "action": "lower"})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Playing at 720p.") {
		t.Fatalf("lower = %d %s", w.Code, w.Body.String())
	}
	if _, _, uri := tv.snapshot(); uri != "http://192.168.0.23:8080/convert/720p/2" {
		t.Errorf("uri after lower = %q", uri)
	}

	// Play now starts the original at once; stop while waiting only ends
	// the wait.
	if w := post(t, api, "/ui/tv/play", map[string]any{"tv": device.ID, "id": "3"}); w.Code != http.StatusOK {
		t.Fatalf("play 3 = %d", w.Code)
	}
	if w := post(t, api, "/ui/tv/control", map[string]any{"tv": device.ID, "action": "start"}); w.Code != http.StatusOK {
		t.Fatalf("start = %d %s", w.Code, w.Body.String())
	}
	if _, _, uri := tv.snapshot(); uri != "http://192.168.0.23:8080/files/3" {
		t.Errorf("uri after start = %q", uri)
	}
	if w := post(t, api, "/ui/tv/play", map[string]any{"tv": device.ID, "id": "1", "quality": "lower"}); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), `"note":"Playing at 720p."`) {
		t.Fatalf("play at a lower quality = %d %s", w.Code, w.Body.String())
	}
	if _, _, uri := tv.snapshot(); uri != "http://192.168.0.23:8080/convert/720p/1" {
		t.Errorf("uri after asking for a lower quality = %q", uri)
	}
	if w := post(t, api, "/ui/tv/play", map[string]any{"tv": device.ID, "id": "2"}); w.Code != http.StatusOK {
		t.Fatalf("play 2 again = %d", w.Code)
	}
	if w := post(t, api, "/ui/tv/control", map[string]any{"tv": device.ID, "action": "stop"}); w.Code != http.StatusOK {
		t.Fatalf("stop = %d", w.Code)
	}
	if s := api.Sessions(); len(s) != 0 {
		t.Errorf("sessions after stopping the wait = %+v", s)
	}
	if _, _, uri := tv.snapshot(); uri != "http://192.168.0.23:8080/convert/720p/1" {
		t.Errorf("stopping the wait changed the TV: %q", uri)
	}
}

func TestAPIExplainsRefusals(t *testing.T) {
	tv, server := newFakeTV(t, "Samsung Electronics")
	device := describe(t, server)
	api := newTestAPI(t, server, device)
	tv.httpStatus = http.StatusUnauthorized
	w := post(t, api, "/ui/tv/play", map[string]any{"tv": device.ID, "id": "1"})
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "Access Notification") {
		t.Errorf("reply = %d %s", w.Code, w.Body.String())
	}
	w = post(t, api, "/ui/tv/play", map[string]any{"tv": "uuid:gone", "id": "1"})
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown TV = %d", w.Code)
	}
	tv.httpStatus = 0
	w = post(t, api, "/ui/tv/play", map[string]any{"tv": device.ID, "id": "9"})
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "no longer in the library") {
		t.Errorf("unknown video = %d %s", w.Code, w.Body.String())
	}
}

func TestAPIListsTVs(t *testing.T) {
	_, server := newFakeTV(t, "Samsung Electronics")
	device := describe(t, server)
	api := newTestAPI(t, server, device)
	w := httptest.NewRecorder()
	api.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ui/tv", nil))
	if !strings.Contains(w.Body.String(), `"name":"[TV] Living room"`) || !strings.Contains(w.Body.String(), `"samsung":true`) {
		t.Errorf("TVs = %s", w.Body.String())
	}
}

func waitFor(t *testing.T, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestFinderUsesItsSearch(t *testing.T) {
	_, server := newFakeTV(t, "LG Electronics")
	var targets []string
	finder := &Finder{Client: server.Client(), Search: func(target string, wait time.Duration) ([]string, error) {
		targets = append(targets, target)
		return []string{server.URL + "/description.xml"}, nil
	}}
	devices := finder.Devices(context.Background(), true)
	if len(devices) != 1 || devices[0].ID != "uuid:tv-1" {
		t.Fatalf("devices = %+v", devices)
	}
	if len(targets) != 1 || targets[0] != mediaRendererType {
		t.Errorf("searched for %v", targets)
	}
}

func TestFinderLeavesOutSpeakers(t *testing.T) {
	for _, test := range []struct {
		name, sink string
		listed     bool
	}{
		{"TV", "http-get:*:audio/mpeg:*,http-get:*:video/mp4:DLNA.ORG_PN=AVC_MP4_HP_HD_AAC", true},
		{"speaker", "http-get:*:audio/mpeg:*,x-rincon-playlist:*:*:*", false},
		{"silent", "", true},
	} {
		tv, server := newFakeTV(t, "Maker")
		tv.sink = test.sink
		finder := &Finder{Client: server.Client(), Search: func(string, time.Duration) ([]string, error) {
			return []string{server.URL + "/description.xml"}, nil
		}}
		if listed := len(finder.Devices(context.Background(), true)) == 1; listed != test.listed {
			t.Errorf("%s: listed = %v, want %v", test.name, listed, test.listed)
		}
	}
}

// A device that the network's multicast does not reach is found by asking
// it directly.
func TestSearchAsksHostsDirectly(t *testing.T) {
	device, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = device.Close() }()
	go func() {
		buffer := make([]byte, 2048)
		for {
			n, source, err := device.ReadFromUDP(buffer)
			if err != nil {
				return
			}
			if header(string(buffer[:n]), "ST") == mediaRendererType {
				_, _ = device.WriteToUDP([]byte("HTTP/1.1 200 OK\r\nLOCATION: http://127.0.0.1:9/direct.xml\r\n\r\n"), source)
			}
		}
	}()
	locations, err := Search(nil, mediaRendererType, device.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	for _, location := range locations {
		if location == "http://127.0.0.1:9/direct.xml" {
			return
		}
	}
	t.Errorf("locations = %v, want the device asked directly", locations)
}

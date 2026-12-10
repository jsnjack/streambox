package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"streambox/internal/media"
	"streambox/internal/server"
)

// home is a streambox server with two episodes, as the relay sees it
// through the VPN.
type home struct {
	srv     *server.Server
	http    *httptest.Server
	history *media.WatchHistory
	videos  map[string][]byte // title → content
	ids     map[string]string // title → ID
	// prefetched counts /files requests that carried the prefetch header,
	// plain counts those that did not.
	prefetched, plain atomic.Int64

	mu sync.Mutex
	// media lists the queries of the relay's /relay/media requests.
	media []string
}

func newHome(t *testing.T) *home {
	t.Helper()
	dir := t.TempDir()
	h := &home{history: &media.WatchHistory{}, videos: map[string][]byte{}, ids: map[string]string{}}
	for name, size := range map[string]int{"Show.S01E01.mkv": 12<<20 + 12345, "Show.S01E02.mkv": 3 << 20} {
		data := make([]byte, size)
		if _, err := rand.Read(data); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
		h.videos[name] = data
	}
	library, err := media.NewLibrary(dir, 7, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range library.AllItems() {
		h.ids[filepath.Base(item.Path)] = item.ID
	}
	h.srv = server.New(server.Config{
		Port: 8080, Name: "Home", UUID: "11111111-2222-4333-8444-555555555555", IP: "127.0.0.1",
		Library: library, History: h.history, Marks: &media.WatchMarks{},
		AdminNetworks: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
		RelaySecret:   []byte("test secret"),
		PlaybackDir:   t.TempDir(),
	})
	t.Cleanup(h.srv.Close)
	handler := h.srv.Handler()
	h.http = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/files/") && r.Method == http.MethodGet {
			if r.Header.Get(prefetchHeader) != "" {
				h.prefetched.Add(1)
			} else {
				h.plain.Add(1)
			}
		}
		if r.URL.Path == "/relay/media" {
			h.mu.Lock()
			h.media = append(h.media, r.URL.RawQuery)
			h.mu.Unlock()
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(h.http.Close)
	return h
}

// pair pairs a relay with the code from the Away page, as an admin.
func (h *home) pair(t *testing.T) Pairing {
	t.Helper()
	resp, err := http.Get(h.http.URL + "/ui/away")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	code := regexp.MustCompile(`class="code">([A-Z2-7]{4}-[A-Z2-7]{4})<`).FindSubmatch(page)
	if code == nil {
		t.Fatalf("no pairing code on the Away page:\n%s", page)
	}
	base, parsed, err := ParsePairLink(h.http.URL+"/relay/pair?code="+string(code[1]), "")
	if err != nil {
		t.Fatal(err)
	}
	pairing, err := Pair(context.Background(), nil, base, parsed, "laptop")
	if err != nil {
		t.Fatal(err)
	}
	if pairing.Name != "Home" || pairing.Server != h.http.URL {
		t.Fatalf("pairing = %+v", pairing)
	}
	return pairing
}

// testRelay is a relay serving 127.0.0.0/8 without SSDP.
type testRelay struct {
	*Relay
	http   *httptest.Server
	cancel context.CancelFunc
	out    *syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func startRelay(t *testing.T, pairing Pairing, cacheDir string, limit int64) *testRelay {
	t.Helper()
	out := &syncBuffer{}
	r, err := New(Config{
		Pairing: pairing, Name: "laptop", Version: "test",
		Allow:    []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
		CacheDir: cacheDir, CacheSize: limit, Out: out,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if r.cache != nil {
		r.cache.Start(ctx)
	}
	state, err := r.up.state(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r.apply(state)
	tr := &testRelay{Relay: r, http: httptest.NewServer(r), cancel: cancel, out: out}
	t.Cleanup(tr.stop)
	return tr
}

func (tr *testRelay) stop() {
	tr.http.Close()
	tr.cancel()
	if tr.cache != nil {
		tr.cache.Close()
	}
}

func get(t *testing.T, target string, header map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range header {
		req.Header.Set(name, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return resp, body
}

func browse(t *testing.T, base, id string) string {
	t.Helper()
	body := `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>` +
		`<u:Browse xmlns:u="urn:schemas-upnp-org:service:ContentDirectory:1"><ObjectID>` + id + `</ObjectID>` +
		`<BrowseFlag>BrowseDirectChildren</BrowseFlag><Filter>*</Filter><StartingIndex>0</StartingIndex>` +
		`<RequestedCount>0</RequestedCount><SortCriteria></SortCriteria></u:Browse></s:Body></s:Envelope>`
	req, err := http.NewRequest(http.MethodPost, base+"/contentdirectory/control", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", `"urn:schemas-upnp-org:service:ContentDirectory:1#Browse"`)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	reply, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("browse %s: %s %s", id, resp.Status, reply)
	}
	return string(reply)
}

func TestParsePairLink(t *testing.T) {
	for _, test := range []struct{ link, server, base, code string }{
		{"http://10.8.0.1:8080/relay/pair?code=ABCD-EFGH", "", "http://10.8.0.1:8080", "ABCD-EFGH"},
		{"ABCD-EFGH", "10.8.0.1:8080", "http://10.8.0.1:8080", "ABCD-EFGH"},
		{" abcd-efgh ", "http://nuc.lan:8080/", "http://nuc.lan:8080", "abcd-efgh"},
	} {
		base, code, err := ParsePairLink(test.link, test.server)
		if err != nil || base != test.base || code != test.code {
			t.Errorf("ParsePairLink(%q, %q) = %q, %q, %v", test.link, test.server, base, code, err)
		}
	}
	for _, bad := range []string{"ABCD-EFGH", "http://10.8.0.1:8080/relay/pair"} {
		if _, _, err := ParsePairLink(bad, ""); err == nil {
			t.Errorf("ParsePairLink(%q) works without a server", bad)
		}
	}
}

func TestPairingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "streambox", "relay.json")
	if _, err := LoadPairing(path); err != ErrNotPaired {
		t.Fatalf("missing file: %v", err)
	}
	want := Pairing{Server: "http://10.8.0.1:8080", ID: "id", Token: "token", Name: "Home"}
	if err := want.Save(path); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, %v", info.Mode(), err)
	}
	got, err := LoadPairing(path)
	if err != nil || got != want {
		t.Fatalf("LoadPairing = %+v, %v", got, err)
	}
}

// At home the relay pairs without a code, naming the server by IP
// address; through a host name it needs the code.
func TestPairAtHomeWithoutCode(t *testing.T) {
	h := newHome(t)
	pairing, err := Pair(context.Background(), nil, h.http.URL, "", "laptop")
	if err != nil || pairing.Name != "Home" || pairing.Token == "" {
		t.Fatalf("pair at home = %+v, %v", pairing, err)
	}
	byName := strings.Replace(h.http.URL, "127.0.0.1", "localhost", 1)
	if _, err := Pair(context.Background(), nil, byName, "", "laptop"); err == nil || !strings.Contains(err.Error(), "Away page") {
		t.Errorf("pair through a host name without a code = %v", err)
	}
}

func TestPairRejectsWrongCode(t *testing.T) {
	h := newHome(t)
	if _, err := Pair(context.Background(), nil, h.http.URL, "AAAA-AAAA", "laptop"); err == nil {
		t.Fatal("a wrong code paired")
	}
}

// TestRelayBrowse checks that the TVs browse the server through the
// relay, with links that lead back to the relay, under the relay's name.
func TestRelayBrowse(t *testing.T) {
	h := newHome(t)
	r := startRelay(t, h.pair(t), "", 0)
	resp, body := get(t, r.http.URL+"/device.xml", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Home (via laptop)") {
		t.Fatalf("device.xml = %s %s", resp.Status, body)
	}
	r.mu.Lock()
	uuid := r.state.UUID
	r.mu.Unlock()
	if !strings.Contains(string(body), uuid) || uuid == "11111111-2222-4333-8444-555555555555" {
		t.Errorf("device.xml does not carry the relay's own UUID %s:\n%s", uuid, body)
	}
	all := browse(t, r.http.URL, "1")
	relayHost := strings.TrimPrefix(r.http.URL, "http://")
	if !strings.Contains(all, relayHost+"/files/") || strings.Contains(all, strings.TrimPrefix(h.http.URL, "http://")) {
		t.Errorf("links do not lead to the relay %s:\n%s", relayHost, all)
	}
	// The admin actions stay out of reach.
	for _, path := range []string{"/ui/delete", "/ui/away", "/relay/state", "/ui/activity"} {
		if resp, _ := get(t, r.http.URL+path, nil); resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s through the relay: %s", path, resp.Status)
		}
	}
	// The server sees the TV's address as a viewer: no delete buttons.
	_, page := get(t, r.http.URL+"/ui", nil)
	if strings.Contains(string(page), `class="del"`) || !strings.Contains(string(page), "Show") {
		t.Errorf("the library through the relay offers admin actions or misses videos:\n%.400s", page)
	}
}

func TestRelayRefusesOtherNetworks(t *testing.T) {
	h := newHome(t)
	r, err := New(Config{Pairing: h.pair(t), Allow: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(r)
	defer server.Close()
	if resp, _ := get(t, server.URL+"/device.xml", nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a request from outside the network: %s", resp.Status)
	}
}

// TestRelayCache checks that a TV plays from the cache, that the relay's
// downloads do not count as watching, and that what the TV read does.
func TestRelayCache(t *testing.T) {
	h := newHome(t)
	dir := t.TempDir()
	r := startRelay(t, h.pair(t), dir, 1<<30)
	id, want := h.ids["Show.S01E01.mkv"], h.videos["Show.S01E01.mkv"]

	resp, body := get(t, r.http.URL+"/files/"+id, map[string]string{"Range": "bytes=1000-2999"})
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, want[1000:3000]) {
		t.Fatalf("range: %s, %d bytes, equal %v", resp.Status, len(body), bytes.Equal(body, want[1000:3000]))
	}
	if resp.Header.Get("contentFeatures.dlna.org") == "" || resp.Header.Get("Content-Type") != "video/x-matroska" {
		t.Errorf("DLNA headers missing: %v", resp.Header)
	}
	resp, body = get(t, r.http.URL+"/files/"+id, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, want) {
		t.Fatalf("whole file: %s, %d of %d bytes", resp.Status, len(body), len(want))
	}
	if n := h.plain.Load(); n != 0 {
		t.Errorf("%d downloads without the prefetch header", n)
	}
	if list := h.history.List(); len(list) != 0 {
		t.Fatalf("the relay's downloads counted as watching: %v", list)
	}
	r.report(context.Background(), make(chan error, 1))
	if list := h.history.List(); len(list) != 1 || filepath.Base(list[0].Path) != "Show.S01E01.mkv" {
		t.Fatalf("history after the relay's report = %v", list)
	}
	if !strings.Contains(r.out.String(), "playing Show") {
		t.Errorf("status lines = %q", r.out.String())
	}
	// The next episode follows once this one is complete.
	waitFor(t, "the next episode to download", func() bool {
		_, ready := r.cache.Stats()
		return ready == 2
	})
	// The cache describes videos by their original, without asking the
	// server to probe them.
	h.mu.Lock()
	media := slices.Clone(h.media)
	h.mu.Unlock()
	if len(media) == 0 {
		t.Error("the cache never described a video")
	}
	for _, query := range media {
		if !strings.Contains(query, "quality=original") {
			t.Errorf("the cache asked for /relay/media?%s, which the server may convert", query)
		}
	}

	// With the server gone, a fresh relay on the same cache still plays.
	r.stop()
	h.http.Close()
	again := startRelayOffline(t, r.cfg.Pairing, dir)
	resp, body = get(t, again.http.URL+"/files/"+id, map[string]string{"Range": "bytes=5000000-"})
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, want[5000000:]) {
		t.Fatalf("offline: %s, %d bytes", resp.Status, len(body))
	}
}

// startRelayOffline starts a relay whose server does not answer.
func startRelayOffline(t *testing.T, pairing Pairing, dir string) *testRelay {
	t.Helper()
	r, err := New(Config{Pairing: pairing, Allow: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}, CacheDir: dir, CacheSize: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.cache.Start(ctx)
	tr := &testRelay{Relay: r, http: httptest.NewServer(r), cancel: cancel, out: &syncBuffer{}}
	t.Cleanup(tr.stop)
	return tr
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestRelayEvents checks that the relay answers the TV's subscription and
// passes on the server's SystemUpdateID.
func TestRelayEvents(t *testing.T) {
	h := newHome(t)
	r := startRelay(t, h.pair(t), "", 0)
	events := make(chan string, 4)
	callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		events <- string(body)
	}))
	defer callback.Close()
	req, _ := http.NewRequest("SUBSCRIBE", r.http.URL+"/contentdirectory/events", nil)
	req.Header.Set("CALLBACK", "<"+callback.URL+"/>")
	req.Header.Set("NT", "upnp:event")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK || resp.Header.Get("SID") == "" {
		t.Fatalf("SUBSCRIBE: %v %v", resp, err)
	}
	_ = resp.Body.Close()
	first := <-events
	r.apply(serverState{Name: "Home (via laptop)", UUID: "new", UpdateID: r.updateID.Load() + 1})
	second := <-events
	if first == second || !strings.Contains(second, fmt.Sprintf("<SystemUpdateID>%d<", r.updateID.Load())) {
		t.Fatalf("events = %q, %q", first, second)
	}
}

// TestRelayPlayNext checks that Play on TV puts the video in the relay's
// ▶ Play next folder, the fallback for a TV that refuses the command.
func TestRelayPlayNext(t *testing.T) {
	h := newHome(t)
	r := startRelay(t, h.pair(t), t.TempDir(), 1<<30)
	id := h.ids["Show.S01E02.mkv"]
	r.prepare(context.Background(), id)
	waitFor(t, "the Play next folder", func() bool {
		return strings.Contains(browse(t, r.http.URL, "0"), "Play next")
	})
	if folder := browse(t, r.http.URL, "playnext"); !strings.Contains(folder, "id=&quot;"+id+"&quot;") {
		t.Fatalf("Play next = %s", folder)
	}
	media, err := remoteLibrary{r.up}.Media(context.Background(), id, r.http.URL, "")
	if err != nil || !strings.HasPrefix(media.URL, r.http.URL+"/files/") || media.Metadata == "" {
		t.Fatalf("Media = %+v, %v", media, err)
	}
	if _, err := (remoteLibrary{r.up}).Media(context.Background(), "nope", r.http.URL, ""); err == nil {
		t.Error("an unknown video has media")
	}
}

func TestRelayNotPaired(t *testing.T) {
	h := newHome(t)
	pairing := h.pair(t)
	pairing.Token = "forged"
	up := newUpstream(pairing, "laptop")
	if _, err := up.state(context.Background()); err != ErrNotPaired {
		t.Fatalf("forged token: %v", err)
	}
}

func TestSpeedProbe(t *testing.T) {
	h := newHome(t)
	up := newUpstream(h.pair(t), "laptop")
	speed, err := up.probe(context.Background())
	if err != nil || speed <= 0 || up.Speed() != speed {
		t.Fatalf("probe = %v, %v", speed, err)
	}
	header := http.Header{}
	up.sign(header)
	if header.Get(linkSpeedHeader) == "" || !strings.Contains(header.Get(tokenHeader), ":") || header.Get(nameHeader) != "laptop" {
		t.Fatalf("signed header = %v", header)
	}
}

func TestClientName(t *testing.T) {
	for agent, want := range map[string]string{
		"SEC_HHP_[TV] Samsung Q7 Series/1.0 DLNADOC/1.50": "Samsung TV",
		"Linux/3.10 UPnP/1.0 LGE_DLNA_SDK/1.6.0":          "LG TV",
		"VLC/3.0.20 LibVLC/3.0.20":                        "VLC",
		"":                                                "device",
	} {
		if got := clientName(agent); got != want {
			t.Errorf("clientName(%q) = %q, want %q", agent, got, want)
		}
	}
}

func TestParseContentRange(t *testing.T) {
	first, last, total, ok := parseContentRange("bytes 100-199/1000")
	if !ok || first != 100 || last != 199 || total != 1000 {
		t.Fatalf("got %d %d %d %v", first, last, total, ok)
	}
	for _, bad := range []string{"", "bytes */1000", "bytes 5-1/10", "bytes 0-10/10", "items 0-1/2"} {
		if _, _, _, ok := parseContentRange(bad); ok {
			t.Errorf("parseContentRange(%q) ok", bad)
		}
	}
}

var _ = url.QueryEscape

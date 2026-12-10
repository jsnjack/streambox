package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"streambox/internal/media"
)

// pairedServer returns a server with relays on and a paired relay's header.
func pairedServer(t *testing.T, cfg Config) (*Server, string) {
	t.Helper()
	cfg.RelaySecret = []byte("test secret")
	s := newTestServer(t, cfg)
	code, _ := s.pairCode()
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/relay/pair", strings.NewReader(`{"code":"`+strings.ToLower(code)+`","name":"Tablet"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("pair = %d %s", w.Code, w.Body.String())
	}
	var paired struct{ ID, Token string }
	if err := json.Unmarshal(w.Body.Bytes(), &paired); err != nil {
		t.Fatal(err)
	}
	return s, paired.ID + ":" + paired.Token
}

func relayRequest(method, target, body, relay string) *http.Request {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.Header.Set(relayTokenHeader, relay)
	r.Header.Set(relayNameHeader, "Tablet")
	r.Host = "192.168.0.23:8080"
	return r
}

func TestPairing(t *testing.T) {
	s, relay := pairedServer(t, Config{Name: "StreamBox", UUID: "server-uuid"})
	if _, ok := s.checkRelay(relay); !ok {
		t.Fatal("the paired token is refused")
	}
	if _, ok := s.checkRelay(relay + "x"); ok {
		t.Error("a wrong token is accepted")
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/relay/pair", strings.NewReader(`{"code":"WRONG-CODE"}`)))
	if w.Code != http.StatusForbidden {
		t.Errorf("wrong code = %d", w.Code)
	}

	// The relay gets its own name and UUID, which follow the server's.
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, relayRequest(http.MethodGet, "/device.xml", "", relay))
	if !strings.Contains(w.Body.String(), "<friendlyName>StreamBox (via Tablet)</friendlyName>") || strings.Contains(w.Body.String(), "server-uuid") {
		t.Errorf("relay device.xml = %s", w.Body.String())
	}
	var state relayState
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, relayRequest(http.MethodGet, "/relay/state", "", relay))
	if err := json.Unmarshal(w.Body.Bytes(), &state); err != nil || state.UUID == "" || !strings.Contains(w.Body.String(), state.UUID) {
		t.Fatalf("state = %s, %v", w.Body.String(), err)
	}
	s.UpdateIdentity("new-server-uuid", "StreamBox")
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, relayRequest(http.MethodGet, "/relay/state", "", relay))
	if strings.Contains(w.Body.String(), state.UUID) {
		t.Error("the relay's UUID did not change with the server's")
	}

	// Disconnecting revokes the token.
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/ui/away/disconnect?id="+strings.Split(relay, ":")[0], nil))
	if w.Code != http.StatusSeeOther {
		t.Fatalf("disconnect = %d", w.Code)
	}
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, relayRequest(http.MethodGet, "/relay/state", "", relay))
	if w.Code != http.StatusForbidden {
		t.Errorf("revoked relay state = %d", w.Code)
	}
}

// A device on an admin network pairs without a code, but only as the app
// or the relay: with the pairing header and the server's IP address.
func TestPairWithoutCode(t *testing.T) {
	s := newTestServer(t, Config{RelaySecret: []byte("test secret")})
	pair := func(change func(*http.Request)) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/relay/pair", strings.NewReader(`{"code":"","name":"Tablet"}`))
		r.Host = "192.168.0.10:8080"
		r.Header.Set(pairHeader, "1")
		change(r)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	w := pair(func(*http.Request) {})
	var paired struct{ ID, Token string }
	if err := json.Unmarshal(w.Body.Bytes(), &paired); w.Code != http.StatusOK || err != nil {
		t.Fatalf("pair at home = %d %s", w.Code, w.Body.String())
	}
	if _, ok := s.checkRelay(paired.ID + ":" + paired.Token); !ok {
		t.Error("the token from pairing at home is refused")
	}
	refused := map[string]func(*http.Request){
		"from a web page":      func(r *http.Request) { r.Header.Del(pairHeader) },
		"through a host name":  func(r *http.Request) { r.Host = "streambox.example:8080" },
		"from another network": func(r *http.Request) { r.RemoteAddr = "203.0.113.5:4000" },
		"through a forward":    func(r *http.Request) { r.Header.Set("X-Forwarded-For", "192.0.2.7") },
	}
	for name, change := range refused {
		if w := pair(change); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "Away page") {
			t.Errorf("pair without a code %s = %d %s", name, w.Code, w.Body.String())
		}
	}
}

func TestRelaysOffWithoutSecret(t *testing.T) {
	s := newTestServer(t, Config{})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/relay/pair", strings.NewReader(`{"code":"x"}`)))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("pair without secret = %d", w.Code)
	}
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ui/away", nil))
	if !strings.Contains(w.Body.String(), "relay_secret = &#34;") && !strings.Contains(w.Body.String(), `relay_secret = "`) {
		t.Errorf("Away page does not explain how to turn relays on: %s", w.Body.String())
	}
}

func TestAwayPage(t *testing.T) {
	s, relay := pairedServer(t, Config{})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, relayRequest(http.MethodPost, "/relay/hello", `{"network":"192.168.0.0/24","address":"192.168.0.23:8080","speed":9200000,"tvs":[{"address":"192.168.0.40","name":"[TV] Samsung"}]}`, relay))
	if w.Code != http.StatusOK {
		t.Fatalf("hello = %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ui/away", nil))
	page := w.Body.String()
	for _, want := range []string{"<svg", "/relay/pair?code=", "Tablet", "192.168.0.0/24", "9.2 Mbps", "[TV] Samsung", "Disconnect", "no code is needed", "streambox relay pair</code>"} {
		if !strings.Contains(page, want) {
			t.Errorf("Away page lacks %q", want)
		}
	}
	// Viewers, including everyone behind a relay, cannot open it.
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, relayRequest(http.MethodGet, "/ui/away", "", relay))
	if w.Code != http.StatusForbidden {
		t.Errorf("Away page through a relay = %d", w.Code)
	}
}

func TestRelayedRequestsTakeTheTVsAddress(t *testing.T) {
	s, relay := pairedServer(t, Config{})
	var seen string
	handler := s.relayClients(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { seen = remoteIP(r) }))
	for _, test := range []struct {
		name, token, want string
	}{
		{"paired relay", relay, "192.168.0.40"},
		{"unpaired forward", "", "192.0.2.1"},
		{"wrong token", relay + "0", "192.0.2.1"},
	} {
		r := httptest.NewRequest(http.MethodGet, "/ui", nil)
		r.Header.Set("X-Forwarded-For", "192.168.0.40")
		if test.token != "" {
			r.Header.Set(relayTokenHeader, test.token)
		}
		handler.ServeHTTP(httptest.NewRecorder(), r)
		if seen != test.want {
			t.Errorf("%s: remote = %s, want %s", test.name, seen, test.want)
		}
	}
}

func TestPrefetchIsNotWatching(t *testing.T) {
	library := testLibraryOf(t, 1000)
	item := library.AllItems()[0]
	history := &media.WatchHistory{}
	s, relay := pairedServer(t, Config{Library: library, History: history, Marks: &media.WatchMarks{}})
	r := relayRequest(http.MethodGet, "/files/"+item.ID, "", relay)
	r.Header.Set(prefetchHeader, "1")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Body.Len() != 1000 {
		t.Fatalf("prefetch = %d, %d bytes", w.Code, w.Body.Len())
	}
	if len(history.List()) != 0 || s.cfg.Marks.Marked(item.Path) {
		t.Fatal("a relay's read-ahead counted as watching")
	}
	// The relay then reports what the TV played: the start and the end.
	report := fmt.Sprintf(`{"events":[{"client":"192.168.0.40","id":%q,"offset":0,"length":600},{"client":"192.168.0.40","id":%q,"offset":900,"length":100}]}`, item.ID, item.ID)
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, relayRequest(http.MethodPost, "/relay/played", report, relay))
	if w.Code != http.StatusOK {
		t.Fatalf("played = %d %s", w.Code, w.Body.String())
	}
	if len(history.List()) != 1 || !s.cfg.Marks.Marked(item.Path) || !strings.Contains(w.Body.String(), item.ID) {
		t.Errorf("history = %d, watched = %v, reply %s", len(history.List()), s.cfg.Marks.Marked(item.Path), w.Body.String())
	}
}

func TestPlayNextFolder(t *testing.T) {
	library := testLibrary(t)
	item := library.AllItems()[0]
	s, relay := pairedServer(t, Config{Library: library})
	browse := func(relayed bool, object, flag string) string {
		body := `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>` +
			`<u:Browse xmlns:u="urn:schemas-upnp-org:service:ContentDirectory:1"><ObjectID>` + object +
			`</ObjectID><BrowseFlag>` + flag + `</BrowseFlag><StartingIndex>0</StartingIndex><RequestedCount>0</RequestedCount></u:Browse></s:Body></s:Envelope>`
		r := relayRequest(http.MethodPost, "/contentdirectory/control", body, relay)
		if !relayed {
			r = httptest.NewRequest(http.MethodPost, "/contentdirectory/control", strings.NewReader(body))
		}
		r.Header.Set("SOAPACTION", `"urn:schemas-upnp-org:service:ContentDirectory:1#Browse"`)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w.Body.String()
	}
	if strings.Contains(browse(true, "0", "BrowseDirectChildren"), "Play next") {
		t.Error("an empty Play next folder is shown")
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, relayRequest(http.MethodPost, "/relay/play-next?id="+item.ID, "", relay))
	if w.Code != http.StatusNoContent {
		t.Fatalf("play-next = %d", w.Code)
	}
	root := browse(true, "0", "BrowseDirectChildren")
	if !strings.Contains(root, "▶ Play next") || strings.Index(root, "Play next") > strings.Index(root, "&gt;All&lt;") {
		t.Errorf("root = %s", root)
	}
	if strings.Contains(browse(false, "0", "BrowseDirectChildren"), "Play next") {
		t.Error("the home network sees a relay's Play next folder")
	}
	folder := browse(true, playNextID, "BrowseDirectChildren")
	if !strings.Contains(folder, "http://192.168.0.23:8080/files/"+item.ID) {
		t.Errorf("Play next folder = %s", folder)
	}
	if !strings.Contains(browse(true, playNextID, "BrowseMetadata"), "childCount=&quot;1&quot;") {
		t.Error("Play next metadata lacks its child count")
	}
}

func TestRelayMediaAndSpeedTest(t *testing.T) {
	library := testLibrary(t)
	item := library.AllItems()[0]
	s, relay := pairedServer(t, Config{Library: library})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, relayRequest(http.MethodGet, "/relay/media?id="+item.ID+"&base=http://192.168.0.23:8080", "", relay))
	if !strings.Contains(w.Body.String(), `"url":"http://192.168.0.23:8080/files/`+item.ID+`"`) {
		t.Errorf("media = %s", w.Body.String())
	}
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, relayRequest(http.MethodGet, "/relay/media?id="+item.ID+"&base=http://x%22%3E:1", "", relay))
	if w.Code != http.StatusBadRequest {
		t.Errorf("bad base = %d", w.Code)
	}
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, relayRequest(http.MethodGet, "/relay/speedtest?bytes=100000", "", relay))
	if w.Code != http.StatusOK || w.Body.Len() != 100000 {
		t.Errorf("speed test = %d, %d bytes", w.Code, w.Body.Len())
	}
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/relay/speedtest?bytes=10", nil))
	if w.Code != http.StatusForbidden {
		t.Errorf("speed test without a relay = %d", w.Code)
	}
}

func TestLibraryJSON(t *testing.T) {
	library := testLibraryOf(t, 10)
	s := newTestServer(t, Config{Library: library})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ui/library.json", nil))
	if !strings.Contains(w.Body.String(), `"episode":"S01E02"`) || !strings.Contains(w.Body.String(), `"title":"Show S01E02"`) {
		t.Errorf("library = %s", w.Body.String())
	}
}

// The QR code's link opens a page whose button hands the server and code
// to the Android app.
func TestPairPageOpensTheApp(t *testing.T) {
	s := newTestServer(t, Config{RelaySecret: []byte("test secret")})
	r := httptest.NewRequest(http.MethodGet, "/relay/pair?code=ABCD-EFGH", nil)
	r.Host = "192.168.1.10:8080"
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	want := `href="streambox://pair?server=http%3A%2F%2F192.168.1.10%3A8080&amp;code=ABCD-EFGH"`
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) {
		t.Errorf("pair page = %d, want %s in\n%s", w.Code, want, w.Body.String())
	}
}

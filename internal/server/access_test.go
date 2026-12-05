package server

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"streambox/internal/media"
)

// arrivedOn makes a request look as if it arrived on the local address addr.
func arrivedOn(r *http.Request, addr string) *http.Request {
	tcp := net.TCPAddrFromAddrPort(netip.MustParseAddrPort(addr))
	return r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, tcp))
}

func TestRequestBase(t *testing.T) {
	s := newTestServer(t, Config{IP: "192.168.1.5", Port: 8080})
	for _, test := range []struct {
		name, host, local, want string
	}{
		{"host with port", "192.168.0.23:8080", "", "http://192.168.0.23:8080"},
		{"name", "nuc.local:8080", "", "http://nuc.local:8080"},
		{"no port takes the port the request arrived on", "192.168.0.23", "192.168.0.23:9000", "http://192.168.0.23:9000"},
		{"no port and no local address takes the configured port", "192.168.0.23", "", "http://192.168.0.23:8080"},
		{"IPv6", "[fe80::1]:8080", "", "http://[fe80::1]:8080"},
		{"markup falls back to the configured address", `x"><evil>:8080`, "", "http://192.168.1.5:8080"},
		{"bad port falls back", "192.168.0.23:80a", "", "http://192.168.1.5:8080"},
		{"empty falls back", "", "", "http://192.168.1.5:8080"},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.Host = test.host
			if test.local != "" {
				r = arrivedOn(r, test.local)
			}
			if got := s.requestBase(r); got != test.want {
				t.Errorf("requestBase = %q, want %q", got, test.want)
			}
		})
	}
}

func TestBrowseLinksFollowTheHost(t *testing.T) {
	library := testLibrary(t)
	s := newTestServer(t, Config{Library: library, IP: "192.168.1.5", Port: 8080})
	body := `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>` +
		`<u:Browse xmlns:u="urn:schemas-upnp-org:service:ContentDirectory:1"><ObjectID>` + library.AllItems()[0].ParentID +
		`</ObjectID><BrowseFlag>BrowseDirectChildren</BrowseFlag><StartingIndex>0</StartingIndex><RequestedCount>0</RequestedCount></u:Browse></s:Body></s:Envelope>`
	for host, want := range map[string]string{
		"192.168.1.5:8080":  "http://192.168.1.5:8080/files/",
		"192.168.0.23:8080": "http://192.168.0.23:8080/files/",
	} {
		r := httptest.NewRequest(http.MethodPost, "/contentdirectory/control", strings.NewReader(body))
		r.Host = host
		r.Header.Set("SOAPACTION", `"urn:schemas-upnp-org:service:ContentDirectory:1#Browse"`)
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, r)
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("Host %s: reply lacks %q: %s", host, want, w.Body.String())
		}
	}
}

func TestRelayed(t *testing.T) {
	for _, test := range []struct {
		name   string
		setup  func(*http.Request) *http.Request
		relays bool
	}{
		{"direct by address", func(r *http.Request) *http.Request {
			r.Host = "192.168.1.5:8080"
			return arrivedOn(r, "192.168.1.5:8080")
		}, false},
		{"direct by name", func(r *http.Request) *http.Request {
			r.Host = "nuc:8080"
			return arrivedOn(r, "192.168.1.5:8080")
		}, false},
		{"loopback", func(r *http.Request) *http.Request {
			r.Host = "127.0.0.1:8080"
			return arrivedOn(r, "127.0.0.1:8080")
		}, false},
		{"forwarded by a port forward", func(r *http.Request) *http.Request {
			r.Host = "192.168.0.23:8080"
			return arrivedOn(r, "10.8.0.1:8080")
		}, true},
		{"relay token", func(r *http.Request) *http.Request {
			r.Header.Set(relayTokenHeader, "secret")
			return r
		}, true},
		{"proxy header", func(r *http.Request) *http.Request {
			r.Header.Set("X-Forwarded-For", "192.168.0.40")
			return r
		}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := test.setup(httptest.NewRequest(http.MethodGet, "/ui", nil))
			if got := relayed(r); got != test.relays {
				t.Errorf("relayed = %v, want %v", got, test.relays)
			}
		})
	}
}

func TestAdminActions(t *testing.T) {
	for _, test := range []struct {
		name     string
		method   string
		networks string
		origin   string
		site     string
		relay    bool
		status   int
	}{
		{name: "admin rescans", method: http.MethodPost, networks: "192.0.2.0/24", status: http.StatusSeeOther},
		{name: "same-origin page", method: http.MethodPost, networks: "192.0.2.0/24", origin: "http://example.com", site: "same-origin", status: http.StatusSeeOther},
		{name: "GET is refused", method: http.MethodGet, networks: "192.0.2.0/24", status: http.StatusMethodNotAllowed},
		{name: "another site's page", method: http.MethodPost, networks: "192.0.2.0/24", origin: "http://evil.example", site: "cross-site", status: http.StatusForbidden},
		{name: "outside the admin networks", method: http.MethodPost, networks: "10.0.0.0/8", status: http.StatusForbidden},
		{name: "through a relay", method: http.MethodPost, networks: "192.0.2.0/24", relay: true, status: http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			rescans := 0
			s := newTestServer(t, Config{
				AdminNetworks: []netip.Prefix{netip.MustParsePrefix(test.networks)},
				OnFileDelete:  func() { rescans++ },
			})
			r := httptest.NewRequest(test.method, "/ui/refresh", nil)
			if test.origin != "" {
				r.Header.Set("Origin", test.origin)
			}
			if test.site != "" {
				r.Header.Set("Sec-Fetch-Site", test.site)
			}
			if test.relay {
				r.Header.Set("X-Forwarded-For", "192.168.0.40")
			}
			w := httptest.NewRecorder()
			s.mux.ServeHTTP(w, r)
			if w.Code != test.status {
				t.Fatalf("status = %d, want %d: %s", w.Code, test.status, w.Body.String())
			}
			if wantRescan := test.status == http.StatusSeeOther; (rescans == 1) != wantRescan {
				t.Errorf("rescans = %d", rescans)
			}
		})
	}
}

func TestViewerCannotDelete(t *testing.T) {
	library := testLibrary(t)
	item := library.AllItems()[0]
	s := newTestServer(t, Config{Library: library, AdminNetworks: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}})
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/ui/delete?id="+item.ID, nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d", w.Code)
	}
	if _, ok := library.Get(item.ID); !ok {
		t.Error("the file is gone")
	}
}

func TestLibraryPageByRole(t *testing.T) {
	library := testLibrary(t)
	for _, admin := range []bool{true, false} {
		network := "10.0.0.0/8"
		if admin {
			network = "192.0.2.0/24"
		}
		s := newTestServer(t, Config{Library: library, History: &media.WatchHistory{}, AdminNetworks: []netip.Prefix{netip.MustParsePrefix(network)}})
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ui", nil))
		page := w.Body.String()
		for _, control := range []string{`class="del"`, `href="/ui/activity"`, `action="/ui/restart"`, `action="/ui/regen-uuid"`, `action="/ui/refresh"`} {
			if strings.Contains(page, control) != admin {
				t.Errorf("admin=%v: page contains %s = %v", admin, control, !admin)
			}
		}
		if !strings.Contains(page, "/ui/watch?id=") || !strings.Contains(page, "?download=1") {
			t.Errorf("admin=%v: page lacks watch or download links", admin)
		}
		w = httptest.NewRecorder()
		s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ui/activity", nil))
		if (w.Code == http.StatusOK) != admin {
			t.Errorf("admin=%v: activity status = %d", admin, w.Code)
		}
	}
}

func TestLocalNetworksIncludeLoopback(t *testing.T) {
	networks := localNetworks()
	found := false
	for _, network := range networks {
		if network.Contains(netip.MustParseAddr("127.0.0.1")) {
			found = true
		}
	}
	if !found {
		t.Errorf("loopback missing from %v", networks)
	}
}

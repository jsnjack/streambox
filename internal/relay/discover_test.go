package relay

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Pairing at home finds the server by its description, and leaves out
// other media servers and relays, which answer the same search.
func TestDescribeServer(t *testing.T) {
	descriptions := map[string]string{
		"/server.xml": `<root><device><deviceType>urn:schemas-upnp-org:device:MediaServer:1</deviceType>` +
			`<friendlyName>Home</friendlyName><manufacturer>StreamBox</manufacturer></device></root>`,
		"/relay.xml": `<root><device><deviceType>urn:schemas-upnp-org:device:MediaServer:1</deviceType>` +
			`<friendlyName>Home (via laptop)</friendlyName><manufacturer>StreamBox</manufacturer></device></root>`,
		"/nas.xml": `<root><device><deviceType>urn:schemas-upnp-org:device:MediaServer:1</deviceType>` +
			`<friendlyName>NAS</friendlyName><manufacturer>Synology</manufacturer></device></root>`,
	}
	devices := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		description, ok := descriptions[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(description))
	}))
	defer devices.Close()
	ctx := context.Background()
	server, err := describeServer(ctx, devices.Client(), devices.URL+"/server.xml")
	if err != nil || server != (FoundServer{Name: "Home", URL: devices.URL}) {
		t.Errorf("server = %+v, %v", server, err)
	}
	for _, path := range []string{"/relay.xml", "/nas.xml"} {
		if _, err := describeServer(ctx, devices.Client(), devices.URL+path); !errors.Is(err, errNotServer) {
			t.Errorf("%s = %v, want errNotServer", path, err)
		}
	}
	if _, err := describeServer(ctx, devices.Client(), devices.URL+"/missing.xml"); err == nil {
		t.Error("a missing description is a server")
	}
}

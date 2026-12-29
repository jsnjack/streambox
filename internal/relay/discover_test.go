package relay

import (
	"context"
	"errors"
	"net"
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

func TestNetworkHosts(t *testing.T) {
	for _, test := range []struct {
		cidr        string
		count       int
		first, last string
	}{
		{"192.168.178.11/24", 253, "192.168.178.1", "192.168.178.254"},
		{"10.1.2.3/8", 253, "10.1.2.1", "10.1.2.254"},
		{"10.0.0.1/30", 1, "10.0.0.2", "10.0.0.2"},
		{"10.0.0.1/32", 0, "", ""},
		{"fe80::1/64", 0, "", ""},
	} {
		ip, network, err := net.ParseCIDR(test.cidr)
		if err != nil {
			t.Fatal(err)
		}
		hosts := networkHosts(&net.IPNet{IP: ip, Mask: network.Mask})
		if len(hosts) != test.count {
			t.Errorf("%s: %d hosts, want %d", test.cidr, len(hosts), test.count)
			continue
		}
		for _, host := range hosts {
			if host.IP.Equal(ip) {
				t.Errorf("%s: asks itself", test.cidr)
			}
		}
		if test.count > 0 && (hosts[0].IP.String() != test.first || hosts[len(hosts)-1].IP.String() != test.last) {
			t.Errorf("%s: %v to %v, want %s to %s", test.cidr, hosts[0].IP, hosts[len(hosts)-1].IP, test.first, test.last)
		}
	}
}

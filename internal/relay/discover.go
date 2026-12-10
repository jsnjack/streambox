package relay

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"streambox/internal/renderer"
	"streambox/internal/ssdp"
)

const mediaServerType = "urn:schemas-upnp-org:device:MediaServer:1"

// FoundServer is a streambox server that answered a search on this
// machine's networks.
type FoundServer struct {
	// Name is the server's name, such as StreamBox.
	Name string
	// URL is its address, such as http://192.168.1.10:8080.
	URL string
}

// errNotServer marks a device that is not a streambox server: another
// media server, or a relay, which shows a server but cannot pair.
var errNotServer = errors.New("not a streambox server")

// FindServers searches this machine's networks for streambox servers, so
// that pairing at home needs no address. Relays answer too, under the
// server's name with "(via …)", and are left out.
func FindServers(ctx context.Context, client *http.Client) ([]FoundServer, error) {
	locations, err := renderer.Search(ssdp.Interfaces(nil), mediaServerType)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Second}
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	byURL := make(map[string]FoundServer)
	for _, location := range locations {
		wg.Add(1)
		go func(location string) {
			defer wg.Done()
			server, err := describeServer(ctx, client, location)
			if err != nil {
				slog.Debug("relay: search for servers", "location", location, "err", err)
				return
			}
			mu.Lock()
			byURL[server.URL] = server
			mu.Unlock()
		}(location)
	}
	wg.Wait()
	found := make([]FoundServer, 0, len(byURL))
	for _, server := range byURL {
		found = append(found, server)
	}
	sort.Slice(found, func(i, j int) bool {
		if found[i].Name != found[j].Name {
			return found[i].Name < found[j].Name
		}
		return found[i].URL < found[j].URL
	})
	return found, nil
}

// describeServer reads the device description at location and returns
// the streambox server it describes, or errNotServer.
func describeServer(ctx context.Context, client *http.Client, location string) (FoundServer, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return FoundServer{}, err
	}
	response, err := client.Do(request)
	if err != nil {
		return FoundServer{}, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return FoundServer{}, fmt.Errorf("description answered %s", response.Status)
	}
	var root struct {
		Device struct {
			Type         string `xml:"deviceType"`
			Name         string `xml:"friendlyName"`
			Manufacturer string `xml:"manufacturer"`
		} `xml:"device"`
	}
	if err := xml.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&root); err != nil {
		return FoundServer{}, fmt.Errorf("decode description: %w", err)
	}
	device := root.Device
	if !strings.HasPrefix(device.Type, "urn:schemas-upnp-org:device:MediaServer:") || device.Manufacturer != "StreamBox" ||
		strings.Contains(device.Name, " (via ") {
		return FoundServer{}, errNotServer
	}
	parsed, err := url.Parse(location)
	if err != nil || parsed.Host == "" {
		return FoundServer{}, fmt.Errorf("location %q: %w", location, err)
	}
	return FoundServer{Name: device.Name, URL: parsed.Scheme + "://" + parsed.Host}, nil
}

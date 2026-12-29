// Package renderer finds TVs that accept playback commands (UPnP
// MediaRenderers) and drives them: load a video, play, pause, seek, stop,
// volume, and the position for a now-playing bar. LG and Samsung TVs are
// both MediaRenderers. The streambox server uses it at home; the relay uses
// it on the network it shares with.
package renderer

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/ipv4"
)

const (
	ssdpAddr          = "239.255.255.250:1900"
	mediaRendererType = "urn:schemas-upnp-org:device:MediaRenderer:1"
	avTransportType   = "urn:schemas-upnp-org:service:AVTransport:1"
	renderingType     = "urn:schemas-upnp-org:service:RenderingControl:1"
	connectionType    = "urn:schemas-upnp-org:service:ConnectionManager:1"
	descriptionLimit  = 256 << 10
	// searchWait is how long a search listens for answers. UPnP devices
	// answer within MX seconds of an M-SEARCH.
	searchWait = 2500 * time.Millisecond
	// staleAfter is how long a search result is reused before Devices
	// searches again.
	staleAfter = 30 * time.Second
	// forgetAfter drops a TV that has not answered for this long.
	forgetAfter = 10 * time.Minute
)

// Device is a TV that accepts playback commands.
type Device struct {
	ID           string `json:"id"` // the device's UDN, such as uuid:…
	Name         string `json:"name"`
	Manufacturer string `json:"manufacturer"`
	Model        string `json:"model"`
	// Control URLs, absolute.
	AVTransport      string `json:"-"`
	RenderingControl string `json:"-"`
	// connectionManager is the ConnectionManager control URL, or "".
	connectionManager string
	seen              time.Time
}

// Samsung reports whether the device is a Samsung TV, which needs the
// workarounds in Play.
func (d Device) Samsung() bool {
	return strings.Contains(strings.ToLower(d.Manufacturer), "samsung")
}

// Host returns the host of the device's control URL.
func (d Device) Host() string {
	parsed, err := url.Parse(d.AVTransport)
	if err != nil {
		return ""
	}
	return parsed.Hostname()
}

// Finder keeps the TVs found on the local networks.
type Finder struct {
	// Interfaces returns the interfaces to search on.
	Interfaces func() []*net.Interface
	// Search, when set, sends the M-SEARCH and returns the description
	// URLs of the devices that answer within wait. The server and the
	// relay send it from their SSDP socket on port 1900 (ssdp.Server.
	// Search): a firewall that lets SSDP in drops answers to the random
	// port the package's Search uses. When it fails, the Finder searches
	// from a random port.
	Search func(target string, wait time.Duration) ([]string, error)
	// Client fetches device descriptions; nil uses a 3-second timeout.
	Client *http.Client

	mu        sync.Mutex
	devices   map[string]Device
	searched  time.Time
	searching chan struct{} // closed when the running search ends
}

// Devices returns the known TVs sorted by name, searching first when the
// last search is older than staleAfter. With wait false it starts the
// search in the background and returns what is known now.
func (f *Finder) Devices(ctx context.Context, wait bool) []Device {
	f.mu.Lock()
	if time.Since(f.searched) > staleAfter && f.searching == nil {
		done := make(chan struct{})
		f.searching = done
		go func() {
			defer close(done)
			found, err := f.search(context.Background())
			f.mu.Lock()
			defer f.mu.Unlock()
			f.searching = nil
			if err != nil {
				slog.Warn("search for TVs", "err", err)
				return
			}
			f.searched = time.Now()
			if f.devices == nil {
				f.devices = make(map[string]Device)
			}
			for _, device := range found {
				f.devices[device.ID] = device
			}
			for id, device := range f.devices {
				if time.Since(device.seen) > forgetAfter {
					delete(f.devices, id)
				}
			}
		}()
	}
	running := f.searching
	f.mu.Unlock()
	if wait && running != nil {
		select {
		case <-running:
		case <-ctx.Done():
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	devices := make([]Device, 0, len(f.devices))
	for _, device := range f.devices {
		devices = append(devices, device)
	}
	sort.Slice(devices, func(i, j int) bool { return devices[i].Name < devices[j].Name })
	return devices
}

// Searching reports whether a search is running.
func (f *Finder) Searching() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.searching != nil
}

// Refresh makes the next Devices call search again.
func (f *Finder) Refresh() {
	f.mu.Lock()
	f.searched = time.Time{}
	f.mu.Unlock()
}

// Get returns a known TV by ID.
func (f *Finder) Get(id string) (Device, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	device, ok := f.devices[id]
	return device, ok
}

// Add records a TV, for tests and for TVs found another way.
func (f *Finder) Add(device Device) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.devices == nil {
		f.devices = make(map[string]Device)
	}
	device.seen = time.Now()
	f.devices[device.ID] = device
	f.searched = time.Now()
}

// search sends M-SEARCH for MediaRenderers on every interface and reads
// the descriptions of the devices that answer.
func (f *Finder) search(ctx context.Context) ([]Device, error) {
	locations, err := f.locations()
	if err != nil {
		return nil, err
	}
	client := f.Client
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Second}
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	var devices []Device
	for _, location := range locations {
		wg.Add(1)
		go func(location string) {
			defer wg.Done()
			device, err := Describe(ctx, client, location)
			if err != nil {
				slog.Debug("read TV description", "location", location, "err", err)
				return
			}
			if !playsVideo(ctx, client, device) {
				slog.Debug("leave out a renderer that plays no video", "name", device.Name, "location", location)
				return
			}
			mu.Lock()
			devices = append(devices, device)
			mu.Unlock()
		}(location)
	}
	wg.Wait()
	return devices, nil
}

// playsVideo reports whether a renderer lists a video format among those
// it plays (ConnectionManager GetProtocolInfo), so that speakers such as a
// Sonos stay out of the list of TVs. A renderer that does not answer, or
// lists nothing, counts as a TV.
func playsVideo(ctx context.Context, client *http.Client, device Device) bool {
	if device.connectionManager == "" {
		return true
	}
	answer, err := (&Controller{Client: client}).call(ctx, device.connectionManager, connectionType, "GetProtocolInfo", nil)
	if err != nil {
		slog.Debug("ask a renderer what it plays", "name", device.Name, "err", err)
		return true
	}
	sink := strings.ToLower(answer["Sink"])
	return sink == "" || strings.Contains(sink, ":video/")
}

// locations returns the description URLs of the MediaRenderers that answer
// a search.
func (f *Finder) locations() ([]string, error) {
	if f.Search != nil {
		locations, err := f.Search(mediaRendererType, searchWait)
		if err == nil {
			return locations, nil
		}
		slog.Debug("search for TVs from the SSDP port", "err", err)
	}
	var interfaces []*net.Interface
	if f.Interfaces != nil {
		interfaces = f.Interfaces()
	}
	return Search(interfaces, mediaRendererType)
}

// Search sends an SSDP M-SEARCH for target, such as
// urn:schemas-upnp-org:device:MediaServer:1, on each interface (or the
// default one when there are none), and returns the description URLs
// (LOCATION) of the devices that answer within searchWait. It also asks each
// of hosts directly: a device that the network's multicast does not reach
// still answers a direct question.
func Search(interfaces []*net.Interface, target string, hosts ...*net.UDPAddr) ([]string, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	if err != nil {
		return nil, fmt.Errorf("open search socket: %w", err)
	}
	defer func() { _ = conn.Close() }()
	packets := ipv4.NewPacketConn(conn)
	destination, err := net.ResolveUDPAddr("udp4", ssdpAddr)
	if err != nil {
		return nil, err
	}
	request := []byte("M-SEARCH * HTTP/1.1\r\nHOST: " + ssdpAddr + "\r\nMAN: \"ssdp:discover\"\r\nMX: 2\r\nST: " +
		target + "\r\nUSER-AGENT: Linux/1.0 UPnP/1.1 StreamBox/1.0\r\n\r\n")
	// Questions to addresses nobody has wait in the buffer until the kernel
	// gives up on them; a full one would hold up the rest.
	_ = conn.SetWriteBuffer(1 << 20)
	send := func() {
		defer func() {
			for _, host := range hosts {
				// Only a multicast search has an MX: it spreads out the answers.
				direct := "M-SEARCH * HTTP/1.1\r\nHOST: " + host.String() + "\r\nMAN: \"ssdp:discover\"\r\nST: " +
					target + "\r\nUSER-AGENT: Linux/1.0 UPnP/1.1 StreamBox/1.0\r\n\r\n"
				_ = conn.SetWriteDeadline(time.Now().Add(searchWait))
				if _, err := conn.WriteToUDP([]byte(direct), host); err != nil {
					slog.Debug("send direct SSDP search", "host", host, "err", err)
				}
			}
		}()
		if len(interfaces) == 0 {
			_, _ = conn.WriteToUDP(request, destination)
			return
		}
		for _, iface := range interfaces {
			if err := packets.SetMulticastInterface(iface); err != nil {
				continue
			}
			if _, err := conn.WriteToUDP(request, destination); err != nil {
				slog.Debug("send SSDP search", "iface", iface.Name, "err", err)
			}
		}
	}
	// UDP may drop a packet; ask twice.
	send()
	time.AfterFunc(300*time.Millisecond, send)

	seen := make(map[string]bool)
	var locations []string
	deadline := time.Now().Add(searchWait)
	buffer := make([]byte, 4096)
	for {
		if err := conn.SetReadDeadline(deadline); err != nil {
			return nil, err
		}
		n, _, err := conn.ReadFromUDP(buffer)
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				break
			}
			return nil, fmt.Errorf("read SSDP search answers: %w", err)
		}
		if location := header(string(buffer[:n]), "LOCATION"); strings.HasPrefix(location, "http://") && !seen[location] {
			seen[location] = true
			locations = append(locations, location)
		}
	}
	return locations, nil
}

// header returns an HTTP-style header from an SSDP message.
func header(message, key string) string {
	prefix := strings.ToUpper(key) + ":"
	for _, line := range strings.Split(message, "\r\n") {
		if strings.HasPrefix(strings.ToUpper(line), prefix) {
			return strings.TrimSpace(line[len(prefix):])
		}
	}
	return ""
}

type descriptionDevice struct {
	DeviceType   string `xml:"deviceType"`
	Name         string `xml:"friendlyName"`
	Manufacturer string `xml:"manufacturer"`
	Model        string `xml:"modelName"`
	ModelNumber  string `xml:"modelNumber"`
	UDN          string `xml:"UDN"`
	Services     []struct {
		Type       string `xml:"serviceType"`
		ControlURL string `xml:"controlURL"`
	} `xml:"serviceList>service"`
	Devices []descriptionDevice `xml:"deviceList>device"`
}

// Describe reads a device description and returns the MediaRenderer in it.
func Describe(ctx context.Context, client *http.Client, location string) (Device, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return Device{}, err
	}
	response, err := client.Do(request)
	if err != nil {
		return Device{}, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return Device{}, fmt.Errorf("description answered %s", response.Status)
	}
	var root struct {
		URLBase string            `xml:"URLBase"`
		Device  descriptionDevice `xml:"device"`
	}
	if err := xml.NewDecoder(io.LimitReader(response.Body, descriptionLimit)).Decode(&root); err != nil {
		return Device{}, fmt.Errorf("decode description: %w", err)
	}
	base, err := url.Parse(location)
	if err != nil {
		return Device{}, err
	}
	if root.URLBase != "" {
		if parsed, err := url.Parse(root.URLBase); err == nil {
			base = parsed
		}
	}
	var find func(descriptionDevice) (Device, bool)
	find = func(d descriptionDevice) (Device, bool) {
		if strings.HasPrefix(d.DeviceType, "urn:schemas-upnp-org:device:MediaRenderer:") {
			device := Device{ID: d.UDN, Name: d.Name, Manufacturer: d.Manufacturer, Model: strings.TrimSpace(d.Model + " " + d.ModelNumber), seen: time.Now()}
			for _, service := range d.Services {
				control, err := base.Parse(service.ControlURL)
				if err != nil {
					continue
				}
				switch {
				case strings.HasPrefix(service.Type, "urn:schemas-upnp-org:service:AVTransport:"):
					device.AVTransport = control.String()
				case strings.HasPrefix(service.Type, "urn:schemas-upnp-org:service:RenderingControl:"):
					device.RenderingControl = control.String()
				case strings.HasPrefix(service.Type, "urn:schemas-upnp-org:service:ConnectionManager:"):
					device.connectionManager = control.String()
				}
			}
			return device, device.AVTransport != "" && device.ID != ""
		}
		for _, child := range d.Devices {
			if device, ok := find(child); ok {
				return device, true
			}
		}
		return Device{}, false
	}
	device, ok := find(root.Device)
	if !ok {
		return Device{}, errors.New("no MediaRenderer with AVTransport in the description")
	}
	if device.Name == "" {
		device.Name = device.Model
	}
	return device, nil
}

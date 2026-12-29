// Package ssdp implements a minimal UPnP/SSDP discovery server.
package ssdp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/ipv4"

	"streambox/internal/loglevel"
)

const (
	ssdpIP   = "239.255.255.250"
	ssdpPort = 1900

	ssdpMaxAge = 1800
	// ssdpAlivePeriod is short on purpose. When auto-regen happens while the
	// TV is off, the byebye+alive multicast goes to no one. If the TV wakes
	// up before we re-announce, it sees a stale SSDP table (old UUID is gone,
	// new one not yet heard) and won't talk to us until the next alive. A
	// 10s cadence keeps that recovery window small without much LAN chatter.
	ssdpAlivePeriod = 10 * time.Second
	// ssdpRejoinPeriod is how often the multicast membership is renewed. A
	// switch or router with IGMP snooping stops passing the group on when no
	// report has come for about four minutes, and a firewall that drops
	// IGMP, as firewalld does, hides the router's queries for one.
	ssdpRejoinPeriod = 2 * time.Minute
)

type entry struct{ nt, usn string }

// ErrNotListening is what Search returns before Start has bound the SSDP
// port, for example when another program holds it.
var ErrNotListening = errors.New("ssdp: not listening on the SSDP port")

// Server handles SSDP multicast discovery for the media server device.
type Server struct {
	mu       sync.RWMutex
	uuid     string
	location string
	iface    *net.Interface // if set, restrict to this interface; otherwise use all physical
	aliveCh  chan struct{}
	conn     *net.UDPConn     // set once in Start; read by UpdateIdentity
	pc       *ipv4.PacketConn // set during Start
	// port is the port Start listens on and group where NOTIFY and
	// M-SEARCH go: 1900 and the SSDP multicast group, except in tests.
	port  int
	group *net.UDPAddr
	// sendMu keeps the multicast interface a sender chose until its
	// messages are out.
	sendMu sync.Mutex
	// searches receive the answers to Search's M-SEARCH requests.
	searchMu sync.Mutex
	searches map[chan string]struct{}
}

// New creates a new SSDP server. iface may be nil for auto-detection.
func New(uuid, location string, iface *net.Interface) *Server {
	return &Server{
		uuid: uuid, location: location, iface: iface, aliveCh: make(chan struct{}, 1),
		port: ssdpPort, group: &net.UDPAddr{IP: net.ParseIP(ssdpIP), Port: ssdpPort},
	}
}

// SendAlive triggers an immediate ssdp:alive NOTIFY burst.
func (s *Server) SendAlive() {
	select {
	case s.aliveCh <- struct{}{}:
	default: // already pending, no need to queue another
	}
}

// SendByebyeFor multicasts ssdp:byebye for an arbitrary UUID, independent of
// the server's current identity. Used to evict cached entries for previously-
// used UUIDs from clients whose SSDP caches outlive max-age.
func (s *Server) SendByebyeFor(uuid string) {
	s.mu.RLock()
	conn := s.conn
	location := s.location
	s.mu.RUnlock()
	if conn == nil {
		return
	}
	s.notifyAs(conn, false, uuid, location)
	slog.Debug("ssdp: byebye sent for old uuid", slog.String("uuid", uuid))
}

func buildEntries(uuid string) []entry {
	u := uuid
	return []entry{
		{"upnp:rootdevice", fmt.Sprintf("uuid:%s::upnp:rootdevice", u)},
		{fmt.Sprintf("uuid:%s", u), fmt.Sprintf("uuid:%s", u)},
		{"urn:schemas-upnp-org:device:MediaServer:1", fmt.Sprintf("uuid:%s::urn:schemas-upnp-org:device:MediaServer:1", u)},
		{"urn:schemas-upnp-org:service:ContentDirectory:1", fmt.Sprintf("uuid:%s::urn:schemas-upnp-org:service:ContentDirectory:1", u)},
		{"urn:schemas-upnp-org:service:ConnectionManager:1", fmt.Sprintf("uuid:%s::urn:schemas-upnp-org:service:ConnectionManager:1", u)},
	}
}

// Start listens for M-SEARCH requests and sends NOTIFY announcements until ctx is done.
func (s *Server) Start(ctx context.Context) error {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: s.port})
	if err != nil {
		return fmt.Errorf("listen udp4 :%d: %w", s.port, err)
	}
	defer func() {
		if cerr := conn.Close(); cerr != nil {
			slog.Log(ctx, loglevel.LevelTrace, "ssdp: close conn", "err", cerr)
		}
	}()
	slog.Debug("ssdp: listening",
		slog.Int("port", s.port),
		slog.String("location", s.location))

	pc := ipv4.NewPacketConn(conn)
	s.pc = pc
	s.mu.Lock()
	s.conn = conn
	s.mu.Unlock()
	if err := pc.SetMulticastTTL(4); err != nil {
		slog.Log(ctx, loglevel.LevelTrace, "ssdp: set multicast ttl", "err", err)
	}

	joined := make(map[int]bool)
	s.joinGroup(pc, joined)
	if len(joined) == 0 {
		slog.Warn("ssdp: failed to join multicast group on any interface — discovery will not work until one is up")
	}

	// Initial alive.
	go s.notify(conn, true)

	go func() {
		ticker := time.NewTicker(ssdpAlivePeriod)
		defer ticker.Stop()
		rejoin := time.NewTicker(ssdpRejoinPeriod)
		defer rejoin.Stop()
		for {
			select {
			case <-ctx.Done():
				s.notify(conn, false)
				return
			case <-rejoin.C:
				s.joinGroup(pc, joined)
			case <-s.aliveCh:
				s.notify(conn, true)
			case <-ticker.C:
				s.notify(conn, true)
			}
		}
	}()

	buf := make([]byte, 2048)
	for {
		if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			slog.Log(ctx, loglevel.LevelTrace, "ssdp: set read deadline", "err", err)
		}
		n, src, err := conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				continue
			}
			slog.Warn("ssdp read failed", slog.Any("err", err))
			continue
		}
		msg := string(buf[:n])
		if strings.HasPrefix(msg, "HTTP/") {
			s.deliver(msg)
			continue
		}
		go s.handle(conn, src, msg)
	}
}

// joinGroup joins the multicast group on every active interface, so that
// M-SEARCH requests arrive. joined holds the indexes of the interfaces
// joined so far: those leave first, because the kernel reports a membership
// to the network only when it is new. An interface that came up after the
// start is joined too.
func (s *Server) joinGroup(pc *ipv4.PacketConn, joined map[int]bool) {
	group := &net.UDPAddr{IP: net.ParseIP(ssdpIP)}
	for _, iface := range s.activeIfaces() {
		if joined[iface.Index] {
			if err := pc.LeaveGroup(iface, group); err != nil {
				slog.Debug("ssdp: LeaveGroup failed", slog.String("iface", iface.Name), slog.Any("err", err))
			}
			delete(joined, iface.Index)
		}
		if err := pc.JoinGroup(iface, group); err != nil {
			slog.Warn("ssdp: JoinGroup failed", slog.String("iface", iface.Name), slog.Any("err", err))
			continue
		}
		joined[iface.Index] = true
		slog.Debug("ssdp: joined multicast group", slog.String("iface", iface.Name))
	}
}

// Search sends an M-SEARCH for target, such as
// urn:schemas-upnp-org:device:MediaRenderer:1, from the server's own
// socket, and returns the description URLs (LOCATION) of the devices that
// answer within wait. Devices answer to the port a search comes from, so
// these answers come to the SSDP port, which a firewall that lets SSDP in
// allows. It drops answers to the random port of a separate socket.
func (s *Server) Search(target string, wait time.Duration) ([]string, error) {
	s.mu.RLock()
	conn := s.conn
	s.mu.RUnlock()
	if conn == nil {
		return nil, ErrNotListening
	}
	answers := make(chan string, 64)
	s.searchMu.Lock()
	if s.searches == nil {
		s.searches = make(map[chan string]struct{})
	}
	s.searches[answers] = struct{}{}
	s.searchMu.Unlock()
	defer func() {
		s.searchMu.Lock()
		delete(s.searches, answers)
		s.searchMu.Unlock()
	}()

	// Devices answer within MX seconds; leave time for the answer to arrive.
	mx := min(max(int((wait-500*time.Millisecond)/time.Second), 1), 5)
	request := []byte(fmt.Sprintf("M-SEARCH * HTTP/1.1\r\nHOST: %s:%d\r\nMAN: \"ssdp:discover\"\r\nMX: %d\r\nST: %s\r\n"+
		"USER-AGENT: Linux/1.0 UPnP/1.1 StreamBox/1.0\r\n\r\n", ssdpIP, ssdpPort, mx, target))
	send := func() {
		for _, iface := range s.activeIfaces() {
			s.sendMu.Lock()
			if s.pc != nil {
				_ = s.pc.SetMulticastInterface(iface)
			}
			if _, err := conn.WriteToUDP(request, s.group); err != nil {
				slog.Debug("ssdp: send search", slog.String("iface", iface.Name), slog.Any("err", err))
			}
			s.sendMu.Unlock()
		}
	}
	// UDP may drop a packet; ask twice.
	send()
	again := time.AfterFunc(300*time.Millisecond, send)
	defer again.Stop()

	timeout := time.NewTimer(wait)
	defer timeout.Stop()
	seen := make(map[string]bool)
	var locations []string
	for {
		select {
		case answer := <-answers:
			if !sameType(ssdpHeader(answer, "ST"), target) {
				continue
			}
			if location := ssdpHeader(answer, "LOCATION"); strings.HasPrefix(location, "http://") && !seen[location] {
				seen[location] = true
				locations = append(locations, location)
			}
		case <-timeout.C:
			return locations, nil
		}
	}
}

// deliver passes an answer to an M-SEARCH to every running Search.
func (s *Server) deliver(answer string) {
	s.searchMu.Lock()
	defer s.searchMu.Unlock()
	for answers := range s.searches {
		select {
		case answers <- answer:
		default: // the search has more answers than it can read; drop this one
		}
	}
}

// sameType reports whether an answer's ST matches the search target. A
// device may answer with its own version of the type, such as
// MediaRenderer:2 for a search for MediaRenderer:1.
func sameType(st, target string) bool {
	if target == "ssdp:all" || strings.EqualFold(st, target) {
		return true
	}
	if !strings.HasPrefix(target, "urn:") {
		return false
	}
	cut := func(t string) string {
		if i := strings.LastIndex(t, ":"); i >= 0 {
			return t[:i]
		}
		return t
	}
	return strings.EqualFold(cut(st), cut(target))
}

func (s *Server) handle(conn *net.UDPConn, src *net.UDPAddr, msg string) {
	if !strings.HasPrefix(msg, "M-SEARCH") {
		return
	}
	st := ssdpHeader(msg, "ST")
	slog.Debug("ssdp: M-SEARCH received",
		slog.String("src", src.String()),
		slog.String("st", st))
	if st == "" {
		return
	}

	s.mu.RLock()
	uuid, location := s.uuid, s.location
	s.mu.RUnlock()

	for _, e := range buildEntries(uuid) {
		if st != "ssdp:all" && st != e.nt {
			continue
		}
		resp := fmt.Sprintf(
			"HTTP/1.1 200 OK\r\n"+
				"CACHE-CONTROL: max-age=%d\r\n"+
				"EXT:\r\n"+
				"LOCATION: %s\r\n"+
				"SERVER: Linux/1.0 UPnP/1.0 StreamBox/1.0\r\n"+
				"ST: %s\r\n"+
				"USN: %s\r\n"+
				"\r\n",
			ssdpMaxAge, location, e.nt, e.usn,
		)
		if _, err := conn.WriteToUDP([]byte(resp), src); err != nil {
			slog.Warn("ssdp: response failed",
				slog.String("src", src.String()),
				slog.Any("err", err))
		} else {
			slog.Debug("ssdp: responded",
				slog.String("src", src.String()),
				slog.String("st", e.nt))
		}
	}
}

func (s *Server) notify(conn *net.UDPConn, alive bool) {
	s.mu.RLock()
	uuid, location := s.uuid, s.location
	s.mu.RUnlock()
	s.notifyAs(conn, alive, uuid, location)
}

func (s *Server) notifyAs(conn *net.UDPConn, alive bool, uuid, location string) {
	for _, iface := range s.activeIfaces() {
		s.sendMu.Lock()
		if s.pc != nil {
			if err := s.pc.SetMulticastInterface(iface); err != nil {
				slog.Log(context.Background(), loglevel.LevelTrace, "ssdp: set multicast interface", "iface", iface.Name, "err", err)
			}
		}
		s.notifyTo(conn, s.group, alive, uuid, location)
		s.sendMu.Unlock()
	}
}

func (s *Server) notifyTo(conn *net.UDPConn, dst *net.UDPAddr, alive bool, uuid, location string) {
	for _, e := range buildEntries(uuid) {
		var msg string
		if alive {
			msg = fmt.Sprintf(
				"NOTIFY * HTTP/1.1\r\n"+
					"HOST: %s:%d\r\n"+
					"CACHE-CONTROL: max-age=%d\r\n"+
					"LOCATION: %s\r\n"+
					"NT: %s\r\n"+
					"NTS: ssdp:alive\r\n"+
					"SERVER: Linux/1.0 UPnP/1.0 StreamBox/1.0\r\n"+
					"USN: %s\r\n"+
					"\r\n",
				ssdpIP, ssdpPort, ssdpMaxAge, location, e.nt, e.usn,
			)
		} else {
			msg = fmt.Sprintf(
				"NOTIFY * HTTP/1.1\r\n"+
					"HOST: %s:%d\r\n"+
					"NT: %s\r\n"+
					"NTS: ssdp:byebye\r\n"+
					"USN: %s\r\n"+
					"\r\n",
				ssdpIP, ssdpPort, e.nt, e.usn,
			)
		}
		if _, err := conn.WriteToUDP([]byte(msg), dst); err != nil {
			slog.Debug("ssdp: notify failed",
				slog.String("dst", dst.IP.String()),
				slog.Any("err", err))
		}
	}
}

// UpdateIdentity swaps the server's UUID and location in-place.
// It sends a byebye under the old identity, updates the fields, then sends
// an alive under the new identity so clients immediately see the new device.
func (s *Server) UpdateIdentity(uuid, location string) {
	s.mu.RLock()
	oldUUID, oldLocation := s.uuid, s.location
	conn := s.conn
	s.mu.RUnlock()

	if conn != nil {
		s.notifyAs(conn, false, oldUUID, oldLocation)
		time.Sleep(200 * time.Millisecond)
	}

	s.mu.Lock()
	s.uuid = uuid
	s.location = location
	s.mu.Unlock()

	if conn != nil {
		s.notifyAs(conn, true, uuid, location)
	}
}

// activeIfaces returns the interfaces to use for sending and joining.
// If a specific interface was configured, only that one is returned.
// Otherwise, all physical interfaces with IPv4 addresses are returned.
func (s *Server) activeIfaces() []*net.Interface {
	return Interfaces(s.iface)
}

// Interfaces returns the interfaces SSDP uses: only iface when it is not
// nil, otherwise every physical interface that is up, supports multicast
// and has an IPv4 address. Virtual interfaces (containers, VMs, tunnels)
// are left out.
func Interfaces(iface *net.Interface) []*net.Interface {
	if iface != nil {
		return []*net.Interface{iface}
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		slog.Log(context.Background(), loglevel.LevelTrace, "ssdp: list interfaces", "err", err)
	}
	var result []*net.Interface
	for i := range ifaces {
		iface := &ifaces[i]
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagMulticast == 0 {
			continue
		}
		if isVirtual(iface.Name) {
			continue
		}
		addrs, aerr := iface.Addrs()
		if aerr != nil {
			slog.Log(context.Background(), loglevel.LevelTrace, "ssdp: iface addrs", "iface", iface.Name, "err", aerr)
		}
		for _, addr := range addrs {
			if ipnet, ok := addr.(*net.IPNet); ok && ipnet.IP.To4() != nil {
				result = append(result, iface)
				break
			}
		}
	}
	return result
}

func isVirtual(name string) bool {
	for _, prefix := range []string{"veth", "virbr", "lxdbr", "docker", "br-", "tun", "tap"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func ssdpHeader(msg, key string) string {
	prefix := strings.ToUpper(key) + ":"
	for _, line := range strings.Split(msg, "\r\n") {
		if strings.HasPrefix(strings.ToUpper(line), prefix) {
			return strings.TrimSpace(line[len(prefix):])
		}
	}
	return ""
}

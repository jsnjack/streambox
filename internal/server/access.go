package server

import (
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Requests come from admins or viewers. Viewers browse, play, download and
// cast; only admins delete files, rescan, restart the service, regenerate
// the identity and see the Activity page. A request is an admin's when it
// comes from one of the admin networks and was not relayed: a relay (the
// tablet at another flat, or any port forward) makes everyone behind it a
// viewer, however the relay itself reaches this server.

// relayTokenHeader carries a paired relay's token. With it, the server
// trusts the relay's X-Forwarded-For and treats the request as relayed.
const relayTokenHeader = "X-StreamBox-Relay"

// localNetworksTTL is how long the list of this machine's networks is
// reused before it is read again, so a VPN that comes up later counts.
const localNetworksTTL = time.Minute

type accessControl struct {
	mu      sync.Mutex
	local   []netip.Prefix
	localAt time.Time
}

// adminNetworks returns the configured admin networks, or by default the
// loopback networks and the networks of this machine's interfaces: the
// home LAN, and a VPN that ends on this machine.
func (s *Server) adminNetworks() []netip.Prefix {
	if s.cfg.AdminNetworks != nil {
		return s.cfg.AdminNetworks
	}
	s.access.mu.Lock()
	defer s.access.mu.Unlock()
	if s.access.local == nil || time.Since(s.access.localAt) > localNetworksTTL {
		s.access.local = localNetworks()
		s.access.localAt = time.Now()
	}
	return s.access.local
}

// localNetworks returns the loopback networks and the network of every
// address on an interface that is up.
func localNetworks() []netip.Prefix {
	networks := []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}
	interfaces, err := net.Interfaces()
	if err != nil {
		slog.Warn("list network interfaces for admin networks", "err", err)
		return networks
	}
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			ip, ok := netip.AddrFromSlice(ipNet.IP)
			if !ok {
				continue
			}
			bits, _ := ipNet.Mask.Size()
			networks = append(networks, netip.PrefixFrom(ip.Unmap(), bits).Masked())
		}
	}
	return networks
}

// relayed reports whether a request came through a relay or a forward:
// it carries a relay token or forwarding headers, or its Host names an IP
// address other than the one this server received it on.
func relayed(r *http.Request) bool {
	if r.Header.Get(relayTokenHeader) != "" || r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("Forwarded") != "" {
		return true
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	hostIP, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil || hostIP.IsLoopback() {
		return false // a name, which the client resolved itself
	}
	local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return false
	}
	localIP, err := netip.ParseAddrPort(local.String())
	return err == nil && localIP.Addr().Unmap() != hostIP.Unmap()
}

// isAdmin reports whether a request may change the library or the service.
func (s *Server) isAdmin(r *http.Request) bool {
	if relayed(r) {
		return false
	}
	addr, err := netip.ParseAddr(remoteIP(r))
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, network := range s.adminNetworks() {
		if network.Contains(addr) {
			return true
		}
	}
	return false
}

// sameOrigin reports whether a browser request was made by a page of this
// server. Requests without the headers, from tools such as curl, pass.
func sameOrigin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
	default:
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	return err == nil && parsed.Host == r.Host
}

// adminAction checks that a request may perform an admin action: a POST
// from a page of this server, by an admin. Otherwise it answers with the
// reason and returns false.
func (s *Server) adminAction(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	if !sameOrigin(r) {
		http.Error(w, "This action must come from a StreamBox page.", http.StatusForbidden)
		return false
	}
	if !s.isAdmin(r) {
		http.Error(w, "Only devices on the home network can do this.", http.StatusForbidden)
		return false
	}
	return true
}

// requestBase returns the scheme and authority for absolute URLs in a
// reply: the Host the client used, so that links through a relay point
// back at the relay, or the configured address when Host is missing or
// malformed. A Host without a port gets the port the request arrived on.
func (s *Server) requestBase(r *http.Request) string {
	fallback := "http://" + net.JoinHostPort(s.cfg.IP, strconv.Itoa(s.cfg.Port))
	if r == nil || r.Host == "" {
		return fallback
	}
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		host, port = strings.Trim(r.Host, "[]"), ""
	}
	if !validHost(host) {
		return fallback
	}
	if port == "" {
		port = strconv.Itoa(s.cfg.Port)
		if local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
			if addr, err := netip.ParseAddrPort(local.String()); err == nil {
				port = strconv.Itoa(int(addr.Port()))
			}
		}
	}
	for _, c := range port {
		if c < '0' || c > '9' {
			return fallback
		}
	}
	return "http://" + net.JoinHostPort(host, port)
}

// validHost accepts an IP address or a DNS name, so a Host header cannot
// inject markup into DIDL-Lite.
func validHost(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	return strings.Trim(host, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-.") == ""
}

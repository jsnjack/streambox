package relay

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"streambox/internal/ssdp"
)

// Network is the network the relay shares the server with, such as the
// Wi-Fi at a friend's flat.
type Network struct {
	Interface *net.Interface
	// Addr is the relay's address there; TVs fetch from it.
	Addr netip.Addr
	// Prefix is the network, such as 192.168.0.0/24. The relay serves only
	// requests from it.
	Prefix netip.Prefix
}

// FindNetwork returns the network to share with: the interface called
// name, or else the physical interface that carries the default route,
// leaving out the one that leads to the server, which is the VPN.
func FindNetwork(name string, server netip.Addr) (Network, error) {
	if name != "" {
		iface, err := net.InterfaceByName(name)
		if err != nil {
			return Network{}, fmt.Errorf("interface %q: %w", name, err)
		}
		return networkOf(iface)
	}
	var candidates []Network
	for _, iface := range ssdp.Interfaces(nil) {
		if network, err := networkOf(iface); err == nil {
			candidates = append(candidates, network)
		}
	}
	if len(candidates) == 0 {
		return Network{}, errors.New("no Wi-Fi or wired network to share with: connect to the TV's network first")
	}
	towardServer, _ := routeAddr(server)
	defaultRoute, _ := routeAddr(netip.MustParseAddr("192.0.2.1"))
	var fallback *Network
	for i := range candidates {
		network := &candidates[i]
		// The interface that leads to the server is the VPN, unless the
		// server is on that very network.
		if network.Addr == towardServer && !network.Prefix.Contains(server) {
			continue
		}
		if network.Addr == defaultRoute {
			return *network, nil
		}
		if fallback == nil {
			fallback = network
		}
	}
	if fallback == nil {
		return Network{}, errors.New("the only network here leads to the home server: connect to the TV's network")
	}
	return *fallback, nil
}

// networkOf returns an interface's first IPv4 network. Point-to-point
// addresses (/32), as VPNs use, do not count.
func networkOf(iface *net.Interface) (Network, error) {
	addrs, err := iface.Addrs()
	if err != nil {
		return Network{}, err
	}
	for _, addr := range addrs {
		ipnet, ok := addr.(*net.IPNet)
		if !ok || ipnet.IP.To4() == nil || ipnet.IP.IsLoopback() {
			continue
		}
		ip, _ := netip.AddrFromSlice(ipnet.IP.To4())
		bits, _ := ipnet.Mask.Size()
		if bits >= 32 {
			continue
		}
		return Network{Interface: iface, Addr: ip, Prefix: netip.PrefixFrom(ip, bits).Masked()}, nil
	}
	return Network{}, fmt.Errorf("interface %s has no IPv4 network", iface.Name)
}

// routeAddr returns the local address the routing table uses to reach
// addr. Connecting a UDP socket sends nothing.
func routeAddr(addr netip.Addr) (netip.Addr, error) {
	if !addr.IsValid() {
		return netip.Addr{}, errors.New("no address")
	}
	conn, err := net.DialUDP("udp", nil, net.UDPAddrFromAddrPort(netip.AddrPortFrom(addr, 9)))
	if err != nil {
		return netip.Addr{}, err
	}
	defer func() { _ = conn.Close() }()
	return conn.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap(), nil
}

// serverAddr resolves the server's host to an address, for the checks.
func serverAddr(ctx context.Context, server string) netip.Addr {
	u, err := url.Parse(server)
	if err != nil {
		return netip.Addr{}
	}
	host := u.Hostname()
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap()
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
	if err != nil || len(addrs) == 0 {
		return netip.Addr{}
	}
	return addrs[0].Unmap()
}

// clientName guesses what kind of device sent a request from its
// User-Agent, until the TV search knows its real name.
func clientName(userAgent string) string {
	lower := strings.ToLower(userAgent)
	switch {
	case userAgent == "":
		return "device"
	case strings.Contains(lower, "samsung") || strings.Contains(userAgent, "SEC_HHP") || strings.Contains(lower, "tizen"):
		return "Samsung TV"
	case strings.Contains(userAgent, "LGE") || strings.Contains(lower, "webos"):
		return "LG TV"
	case strings.Contains(userAgent, "Android"):
		return "Android device"
	case strings.Contains(userAgent, "iPhone") || strings.Contains(userAgent, "iPad"):
		return "Apple device"
	case strings.Contains(userAgent, "Mozilla/"):
		return "browser"
	}
	name, _, _ := strings.Cut(userAgent, " ")
	name, _, _ = strings.Cut(name, "/")
	if runes := []rune(name); len(runes) > 24 {
		name = string(runes[:24])
	}
	return name
}

package ssdp

import (
	"context"
	"errors"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/ipv4"
)

const rendererType = "urn:schemas-upnp-org:device:MediaRenderer:1"

// startTestServer starts a Server on a random loopback port that sends its
// NOTIFY and M-SEARCH messages to group instead of the multicast group.
func startTestServer(t *testing.T, group *net.UDPAddr) *Server {
	t.Helper()
	loopback, err := net.InterfaceByName("lo")
	if err != nil {
		t.Skip("no loopback interface:", err)
	}
	s := New("uuid-1", "http://127.0.0.1:8080/device.xml", loopback)
	s.port, s.group = 0, group
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := s.Start(ctx); err != nil {
			t.Errorf("Start: %v", err)
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	deadline := time.Now().Add(3 * time.Second)
	for s.listening() == nil {
		if time.Now().After(deadline) {
			t.Fatal("the server did not start listening")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return s
}

func (s *Server) listening() *net.UDPAddr {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.conn == nil {
		return nil
	}
	return s.conn.LocalAddr().(*net.UDPAddr)
}

// TestSearchAnswersComeToTheSSDPPort checks that the M-SEARCH leaves from
// the port the server listens on, so that the answers arrive where a
// firewall lets SSDP in, and that Search collects them.
func TestSearchAnswersComeToTheSSDPPort(t *testing.T) {
	device, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = device.Close() }()
	s := startTestServer(t, device.LocalAddr().(*net.UDPAddr))

	sources := make(chan *net.UDPAddr, 8)
	go func() {
		buffer := make([]byte, 2048)
		for {
			n, source, err := device.ReadFromUDP(buffer)
			if err != nil {
				return
			}
			message := string(buffer[:n])
			if !strings.HasPrefix(message, "M-SEARCH") {
				continue // the server's NOTIFY announcements
			}
			sources <- source
			for _, answer := range []string{
				"ST: " + rendererType + "\r\nLOCATION: http://127.0.0.1:9/tv.xml",
				"ST: urn:schemas-upnp-org:device:MediaRenderer:2\r\nLOCATION: http://127.0.0.1:9/tv2.xml",
				"ST: urn:schemas-upnp-org:device:MediaServer:1\r\nLOCATION: http://127.0.0.1:9/server.xml",
			} {
				_, _ = device.WriteToUDP([]byte("HTTP/1.1 200 OK\r\nCACHE-CONTROL: max-age=1800\r\n"+answer+"\r\n\r\n"), source)
			}
		}
	}()

	locations, err := s.Search(rendererType, 700*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"http://127.0.0.1:9/tv.xml", "http://127.0.0.1:9/tv2.xml"}
	if !reflect.DeepEqual(locations, want) {
		t.Errorf("locations = %v, want %v", locations, want)
	}
	select {
	case source := <-sources:
		if port := s.listening().Port; source.Port != port {
			t.Errorf("M-SEARCH came from port %d, want the listening port %d", source.Port, port)
		}
	default:
		t.Fatal("the device received no M-SEARCH")
	}
}

func TestSearchBeforeStart(t *testing.T) {
	s := New("uuid-1", "http://127.0.0.1:8080/device.xml", nil)
	if _, err := s.Search(rendererType, time.Millisecond); !errors.Is(err, ErrNotListening) {
		t.Errorf("err = %v, want ErrNotListening", err)
	}
}

func TestSameType(t *testing.T) {
	for _, test := range []struct {
		st, target string
		want       bool
	}{
		{rendererType, rendererType, true},
		{"urn:schemas-upnp-org:device:MediaRenderer:2", rendererType, true},
		{"urn:schemas-upnp-org:device:MediaServer:1", rendererType, false},
		{"upnp:rootdevice", "ssdp:all", true},
		{"upnp:rootdevice", rendererType, false},
		{"uuid:a", "uuid:b", false},
	} {
		if got := sameType(test.st, test.target); got != test.want {
			t.Errorf("sameType(%q, %q) = %v, want %v", test.st, test.target, got, test.want)
		}
	}
}

// The membership is renewed while the server runs; joining again without
// leaving first fails, so a second round shows that it left.
func TestJoinGroupAgain(t *testing.T) {
	loopback, err := net.InterfaceByName("lo")
	if err != nil {
		t.Skip("no loopback interface:", err)
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	packets := ipv4.NewPacketConn(conn)
	s := New("uuid-1", "http://127.0.0.1:8080/device.xml", loopback)
	joined := make(map[int]bool)
	for round := 1; round <= 2; round++ {
		s.joinGroup(packets, joined)
		if !joined[loopback.Index] {
			t.Fatalf("round %d: not joined", round)
		}
	}
	if err := packets.JoinGroup(loopback, &net.UDPAddr{IP: net.ParseIP(ssdpIP)}); err == nil {
		t.Error("the socket was not a member after the second round")
	}
}

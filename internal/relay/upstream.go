package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	tokenHeader     = "X-StreamBox-Relay"
	nameHeader      = "X-StreamBox-Relay-Name"
	prefetchHeader  = "X-StreamBox-Prefetch"
	linkSpeedHeader = "X-StreamBox-Link-Speed"
	apiTimeout      = 15 * time.Second
)

// upstream talks to the home server as a paired relay.
type upstream struct {
	server    string // http://10.8.0.1:8080
	pairing   Pairing
	name      string // this relay's name
	transport *http.Transport
	api       *http.Client // short requests

	speed   atomic.Uint64 // float64 bits: download speed from the server, bits/s
	latency atomic.Uint64 // float64 bits: milliseconds

	mu     sync.Mutex
	lastOK time.Time
	failed time.Time // since when requests fail; zero while they work
}

func newUpstream(pairing Pairing, name string) *upstream {
	transport := &http.Transport{
		Proxy:                 nil, // the server is on the VPN, never behind a proxy
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
		// Video goes through as it is; compressing it costs CPU for nothing.
		DisableCompression: true,
	}
	return &upstream{
		server:    strings.TrimRight(pairing.Server, "/"),
		pairing:   pairing,
		name:      name,
		transport: transport,
		api:       &http.Client{Transport: transport, Timeout: apiTimeout},
	}
}

// sign adds the relay's token, name and measured speed to a request to the
// server.
func (u *upstream) sign(header http.Header) {
	header.Set(tokenHeader, u.pairing.ID+":"+u.pairing.Token)
	header.Set(nameHeader, u.name)
	if speed := u.Speed(); speed > 0 {
		header.Set(linkSpeedHeader, strconv.FormatInt(int64(speed), 10))
	}
}

// Speed is the measured download speed from the server in bits per
// second, 0 until measured.
func (u *upstream) Speed() float64 { return math.Float64frombits(u.speed.Load()) }

// Latency is the last measured round trip to the server in milliseconds.
func (u *upstream) Latency() float64 { return math.Float64frombits(u.latency.Load()) }

func (u *upstream) setSpeed(bits float64) { u.speed.Store(math.Float64bits(bits)) }

func (u *upstream) setLatency(ms float64) { u.latency.Store(math.Float64bits(ms)) }

// noteResult records whether the server answered, for the status lines.
func (u *upstream) noteResult(err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if err == nil {
		u.lastOK, u.failed = time.Now(), time.Time{}
	} else if u.failed.IsZero() {
		u.failed = time.Now()
	}
}

// down returns since when the server has not answered, or zero.
func (u *upstream) down() time.Time {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.failed
}

func (u *upstream) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, u.server+path, body)
	if err != nil {
		return nil, err
	}
	u.sign(req.Header)
	return req, nil
}

// do sends a request; a 403 becomes ErrNotPaired.
func (u *upstream) do(client *http.Client, req *http.Request) (*http.Response, error) {
	resp, err := client.Do(req)
	u.noteResult(err)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusForbidden {
		_ = resp.Body.Close()
		return nil, ErrNotPaired
	}
	return resp, nil
}

// call sends a short API request and decodes its JSON answer into out,
// when out is not nil.
func (u *upstream) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := u.newRequest(ctx, method, path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := u.do(u.api, req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return errNotFound
	}
	if resp.StatusCode/100 != 2 {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(message)))
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

// serverState is what /relay/state and /relay/hello answer: the identity
// this relay announces for the server.
type serverState struct {
	Name     string `json:"name"`
	UUID     string `json:"uuid"`
	UpdateID int64  `json:"updateID"`
}

// state asks the server for its identity and measures the round trip.
func (u *upstream) state(ctx context.Context) (serverState, error) {
	var state serverState
	started := time.Now()
	err := u.call(ctx, http.MethodGet, "/relay/state", nil, &state)
	if err == nil {
		u.setLatency(float64(time.Since(started).Microseconds()) / 1000)
	}
	return state, err
}

// probe measures the download speed with up to two requests to
// /relay/speedtest: a small one, then one sized to take about two seconds.
func (u *upstream) probe(ctx context.Context) (float64, error) {
	size := int64(1 << 20)
	var speed float64
	for round := 0; round < 2; round++ {
		measured, err := u.download(ctx, size)
		if err != nil {
			return 0, err
		}
		speed = measured
		next := int64(speed / 8 * 2)
		if next <= size*2 {
			break
		}
		size = min(next, 32<<20)
	}
	u.setSpeed(speed)
	return speed, nil
}

func (u *upstream) download(ctx context.Context, size int64) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := u.newRequest(ctx, http.MethodGet, "/relay/speedtest?bytes="+strconv.FormatInt(size, 10), nil)
	if err != nil {
		return 0, err
	}
	resp, err := u.do(&http.Client{Transport: u.transport}, req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("speed test: %s", resp.Status)
	}
	// Time from the first byte, so the round trip does not count.
	first := make([]byte, 1)
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		return 0, err
	}
	started := time.Now()
	n, err := io.Copy(io.Discard, resp.Body)
	if err != nil {
		return 0, err
	}
	elapsed := time.Since(started).Seconds()
	if elapsed <= 0 {
		elapsed = 0.001
	}
	return float64(n) * 8 / elapsed, nil
}

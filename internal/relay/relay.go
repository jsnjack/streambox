package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"streambox/internal/gena"
	"streambox/internal/renderer"
	"streambox/internal/ssdp"
)

const (
	stateEvery   = 5 * time.Second
	helloEvery   = 30 * time.Second
	reportEvery  = 10 * time.Second
	probeEvery   = 15 * time.Minute
	clientForget = 30 * time.Minute
	// DefaultCacheSize is how much video the cache keeps by default.
	DefaultCacheSize = 16 << 30
)

// Config configures a relay.
type Config struct {
	Pairing Pairing
	// Name is how the TVs see this relay: "<server> (via <Name>)".
	Name    string
	Version string
	// Port is the HTTP port the TVs use; 8080 when 0.
	Port int
	// Interface names the network to share with; "" picks one.
	Interface string
	// Allow lists the networks served; nil serves the shared network and
	// this machine.
	Allow []netip.Prefix
	// CacheDir holds the read-ahead cache; "" sends videos straight
	// through instead.
	CacheDir  string
	CacheSize int64
	// Out receives the status lines a person reads; nil discards them.
	Out io.Writer
}

// Relay shows the server to the TVs on one network.
type Relay struct {
	cfg      Config
	up       *upstream
	cache    *Cache
	network  Network
	finder   *renderer.Finder
	tv       *renderer.API
	proxy    *httputil.ReverseProxy
	subs     gena.Subscriptions
	announce *ssdp.Server

	updateID atomic.Int64
	// helloNow makes the relay report to the server at once, such as when
	// a TV arrives.
	helloNow chan struct{}

	mu       sync.Mutex
	state    serverState
	location string
	clients  map[string]*client
	outMu    sync.Mutex
}

// client is a device on the shared network that used the relay.
type client struct {
	name    string
	seen    time.Time
	playing string
}

// New prepares a relay. Run starts it.
func New(cfg Config) (*Relay, error) {
	if cfg.Port == 0 {
		cfg.Port = 8080
	}
	if cfg.Name == "" {
		cfg.Name = "relay"
	}
	if cfg.Out == nil {
		cfg.Out = io.Discard
	}
	if cfg.CacheSize <= 0 {
		cfg.CacheSize = DefaultCacheSize
	}
	r := &Relay{cfg: cfg, up: newUpstream(cfg.Pairing, cfg.Name), clients: make(map[string]*client), helloNow: make(chan struct{}, 1)}
	target, err := url.Parse(r.up.server)
	if err != nil || target.Host == "" {
		return nil, fmt.Errorf("the pairing has a bad server address %q", cfg.Pairing.Server)
	}
	r.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			// The server builds its links from Host, so they lead back here.
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
			pr.Out.Header.Del(prefetchHeader)
			pr.Out.Header.Del(linkSpeedHeader)
			r.up.sign(pr.Out.Header)
		},
		Transport:     r.up.transport,
		FlushInterval: -1,
		ModifyResponse: func(*http.Response) error {
			r.up.noteResult(nil)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			if req.Context().Err() == nil {
				r.up.noteResult(err)
				slog.Debug("relay: forward", "path", req.URL.Path, "err", err)
			}
			http.Error(w, "The home server does not answer. Is the VPN on the relay connected?", http.StatusBadGateway)
		},
	}
	r.finder = &renderer.Finder{
		Interfaces: func() []*net.Interface {
			if r.network.Interface == nil {
				return nil
			}
			return []*net.Interface{r.network.Interface}
		},
		// From the announcing socket, so that a firewall on this machine
		// that lets SSDP in lets the TVs' answers in too.
		Search: func(target string, wait time.Duration) ([]string, error) {
			if r.announce == nil {
				return nil, ssdp.ErrNotListening
			}
			return r.announce.Search(target, wait)
		},
	}
	r.tv = &renderer.API{Finder: r.finder, Library: remoteLibrary{r.up}, Port: cfg.Port, Prepare: r.prepare, Hold: r.hold}
	if cfg.CacheDir != "" {
		cache, err := newCache(cfg.CacheDir, cfg.CacheSize, r.up)
		if err != nil {
			return nil, fmt.Errorf("open the cache in %s: %w", cfg.CacheDir, err)
		}
		cache.onPlay = r.notePlaying
		r.cache = cache
	}
	return r, nil
}

// Run shares the server until ctx is done. It returns ErrNotPaired when
// the server refuses the relay.
func (r *Relay) Run(ctx context.Context) error {
	server := serverAddr(ctx, r.up.server)
	network, err := FindNetwork(r.cfg.Interface, server)
	if err != nil {
		return err
	}
	r.network = network

	state, err := r.reachServer(ctx)
	if err != nil {
		return err
	}
	speed, probeErr := r.up.probe(ctx)
	if probeErr != nil {
		slog.Debug("relay: speed test", "err", probeErr)
	}
	r.line("✓", "Home server", fmt.Sprintf("%-26s %s", r.up.server, linkSummary(r.up.Latency(), speed)))
	where := fmt.Sprintf("%s %s/%d", network.Interface.Name, network.Addr, network.Prefix.Bits())
	if network.Prefix.Contains(server) {
		r.line("!", "This network", fmt.Sprintf("%-26s the home server is on this network: TVs here can use it directly", where))
	} else {
		r.line("✓", "This network", fmt.Sprintf("%-26s no address clash with home", where))
	}

	listener, err := net.Listen("tcp", ":"+strconv.Itoa(r.cfg.Port))
	if err != nil {
		return fmt.Errorf("listen on port %d: %w (another program may use it: choose another with --port)", r.cfg.Port, err)
	}
	address := net.JoinHostPort(network.Addr.String(), strconv.Itoa(r.cfg.Port))
	r.mu.Lock()
	r.state, r.location = state, "http://"+address+"/device.xml"
	r.mu.Unlock()
	r.updateID.Store(state.UpdateID)

	work, stop := context.WithCancel(context.Background())
	defer stop()
	if r.cache != nil {
		r.cache.Start(work)
	}
	r.announce = ssdp.New(state.UUID, r.location, network.Interface)
	announced := make(chan struct{})
	go func() {
		defer close(announced)
		if err := r.announce.Start(work); err != nil && work.Err() == nil {
			r.line("✗", "Announcing", fmt.Sprintf("%v: TVs will not list it, but their browser can open http://%s", err, address))
		}
	}()
	httpServer := &http.Server{Handler: r, ReadHeaderTimeout: 15 * time.Second, IdleTimeout: 2 * time.Minute}
	served := make(chan error, 1)
	go func() { served <- httpServer.Serve(listener) }()

	r.line("✓", "Sharing", fmt.Sprintf("%q with %s, read-only", state.Name, network.Prefix))
	r.line(" ", "TV browser", "http://"+address)

	failed := make(chan error, 1)
	go r.loop(work, stateEvery, false, func() { r.followState(work, failed) })
	go r.helloLoop(work)
	go r.loop(work, reportEvery, false, func() { r.report(work, failed) })
	go r.loop(work, probeEvery, false, func() { r.probeIfIdle(work) })

	select {
	case <-ctx.Done():
		err = nil
	case err = <-served:
	case err = <-failed:
	}
	// Tell the TVs the server is gone before the announcer stops.
	r.mu.Lock()
	uuid := r.state.UUID
	r.mu.Unlock()
	r.announce.SendByebyeFor(uuid)
	shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdown)
	stop()
	// What the TVs read since the last report still counts as watching.
	final, cancelFinal := context.WithTimeout(context.Background(), 3*time.Second)
	r.report(final, make(chan error, 1))
	cancelFinal()
	if r.cache != nil {
		r.cache.Close()
	}
	<-announced
	r.say("stopped sharing")
	return err
}

// loop runs fn every interval until ctx is done, first at once when now
// is set.
func (r *Relay) loop(ctx context.Context, every time.Duration, now bool, fn func()) {
	if now {
		fn()
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			fn()
		}
	}
}

// helloLoop reports to the server every helloEvery, and at once when
// something the Away page shows changes.
func (r *Relay) helloLoop(ctx context.Context) {
	ticker := time.NewTicker(helloEvery)
	defer ticker.Stop()
	for {
		r.hello(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-r.helloNow:
		}
	}
}

func (r *Relay) sayHello() {
	select {
	case r.helloNow <- struct{}{}:
	default:
	}
}

// reachServer waits until the server answers.
func (r *Relay) reachServer(ctx context.Context) (serverState, error) {
	told := false
	for {
		state, err := r.up.state(ctx)
		if err == nil {
			return state, nil
		}
		if errors.Is(err, ErrNotPaired) {
			return serverState{}, err
		}
		if !told {
			r.line("✗", "Home server", fmt.Sprintf("%s does not answer (%v). Waiting: is the VPN connected?", r.up.server, err))
			told = true
		}
		select {
		case <-ctx.Done():
			return serverState{}, ctx.Err()
		case <-time.After(stateEvery):
		}
	}
}

// followState follows the server's identity: a new UUID is announced
// with byebye for the old one, and a new SystemUpdateID goes to the TVs
// that subscribed.
func (r *Relay) followState(ctx context.Context, failed chan<- error) {
	wasDown := r.up.down()
	state, err := r.up.state(ctx)
	if errors.Is(err, ErrNotPaired) {
		r.say("the server disconnected this relay: pair it again from its Away page")
		select {
		case failed <- err:
		default:
		}
		return
	}
	if err != nil {
		if wasDown.IsZero() && ctx.Err() == nil {
			r.say("home server unreachable: videos already on this device still play")
		}
		return
	}
	if !wasDown.IsZero() {
		r.say("home server back after " + time.Since(wasDown).Round(time.Second).String())
	}
	r.apply(state)
}

func (r *Relay) apply(state serverState) {
	r.mu.Lock()
	old, location := r.state, r.location
	r.state = state
	r.mu.Unlock()
	if old.UUID != "" && old.UUID != state.UUID && r.announce != nil {
		slog.Info("relay: server identity changed", "uuid", state.UUID)
		go r.announce.UpdateIdentity(state.UUID, location)
	}
	if r.updateID.Swap(state.UpdateID) != state.UpdateID {
		go r.subs.Notify(state.UpdateID)
	}
}

// helloStatus is what the relay tells the server for its Away page.
type helloStatus struct {
	Version string    `json:"version"`
	Network string    `json:"network"`
	Address string    `json:"address"`
	Speed   float64   `json:"speed"`
	Latency float64   `json:"latency"`
	Cached  int64     `json:"cached"`
	Ready   int       `json:"ready"`
	TVs     []helloTV `json:"tvs"`
}

type helloTV struct {
	Address string `json:"address"`
	Name    string `json:"name"`
	Playing string `json:"playing,omitempty"`
}

func (r *Relay) hello(ctx context.Context) {
	status := helloStatus{
		Version: r.cfg.Version,
		Network: r.network.Prefix.String(),
		Address: net.JoinHostPort(r.network.Addr.String(), strconv.Itoa(r.cfg.Port)),
		Speed:   r.up.Speed(), Latency: r.up.Latency(),
		TVs: r.clientList(),
	}
	if r.cache != nil {
		status.Cached, status.Ready = r.cache.Stats()
	}
	var state serverState
	if err := r.up.call(ctx, http.MethodPost, "/relay/hello", status, &state); err != nil {
		slog.Debug("relay: hello", "err", err)
		return
	}
	r.apply(state)
}

// report sends what the TVs read from the cache to the server, for its
// watch history and watched marks.
func (r *Relay) report(ctx context.Context, failed chan<- error) {
	if r.cache == nil {
		return
	}
	events := r.cache.takePlayed()
	if len(events) == 0 {
		return
	}
	var answer struct {
		Finished []string `json:"finished"`
	}
	err := r.up.call(ctx, http.MethodPost, "/relay/played", map[string]any{"events": events}, &answer)
	if err != nil {
		r.cache.returnPlayed(events)
		if errors.Is(err, ErrNotPaired) {
			select {
			case failed <- err:
			default:
			}
		}
		return
	}
	for _, title := range r.cache.markFinished(answer.Finished) {
		r.say(title + "  watched to the end ✓")
	}
}

// probeIfIdle measures the link when the downloads have not lately.
func (r *Relay) probeIfIdle(ctx context.Context) {
	if r.cache != nil {
		r.cache.mu.Lock()
		busy := r.cache.sampleBusy
		r.cache.mu.Unlock()
		if busy {
			return
		}
	}
	if _, err := r.up.probe(ctx); err != nil {
		slog.Debug("relay: speed test", "err", err)
	}
}

// ServeHTTP serves the TVs: events and Play on TV here, videos from the
// cache, and everything else from the server.
func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	remote := remoteAddr(req)
	if !r.allowed(remote) {
		http.Error(w, "This StreamBox relay serves only its own network.", http.StatusForbidden)
		return
	}
	r.noteClient(remote, req.UserAgent())
	path := req.URL.Path
	switch {
	case adminOnly(path):
		http.Error(w, "Not available through a relay.", http.StatusForbidden)
	case path == "/contentdirectory/events" || path == "/connectionmanager/events":
		r.subs.Handle(w, req, r.updateID.Load, nil)
	case path == "/ui/tv" || strings.HasPrefix(path, "/ui/tv/"):
		r.tv.ServeHTTP(w, req)
	case strings.HasPrefix(path, "/files/") && r.cache != nil &&
		(req.Method == http.MethodGet || req.Method == http.MethodHead) && !req.URL.Query().Has("download"):
		r.serveFile(w, req, strings.TrimPrefix(path, "/files/"), remote)
	default:
		r.proxy.ServeHTTP(w, req)
	}
}

// adminOnly lists what the relay never forwards: the server refuses it
// to relayed requests anyway, and the relay's own API is not for TVs.
func adminOnly(path string) bool {
	switch path {
	case "/ui/delete", "/ui/refresh", "/ui/restart", "/ui/regen-uuid", "/ui/activity":
		return true
	}
	return strings.HasPrefix(path, "/ui/away") || strings.HasPrefix(path, "/relay/")
}

func remoteAddr(req *http.Request) netip.Addr {
	addrPort, err := netip.ParseAddrPort(req.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	return addrPort.Addr().Unmap()
}

func (r *Relay) allowed(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	if r.cfg.Allow != nil {
		for _, prefix := range r.cfg.Allow {
			if prefix.Contains(addr) {
				return true
			}
		}
		return false
	}
	return addr.IsLoopback() || r.network.Prefix.IsValid() && r.network.Prefix.Contains(addr)
}

func (r *Relay) serveFile(w http.ResponseWriter, req *http.Request, id string, remote netip.Addr) {
	e, err := r.cache.open(req.Context(), id)
	if errors.Is(err, errNotFound) {
		http.NotFound(w, req)
		return
	}
	if err != nil {
		http.Error(w, "The home server does not answer, and this video is not on the relay yet.", http.StatusBadGateway)
		return
	}
	for name, values := range e.header {
		w.Header()[name] = values
	}
	modified, _ := http.ParseTime(e.header.Get("Last-Modified"))
	if req.Method == http.MethodHead {
		// A HEAD reads nothing, so it does not start a download.
		http.ServeContent(w, req, "", modified, io.NewSectionReader(e.file, 0, e.size))
		return
	}
	content := r.cache.newReader(req.Context(), e, remote.String())
	defer content.Close()
	http.ServeContent(w, req, "", modified, content)
}

// prepare runs before Play on TV sends a video: it puts the video in the
// relay's ▶ Play next folder, the fallback when the TV refuses the
// command, and starts its download.
func (r *Relay) prepare(ctx context.Context, id string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), apiTimeout)
		defer cancel()
		if err := r.up.call(ctx, http.MethodPost, "/relay/play-next?id="+url.QueryEscape(id), nil, nil); err != nil {
			slog.Debug("relay: play next", "err", err)
		}
	}()
	if r.cache != nil {
		r.cache.Prepare(ctx, id)
	}
}

// hold is Play on TV's buffer: the cache downloads the original, and the
// TV waits until the rest can arrive before playback reaches it.
func (r *Relay) hold(ctx context.Context, id string, media renderer.Media) time.Duration {
	if r.cache == nil {
		return 0
	}
	return r.cache.Hold(ctx, id, media.Duration, r.up.Speed())
}

// noteClient remembers a device that used the relay and says when one
// arrives.
func (r *Relay) noteClient(addr netip.Addr, userAgent string) {
	if addr.IsLoopback() {
		return
	}
	key := addr.String()
	r.mu.Lock()
	known := r.clients[key]
	fresh := known == nil || time.Since(known.seen) > clientForget
	if known == nil {
		known = &client{name: clientName(userAgent)}
		r.clients[key] = known
	}
	known.seen = time.Now()
	for other, c := range r.clients {
		if time.Since(c.seen) > 2*clientForget {
			delete(r.clients, other)
		}
	}
	r.mu.Unlock()
	if fresh {
		r.say(r.clientLabel(key) + "  browsing")
		r.sayHello()
	}
}

// clientLabel names a device: the TV's own name when a search found it.
func (r *Relay) clientLabel(addr string) string {
	for _, device := range r.finder.Devices(context.Background(), false) {
		if device.Host() == addr {
			r.mu.Lock()
			if c := r.clients[addr]; c != nil {
				c.name = device.Name
			}
			r.mu.Unlock()
			return device.Name + "  " + addr
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	name := "device"
	if c := r.clients[addr]; c != nil {
		name = c.name
	}
	return name + "  " + addr
}

func (r *Relay) notePlaying(addr, _, title string) {
	r.mu.Lock()
	if c := r.clients[addr]; c != nil {
		c.playing = title
	}
	r.mu.Unlock()
	r.say(fmt.Sprintf("%s  playing %s · %s", r.clientLabel(addr), title, linkSummary(0, r.up.Speed())))
	r.sayHello()
}

func (r *Relay) clientList() []helloTV {
	r.mu.Lock()
	defer r.mu.Unlock()
	list := make([]helloTV, 0, len(r.clients))
	for addr, c := range r.clients {
		if time.Since(c.seen) <= 10*time.Minute {
			list = append(list, helloTV{Address: addr, Name: c.name, Playing: c.playing})
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Address < list[j].Address })
	return list
}

// line prints a check: a mark, a label and the details.
func (r *Relay) line(mark, label, text string) {
	r.outMu.Lock()
	defer r.outMu.Unlock()
	_, _ = fmt.Fprintf(r.cfg.Out, "%s %-13s %s\n", mark, label, text)
}

// say prints an event with the time.
func (r *Relay) say(text string) {
	r.outMu.Lock()
	defer r.outMu.Unlock()
	_, _ = fmt.Fprintf(r.cfg.Out, "%s  %s\n", time.Now().Format("15:04"), text)
}

// linkSummary describes the link: "24 ms · 38.0 Mbps".
func linkSummary(latency, speed float64) string {
	var parts []string
	if latency > 0 {
		parts = append(parts, fmt.Sprintf("%.0f ms", latency))
	}
	if speed > 0 {
		parts = append(parts, fmt.Sprintf("%.1f Mbps", speed/1e6))
	}
	if len(parts) == 0 {
		return "speed unknown"
	}
	return strings.Join(parts, " · ")
}

// remoteLibrary describes videos for Play on TV from the server, with
// links to this relay.
type remoteLibrary struct{ up *upstream }

type remoteMedia struct {
	URL      string  `json:"url"`
	Title    string  `json:"title"`
	MIMEType string  `json:"mime"`
	Metadata string  `json:"metadata"`
	Next     string  `json:"next"`
	Note     string  `json:"note"`
	Duration float64 `json:"duration"`
}

// describe asks the server about a video. quality is "" for the original
// with its duration, renderer.QualityLower for a converted stream that fits
// this relay's link, or "original" for the original without probing it.
func (l remoteLibrary) describe(ctx context.Context, id, base, quality string) (remoteMedia, error) {
	var media remoteMedia
	err := l.up.call(ctx, http.MethodGet, mediaPath(id, base, quality), nil, &media)
	if errors.Is(err, errNotFound) {
		return media, renderer.ErrUnknownVideo
	}
	return media, err
}

func (l remoteLibrary) Media(ctx context.Context, id, base, quality string) (renderer.Media, error) {
	media, err := l.describe(ctx, id, base, quality)
	if err != nil {
		return renderer.Media{}, err
	}
	return renderer.Media{URL: media.URL, Title: media.Title, MIMEType: media.MIMEType, Metadata: media.Metadata,
		Duration: media.Duration, Note: media.Note}, nil
}

func (l remoteLibrary) Next(ctx context.Context, id string) (string, error) {
	media, err := l.describe(ctx, id, infoBase, "original")
	return media.Next, err
}

// mediaPath is the /relay/media request for a video.
func mediaPath(id, base, quality string) string {
	path := "/relay/media?id=" + url.QueryEscape(id) + "&base=" + url.QueryEscape(base)
	if quality != "" {
		path += "&quality=" + url.QueryEscape(quality)
	}
	return path
}

package renderer

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Library describes videos to the API.
type Library interface {
	// Media describes the video with the given ID for a TV, with its URLs
	// under base, such as http://192.168.1.5:8080.
	Media(ctx context.Context, id, base string) (Media, error)
	// Next returns the ID of the video to play after id, or "" for none.
	Next(ctx context.Context, id string) (string, error)
}

// ErrUnknownVideo is what Library.Media returns for an ID it does not know.
var ErrUnknownVideo = errors.New("unknown video")

const (
	// startGrace is how long after a play command a stopped TV is still
	// taken to be starting.
	startGrace = 20 * time.Second
	// endMargin: a video that stops within this of its end has ended.
	endMargin = 30 * time.Second
	// stoppedLinger is how long a stopped session stays visible.
	stoppedLinger = 10 * time.Second
	// unreachableAfter ends a session whose TV stopped answering.
	unreachableAfter = 30 * time.Second
	// volumeEvery: the volume is read on every this many polls.
	volumeEvery    = 5
	commandTimeout = 30 * time.Second
)

// API serves the web UI's Play on TV endpoints under /ui/tv:
//
//	GET  /ui/tv          the TVs found ({"tvs":[…],"searching":bool}); ?refresh=1 searches again
//	POST /ui/tv/play     {"tv":id,"id":video,"next":bool} loads and plays a video
//	POST /ui/tv/control  {"tv":id,"action":"pause|resume|stop|seek|volume|next","value":n}
//	GET  /ui/tv/status   what each TV playing a video from here is doing
type API struct {
	Finder  *Finder
	Control *Controller
	Library Library
	// Port is the HTTP port TVs fetch videos from on this machine.
	Port int
	// Prepare, when set, runs before a video goes to a TV, so its first
	// bytes are ready when the TV asks: Samsung TVs give up at once
	// (error 716) otherwise. The relay starts its download here.
	Prepare func(ctx context.Context, id string)
	// LocalAddr returns this machine's address on the network of the TV
	// at host; nil asks the routing table.
	LocalAddr func(host string) (string, error)
	// PollInterval is how often a playing TV is asked for its position;
	// 0 means every second.
	PollInterval time.Duration

	mu       sync.Mutex
	sessions map[string]*session
}

// session is one TV playing a video sent from here.
type session struct {
	device  Device
	id      string
	title   string
	next    bool
	status  Status
	volume  int // -1 until read
	message string
	started time.Time
	stopped time.Time // when the TV was first seen stopped, zero while it plays
	lastOK  time.Time
	cancel  context.CancelFunc
}

// SessionView is a session as the web UI sees it.
type SessionView struct {
	TV       string  `json:"tv"`
	TVName   string  `json:"tvName"`
	Samsung  bool    `json:"samsung"`
	ID       string  `json:"id"`
	Title    string  `json:"title"`
	State    string  `json:"state"`
	Position float64 `json:"position"`
	Duration float64 `json:"duration"`
	Volume   int     `json:"volume"`
	Next     bool    `json:"next"`
	Message  string  `json:"message,omitempty"`
}

func (a *API) controller() *Controller {
	if a.Control != nil {
		return a.Control
	}
	return &Controller{}
}

func (a *API) pollInterval() time.Duration {
	if a.PollInterval > 0 {
		return a.PollInterval
	}
	return time.Second
}

// ServeHTTP routes the /ui/tv endpoints.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch strings.TrimSuffix(r.URL.Path, "/") {
	case "/ui/tv":
		a.serveDevices(w, r)
	case "/ui/tv/play":
		a.servePlay(w, r)
	case "/ui/tv/control":
		a.serveControl(w, r)
	case "/ui/tv/status":
		a.serveStatus(w, r)
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		slog.Debug("write TV API reply", "err", err)
	}
}

// failure is an error reply: what went wrong and what to do about it.
type failure struct {
	Error string `json:"error"`
	Hint  string `json:"hint,omitempty"`
}

func method(w http.ResponseWriter, r *http.Request, want string) bool {
	if r.Method == want {
		return true
	}
	w.Header().Set("Allow", want)
	writeJSON(w, http.StatusMethodNotAllowed, failure{Error: "method not allowed"})
	return false
}

func (a *API) serveDevices(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodGet) {
		return
	}
	refresh := r.URL.Query().Get("refresh") == "1"
	if refresh {
		a.Finder.Refresh()
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*searchWait)
	defer cancel()
	devices := a.Finder.Devices(ctx, refresh)
	type tv struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Model   string `json:"model"`
		Samsung bool   `json:"samsung"`
	}
	tvs := make([]tv, 0, len(devices))
	for _, device := range devices {
		tvs = append(tvs, tv{device.ID, device.Name, device.Model, device.Samsung()})
	}
	writeJSON(w, http.StatusOK, struct {
		TVs       []tv `json:"tvs"`
		Searching bool `json:"searching"`
	}{tvs, a.Finder.Searching()})
}

func (a *API) servePlay(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodPost) {
		return
	}
	var request struct {
		TV   string `json:"tv"`
		ID   string `json:"id"`
		Next bool   `json:"next"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&request); err != nil {
		writeJSON(w, http.StatusBadRequest, failure{Error: "invalid request"})
		return
	}
	device, ok := a.Finder.Get(request.TV)
	if !ok {
		writeJSON(w, http.StatusNotFound, failure{Error: "That TV is no longer on the network.", Hint: "Search for TVs again."})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), commandTimeout)
	defer cancel()
	title, err := a.play(ctx, device, request.ID)
	if err != nil {
		status, reply := explain(device, err)
		slog.Warn("play on TV", "tv", device.Name, "err", err)
		writeJSON(w, status, reply)
		return
	}
	a.startSession(device, request.ID, title, request.Next)
	writeJSON(w, http.StatusOK, struct {
		Title string `json:"title"`
	}{title})
}

// play sends one video to a TV and returns its title.
func (a *API) play(ctx context.Context, device Device, id string) (string, error) {
	base, err := a.base(device)
	if err != nil {
		return "", err
	}
	media, err := a.Library.Media(ctx, id, base)
	if err != nil {
		return "", err
	}
	if a.Prepare != nil {
		a.Prepare(ctx, id)
	}
	if err := a.controller().Play(ctx, device, media); err != nil {
		return "", err
	}
	slog.Info("playing on TV", "tv", device.Name, "title", media.Title)
	return media.Title, nil
}

// explain turns a failed command into a reply for the person holding the
// phone.
func explain(device Device, err error) (int, failure) {
	switch {
	case errors.Is(err, ErrUnknownVideo):
		return http.StatusNotFound, failure{Error: "This video is no longer in the library.", Hint: "Refresh the page."}
	case errors.Is(err, ErrNotAllowed) || errors.Is(err, context.DeadlineExceeded):
		reply := failure{Error: device.Name + " did not accept the video."}
		if device.Samsung() {
			reply.Hint = "If the TV asks whether to allow this device, choose Allow and press Play again. To stop it asking, set Settings → General → External Device Manager → Device Connection Manager → Access Notification to First time only."
		} else {
			reply.Hint = "Check the TV for a question about this device, then press Play again."
		}
		return http.StatusBadGateway, reply
	case code(err) == errResourceNotFound:
		return http.StatusBadGateway, failure{Error: device.Name + " could not open the video.", Hint: "Press Play again. If it keeps failing, open StreamBox in the TV's media app and play it from there."}
	case code(err) == errIllegalMIME:
		return http.StatusBadGateway, failure{Error: device.Name + " cannot play this kind of file.", Hint: "Play it in the browser instead, which converts it."}
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return http.StatusBadGateway, failure{Error: device.Name + " did not answer.", Hint: "Check that the TV is on, then search for TVs again."}
	}
	return http.StatusBadGateway, failure{Error: device.Name + " refused the video: " + err.Error()}
}

// base returns the URL prefix the TV can fetch videos from.
func (a *API) base(device Device) (string, error) {
	host := device.Host()
	if host == "" {
		return "", errors.New("the TV has no address")
	}
	lookup := a.LocalAddr
	if lookup == nil {
		lookup = routeAddr
	}
	local, err := lookup(host)
	if err != nil {
		return "", err
	}
	return "http://" + net.JoinHostPort(local, strconv.Itoa(a.Port)), nil
}

// routeAddr returns the local address the routing table uses to reach
// host. Connecting a UDP socket sends nothing.
func routeAddr(host string) (string, error) {
	conn, err := net.Dial("udp", net.JoinHostPort(host, "1900"))
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	addr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		return "", errors.New("no local address towards the TV")
	}
	return addr.IP.String(), nil
}

// startSession replaces any session on the TV with a new one and starts
// following it.
func (a *API) startSession(device Device, id, title string, next bool) {
	ctx, cancel := context.WithCancel(context.Background())
	current := &session{device: device, id: id, title: title, next: next, volume: -1,
		started: time.Now(), lastOK: time.Now(), cancel: cancel, status: Status{State: "TRANSITIONING"}}
	a.mu.Lock()
	if a.sessions == nil {
		a.sessions = make(map[string]*session)
	}
	if old := a.sessions[device.ID]; old != nil {
		old.cancel()
	}
	a.sessions[device.ID] = current
	a.mu.Unlock()
	go a.follow(ctx, current)
}

// follow polls the TV until the session ends, and plays the next video
// when one ends and the session asks for it.
func (a *API) follow(ctx context.Context, current *session) {
	ticker := time.NewTicker(a.pollInterval())
	defer ticker.Stop()
	defer a.endSession(current)
	for polls := 0; ; polls++ {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		status, err := a.controller().Status(callCtx, current.device)
		volume := -1
		if err == nil && polls%volumeEvery == 0 {
			if v, err := a.controller().Volume(callCtx, current.device); err == nil {
				volume = v
			}
		}
		cancel()
		now := time.Now()
		a.mu.Lock()
		if err != nil {
			stale := now.Sub(current.lastOK) > unreachableAfter
			a.mu.Unlock()
			if stale {
				slog.Info("TV stopped answering", "tv", current.device.Name)
				return
			}
			continue
		}
		previous := current.status
		current.lastOK = now
		current.status = status
		if volume >= 0 {
			current.volume = volume
		}
		playing := status.State == "PLAYING" || status.State == "PAUSED_PLAYBACK" || status.State == "TRANSITIONING"
		if playing {
			current.stopped = time.Time{}
			current.message = ""
		} else if current.stopped.IsZero() {
			current.stopped = now
		}
		starting := now.Sub(current.started) < startGrace
		ended := !playing && !starting && previous.Duration > 0 && previous.Position >= previous.Duration-endMargin
		gone := !playing && !starting && now.Sub(current.stopped) > stoppedLinger
		next, id := current.next, current.id
		a.mu.Unlock()
		if ended && next {
			if a.playNext(ctx, current, id) {
				continue
			}
			return
		}
		if ended || gone {
			return
		}
	}
}

// playNext sends the video after id to the session's TV and reports
// whether it plays.
func (a *API) playNext(ctx context.Context, current *session, id string) bool {
	nextID, err := a.Library.Next(ctx, id)
	if err != nil || nextID == "" {
		return false
	}
	playCtx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	title, err := a.play(playCtx, current.device, nextID)
	if err != nil {
		slog.Warn("play next episode on TV", "tv", current.device.Name, "err", err)
		return false
	}
	a.mu.Lock()
	current.id, current.title, current.started = nextID, title, time.Now()
	current.status = Status{State: "TRANSITIONING"}
	current.stopped = time.Time{}
	a.mu.Unlock()
	return true
}

func (a *API) endSession(current *session) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sessions[current.device.ID] == current {
		delete(a.sessions, current.device.ID)
	}
	current.cancel()
}

func (a *API) serveStatus(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Sessions []SessionView `json:"sessions"`
	}{a.Sessions()})
}

// Sessions returns what each TV playing a video from here is doing.
func (a *API) Sessions() []SessionView {
	a.mu.Lock()
	defer a.mu.Unlock()
	views := make([]SessionView, 0, len(a.sessions))
	for _, current := range a.sessions {
		views = append(views, SessionView{TV: current.device.ID, TVName: current.device.Name, Samsung: current.device.Samsung(),
			ID: current.id, Title: current.title, State: current.status.State,
			Position: current.status.Position.Seconds(), Duration: current.status.Duration.Seconds(),
			Volume: current.volume, Next: current.next, Message: current.message})
	}
	return views
}

func (a *API) serveControl(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodPost) {
		return
	}
	var request struct {
		TV     string  `json:"tv"`
		Action string  `json:"action"`
		Value  float64 `json:"value"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&request); err != nil {
		writeJSON(w, http.StatusBadRequest, failure{Error: "invalid request"})
		return
	}
	a.mu.Lock()
	current := a.sessions[request.TV]
	a.mu.Unlock()
	device, known := a.Finder.Get(request.TV)
	if current != nil {
		device, known = current.device, true
	}
	if !known {
		writeJSON(w, http.StatusNotFound, failure{Error: "That TV is no longer on the network."})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), commandTimeout)
	defer cancel()
	control := a.controller()
	var err error
	switch request.Action {
	case "pause":
		err = control.Pause(ctx, device)
	case "resume":
		err = control.Resume(ctx, device)
	case "stop":
		err = control.Stop(ctx, device)
		if current != nil {
			a.endSession(current)
		}
	case "seek":
		err = control.Seek(ctx, device, time.Duration(request.Value*float64(time.Second)))
		if code(err) != 0 && current != nil {
			a.mu.Lock()
			current.message = "This TV cannot seek from here; use its remote."
			a.mu.Unlock()
		}
	case "volume":
		err = control.SetVolume(ctx, device, int(request.Value))
		if err == nil && current != nil {
			a.mu.Lock()
			current.volume = int(request.Value)
			a.mu.Unlock()
		}
	case "next":
		if current != nil {
			a.mu.Lock()
			current.next = request.Value != 0
			a.mu.Unlock()
		}
	default:
		writeJSON(w, http.StatusBadRequest, failure{Error: "unknown action"})
		return
	}
	if err != nil {
		status, reply := explain(device, err)
		writeJSON(w, status, reply)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

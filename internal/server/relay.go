package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"streambox/internal/media"
)

// A relay is a streambox relay (`streambox relay` on a laptop, or the
// Android app) on another network, such as a friend's flat. It announces
// this server to the TVs there and forwards their requests over a VPN.
// Pairing gives a relay an ID and a token derived from RelaySecret; with
// it, this server trusts the relay's X-Forwarded-For, so the Activity
// page, client detection and the watch tracker see the TV, and it gives
// the relay its own device name and UUID.

const (
	relayNameHeader = "X-StreamBox-Relay-Name"
	// pairHeader marks a pairing request from the app or the relay rather
	// than a web page, which cannot send it to another site without that
	// site's consent: a device on an admin network pairs with it alone.
	pairHeader = "X-StreamBox-Pair"
	// prefetchHeader marks a relay's read-ahead downloads, which are not
	// watching: the relay reports what the TV played with /relay/played.
	prefetchHeader = "X-StreamBox-Prefetch"
	pairCodeTTL    = 15 * time.Minute
	playNextID     = "playnext"
	playNextLimit  = 5
	speedTestLimit = 64 << 20
	relayForgetAge = 10 * time.Minute
)

type relayKey struct{}

// relayRegistry holds pairing codes and what relays report, in memory.
type relayRegistry struct {
	mu          sync.Mutex
	code        string
	codeExpires time.Time
	revoked     map[string]bool
	relays      map[string]*relayStatus
	playNext    map[string][]string
}

// relayStatus is a relay's last report, for the Away page.
type relayStatus struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Version string    `json:"version"`
	Network string    `json:"network"` // the network it shares with, such as 192.168.0.0/24
	Address string    `json:"address"` // its address there
	Speed   float64   `json:"speed"`   // bits per second from this server
	Latency float64   `json:"latency"` // milliseconds
	Cached  int64     `json:"cached"`  // bytes of video on the relay
	Ready   int       `json:"ready"`   // videos fully on the relay
	TVs     []relayTV `json:"tvs"`
	Seen    time.Time `json:"-"`
	Remote  string    `json:"-"`
}

type relayTV struct {
	Address string `json:"address"`
	Name    string `json:"name"`
	Playing string `json:"playing,omitempty"`
}

// relayToken returns the token for a relay ID.
func relayToken(secret []byte, id string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("streambox relay " + id))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

// relayID returns the ID of the paired relay that sent a request, from
// its X-StreamBox-Relay header ("id:token").
func (s *Server) relayID(r *http.Request) (string, bool) {
	if id, ok := r.Context().Value(relayKey{}).(string); ok {
		return id, true
	}
	return s.checkRelay(r.Header.Get(relayTokenHeader))
}

func (s *Server) checkRelay(value string) (string, bool) {
	if len(s.cfg.RelaySecret) == 0 || value == "" {
		return "", false
	}
	id, token, ok := strings.Cut(value, ":")
	if !ok || id == "" || subtle.ConstantTimeCompare([]byte(token), []byte(relayToken(s.cfg.RelaySecret, id))) != 1 {
		return "", false
	}
	s.relays.mu.Lock()
	revoked := s.relays.revoked[id]
	s.relays.mu.Unlock()
	return id, !revoked
}

// relayClients makes requests from a paired relay look like the TV behind
// it: RemoteAddr becomes the address in X-Forwarded-For. The relay header
// stays, so the request still counts as relayed (a viewer's).
func (s *Server) relayClients(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := s.checkRelay(r.Header.Get(relayTokenHeader))
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		ctx := context.WithValue(r.Context(), relayKey{}, id)
		if forwarded := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-For"), ",")[0]); forwarded != "" {
			if addr, err := netip.ParseAddr(forwarded); err == nil {
				r = r.Clone(ctx)
				r.RemoteAddr = net.JoinHostPort(addr.String(), "0")
				next.ServeHTTP(w, r)
				return
			}
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// prefetch reports whether a request is a paired relay's read-ahead.
func (s *Server) prefetch(r *http.Request) bool {
	if r.Header.Get(prefetchHeader) == "" {
		return false
	}
	_, ok := s.relayID(r)
	return ok
}

// relayName returns the name a relay gives itself, cleaned for display.
func relayName(r *http.Request) string {
	name := strings.Map(func(c rune) rune {
		if unicode.IsPrint(c) && c != '<' && c != '>' && c != '&' {
			return c
		}
		return -1
	}, strings.TrimSpace(r.Header.Get(relayNameHeader)))
	if len([]rune(name)) > 40 {
		name = string([]rune(name)[:40])
	}
	if name == "" {
		return "relay"
	}
	return name
}

// relayIdentity returns the device name and UUID a relay announces: the
// server's name with the relay's, and a UUID derived from the server's
// UUID and the relay's ID, so it changes whenever the server's does and
// differs from it, in case a TV sees both.
func (s *Server) relayIdentity(r *http.Request, id string) (name, uuid string) {
	s.identityMu.RLock()
	name, serverUUID := s.cfg.Name, s.cfg.UUID
	s.identityMu.RUnlock()
	sum := sha256.Sum256([]byte(serverUUID + "/" + id))
	sum[6] = sum[6]&0x0f | 0x50 // version 5 style
	sum[8] = sum[8]&0x3f | 0x80
	uuid = fmt.Sprintf("%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
	return name + " (via " + relayName(r) + ")", uuid
}

// relayAuth answers 403 unless the request comes from a paired relay.
func (s *Server) relayAuth(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, ok := s.relayID(r)
	if !ok {
		http.Error(w, "This relay is not paired with this server, or was disconnected. Pair it again from the Away page.", http.StatusForbidden)
	}
	return id, ok
}

// newPairCode returns the current pairing code, making one when there is
// none or it expired.
func (s *Server) pairCode() (string, time.Time) {
	s.relays.mu.Lock()
	defer s.relays.mu.Unlock()
	if s.relays.code == "" || time.Now().After(s.relays.codeExpires) {
		var raw [5]byte
		if _, err := rand.Read(raw[:]); err != nil {
			slog.Error("make pairing code", "err", err)
			return "", time.Time{}
		}
		code := base32.StdEncoding.EncodeToString(raw[:])
		s.relays.code = code[:4] + "-" + code[4:]
		s.relays.codeExpires = time.Now().Add(pairCodeTTL)
	}
	return s.relays.code, s.relays.codeExpires
}

func normalizeCode(code string) string {
	return strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(code), " ", ""), "-", ""))
}

// pairsWithoutCode reports whether a device may pair without a code: it
// is an admin's (on an admin network, not relayed), so it could change the
// library anyway; it sends pairHeader, so it is not a page on another
// site; and it names this server by IP address, which a page cannot reach
// through a host name it controls (DNS rebinding).
func (s *Server) pairsWithoutCode(r *http.Request) bool {
	if r.Header.Get(pairHeader) == "" || !s.isAdmin(r) {
		return false
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	_, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil
}

// servePair pairs a relay: POST {"code","name"} answers {"id","token"}.
// A device on the home network leaves the code out (pairsWithoutCode).
// GET shows a page for someone who opened the QR code's link in a browser.
func (s *Server) servePair(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		code := r.URL.Query().Get("code")
		base := s.requestBase(r)
		app := "streambox://pair?server=" + url.QueryEscape(base) + "&code=" + url.QueryEscape(code)
		_, err := fmt.Fprintf(w, pairPage, escXML(app), escXML(code), escXML(base+r.URL.RequestURI()))
		logFprintErr(r.Context(), "write pairing page", err)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if len(s.cfg.RelaySecret) == 0 {
		http.Error(w, "Relays are off: this server has no relay_secret.", http.StatusServiceUnavailable)
		return
	}
	var request struct {
		Code string `json:"code"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&request); err != nil {
		http.Error(w, "invalid pairing request", http.StatusBadRequest)
		return
	}
	how := "code"
	if strings.TrimSpace(request.Code) == "" {
		if !s.pairsWithoutCode(r) {
			http.Error(w, "Pairing without a code works only from the home network, with the server's IP address. Enter the code from the server's Away page.", http.StatusForbidden)
			return
		}
		how = "home network"
	} else {
		s.relays.mu.Lock()
		want, expires := s.relays.code, s.relays.codeExpires
		s.relays.mu.Unlock()
		if want == "" || time.Now().After(expires) ||
			subtle.ConstantTimeCompare([]byte(normalizeCode(request.Code)), []byte(normalizeCode(want))) != 1 {
			time.Sleep(time.Second) // slow down guessing
			http.Error(w, "This pairing code is wrong or expired. Open the Away page for a new one.", http.StatusForbidden)
			return
		}
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		http.Error(w, "could not pair", http.StatusInternalServerError)
		return
	}
	id := hex.EncodeToString(raw[:])
	slog.Info("relay paired", "relay", id, "name", request.Name, "remote", remoteIP(r), "with", how)
	writePlayerJSON(w, r, struct {
		ID    string `json:"id"`
		Token string `json:"token"`
		Name  string `json:"name"`
	}{id, relayToken(s.cfg.RelaySecret, id), s.cfg.Name})
}

// relayState is what a relay polls to follow this server's identity.
type relayState struct {
	Name     string `json:"name"`
	UUID     string `json:"uuid"`
	UpdateID int64  `json:"updateID"`
}

func (s *Server) serveRelayState(w http.ResponseWriter, r *http.Request) {
	id, ok := s.relayAuth(w, r)
	if !ok {
		return
	}
	name, uuid := s.relayIdentity(r, id)
	writePlayerJSON(w, r, relayState{name, uuid, s.updateID.Load()})
}

// serveRelayHello records a relay's status for the Away page.
func (s *Server) serveRelayHello(w http.ResponseWriter, r *http.Request) {
	id, ok := s.relayAuth(w, r)
	if !ok || !playbackMethod(w, r, http.MethodPost) {
		return
	}
	var status relayStatus
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&status); err != nil {
		http.Error(w, "invalid relay status", http.StatusBadRequest)
		return
	}
	status.ID, status.Name, status.Seen, status.Remote = id, relayName(r), time.Now(), remoteIP(r)
	s.relays.mu.Lock()
	if s.relays.relays == nil {
		s.relays.relays = make(map[string]*relayStatus)
	}
	if _, known := s.relays.relays[id]; !known {
		slog.Info("relay connected", "relay", status.Name, "network", status.Network, "speed_mbps", status.Speed/1e6)
	}
	s.relays.relays[id] = &status
	for other, old := range s.relays.relays {
		if time.Since(old.Seen) > relayForgetAge {
			delete(s.relays.relays, other)
		}
	}
	s.relays.mu.Unlock()
	name, uuid := s.relayIdentity(r, id)
	writePlayerJSON(w, r, relayState{name, uuid, s.updateID.Load()})
}

// servePlayed takes what a relay served to its TVs from its cache, so the
// watch history and watched marks work as if the TV had fetched the file
// from here.
func (s *Server) servePlayed(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.relayAuth(w, r); !ok || !playbackMethod(w, r, http.MethodPost) {
		return
	}
	var report struct {
		Events []struct {
			Client string `json:"client"`
			ID     string `json:"id"`
			Offset int64  `json:"offset"`
			Length int64  `json:"length"`
		} `json:"events"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&report); err != nil {
		http.Error(w, "invalid report", http.StatusBadRequest)
		return
	}
	finished := []string{}
	for _, event := range report.Events {
		obj, ok := s.cfg.Library.Get(event.ID)
		item, isItem := obj.(*media.Item)
		client, err := netip.ParseAddr(event.Client)
		if !ok || !isItem || err != nil || event.Offset < 0 || event.Length <= 0 {
			continue
		}
		tv := r.Clone(r.Context())
		tv.RemoteAddr = net.JoinHostPort(client.String(), "0")
		started, done := s.watching.add(client.String(), item.ID, item.Size, event.Offset, event.Length, time.Now())
		if started && s.cfg.History != nil {
			s.cfg.History.Record(item)
			s.audit(tv, activityWatched, item.Path)
		}
		if done {
			s.markWatched(tv, item)
		}
		if s.cfg.Marks.Marked(item.Path) {
			finished = append(finished, item.ID)
		}
	}
	writePlayerJSON(w, r, struct {
		Finished []string `json:"finished"`
	}{finished})
}

// serveSpeedTest sends ?bytes= bytes that do not compress, so a relay can
// measure the link.
func (s *Server) serveSpeedTest(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.relayAuth(w, r); !ok {
		return
	}
	size, err := strconv.ParseInt(r.URL.Query().Get("bytes"), 10, 64)
	if err != nil || size <= 0 || size > speedTestLimit {
		http.Error(w, "bytes must be between 1 and 64 MiB", http.StatusBadRequest)
		return
	}
	block := make([]byte, 64<<10)
	if _, err := rand.Read(block); err != nil {
		http.Error(w, "speed test unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	for size > 0 {
		n := min(size, int64(len(block)))
		if _, err := w.Write(block[:n]); err != nil {
			return
		}
		size -= n
	}
}

// serveRelayMedia describes a video for the relay's Play on TV, with links
// under the relay's own address (?base=). ?quality= says which stream:
//
//   - "" (Play on TV): the original, with its duration, so the relay can
//     work out how long to buffer before the TV starts;
//   - "lower": converted to the best level the relay's link carries
//     (convertLevelFor), only when the person pressing Play asks for it;
//   - a level name: converted to that level;
//   - "original": the original, without probing it (the relay's cache).
//
// The reply names the quality it chose, and why in note.
func (s *Server) serveRelayMedia(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.relayAuth(w, r); !ok {
		return
	}
	base, err := url.Parse(r.URL.Query().Get("base"))
	if err != nil || base.Scheme != "http" || !validHost(base.Hostname()) || base.Path != "" {
		http.Error(w, "base must be http://host:port", http.StatusBadRequest)
		return
	}
	id, quality := r.URL.Query().Get("id"), r.URL.Query().Get("quality")
	level, convert := playbackLevel{}, false
	switch quality {
	case "", "original", qualityLower:
	default:
		if level, convert = findPlaybackLevel(quality); !convert {
			http.Error(w, "unknown quality", http.StatusBadRequest)
			return
		}
	}
	prefix := "http://" + base.Host
	video, err := tvLibrary{s}.Media(r.Context(), id, prefix, "")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	obj, _ := s.cfg.Library.Get(id)
	item := obj.(*media.Item)
	info, known := s.playback.cached(item.Path)
	if !known && quality != "original" && s.playback.shouldProbe(item.Path) {
		// Probe once: inspect remembers the result, and a file that cannot
		// be probed is not tried again for a while.
		if info, err = s.playback.inspect(r.Context(), item.Path); err != nil {
			s.playback.probeFailed(item.Path, err)
		}
	}
	note := ""
	if quality == qualityLower {
		speed := linkSpeed(r)
		if level, convert = convertLevelFor(info, speed); convert {
			note = convertNote(level, info, speed)
		} else {
			note = "The connection carries the original, so it plays as it is."
		}
	}
	if s.playback.ffmpeg == "" && convert {
		convert, note = false, "The server cannot convert videos without FFmpeg, so the original plays."
	}
	quality = "original"
	if convert {
		quality = level.Name
		video.URL = prefix + convertPrefix + level.Name + "/" + id
		video.MIMEType = convertMIME
		video.Metadata = s.buildDIDL(didlView{base: prefix, level: &level}, []media.Object{item}, item.ParentID)
	}
	writePlayerJSON(w, r, struct {
		URL      string  `json:"url"`
		Title    string  `json:"title"`
		MIMEType string  `json:"mime"`
		Metadata string  `json:"metadata"`
		Next     string  `json:"next"`
		Quality  string  `json:"quality"`
		Note     string  `json:"note,omitempty"`
		Bitrate  float64 `json:"bitrate,omitempty"`
		Duration float64 `json:"duration,omitempty"`
	}{video.URL, video.Title, video.MIMEType, video.Metadata, nextItem(s.cfg.Library, id),
		quality, note, info.Bitrate, info.Duration})
}

// servePlayNext puts a video at the top of the relay's ▶ Play next folder,
// the fallback for a TV that refuses Play on TV: it only needs browsing.
func (s *Server) servePlayNext(w http.ResponseWriter, r *http.Request) {
	id, ok := s.relayAuth(w, r)
	if !ok || !playbackMethod(w, r, http.MethodPost) {
		return
	}
	item := r.URL.Query().Get("id")
	if obj, ok := s.cfg.Library.Get(item); !ok {
		http.NotFound(w, r)
		return
	} else if _, isItem := obj.(*media.Item); !isItem {
		http.NotFound(w, r)
		return
	}
	s.relays.mu.Lock()
	if s.relays.playNext == nil {
		s.relays.playNext = make(map[string][]string)
	}
	queue := []string{item}
	for _, old := range s.relays.playNext[id] {
		if old != item && len(queue) < playNextLimit {
			queue = append(queue, old)
		}
	}
	s.relays.playNext[id] = queue
	s.relays.mu.Unlock()
	// TVs that subscribed hear that the folder changed.
	s.BumpUpdateID()
	w.WriteHeader(http.StatusNoContent)
}

// playNextItems returns the videos in a relay's ▶ Play next folder.
func (s *Server) playNextItems(relay string) []media.Object {
	s.relays.mu.Lock()
	ids := append([]string(nil), s.relays.playNext[relay]...)
	s.relays.mu.Unlock()
	items := make([]media.Object, 0, len(ids))
	for _, id := range ids {
		if obj, ok := s.cfg.Library.Get(id); ok {
			if _, isItem := obj.(*media.Item); isItem {
				items = append(items, obj)
			}
		}
	}
	return items
}

// relaysSeen returns the relays that reported recently, newest first.
func (s *Server) relaysSeen() []relayStatus {
	s.relays.mu.Lock()
	defer s.relays.mu.Unlock()
	list := make([]relayStatus, 0, len(s.relays.relays))
	for _, status := range s.relays.relays {
		if time.Since(status.Seen) <= relayForgetAge {
			list = append(list, *status)
		}
	}
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && list[j].Seen.After(list[j-1].Seen); j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
	return list
}

// serveDisconnect revokes a relay until the server restarts.
func (s *Server) serveDisconnect(w http.ResponseWriter, r *http.Request) {
	if !s.adminAction(w, r) {
		return
	}
	id := r.FormValue("id")
	s.relays.mu.Lock()
	if s.relays.revoked == nil {
		s.relays.revoked = make(map[string]bool)
	}
	s.relays.revoked[id] = true
	delete(s.relays.relays, id)
	s.relays.mu.Unlock()
	slog.Info("relay disconnected", "relay", id, "remote", remoteIP(r))
	http.Redirect(w, r, "/ui/away", http.StatusSeeOther)
}

const pairPage = `<!DOCTYPE html><html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1"><title>Pair a relay · StreamBox</title>
<style>body{font-family:system-ui,sans-serif;max-width:560px;margin:3em auto;padding:0 1.2em;background:#111;color:#eee;line-height:1.5}
code{background:#222;padding:.15em .4em;border-radius:4px}.code{font-size:2em;letter-spacing:.1em;font-weight:700}
.open{display:inline-block;background:#2f6fd1;color:#fff;text-decoration:none;font-weight:600;padding:.7em 1.2em;border-radius:8px}</style></head><body>
<h1>Pair a StreamBox relay</h1>
<p><a class="open" href="%s">Open in the StreamBox app</a></p>
<p>Or enter this code in the app, with this server's address:</p>
<p class="code">%s</p>
<p>On a laptop: <code>streambox relay pair '%s'</code></p>
<p>The code works for 15 minutes.</p>
</body></html>`

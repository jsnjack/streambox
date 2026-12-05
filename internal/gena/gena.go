// Package gena keeps UPnP event subscriptions (GENA) and sends their
// SystemUpdateID events. The server uses it for TVs on the home network;
// the relay uses it for TVs on the network it shares with, because the
// server cannot reach their callback URLs.
package gena

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"streambox/internal/loglevel"
)

// Timeout is how long a subscription lasts without renewal.
const Timeout = 1800 * time.Second

var notifyClient = &http.Client{Timeout: 5 * time.Second}

type subscription struct {
	callback string
	expiry   time.Time
	// seq is the next SEQ value to emit on a NOTIFY for this subscription.
	// Per UPnP eventing spec, SEQ starts at 0 for each new subscription and
	// increments per-NOTIFY within that subscription.
	seq int64
}

// Subscriptions tracks active UPnP event subscribers.
type Subscriptions struct {
	mu   sync.Mutex
	subs map[string]subscription // sid → subscription
}

// Add records a subscriber whose events go to callback and returns its SID.
func (ss *Subscriptions) Add(callback string) string {
	sid := fmt.Sprintf("uuid:streambox-sub-%d", time.Now().UnixNano())
	ss.mu.Lock()
	if ss.subs == nil {
		ss.subs = make(map[string]subscription)
	}
	// Purge expired entries while we have the lock.
	now := time.Now()
	for id, s := range ss.subs {
		if now.After(s.expiry) {
			delete(ss.subs, id)
		}
	}
	ss.subs[sid] = subscription{callback: callback, expiry: now.Add(Timeout)}
	ss.mu.Unlock()
	return sid
}

// Renew extends the timeout on an existing subscription. Returns false if the
// SID is unknown (expired or evicted) so the caller can reply 412 and force a
// fresh SUBSCRIBE from the control point.
func (ss *Subscriptions) Renew(sid string) bool {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	s, ok := ss.subs[sid]
	if !ok {
		return false
	}
	s.expiry = time.Now().Add(Timeout)
	ss.subs[sid] = s
	return true
}

// Remove forgets a subscriber.
func (ss *Subscriptions) Remove(sid string) {
	ss.mu.Lock()
	delete(ss.subs, sid)
	ss.mu.Unlock()
}

// Handle answers a SUBSCRIBE, renewal or UNSUBSCRIBE request. current
// returns the SystemUpdateID for a new subscriber's first event;
// subscribed, when set, runs after each new subscription.
func (ss *Subscriptions) Handle(w http.ResponseWriter, r *http.Request, current func() int64, subscribed func()) {
	timeout := fmt.Sprintf("Second-%d", int(Timeout.Seconds()))
	switch r.Method {
	case "SUBSCRIBE":
		callback := strings.Trim(r.Header.Get("CALLBACK"), "<>")
		if callback == "" {
			// Renewal. Per UPnP spec, an unknown SID must return 412 so the
			// control point re-SUBSCRIBEs (and receives a fresh initial
			// event with current state).
			sid := r.Header.Get("SID")
			if !ss.Renew(sid) {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			w.Header().Set("SID", sid)
			w.Header().Set("TIMEOUT", timeout)
			return
		}
		sid := ss.Add(callback)
		w.Header().Set("SID", sid)
		w.Header().Set("TIMEOUT", timeout)
		if subscribed != nil {
			subscribed()
		}
		// Send the initial event with the current SystemUpdateID; drop the
		// subscription if the callback isn't reachable.
		go func() {
			if !ss.NotifyOne(sid, current()) {
				ss.Remove(sid)
			}
		}()
	case "UNSUBSCRIBE":
		ss.Remove(r.Header.Get("SID"))
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// Notify sends updateID to every subscriber and evicts those that fail.
func (ss *Subscriptions) Notify(updateID int64) {
	ss.mu.Lock()
	now := time.Now()
	active := make(map[string]string, len(ss.subs))
	for sid, s := range ss.subs {
		if now.Before(s.expiry) {
			active[sid] = s.callback
		} else {
			delete(ss.subs, sid)
		}
	}
	ss.mu.Unlock()
	var failed []string
	for sid := range active {
		if !ss.NotifyOne(sid, updateID) {
			failed = append(failed, sid)
		}
	}
	if len(failed) > 0 {
		ss.mu.Lock()
		for _, sid := range failed {
			delete(ss.subs, sid)
		}
		ss.mu.Unlock()
	}
}

// NotifyOne sends a SystemUpdateID event to a single subscriber. Returns
// false if the callback is unreachable so the caller can evict the dead sub;
// the next time the control point talks to us, renew will 412 and force a
// clean re-SUBSCRIBE.
func (ss *Subscriptions) NotifyOne(sid string, updateID int64) bool {
	ss.mu.Lock()
	s, ok := ss.subs[sid]
	if !ok {
		ss.mu.Unlock()
		return false
	}
	seq := s.seq
	s.seq++
	ss.subs[sid] = s
	ss.mu.Unlock()
	body := fmt.Sprintf(
		`<?xml version="1.0"?>`+
			`<e:propertyset xmlns:e="urn:schemas-upnp-org:event-1-0">`+
			`<e:property><SystemUpdateID>%d</SystemUpdateID></e:property>`+
			`</e:propertyset>`,
		updateID,
	)
	req, err := http.NewRequest("NOTIFY", s.callback, strings.NewReader(body))
	if err != nil {
		slog.Warn("event: bad callback URL",
			slog.String("callback", s.callback),
			slog.Any("err", err))
		return false
	}
	req.Header.Set("Content-Type", "text/xml")
	req.Header.Set("NT", "upnp:event")
	req.Header.Set("NTS", "upnp:propchange")
	req.Header.Set("SID", sid)
	req.Header.Set("SEQ", fmt.Sprintf("%d", seq))
	resp, err := notifyClient.Do(req)
	if err != nil {
		slog.Warn("event: NOTIFY failed, evicting subscription",
			slog.String("callback", s.callback),
			slog.Any("err", err))
		return false
	}
	if cerr := resp.Body.Close(); cerr != nil {
		slog.Log(context.Background(), loglevel.LevelTrace, "event: close notify body", "err", cerr)
	}
	slog.Debug("event: NOTIFY sent",
		slog.String("callback", s.callback),
		slog.String("status", resp.Status))
	return true
}

package server

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"streambox/internal/loglevel"
)

const (
	// traceBodyLimit caps how much of a SOAP request or reply the trace log keeps.
	traceBodyLimit = 16 << 10

	// chunkingThreshold is the reply size above which net/http switches to
	// chunked transfer encoding when the handler sets no Content-Length.
	chunkingThreshold = 2048

	// rootProbeLimit root BrowseMetadata requests within rootProbeWindow,
	// with no BrowseDirectChildren in between, trigger a warning. Samsung TVs
	// repeat that request about once a second when they cannot parse the reply.
	rootProbeLimit  = 4
	rootProbeWindow = 10 * time.Second
)

// logRequests writes one INFO "access" line per request once its reply is
// done: who asked (IP address, client family, User-Agent), what they asked
// for, the file it concerned, and the outcome. When trace logging is on, it
// also logs request headers, SOAP bodies in both directions, and the reply's
// transfer encoding.
func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		client := s.clients.identify(r)
		remote := remoteIP(r)
		s.activity.seen(remote, client, r.UserAgent(), time.Now())
		trace := slog.Default().Enabled(ctx, loglevel.LevelTrace)
		soap := trace && r.Method == http.MethodPost
		if trace {
			var requestBody []byte
			if soap {
				requestBody = peekBody(r)
			}
			slog.Log(ctx, loglevel.LevelTrace, "http request",
				slog.String("method", r.Method),
				slog.String("uri", r.RequestURI),
				slog.String("proto", r.Proto),
				slog.String("host", r.Host),
				slog.String("remote", r.RemoteAddr),
				slog.String("client", string(client)),
				slog.String("headers", formatHeaders(r.Header)),
				slog.String("body", string(requestBody)))
		}

		note := &accessNote{}
		r = r.WithContext(context.WithValue(ctx, accessNoteKey{}, note))
		rec := &recordingWriter{ResponseWriter: w}
		if soap {
			rec.capture = &bytes.Buffer{}
		}
		video := strings.HasPrefix(r.URL.Path, "/files/") || strings.HasPrefix(r.URL.Path, "/playback/")
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/files/") {
			stream := s.activity.startStream(remote, client, r.UserAgent(), note, rec, r.URL.Query().Has("download"))
			defer s.activity.endStream(stream)
		}
		start := time.Now()
		next.ServeHTTP(rec, r)
		elapsed := time.Since(start)

		path, cpu, session := note.snapshot()
		written := rec.written.Load()
		if session != nil {
			session.addSent(written)
		}
		s.activity.served(remote, path, written, video, session != nil, cpu)
		access := []slog.Attr{
			slog.String("remote", remote),
			slog.String("client", string(client)),
			slog.String("method", r.Method),
			slog.String("uri", r.RequestURI),
			slog.Int("status", rec.statusCode()),
			slog.Int64("bytes", written),
			slog.Duration("duration", elapsed.Round(time.Millisecond)),
		}
		if path != "" {
			access = append(access, slog.String("file", filepath.Base(path)))
		}
		if cpu > 0 {
			access = append(access, slog.Duration("cpu", cpu.Round(time.Millisecond)))
		}
		access = append(access, slog.String("user_agent", r.UserAgent()))
		slog.LogAttrs(ctx, slog.LevelInfo, "access", access...)
		if !trace {
			return
		}
		replyBody := ""
		if rec.capture != nil {
			replyBody = rec.capture.String()
		}
		slog.Log(ctx, loglevel.LevelTrace, "http response",
			slog.String("method", r.Method),
			slog.String("uri", r.RequestURI),
			slog.String("remote", r.RemoteAddr),
			slog.Int("status", rec.statusCode()),
			slog.Int64("bytes", written),
			slog.Bool("chunked", rec.chunked(r)),
			slog.Duration("duration", elapsed),
			slog.String("body", replyBody))
	})
}

// accessNote carries what a handler learned about a request to the access
// line that logRequests writes after the handler returns, and to the Activity
// page, which may read it while the request runs.
type accessNote struct {
	mu      sync.Mutex
	path    string
	cpu     time.Duration
	session *playbackSession
}

type accessNoteKey struct{}

func (n *accessNote) snapshot() (path string, cpu time.Duration, session *playbackSession) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.path, n.cpu, n.session
}

func requestNote(r *http.Request) *accessNote {
	note, _ := r.Context().Value(accessNoteKey{}).(*accessNote)
	return note
}

// noteFile names the video a request concerns in its access line. File and
// thumbnail URLs carry only an ID, which a reader of the log cannot map back
// to a file once the library changes.
func noteFile(r *http.Request, path string) {
	if note := requestNote(r); note != nil {
		note.mu.Lock()
		note.path = path
		note.mu.Unlock()
	}
}

// noteSession credits the bytes of a browser playback request to its
// conversion session.
func noteSession(r *http.Request, session *playbackSession) {
	if note := requestNote(r); note != nil {
		note.mu.Lock()
		note.session = session
		note.mu.Unlock()
	}
}

// addRequestCPU credits the CPU time of a finished helper process, such as
// FFmpeg making a thumbnail, to the request it ran for and so to the device
// that sent it.
func addRequestCPU(ctx context.Context, state *os.ProcessState) {
	if note, ok := ctx.Value(accessNoteKey{}).(*accessNote); ok {
		note.mu.Lock()
		note.cpu += processCPU(state)
		note.mu.Unlock()
	}
}

// peekBody reads up to traceBodyLimit bytes of the request body and puts them
// back, so the handler still reads the whole body.
func peekBody(r *http.Request) []byte {
	head, err := io.ReadAll(io.LimitReader(r.Body, traceBodyLimit))
	if err != nil {
		slog.Log(r.Context(), loglevel.LevelTrace, "trace: read request body", "err", err)
	}
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), r.Body), r.Body}
	return head
}

// formatHeaders renders headers as "Name: value" pairs in a stable order.
func formatHeaders(h http.Header) string {
	names := make([]string, 0, len(h))
	for name := range h {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, len(names))
	for i, name := range names {
		parts[i] = name + ": " + strings.Join(h[name], ", ")
	}
	return strings.Join(parts, "; ")
}

// recordingWriter records the status and size of a reply and, when capture
// is set, its first traceBodyLimit bytes.
type recordingWriter struct {
	http.ResponseWriter
	status  int
	written atomic.Int64 // read by the Activity page while a stream runs
	capture *bytes.Buffer
}

func (w *recordingWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *recordingWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.written.Add(int64(n))
	if w.capture != nil && w.capture.Len() < traceBodyLimit {
		w.capture.Write(p[:min(n, traceBodyLimit-w.capture.Len())])
	}
	return n, err
}

// ReadFrom keeps net/http's sendfile path for file replies.
func (w *recordingWriter) ReadFrom(src io.Reader) (int64, error) {
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok && w.capture == nil {
		n, err := rf.ReadFrom(src)
		w.written.Add(n)
		return n, err
	}
	return io.Copy(writerOnly{w}, src)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *recordingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *recordingWriter) statusCode() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

// chunked reports whether net/http sent the reply with chunked encoding.
func (w *recordingWriter) chunked(r *http.Request) bool {
	return r.ProtoAtLeast(1, 1) &&
		r.Method != http.MethodHead &&
		w.Header().Get("Content-Length") == "" &&
		w.written.Load() > chunkingThreshold
}

// writerOnly hides a writer's ReadFrom method so io.Copy falls back to Write.
type writerOnly struct{ io.Writer }

// rootProbes detects clients that keep requesting the root container's
// metadata without ever browsing its children.
type rootProbes struct {
	mu   sync.Mutex
	byIP map[string]*rootProbe
}

type rootProbe struct {
	first  time.Time
	count  int
	warned bool
}

// observe records a Browse request from ip and reports whether that client
// has just crossed rootProbeLimit. It reports each client once until the
// client browses children.
func (p *rootProbes) observe(ip, browseFlag, objectID string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if browseFlag == browseDirectChildren {
		delete(p.byIP, ip)
		return false
	}
	if browseFlag != browseMetadata || objectID != rootObjectID {
		return false
	}
	if p.byIP == nil {
		p.byIP = make(map[string]*rootProbe)
	}
	probe := p.byIP[ip]
	if probe == nil {
		probe = &rootProbe{first: now}
		p.byIP[ip] = probe
	}
	if now.Sub(probe.first) > rootProbeWindow {
		probe.first = now
		probe.count = 0
	}
	probe.count++
	if probe.count < rootProbeLimit || probe.warned {
		return false
	}
	probe.warned = true
	return true
}

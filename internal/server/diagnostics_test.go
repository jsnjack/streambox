package server

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"streambox/internal/loglevel"
	"streambox/internal/media"
)

func TestRootProbesObserve(t *testing.T) {
	type browse struct {
		flag     string
		objectID string
		after    time.Duration
	}
	rootMetadata := browse{flag: browseMetadata, objectID: rootObjectID, after: time.Second}
	tests := []struct {
		name     string
		requests []browse
		wantWarn []bool
	}{
		{
			name:     "repeated root metadata warns once",
			requests: []browse{rootMetadata, rootMetadata, rootMetadata, rootMetadata, rootMetadata},
			wantWarn: []bool{false, false, false, true, false},
		},
		{
			name: "browsing children resets the count",
			requests: []browse{rootMetadata, rootMetadata, rootMetadata,
				{flag: browseDirectChildren, objectID: rootObjectID, after: time.Second},
				rootMetadata},
			wantWarn: []bool{false, false, false, false, false},
		},
		{
			name: "requests spread beyond the window do not warn",
			requests: []browse{rootMetadata, rootMetadata, rootMetadata,
				{flag: browseMetadata, objectID: rootObjectID, after: rootProbeWindow}},
			wantWarn: []bool{false, false, false, false},
		},
		{
			name: "metadata of other objects does not count",
			requests: []browse{
				{flag: browseMetadata, objectID: "1"}, {flag: browseMetadata, objectID: "1"},
				{flag: browseMetadata, objectID: "1"}, {flag: browseMetadata, objectID: "1"}},
			wantWarn: []bool{false, false, false, false},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var probes rootProbes
			now := time.Unix(1_700_000_000, 0)
			for i, request := range test.requests {
				now = now.Add(request.after)
				if got := probes.observe("192.0.2.10", request.flag, request.objectID, now); got != test.wantWarn[i] {
					t.Errorf("request %d: warn = %v, want %v", i, got, test.wantWarn[i])
				}
			}
		})
	}
}

func TestLogRequests(t *testing.T) {
	tests := []struct {
		name        string
		level       slog.Level
		requestBody string
		replySize   int
		wantLogged  []string
		wantMissing []string
	}{
		{
			name:        "trace logs SOAP bodies and a chunked reply",
			level:       loglevel.LevelTrace,
			requestBody: "<s:Envelope>browse</s:Envelope>",
			replySize:   chunkingThreshold + 1,
			wantLogged:  []string{`msg="http request"`, `body=<s:Envelope>browse</s:Envelope>`, "Soapaction: Browse", "status=200", "chunked=true"},
		},
		{
			name:        "trace passes a body larger than the log limit through whole",
			level:       loglevel.LevelTrace,
			requestBody: strings.Repeat("x", traceBodyLimit+10),
			replySize:   10,
			wantLogged:  []string{"chunked=false", "bytes=10"},
		},
		{
			name:        "info logs one access line without bodies",
			level:       slog.LevelInfo,
			requestBody: "<s:Envelope>browse</s:Envelope>",
			replySize:   10,
			wantLogged: []string{"msg=access", "remote=192.0.2.1", "client=unknown", "method=POST",
				"uri=/contentdirectory/control", "status=200", "bytes=10", `user_agent=""`},
			wantMissing: []string{`msg="http request"`, "<s:Envelope>", "file="},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: test.level})))
			t.Cleanup(func() { slog.SetDefault(previous) })

			var received string
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
				}
				received = string(body)
				if _, err := w.Write(bytes.Repeat([]byte("r"), test.replySize)); err != nil {
					t.Errorf("write reply: %v", err)
				}
			})
			s := newTestServer(t, Config{})
			request := httptest.NewRequest("POST", "/contentdirectory/control", strings.NewReader(test.requestBody))
			request.Header.Set("SOAPACTION", "Browse")
			s.logRequests(handler).ServeHTTP(httptest.NewRecorder(), request)

			if received != test.requestBody {
				t.Errorf("handler received %d bytes, want %d", len(received), len(test.requestBody))
			}
			for _, want := range test.wantLogged {
				if !strings.Contains(logs.String(), want) {
					t.Errorf("log does not contain %q:\n%s", want, logs.String())
				}
			}
			for _, unwanted := range test.wantMissing {
				if strings.Contains(logs.String(), unwanted) {
					t.Errorf("log contains %q:\n%s", unwanted, logs.String())
				}
			}
		})
	}
}

func TestAccessLog(t *testing.T) {
	tests := []struct {
		name        string
		target      func(item *media.Item) string
		wantLogged  []string
		wantMissing []string
		wantRestart bool
	}{
		{
			name:   "file request names the file and who watched it",
			target: func(item *media.Item) string { return "/files/" + item.ID },
			wantLogged: []string{`msg=access remote=192.0.2.1 client=unknown method=GET`, "status=200", "bytes=5",
				`file="A Movie.mp4"`, "user_agent=TestTV/1.0",
				"msg=watched path=", "A Movie.mp4", "remote=192.0.2.1"},
		},
		{
			name:        "download logs who downloaded which file",
			target:      func(item *media.Item) string { return "/files/" + item.ID + "?download=1" },
			wantLogged:  []string{`msg="file downloaded" path=`, "A Movie.mp4", "user_agent=TestTV/1.0", `file="A Movie.mp4"`},
			wantMissing: []string{"msg=watched"},
		},
		{
			name:        "thumbnail request names the file",
			target:      func(item *media.Item) string { return "/thumbnails/" + item.ID },
			wantLogged:  []string{"msg=access", `file="A Movie.mp4"`},
			wantMissing: []string{"msg=watched"},
		},
		{
			name:   "delete logs who deleted which file",
			target: func(item *media.Item) string { return "/ui/delete?id=" + item.ID },
			wantLogged: []string{`msg="file deleted" path=`, "A Movie.mp4", "user_agent=TestTV/1.0",
				"status=303", `file="A Movie.mp4"`},
		},
		{
			name:        "unknown file has no file name",
			target:      func(*media.Item) string { return "/files/unknown" },
			wantLogged:  []string{"msg=access", "uri=/files/unknown", "status=404"},
			wantMissing: []string{"file=", "msg=watched"},
		},
		{
			name:        "restart is logged before it runs",
			target:      func(*media.Item) string { return "/ui/restart" },
			wantLogged:  []string{`msg="service restart requested" remote=192.0.2.1 client=unknown user_agent=TestTV/1.0`, "uri=/ui/restart", "status=200"},
			wantRestart: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var logs syncBuffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
			t.Cleanup(func() { slog.SetDefault(previous) })

			library := testLibrary(t)
			item := library.AllItems()[0]
			restarted := make(chan struct{})
			s := newTestServer(t, Config{Library: library, History: &media.WatchHistory{},
				OnRestartService: func() { close(restarted) }})
			s.thumbnails = testThumbnails(func(context.Context, string) ([]byte, error) { return testJPEG(t), nil })
			method := http.MethodGet
			if strings.HasPrefix(test.target(item), "/ui/delete") || test.target(item) == "/ui/restart" {
				method = http.MethodPost
			}
			request := httptest.NewRequest(method, test.target(item), nil)
			request.Header.Set("User-Agent", "TestTV/1.0")
			s.logRequests(s.mux).ServeHTTP(httptest.NewRecorder(), request)
			if test.wantRestart {
				select {
				case <-restarted:
				case <-time.After(5 * time.Second):
					t.Fatal("restart did not run")
				}
			}

			got := logs.String()
			for _, want := range test.wantLogged {
				if !strings.Contains(got, want) {
					t.Errorf("log does not contain %q:\n%s", want, got)
				}
			}
			for _, unwanted := range test.wantMissing {
				if strings.Contains(got, unwanted) {
					t.Errorf("log contains %q:\n%s", unwanted, got)
				}
			}
		})
	}
}

// syncBuffer is a bytes.Buffer that is safe to log into from the goroutine
// that runs a restart callback.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestAccessLogCPU(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	s := newTestServer(t, Config{})
	handler := s.logRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		note := requestNote(r)
		note.mu.Lock()
		note.cpu = 1500 * time.Millisecond // as if FFmpeg made a thumbnail
		note.mu.Unlock()
	}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/thumbnails/x", nil))
	if !strings.Contains(logs.String(), "cpu=1.5s") {
		t.Errorf("access line lacks the CPU time:\n%s", logs.String())
	}
	if got := s.activity.devices["192.0.2.1"].cpu; got != 1500*time.Millisecond {
		t.Errorf("device CPU = %v, want 1.5s", got)
	}
}

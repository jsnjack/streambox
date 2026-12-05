package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeHome serves videos like the server's /files, with a gate that holds
// the downloads and a number of downloads to break halfway.
type fakeHome struct {
	videos map[string][]byte
	gate   chan struct{}
	broken atomic.Int32
	gets   atomic.Int32
	http   *httptest.Server
}

func newFakeHome(t *testing.T, sizes map[string]int) *fakeHome {
	t.Helper()
	f := &fakeHome{videos: map[string][]byte{}, gate: make(chan struct{})}
	close(f.gate)
	for id, size := range sizes {
		data := make([]byte, size)
		if _, err := rand.Read(data); err != nil {
			t.Fatal(err)
		}
		f.videos[id] = data
	}
	f.http = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.http.Close)
	return f
}

func (f *fakeHome) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/relay/media":
		_, _ = io.WriteString(w, `{"title":"Video `+r.URL.Query().Get("id")+`"}`)
	case strings.HasPrefix(r.URL.Path, "/files/"):
		data, ok := f.videos[strings.TrimPrefix(r.URL.Path, "/files/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodGet {
			f.gets.Add(1)
			select {
			case <-f.gate:
			case <-r.Context().Done():
				return
			}
			if f.broken.Add(-1) >= 0 {
				// Send part of the range, then drop the connection, as a VPN
				// that goes down does.
				w.Header().Set("Content-Length", "1048576")
				w.Header().Set("Content-Range", r.Header.Get("Range"))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(data[:1000])
				panic(http.ErrAbortHandler)
			}
		}
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "", time.Unix(1700000000, 0), bytes.NewReader(data))
	default:
		http.NotFound(w, r)
	}
}

func fakeCache(t *testing.T, f *fakeHome, limit int64) (*Cache, *httptest.Server) {
	t.Helper()
	up := newUpstream(Pairing{Server: f.http.URL, ID: "id", Token: "token"}, "test")
	cache, err := newCache(t.TempDir(), limit, up)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cache.Start(ctx)
	tv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/files/")
		e, err := cache.open(r.Context(), id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		for name, values := range e.header {
			w.Header()[name] = values
		}
		reader := cache.newReader(r.Context(), e, "192.0.2.7")
		defer reader.Close()
		http.ServeContent(w, r, "", time.Time{}, reader)
	}))
	t.Cleanup(func() {
		tv.Close()
		cancel()
		cache.Close()
	})
	return cache, tv
}

// TestCacheHoldsTheTV checks that a TV asking for bytes not yet here
// waits for them instead of failing.
func TestCacheHoldsTheTV(t *testing.T) {
	f := newFakeHome(t, map[string]int{"v1": 3<<20 + 77})
	f.gate = make(chan struct{})
	_, tv := fakeCache(t, f, 1<<30)
	var body []byte
	var status int
	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, err := http.Get(tv.URL + "/files/v1")
		if err != nil {
			return
		}
		status = resp.StatusCode
		body, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
	}()
	select {
	case <-done:
		t.Fatal("the TV got an answer with no data downloaded")
	case <-time.After(300 * time.Millisecond):
	}
	close(f.gate)
	<-done
	if status != http.StatusOK || !bytes.Equal(body, f.videos["v1"]) {
		t.Fatalf("status %d, %d bytes, equal %v", status, len(body), bytes.Equal(body, f.videos["v1"]))
	}
}

// TestCacheSurvivesDrops checks that downloads that break halfway are
// retried and the TV still gets every byte right.
func TestCacheSurvivesDrops(t *testing.T) {
	f := newFakeHome(t, map[string]int{"v1": 5<<20 + 3})
	f.broken.Store(2)
	_, tv := fakeCache(t, f, 1<<30)
	resp, err := http.Get(tv.URL + "/files/v1")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || !bytes.Equal(body, f.videos["v1"]) {
		t.Fatalf("%d bytes, equal %v, %v", len(body), bytes.Equal(body, f.videos["v1"]), err)
	}
	if f.gets.Load() < 3 {
		t.Errorf("only %d downloads: the broken ones were not retried", f.gets.Load())
	}
}

// TestCacheEvicts checks that the cache keeps under its limit, dropping
// the least recently used video.
func TestCacheEvicts(t *testing.T) {
	f := newFakeHome(t, map[string]int{"v1": 2 << 20, "v2": 2 << 20})
	cache, tv := fakeCache(t, f, 3<<20)
	for _, id := range []string{"v1", "v2"} {
		resp, err := http.Get(tv.URL + "/files/" + id)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		time.Sleep(10 * time.Millisecond)
	}
	waitFor(t, "eviction", func() bool {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		return cache.files["v1"] == nil && cache.files["v2"] != nil && cache.total <= 3<<20
	})
	if _, err := os.Stat(filepath.Join(cache.dir, "v1.data")); !os.IsNotExist(err) {
		t.Errorf("the evicted video's file stays: %v", err)
	}
}

// TestCacheRecordsWhatTheTVRead checks the ranges reported to the server.
func TestCacheRecordsWhatTheTVRead(t *testing.T) {
	f := newFakeHome(t, map[string]int{"v1": 9 << 20})
	cache, tv := fakeCache(t, f, 1<<30)
	var mu sync.Mutex
	var plays []string
	cache.onPlay = func(client, id, title string) {
		mu.Lock()
		plays = append(plays, client+" "+title)
		mu.Unlock()
	}
	req, _ := http.NewRequest(http.MethodGet, tv.URL+"/files/v1", nil)
	req.Header.Set("Range", "bytes=1048576-")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	var total int64
	for _, event := range cache.takePlayed() {
		if event.Client != "192.0.2.7" || event.ID != "v1" || event.Offset < 1<<20 {
			t.Errorf("event = %+v", event)
		}
		total += event.Length
	}
	if total != 8<<20 {
		t.Errorf("recorded %d bytes, want %d", total, 8<<20)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(plays) != 1 || plays[0] != "192.0.2.7 Video v1" {
		t.Errorf("plays = %q", plays)
	}
}

func TestStartDelay(t *testing.T) {
	const episode = 47 * 60          // seconds
	size := int64(episode * 6e6 / 8) // 6 Mbps
	tests := []struct {
		name    string
		missing int64
		speed   float64
		want    time.Duration
	}{
		{"fast enough with headroom", size, 7.8e6 + 1, 0},
		{"just slower than the video", size, 6e6, time.Duration(0.3 * episode * float64(time.Second))},
		// 2,115 MB at 5 Mbps, 1.3 times: 4,399 s, less 2,820 s of playback.
		{"slower still", size, 5e6, time.Duration((float64(size)*8*1.3/5e6 - episode) * float64(time.Second))},
		{"half downloaded", size / 2, 5e6, 0},
		{"all here", 0, 1e6, 0},
		{"speed unknown", size, 0, 0},
	}
	for _, test := range tests {
		got := startDelay(test.missing, episode, test.speed)
		if diff := got - test.want; diff < -time.Second || diff > time.Second {
			t.Errorf("%s: %v, want %v", test.name, got, test.want)
		}
	}
}

// TestCacheHolds checks that a held video downloads whole, and that the
// wait falls as it arrives.
func TestCacheHolds(t *testing.T) {
	f := newFakeHome(t, map[string]int{"v1": 6 << 20})
	cache, _ := fakeCache(t, f, 1<<30)
	// 6 MiB lasting 10 s is 5 Mbps; 1 Mbps needs 6.5 times as long, less 10 s.
	if wait := cache.Hold(context.Background(), "v1", 10, 1e6); wait < 50*time.Second || wait > 70*time.Second {
		t.Errorf("first wait = %v", wait)
	}
	waitFor(t, "the held video to download", func() bool {
		_, ready := cache.Stats()
		return ready == 1
	})
	if wait := cache.Hold(context.Background(), "v1", 10, 1e6); wait != 0 {
		t.Errorf("wait once downloaded = %v", wait)
	}
}

func TestBitsetRoundTrip(t *testing.T) {
	b := newBitset(130)
	for _, i := range []int{0, 63, 64, 129} {
		b.set(i)
	}
	got := decodeBits(b.encode(), 130)
	for i := 0; i < 130; i++ {
		if got.has(i) != b.has(i) {
			t.Fatalf("bit %d differs", i)
		}
	}
}

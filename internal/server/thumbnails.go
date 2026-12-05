package server

import (
	"bytes"
	"container/list"
	"context"
	"fmt"
	"image/jpeg"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"streambox/internal/loglevel"
	"streambox/internal/media"
)

const (
	thumbnailLimit    = 256
	thumbnailTimeout  = 20 * time.Second
	thumbnailRetry    = time.Minute
	thumbnailSize     = 160 // JPEG_TN permits at most 160 pixels on either axis.
	thumbnailFeatures = "DLNA.ORG_PN=JPEG_TN;DLNA.ORG_OP=01;DLNA.ORG_CI=1;DLNA.ORG_FLAGS=00F00000000000000000000000000000"
	// thumbnailVersion is part of the ETag. Bump it when the image content
	// changes so browsers that revalidate a cached thumbnail fetch the new one.
	thumbnailVersion = 3
	// thumbnailWatchedSuffix ends the thumbnail path of a file watched to the
	// end. TVs cache thumbnails by URL, so a new URL makes them fetch the
	// image with the watched badge. Both paths serve the current state.
	thumbnailWatchedSuffix = "/watched"
)

type thumbnailEntry struct {
	path    string
	size    int64
	modTime time.Time
	data    []byte
	err     error
	retryAt time.Time
}

// thumbnailCache holds video frames without badges, which serveThumbnail
// draws on every request because the watched state changes without the
// file. Cache failures too: one video appears in several web and DLNA
// listings.
type thumbnailCache struct {
	mu       sync.Mutex
	entries  map[string]*list.Element
	order    list.List
	gate     chan struct{}
	generate func(context.Context, string) ([]byte, error)
}

func newThumbnailCache() *thumbnailCache {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		slog.Warn("thumbnails disabled: install FFmpeg and restart streambox", "err", err)
		return nil
	}
	return &thumbnailCache{
		entries: make(map[string]*list.Element),
		gate:    make(chan struct{}, 1),
		generate: func(ctx context.Context, path string) ([]byte, error) {
			return extractThumbnail(ctx, ffmpeg, path)
		},
	}
}

func (c *thumbnailCache) cached(path string, info os.FileInfo) ([]byte, error, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	element, ok := c.entries[path]
	if !ok {
		return nil, nil, false
	}
	entry := element.Value.(thumbnailEntry)
	if entry.size != info.Size() || !entry.modTime.Equal(info.ModTime()) ||
		(entry.err != nil && !time.Now().Before(entry.retryAt)) {
		return nil, nil, false
	}
	c.order.MoveToFront(element)
	return entry.data, entry.err, true
}

func (c *thumbnailCache) get(ctx context.Context, path string, info os.FileInfo) ([]byte, error) {
	if data, err, ok := c.cached(path, info); ok {
		return data, err
	}
	ctx, cancel := context.WithTimeout(ctx, thumbnailTimeout)
	defer cancel()
	select {
	case c.gate <- struct{}{}:
		defer func() { <-c.gate }()
	case <-ctx.Done():
		return nil, fmt.Errorf("wait for thumbnail generation: %w", ctx.Err())
	}
	if data, err, ok := c.cached(path, info); ok {
		return data, err
	}
	data, err := c.generate(ctx, path)
	if ctx.Err() != nil {
		return nil, fmt.Errorf("generate thumbnail for %q: %w", path, ctx.Err())
	}
	if err != nil {
		slog.Warn("generate thumbnail failed", "path", path, "err", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.entries[path]; ok {
		c.order.Remove(old)
	}
	c.entries[path] = c.order.PushFront(thumbnailEntry{
		path: path, size: info.Size(), modTime: info.ModTime(),
		data: data, err: err, retryAt: time.Now().Add(thumbnailRetry),
	})
	if c.order.Len() > thumbnailLimit {
		old := c.order.Back()
		delete(c.entries, old.Value.(thumbnailEntry).path)
		c.order.Remove(old)
	}
	return data, err
}

func extractThumbnail(ctx context.Context, ffmpeg, path string) ([]byte, error) {
	// Absolute paths keep filenames beginning with '-' or containing ':' from
	// being interpreted as options or input protocols by FFmpeg.
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve thumbnail source: %w", err)
	}
	for _, seek := range []string{"5", "0"} {
		cmd := exec.CommandContext(ctx, ffmpeg,
			"-hide_banner", "-loglevel", "error", "-nostdin",
			"-ss", seek, "-threads", "1", "-i", path,
			"-map", "0:v:0", "-frames:v", "1", "-an", "-sn",
			// Frames wider than 16:9 are padded to 16:9 with black bars, so
			// the centre square that TVs keep, and the badges in it, are at
			// least 90 pixels high (see badgeThumbnail).
			"-vf", fmt.Sprintf(`scale=%d:%d:force_original_aspect_ratio=decrease,pad=iw:max(ih\,iw*9/16):(ow-iw)/2:(oh-ih)/2,setsar=1`, thumbnailSize, thumbnailSize),
			"-threads", "1", "-filter_threads", "1", "-c:v", "mjpeg", "-pix_fmt", "yuvj420p", "-q:v", "3",
			"-f", "image2pipe", "pipe:1")
		var stderr processLog
		cmd.Stderr = &stderr
		data, err := cmd.Output()
		addRequestCPU(ctx, cmd.ProcessState)
		if err != nil {
			return nil, fmt.Errorf("extract video frame from %q: %w: %s", path, err, strings.TrimSpace(stderr.String()))
		}
		// Seeking past the end of a short video succeeds with no output. Retry
		// from the start rather than returning an empty or broken JPEG.
		if len(data) == 0 {
			continue
		}
		image, err := jpeg.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("decode thumbnail from %q: %w", path, err)
		}
		if image.Width > thumbnailSize || image.Height > thumbnailSize {
			return nil, fmt.Errorf("thumbnail from %q exceeds JPEG_TN dimensions", path)
		}
		return data, nil
	}
	return nil, fmt.Errorf("no video frame found in %q", path)
}

func (s *Server) serveThumbnail(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.thumbnails == nil {
		http.NotFound(w, r)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/thumbnails/")
	id = strings.TrimSuffix(id, thumbnailWatchedSuffix)
	obj, ok := s.cfg.Library.Get(id)
	item, isItem := obj.(*media.Item)
	if !ok || !isItem {
		http.NotFound(w, r)
		return
	}
	noteFile(r, item.Path)
	info, err := os.Stat(item.Path)
	if err != nil {
		slog.Log(r.Context(), loglevel.LevelTrace, "stat thumbnail source", "path", item.Path, "err", err)
		http.NotFound(w, r)
		return
	}
	if !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	frame, err := s.thumbnails.get(r.Context(), item.Path, info)
	if err != nil {
		slog.Log(r.Context(), loglevel.LevelTrace, "serve thumbnail", "path", item.Path, "err", err)
		http.Error(w, "thumbnail unavailable", http.StatusServiceUnavailable)
		return
	}
	watched := s.cfg.Marks.Marked(item.Path)
	data, err := badgeThumbnail(frame, media.EpisodeCode(filepath.Base(item.Path)), watched)
	if err != nil {
		slog.Warn("draw thumbnail badges", "path", item.Path, "err", err)
		http.Error(w, "thumbnail unavailable", http.StatusServiceUnavailable)
		return
	}
	state := ""
	if watched {
		state = "-watched"
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", fmt.Sprintf(`"%s-%d-%d-v%d%s"`, item.ID, info.Size(), info.ModTime().UnixNano(), thumbnailVersion, state))
	w.Header().Set("transferMode.dlna.org", "Interactive")
	w.Header().Set("contentFeatures.dlna.org", thumbnailFeatures)
	// A zero time sends no Last-Modified: marking a file watched changes its
	// thumbnail but not its modification time, so If-Modified-Since would
	// answer 304 with the old image. Clients revalidate with the ETag.
	http.ServeContent(w, r, "thumbnail.jpg", time.Time{}, bytes.NewReader(data))
}

// thumbnailPath returns the URL path of an item's thumbnail, which differs
// once the item is watched to the end.
func thumbnailPath(item *media.Item, watched bool) string {
	if watched {
		return "/thumbnails/" + item.ID + thumbnailWatchedSuffix
	}
	return "/thumbnails/" + item.ID
}

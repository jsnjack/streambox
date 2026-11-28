package media

import (
	"context"
	"fmt"
	"hash/fnv"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/fsnotify/fsnotify"

	"streambox/internal/loglevel"
)

var videoExts = map[string]string{
	".mp4":  "video/mp4",
	".m4v":  "video/mp4",
	".mkv":  "video/x-matroska",
	".avi":  "video/avi",
	".mov":  "video/quicktime",
	".wmv":  "video/x-ms-wmv",
	".ts":   "video/mpeg",
	".m2ts": "video/mpeg",
	".flv":  "video/x-flv",
	".webm": "video/webm",
	".ogv":  "video/ogg",
	".3gp":  "video/3gpp",
}

// Title-cleaning regexes, ported from rygel-titlefix.
var (
	reYear   = regexp.MustCompile(`.*?([21]\d{3})`)
	reEpFull = regexp.MustCompile(`(?i).*?(S\d{2}E\d{2})`)
	reEpCode = regexp.MustCompile(`(?i)S\d{2}E\d{2}`)
)

// Episode patterns for EpisodeCode: "S01E02" (also "s1e2", "S01 E02") and
// "1x02". The second form needs separators on both sides and a two-digit
// episode so resolutions ("1920x1080") and codecs ("5.1x264") never match.
var (
	reSeasonEpisode = regexp.MustCompile(`(?i)s(\d{1,2})[ ._-]?e(\d{1,3})`)
	reCrossEpisode  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(\d{1,2})x(\d{2})(?:[^a-z0-9]|$)`)
)

// EpisodeCode returns the normalised "S01E02" code of a TV episode file name,
// or "" when the name has no season and episode. Multi-episode files return
// their first episode.
func EpisodeCode(name string) string {
	match := reSeasonEpisode.FindStringSubmatch(name)
	if match == nil {
		match = reCrossEpisode.FindStringSubmatch(name)
	}
	if match == nil {
		return ""
	}
	season, err := strconv.Atoi(match[1])
	if err != nil {
		return ""
	}
	episode, err := strconv.Atoi(match[2])
	if err != nil {
		return ""
	}
	return fmt.Sprintf("S%02dE%02d", season, episode)
}

// cleanTitle converts a raw filename stem into a human-readable title.
// Logic mirrors rygel-titlefix/cmd/utils.go processFilename():
//   - if a year is found, take everything before it as the title
//   - else if an episode code (SxxExx) is found, take the prefix
//   - replace dots with spaces, apply title case, append episode code if present
func cleanTitle(stem string) string {
	yearMatch := reYear.FindString(stem)
	episode := reEpCode.FindString(stem)

	var title string
	if yearMatch != "" && len(yearMatch) > 4 {
		title = clearDots(yearMatch[:len(yearMatch)-4])
	} else {
		epMatch := reEpFull.FindString(stem)
		if epMatch != "" {
			title = clearDots(epMatch[:len(epMatch)-len(episode)])
		} else {
			title = clearDots(stem)
		}
	}

	if episode != "" {
		ep := strings.ToUpper(episode)
		if idx := strings.Index(strings.ToUpper(title), strings.ToUpper(episode)); idx >= 0 {
			title = title[:idx] + ep
		} else {
			title += " " + ep
		}
	}

	return titleCase(title)
}

func clearDots(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, ".", " "))
}

func titleCase(s string) string {
	prev := true
	runes := []rune(s)
	for i, r := range runes {
		if unicode.IsSpace(r) {
			prev = true
		} else if prev {
			runes[i] = unicode.ToUpper(r)
			prev = false
		}
	}
	return string(runes)
}

const (
	idRoot   = "0"
	idAll    = "1"
	idRecent = "2"
)

// Object is implemented by both Container and Item.
type Object interface {
	GetID() string
	GetParentID() string
	GetTitle() string
}

// Container represents a browsable folder.
type Container struct {
	ID       string
	ParentID string
	Title    string
	children []string
}

func (c *Container) GetID() string       { return c.ID }
func (c *Container) GetParentID() string { return c.ParentID }
func (c *Container) GetTitle() string    { return c.Title }

// Item represents a single video file.
type Item struct {
	ID       string
	ParentID string
	Title    string
	Path     string
	MIMEType string
	Size     int64
}

func (i *Item) GetID() string       { return i.ID }
func (i *Item) GetParentID() string { return i.ParentID }
func (i *Item) GetTitle() string    { return i.Title }

// Library holds an in-memory index of all media objects.
type Library struct {
	mu            sync.RWMutex
	objects       map[string]Object
	containers    map[string]*Container
	recentIDs     []string // IDs of all "Recent" virtual containers
	recentBuckets int      // number of recent buckets (stored for Reload)
	videoCount    int
}

// NewLibrary scans root recursively and builds the media index.
// recentDays controls how many days back the "Recent" virtual folder covers
// (0 = disable Recent). recentBuckets controls how many "Recent" folders are
// created (≥1); multiple buckets let clients force a fresh listing by
// navigating to an unvisited folder.
func NewLibrary(root string, recentDays int, recentBuckets int) (*Library, error) {
	if recentBuckets < 1 {
		recentBuckets = 1
	}
	l := &Library{
		objects:       make(map[string]Object),
		containers:    make(map[string]*Container),
		recentBuckets: recentBuckets,
	}

	rootC := &Container{ID: idRoot, ParentID: "-1", Title: "root"}
	l.objects[idRoot] = rootC
	l.containers[idRoot] = rootC

	allC := &Container{ID: idAll, ParentID: idRoot, Title: "All"}
	l.objects[idAll] = allC
	l.containers[idAll] = allC
	rootC.children = append(rootC.children, idAll)

	for i := 0; i < recentBuckets; i++ {
		id := idRecent
		if i > 0 {
			id = fmt.Sprintf("%s-%d", idRecent, i)
		}
		title := "Recent"
		if recentBuckets > 1 {
			title = fmt.Sprintf("Recent %d", i+1)
		}
		c := &Container{ID: id, ParentID: idRoot, Title: title}
		l.objects[id] = c
		l.containers[id] = c
		l.recentIDs = append(l.recentIDs, id)
		rootC.children = append(rootC.children, id)
	}

	cutoff := time.Time{}
	if recentDays > 0 {
		cutoff = time.Now().AddDate(0, 0, -recentDays)
	}

	if err := l.scan(root, idAll, cutoff, true); err != nil {
		return nil, err
	}
	return l, nil
}

// pathID returns a stable string ID derived from a filesystem path.
func pathID(path string) string {
	h := fnv.New64a()
	if _, err := h.Write([]byte(path)); err != nil {
		slog.Log(context.Background(), loglevel.LevelTrace, "pathID: hash write", "err", err)
	}
	return strconv.FormatUint(h.Sum64(), 10)
}

func (l *Library) scan(dir, parentID string, recentCutoff time.Time, flatten bool) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if entry.IsDir() {
			if flatten {
				if err := l.scan(path, parentID, recentCutoff, flatten); err != nil {
					return err
				}
				continue
			}
			id := pathID(path)
			c := &Container{ID: id, ParentID: parentID, Title: entry.Name()}
			l.mu.Lock()
			l.objects[id] = c
			l.containers[id] = c
			if parent, ok := l.containers[parentID]; ok {
				parent.children = append(parent.children, id)
			}
			l.mu.Unlock()
			if err := l.scan(path, id, recentCutoff, flatten); err != nil {
				return err
			}
		} else {
			mime, ok := videoExts[strings.ToLower(filepath.Ext(entry.Name()))]
			if !ok {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				continue
			}
			id := pathID(path)
			stem := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
			item := &Item{
				ID:       id,
				ParentID: parentID,
				Title:    cleanTitle(stem),
				Path:     path,
				MIMEType: mime,
				Size:     info.Size(),
			}
			l.mu.Lock()
			l.objects[id] = item
			if parent, ok := l.containers[parentID]; ok {
				parent.children = append(parent.children, id)
			}
			if !recentCutoff.IsZero() && !info.ModTime().Before(recentCutoff) {
				for _, rid := range l.recentIDs {
					l.containers[rid].children = append(l.containers[rid].children, id)
				}
			}
			l.videoCount++
			l.mu.Unlock()
		}
	}
	return nil
}

// AllItems returns all video items (flat).
func (l *Library) AllItems() []*Item {
	return l.containerItems(idAll)
}

// RecentItems returns video items from the Recent virtual folder.
func (l *Library) RecentItems() []*Item {
	return l.containerItems(idRecent)
}

func (l *Library) containerItems(containerID string) []*Item {
	l.mu.RLock()
	defer l.mu.RUnlock()
	c, ok := l.containers[containerID]
	if !ok {
		return nil
	}
	result := make([]*Item, 0, len(c.children))
	for _, id := range c.children {
		if item, ok := l.objects[id].(*Item); ok {
			result = append(result, item)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Title < result[j].Title
	})
	return result
}

// VideoCount returns the total number of indexed video files.
func (l *Library) VideoCount() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.videoCount
}

// Get returns the object for a given ID.
func (l *Library) Get(id string) (Object, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	obj, ok := l.objects[id]
	return obj, ok
}

// Children returns the direct children of a container.
func (l *Library) Children(containerID string) []Object {
	l.mu.RLock()
	defer l.mu.RUnlock()
	c, ok := l.containers[containerID]
	if !ok {
		return nil
	}
	result := make([]Object, 0, len(c.children))
	for _, id := range c.children {
		if obj, ok := l.objects[id]; ok {
			result = append(result, obj)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].GetTitle() < result[j].GetTitle()
	})
	return result
}

// Reload rescans the media directory in-place under the write lock.
func (l *Library) Reload(root string, recentDays int) error {
	l.mu.RLock()
	buckets := l.recentBuckets
	l.mu.RUnlock()
	fresh, err := NewLibrary(root, recentDays, buckets)
	if err != nil {
		return err
	}
	l.mu.Lock()
	l.objects = fresh.objects
	l.containers = fresh.containers
	l.recentIDs = fresh.recentIDs
	l.videoCount = fresh.videoCount
	l.mu.Unlock()
	return nil
}

// Watch monitors root for file additions/removals and calls onChange (debounced 2s).
// Subdirectories created at runtime are added to the watch automatically.
func Watch(ctx context.Context, root string, onChange func()) error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}

	// Add root and all existing subdirectories.
	if err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		return watcher.Add(path)
	}); err != nil {
		if cerr := watcher.Close(); cerr != nil {
			slog.Log(ctx, loglevel.LevelTrace, "media watcher: close", "err", cerr)
		}
		return fmt.Errorf("media watcher: walk %q: %w", root, err)
	}

	go func() {
		defer func() {
			if cerr := watcher.Close(); cerr != nil {
				slog.Log(ctx, loglevel.LevelTrace, "media watcher: close", "err", cerr)
			}
		}()
		timer := time.NewTimer(0)
		timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case event, ok := <-watcher.Events:
				if !ok {
					return
				}
				if event.Has(fsnotify.Create) || event.Has(fsnotify.Remove) || event.Has(fsnotify.Rename) {
					// Watch newly created subdirectories.
					if event.Has(fsnotify.Create) {
						if info, err := os.Stat(event.Name); err == nil && info.IsDir() {
							if err := watcher.Add(event.Name); err != nil {
								slog.Warn("media watcher: add dir",
									slog.String("path", event.Name),
									slog.Any("err", err))
							}
						}
					}
					timer.Reset(2 * time.Second)
				}
			case <-timer.C:
				onChange()
			case err, ok := <-watcher.Errors:
				if !ok {
					return
				}
				slog.Warn("media watcher error", slog.Any("err", err))
			}
		}
	}()
	return nil
}

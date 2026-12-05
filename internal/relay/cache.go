package relay

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The cache serves videos to the TVs from disk and downloads them from
// the server ahead of the TV, so a slow or unstable VPN does not stall
// playback. A video is a sparse file plus a bitmap of the 1 MiB blocks
// present. Four workers download runs of up to 8 MiB, in this order:
//
//  1. the block a TV is waiting for;
//  2. the first and last 4 MiB of a video a TV has open, where MP4 and
//     MKV keep their index, which TVs read before they start;
//  3. the 16 MiB ahead of each TV;
//  4. the rest of each video being watched, ahead of the TV first;
//  5. the next episode, once the one being watched is complete.
//
// A TV that asks for bytes not yet here waits for them instead of getting
// an error. Downloads carry X-StreamBox-Prefetch, so the server does not
// count them as watching; the relay reports what the TVs read instead.

const (
	blockSize       = 1 << 20
	runBlocks       = 8
	indexBlocks     = 4
	nearAhead       = 16
	downloadWorkers = 4
	// watchThreshold is how much of a video a TV reads before the whole
	// video downloads: less is a preview or an index read.
	watchThreshold = 8 << 20
	watchingFor    = 30 * time.Minute
	preparedFor    = 5 * time.Minute
	// holdHeadroom: Play on TV starts when the missing bytes would arrive
	// this much faster than needed, so a VPN that slows down for a while
	// does not stall the TV. The server uses the same margin
	// (convertHeadroom).
	holdHeadroom = 1.3
	revalidate   = time.Minute
	// holdLimit is how long a TV's request waits for data before it fails.
	holdLimit = 5 * time.Minute
	// finishedIdle: a video watched to the end leaves the cache after this
	// long unread.
	finishedIdle = 30 * time.Minute
	saveEvery    = 10 * time.Second
	reportChunk  = 4 << 20
	playedLimit  = 4096
	copyBuffer   = 256 << 10
	// infoBase is the base the relay passes to /relay/media when it only
	// needs the title and the next video, not the links.
	infoBase = "http://127.0.0.1"
)

var (
	errNotFound = errors.New("not found")
	errGone     = errors.New("the video changed on the server")
	errStalled  = errors.New("no data from the server")
	validID     = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	// keptHeaders are the server's reply headers the cache replays to TVs.
	keptHeaders = []string{"Content-Type", "Last-Modified", "Etag", "Contentfeatures.dlna.org", "Transfermode.dlna.org"}
)

type bitset []uint64

func newBitset(n int) bitset    { return make(bitset, (n+63)/64) }
func (b bitset) has(i int) bool { return b[i/64]&(1<<(i%64)) != 0 }
func (b bitset) set(i int)      { b[i/64] |= 1 << (i % 64) }
func (b bitset) clear(i int)    { b[i/64] &^= 1 << (i % 64) }

// encode returns the bitset as little-endian bytes, for the record on disk.
func (b bitset) encode() []byte {
	data := make([]byte, 0, len(b)*8)
	for _, word := range b {
		data = binary.LittleEndian.AppendUint64(data, word)
	}
	return data
}

func decodeBits(data []byte, n int) bitset {
	b := newBitset(n)
	for i := range b {
		if len(data) >= (i+1)*8 {
			b[i] = binary.LittleEndian.Uint64(data[i*8:])
		}
	}
	// Blocks past the end do not exist.
	for i := n; i < len(b)*64; i++ {
		b.clear(i)
	}
	return b
}

// entry is one video in the cache.
type entry struct {
	id     string
	size   int64
	blocks int
	header http.Header
	title  string
	next   string

	file  *os.File
	have  bitset
	busy  bitset // blocks a worker is downloading
	count int    // blocks present
	bytes int64  // bytes present
	runs  []*job
	waits map[int]int // block → TVs waiting for it

	playhead  int64
	lastRead  time.Time
	readBytes int64 // read by TVs since lastRead was last older than watchingFor
	readers   int
	prepared  time.Time
	upNext    bool
	finished  bool
	used      time.Time
	checked   time.Time
	described bool
	retryAt   time.Time
	failures  int
	dirty     bool
	gone      bool
	changed   chan struct{}
	announced map[string]time.Time
}

func (e *entry) blockLen(b int) int64 {
	return min(int64(blockSize), e.size-int64(b)*blockSize)
}

// inUse reports whether a TV has the video open or is about to.
func (e *entry) inUse(now time.Time) bool {
	return e.readers > 0 || now.Sub(e.prepared) < preparedFor
}

// watching reports whether a TV is watching the video, so all of it
// should download.
func (e *entry) watching(now time.Time) bool {
	if now.Sub(e.prepared) < preparedFor {
		return true
	}
	return e.readBytes >= watchThreshold && (e.readers > 0 || now.Sub(e.lastRead) < watchingFor)
}

func (e *entry) complete() bool { return e.count == e.blocks }

// available returns how many bytes from pos are present, 0 when the byte
// at pos is not.
func (e *entry) available(pos int64) int64 {
	b := int(pos / blockSize)
	if b < e.blocks && e.have.has(b) {
		end := b + 1
		for end < e.blocks && end < b+4 && e.have.has(end) {
			end++
		}
		return min(int64(end)*blockSize, e.size) - pos
	}
	for _, run := range e.runs {
		if start := int64(run.first) * blockSize; pos >= start && pos < run.cur {
			return run.cur - pos
		}
	}
	return 0
}

func (e *entry) broadcast() {
	close(e.changed)
	e.changed = make(chan struct{})
}

// job downloads blocks [first, last) of a video, or opens a video when
// open is set.
type job struct {
	e     *entry
	first int
	last  int
	cur   int64 // bytes written up to here
	done  int   // blocks completed
	open  string
}

// playedEvent is a range of a video a TV read, for /relay/played.
type playedEvent struct {
	Client string `json:"client"`
	ID     string `json:"id"`
	Offset int64  `json:"offset"`
	Length int64  `json:"length"`
}

// Cache is the read-ahead cache. Start runs its workers.
type Cache struct {
	dir   string
	limit int64
	up    *upstream
	// onPlay, when set, runs when a TV starts watching a video.
	onPlay func(client, id, title string)

	client  *http.Client
	buffers sync.Pool

	mu         sync.Mutex
	files      map[string]*entry
	opening    map[string]bool
	openFailed map[string]time.Time
	played     []playedEvent
	total      int64
	wake       chan struct{}
	downloaded int64 // bytes since the last speed sample
	sampleBusy bool

	wg sync.WaitGroup
}

// NewCache opens the cache in dir, keeping at most limit bytes of video,
// and loads what an earlier run left there.
func newCache(dir string, limit int64, up *upstream) (*Cache, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	c := &Cache{
		dir: dir, limit: limit, up: up,
		client:     &http.Client{Transport: up.transport},
		files:      make(map[string]*entry),
		opening:    make(map[string]bool),
		openFailed: make(map[string]time.Time),
		wake:       make(chan struct{}, 1),
	}
	c.buffers.New = func() any { buffer := make([]byte, copyBuffer); return &buffer }
	c.load()
	return c, nil
}

// record is an entry on disk, next to its data file.
type record struct {
	ID       string      `json:"id"`
	Size     int64       `json:"size"`
	Header   http.Header `json:"header"`
	Title    string      `json:"title,omitempty"`
	Next     string      `json:"next,omitempty"`
	Have     []byte      `json:"have"`
	Used     time.Time   `json:"used"`
	Finished bool        `json:"finished,omitempty"`
}

func (c *Cache) path(id, ext string) string { return filepath.Join(c.dir, id+ext) }

// load reads the entries an earlier run saved and removes files that do
// not belong to one.
func (c *Cache) load() {
	names, err := os.ReadDir(c.dir)
	if err != nil {
		slog.Warn("read relay cache", "dir", c.dir, "err", err)
		return
	}
	for _, name := range names {
		id, ok := strings.CutSuffix(name.Name(), ".json")
		if !ok || !validID.MatchString(id) {
			continue
		}
		e, err := c.loadEntry(id)
		if err != nil {
			slog.Debug("drop cached video", "id", id, "err", err)
			c.removeFiles(id)
			continue
		}
		c.files[id] = e
		c.total += e.bytes
	}
	for _, name := range names {
		id, _, _ := strings.Cut(name.Name(), ".")
		if _, kept := c.files[id]; !kept {
			_ = os.Remove(filepath.Join(c.dir, name.Name()))
		}
	}
}

func (c *Cache) loadEntry(id string) (*entry, error) {
	data, err := os.ReadFile(c.path(id, ".json"))
	if err != nil {
		return nil, err
	}
	var rec record
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, err
	}
	if rec.ID != id || rec.Size < 0 {
		return nil, errors.New("bad record")
	}
	file, err := os.OpenFile(c.path(id, ".data"), os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if info, err := file.Stat(); err != nil || info.Size() != rec.Size {
		_ = file.Close()
		return nil, errors.New("data file has the wrong size")
	}
	e := newEntry(id, rec.Size, rec.Header, file)
	e.title, e.next, e.used, e.finished = rec.Title, rec.Next, rec.Used, rec.Finished
	e.described = rec.Title != ""
	e.have = decodeBits(rec.Have, e.blocks)
	for b := 0; b < e.blocks; b++ {
		if e.have.has(b) {
			e.count++
			e.bytes += e.blockLen(b)
		}
	}
	return e, nil
}

func newEntry(id string, size int64, header http.Header, file *os.File) *entry {
	blocks := int((size + blockSize - 1) / blockSize)
	return &entry{
		id: id, size: size, blocks: blocks, header: header, file: file,
		have: newBitset(blocks), busy: newBitset(blocks),
		waits: make(map[int]int), changed: make(chan struct{}),
		announced: make(map[string]time.Time), used: time.Now(),
	}
}

func (c *Cache) removeFiles(id string) {
	for _, ext := range []string{".json", ".data", ".json.tmp"} {
		if err := os.Remove(c.path(id, ext)); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Debug("remove cached video", "id", id, "err", err)
		}
	}
}

// removeLocked drops an entry and its files; readers still holding it fail.
func (c *Cache) removeLocked(e *entry) {
	if e.gone {
		return
	}
	e.gone = true
	if c.files[e.id] == e {
		delete(c.files, e.id)
	}
	c.total -= e.bytes
	e.broadcast()
	_ = e.file.Close()
	c.removeFiles(e.id)
}

// Start runs the download workers and the saver until ctx is done.
func (c *Cache) Start(ctx context.Context) {
	for i := 0; i < downloadWorkers; i++ {
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			c.work(ctx)
		}()
	}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		ticker := time.NewTicker(saveEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.sweep(time.Now())
				c.save()
			}
		}
	}()
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.measure(ctx)
	}()
}

// Close waits for the workers to stop and saves what is cached. Cancel
// Start's context first.
func (c *Cache) Close() {
	c.wg.Wait()
	c.save()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range c.files {
		_ = e.file.Close()
	}
}

func (c *Cache) kick() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *Cache) work(ctx context.Context) {
	idle := time.NewTicker(time.Second)
	defer idle.Stop()
	for ctx.Err() == nil {
		c.mu.Lock()
		j := c.nextJob(time.Now())
		c.mu.Unlock()
		if j == nil {
			select {
			case <-ctx.Done():
			case <-c.wake:
			case <-idle.C:
			}
			continue
		}
		// There may be more work for the other workers.
		c.kick()
		c.run(ctx, j)
	}
}

// claim reserves up to max blocks from block b for a download.
func (c *Cache) claim(e *entry, b, max int) *job {
	if b < 0 || b >= e.blocks || e.have.has(b) || e.busy.has(b) || max <= 0 {
		return nil
	}
	last := b + 1
	for last < e.blocks && last-b < max && !e.have.has(last) && !e.busy.has(last) {
		last++
	}
	for i := b; i < last; i++ {
		e.busy.set(i)
	}
	j := &job{e: e, first: b, last: last, cur: int64(b) * blockSize}
	e.runs = append(e.runs, j)
	return j
}

// fill claims the first missing blocks ahead of the playhead, then from
// the start.
func (c *Cache) fill(e *entry) *job {
	start := int(e.playhead / blockSize)
	for b := start; b < e.blocks; b++ {
		if j := c.claim(e, b, runBlocks); j != nil {
			return j
		}
	}
	for b := 0; b < start && b < e.blocks; b++ {
		if j := c.claim(e, b, runBlocks); j != nil {
			return j
		}
	}
	return nil
}

// nextJob picks the next download, in the order the package comment
// gives. Call with c.mu held.
func (c *Cache) nextJob(now time.Time) *job {
	entries := make([]*entry, 0, len(c.files))
	for _, e := range c.files {
		if !now.Before(e.retryAt) {
			entries = append(entries, e)
		}
	}
	recent := func(e *entry) time.Time {
		if e.prepared.After(e.lastRead) {
			return e.prepared
		}
		return e.lastRead
	}
	sort.Slice(entries, func(i, j int) bool { return recent(entries[i]).After(recent(entries[j])) })
	for _, e := range entries {
		for b := range e.waits {
			if j := c.claim(e, b, runBlocks); j != nil {
				return j
			}
		}
	}
	for _, e := range entries {
		if !e.inUse(now) {
			continue
		}
		for b := 0; b < min(indexBlocks, e.blocks); b++ {
			if j := c.claim(e, b, indexBlocks-b); j != nil {
				return j
			}
		}
		for b := max(0, e.blocks-indexBlocks); b < e.blocks; b++ {
			if j := c.claim(e, b, e.blocks-b); j != nil {
				return j
			}
		}
	}
	for _, e := range entries {
		if !e.inUse(now) {
			continue
		}
		start := int(e.playhead / blockSize)
		for b := start; b < min(e.blocks, start+nearAhead); b++ {
			if j := c.claim(e, b, runBlocks); j != nil {
				return j
			}
		}
	}
	for _, e := range entries {
		if e.watching(now) && !e.complete() {
			c.trimLocked(now, runBlocks*blockSize)
			if j := c.fill(e); j != nil {
				return j
			}
		}
	}
	for _, e := range entries {
		if !e.watching(now) || !e.complete() || e.next == "" {
			continue
		}
		next := c.files[e.next]
		if next == nil {
			if !c.opening[e.next] && now.Sub(c.openFailed[e.next]) > time.Minute {
				c.opening[e.next] = true
				return &job{open: e.next}
			}
			continue
		}
		if next.finished || next.complete() || now.Before(next.retryAt) {
			continue
		}
		// The next episode only takes free space or old videos' space.
		if !c.trimLocked(now, next.size-next.bytes) {
			continue
		}
		next.upNext = true
		if j := c.fill(next); j != nil {
			return j
		}
	}
	return nil
}

// protected reports whether an entry must stay in the cache.
func (e *entry) protected(now time.Time) bool {
	return e.readers > 0 || len(e.runs) > 0 || len(e.waits) > 0 || e.inUse(now) || e.watching(now) || e.upNext && !e.finished
}

// trimLocked removes the least recently used videos until need more bytes
// fit under the limit, videos watched to the end first. It reports
// whether they fit.
func (c *Cache) trimLocked(now time.Time, need int64) bool {
	for c.total+need > c.limit {
		var victim *entry
		for _, e := range c.files {
			if e.protected(now) {
				continue
			}
			if victim == nil || e.finished && !victim.finished || e.finished == victim.finished && e.used.Before(victim.used) {
				victim = e
			}
		}
		if victim == nil {
			return false
		}
		slog.Debug("relay cache: evict", "id", victim.id, "title", victim.title, "bytes", victim.bytes)
		c.removeLocked(victim)
	}
	return true
}

// sweep removes videos watched to the end that nobody read for a while.
func (c *Cache) sweep(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range c.files {
		if e.finished && !e.protected(now) && now.Sub(e.lastRead) > finishedIdle && now.Sub(e.used) > finishedIdle {
			slog.Debug("relay cache: remove watched video", "id", e.id, "title", e.title)
			c.removeLocked(e)
		}
	}
}

func (c *Cache) run(ctx context.Context, j *job) {
	if j.open != "" {
		e, err := c.open(ctx, j.open)
		c.mu.Lock()
		delete(c.opening, j.open)
		if err != nil {
			c.openFailed[j.open] = time.Now()
		} else {
			e.upNext = true
		}
		c.mu.Unlock()
		c.kick()
		return
	}
	err := c.fetch(ctx, j)
	c.mu.Lock()
	defer c.mu.Unlock()
	e := j.e
	for b := j.first + j.done; b < j.last; b++ {
		e.busy.clear(b)
	}
	for i, run := range e.runs {
		if run == j {
			e.runs = append(e.runs[:i], e.runs[i+1:]...)
			break
		}
	}
	switch {
	case err == nil:
		e.failures, e.retryAt = 0, time.Time{}
	case errors.Is(err, errGone) || errors.Is(err, errNotFound):
		c.removeLocked(e)
	case ctx.Err() == nil:
		e.failures++
		backoff := min(30*time.Second, 500*time.Millisecond<<min(e.failures, 6))
		e.retryAt = time.Now().Add(backoff)
		slog.Debug("relay cache: download failed", "id", e.id, "err", err, "retry_in", backoff)
	}
	if !e.gone {
		e.broadcast()
	}
	c.trimLocked(time.Now(), 0)
}

// fetch downloads a job's blocks into the data file.
func (c *Cache) fetch(ctx context.Context, j *job) error {
	e := j.e
	start, end := int64(j.first)*blockSize, min(int64(j.last)*blockSize, e.size)
	req, err := c.up.newRequest(ctx, http.MethodGet, "/files/"+e.id, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end-1))
	req.Header.Set(prefetchHeader, "1")
	resp, err := c.up.do(c.client, req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusPartialContent:
		first, last, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if ok && total != e.size {
			return errGone
		}
		if !ok || first != start || last != end-1 {
			return fmt.Errorf("the server sent %q for bytes %d-%d", resp.Header.Get("Content-Range"), start, end-1)
		}
	case http.StatusOK:
		if resp.ContentLength != e.size {
			return errGone
		}
		if start != 0 {
			return errors.New("the server ignored the range")
		}
	case http.StatusNotFound, http.StatusGone:
		return errNotFound
	case http.StatusRequestedRangeNotSatisfiable:
		return errGone
	default:
		return fmt.Errorf("the server answered %s", resp.Status)
	}
	bufferPointer := c.buffers.Get().(*[]byte)
	defer c.buffers.Put(bufferPointer)
	buffer := *bufferPointer
	pos := start
	for pos < end {
		want := min(int64(len(buffer)), end-pos)
		n, readErr := io.ReadAtLeast(resp.Body, buffer[:want], int(min(want, 64<<10)))
		if n > 0 {
			if _, err := e.file.WriteAt(buffer[:n], pos); err != nil {
				return fmt.Errorf("write the cache: %w", err)
			}
			pos += int64(n)
			c.progress(j, pos, n)
		}
		if readErr != nil {
			if pos < end {
				return readErr
			}
			break
		}
	}
	return nil
}

// progress records a job's bytes, marks its complete blocks and wakes the
// TVs waiting for them.
func (c *Cache) progress(j *job, pos int64, n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := j.e
	j.cur = pos
	c.downloaded += int64(n)
	for b := j.first + j.done; b < j.last && (int64(b)*blockSize+e.blockLen(b) <= pos); b++ {
		e.busy.clear(b)
		if !e.have.has(b) {
			e.have.set(b)
			e.count++
			e.bytes += e.blockLen(b)
			c.total += e.blockLen(b)
		}
		j.done++
		e.dirty = true
	}
	if !e.gone {
		e.broadcast()
	}
}

// parseContentRange parses "bytes first-last/total".
func parseContentRange(value string) (first, last, total int64, ok bool) {
	rest, found := strings.CutPrefix(value, "bytes ")
	if !found {
		return 0, 0, 0, false
	}
	span, size, found := strings.Cut(rest, "/")
	if !found {
		return 0, 0, 0, false
	}
	from, to, found := strings.Cut(span, "-")
	if !found {
		return 0, 0, 0, false
	}
	var err1, err2, err3 error
	first, err1 = strconv.ParseInt(from, 10, 64)
	last, err2 = strconv.ParseInt(to, 10, 64)
	total, err3 = strconv.ParseInt(size, 10, 64)
	return first, last, total, err1 == nil && err2 == nil && err3 == nil && first <= last && last < total
}

// measure updates the link speed from the downloads every two seconds
// while the workers are busy.
func (c *Cache) measure(ctx context.Context) {
	const every = 2 * time.Second
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		c.mu.Lock()
		bytes := c.downloaded
		c.downloaded = 0
		busy := 0
		for _, e := range c.files {
			busy += len(e.runs)
		}
		wasBusy := c.sampleBusy
		c.sampleBusy = busy > 0
		c.mu.Unlock()
		// Only a window busy from start to end shows the link's speed.
		if !wasBusy || busy == 0 || bytes == 0 {
			continue
		}
		sample := float64(bytes) * 8 / every.Seconds()
		if old := c.up.Speed(); old > 0 {
			sample = 0.6*old + 0.4*sample
		}
		c.up.setSpeed(sample)
	}
}

// head describes a video from the server's reply headers.
func (c *Cache) head(ctx context.Context, id string) (int64, http.Header, error) {
	req, err := c.up.newRequest(ctx, http.MethodHead, "/files/"+id, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set(prefetchHeader, "1")
	req.Header.Set("getcontentFeatures.dlna.org", "1")
	resp, err := c.up.do(c.client, req)
	if err != nil {
		return 0, nil, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return 0, nil, errNotFound
	}
	if resp.StatusCode != http.StatusOK || resp.ContentLength < 0 {
		return 0, nil, fmt.Errorf("the server answered %s", resp.Status)
	}
	header := make(http.Header)
	for _, name := range keptHeaders {
		if value := resp.Header.Values(name); len(value) > 0 {
			header[http.CanonicalHeaderKey(name)] = value
		}
	}
	return resp.ContentLength, header, nil
}

// open returns the cache entry for a video, creating it from the server's
// description. While the server does not answer, it returns what is cached.
func (c *Cache) open(ctx context.Context, id string) (*entry, error) {
	if !validID.MatchString(id) {
		return nil, errNotFound
	}
	now := time.Now()
	c.mu.Lock()
	e := c.files[id]
	// Check a cached video against the server once a minute, and not while
	// the server does not answer: then play what is here at once.
	if e != nil && (now.Sub(e.checked) < revalidate || !c.up.down().IsZero()) {
		e.used = now
		c.mu.Unlock()
		return e, nil
	}
	c.mu.Unlock()
	headCtx := ctx
	if e != nil {
		var cancel context.CancelFunc
		headCtx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	size, header, err := c.head(headCtx, id)
	c.mu.Lock()
	defer c.mu.Unlock()
	e = c.files[id]
	switch {
	case errors.Is(err, errNotFound):
		if e != nil {
			c.removeLocked(e)
		}
		return nil, errNotFound
	case err != nil && e != nil:
		e.used = now
		return e, nil
	case err != nil:
		return nil, err
	}
	if e != nil && (e.size != size || e.header.Get("Last-Modified") != header.Get("Last-Modified")) {
		slog.Debug("relay cache: video changed on the server", "id", id)
		c.removeLocked(e)
		e = nil
	}
	if e == nil {
		file, err := os.OpenFile(c.path(id, ".data"), os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			return nil, fmt.Errorf("create the cache file: %w", err)
		}
		if err := file.Truncate(size); err != nil {
			_ = file.Close()
			return nil, fmt.Errorf("size the cache file: %w", err)
		}
		e = newEntry(id, size, header, file)
		e.dirty = true
		c.files[id] = e
	}
	e.checked, e.used = now, now
	if !e.described {
		e.described = true
		go c.describe(id)
	}
	return e, nil
}

// describe fetches a video's title and the video after it.
func (c *Cache) describe(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), apiTimeout)
	defer cancel()
	var info struct {
		Title string `json:"title"`
		Next  string `json:"next"`
	}
	err := c.up.call(ctx, http.MethodGet, mediaPath(id, infoBase, "original"), nil, &info)
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.files[id]
	if e == nil {
		return
	}
	if err != nil {
		e.described = false
		return
	}
	e.title, e.next, e.dirty = info.Title, info.Next, true
	c.kick()
}

// name returns a video's title, or its ID while unknown.
func (e *entry) name() string {
	if e.title != "" {
		return e.title
	}
	return "video " + e.id
}

// wait blocks until the byte at pos is present and returns how many bytes
// from pos are. It marks pos as the TV's position.
func (c *Cache) wait(ctx context.Context, e *entry, pos int64) (int64, error) {
	var timer *time.Timer
	c.mu.Lock()
	defer c.mu.Unlock()
	waiting := -1
	defer func() {
		if waiting >= 0 {
			if e.waits[waiting]--; e.waits[waiting] <= 0 {
				delete(e.waits, waiting)
			}
		}
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		if e.gone {
			return 0, errGone
		}
		e.playhead, e.lastRead = pos, time.Now()
		if n := e.available(pos); n > 0 {
			return n, nil
		}
		if waiting < 0 {
			waiting = int(pos / blockSize)
			e.waits[waiting]++
			// A TV waits now, so retry a failing download at once.
			e.retryAt = time.Time{}
			c.kick()
		}
		if timer == nil {
			timer = time.NewTimer(holdLimit)
		}
		changed := e.changed
		c.mu.Unlock()
		var err error
		select {
		case <-changed:
		case <-ctx.Done():
			err = ctx.Err()
		case <-timer.C:
			err = errStalled
		}
		c.mu.Lock()
		if err != nil {
			return 0, err
		}
	}
}

// newReader returns a reader over a video for a TV's request.
func (c *Cache) newReader(ctx context.Context, e *entry, client string) *reader {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !e.lastRead.IsZero() && time.Since(e.lastRead) > watchingFor && e.readers == 0 {
		e.readBytes = 0
	}
	e.readers++
	e.used = time.Now()
	return &reader{c: c, e: e, ctx: ctx, client: client, runStart: -1}
}

// reader serves a cached video to http.ServeContent, waiting for data that
// has not arrived, and records what the TV read.
type reader struct {
	c        *Cache
	e        *entry
	ctx      context.Context
	client   string
	pos      int64
	runStart int64 // start of the bytes read and not yet recorded, or -1
	runEnd   int64
}

func (r *reader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += r.pos
	case io.SeekEnd:
		offset += r.e.size
	}
	if offset < 0 {
		return 0, errors.New("seek before the start")
	}
	r.pos = offset
	return offset, nil
}

func (r *reader) Read(p []byte) (int, error) {
	if r.pos >= r.e.size {
		return 0, io.EOF
	}
	available, err := r.c.wait(r.ctx, r.e, r.pos)
	if err != nil {
		return 0, err
	}
	if int64(len(p)) > available {
		p = p[:available]
	}
	n, err := r.e.file.ReadAt(p, r.pos)
	if n > 0 {
		if r.runStart < 0 || r.runEnd != r.pos {
			r.flush()
			r.runStart = r.pos
		}
		r.runEnd = r.pos + int64(n)
		if r.runEnd-r.runStart >= reportChunk {
			r.flush()
		}
	}
	r.pos += int64(n)
	if errors.Is(err, io.EOF) && n > 0 {
		err = nil
	}
	return n, err
}

// flush records the bytes read since the last flush.
func (r *reader) flush() {
	if r.runStart < 0 || r.runEnd <= r.runStart {
		r.runStart = -1
		return
	}
	r.c.record(r.e, r.client, r.runStart, r.runEnd-r.runStart)
	r.runStart = -1
}

// Close records the rest of what the TV read and releases the video.
func (r *reader) Close() {
	r.flush()
	r.c.mu.Lock()
	r.e.readers--
	r.c.mu.Unlock()
}

// record notes bytes a TV read, for the server's watch history.
func (c *Cache) record(e *entry, client string, offset, length int64) {
	c.mu.Lock()
	before := e.readBytes
	e.readBytes += length
	if len(c.played) >= playedLimit {
		c.played = c.played[1:]
	}
	c.played = append(c.played, playedEvent{Client: client, ID: e.id, Offset: offset, Length: length})
	announce := before < watchThreshold && e.readBytes >= watchThreshold && time.Since(e.announced[client]) > watchingFor
	if announce {
		e.announced[client] = time.Now()
	}
	onPlay, title := c.onPlay, e.name()
	c.mu.Unlock()
	if announce {
		c.kick()
		if onPlay != nil {
			onPlay(client, e.id, title)
		}
	}
}

// takePlayed returns and forgets the ranges the TVs read.
func (c *Cache) takePlayed() []playedEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	events := c.played
	c.played = nil
	return events
}

// returnPlayed puts back ranges the server did not take.
func (c *Cache) returnPlayed(events []playedEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.played = append(events, c.played...)
	if extra := len(c.played) - playedLimit; extra > 0 {
		c.played = c.played[extra:]
	}
}

// markFinished records videos the server marked watched to the end and
// returns the titles of those not marked before.
func (c *Cache) markFinished(ids []string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var titles []string
	for _, id := range ids {
		if e := c.files[id]; e != nil && !e.finished {
			e.finished, e.dirty = true, true
			titles = append(titles, e.name())
		}
	}
	return titles
}

// Prepare starts downloading a video before it goes to a TV and waits up
// to 15 seconds for its first and last blocks: Samsung TVs give up at once
// when the first bytes are slow.
func (c *Cache) Prepare(ctx context.Context, id string) {
	e, err := c.open(ctx, id)
	if err != nil {
		return
	}
	c.mu.Lock()
	e.prepared, e.playhead, e.retryAt = time.Now(), 0, time.Time{}
	c.mu.Unlock()
	c.kick()
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	for {
		c.mu.Lock()
		ready := e.gone || e.blocks == 0 || e.have.has(0) && e.have.has(e.blocks-1)
		changed := e.changed
		c.mu.Unlock()
		if ready {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return
		case <-timer.C:
			return
		}
	}
}

// Hold keeps a video downloading for a TV that will play it from the
// start, and returns how long the TV should wait so that playback does not
// catch up with the download: see startDelay. 0 when it can start now or
// the wait is unknown.
func (c *Cache) Hold(ctx context.Context, id string, duration, speed float64) time.Duration {
	e, err := c.open(ctx, id)
	if err != nil {
		return 0
	}
	c.mu.Lock()
	e.prepared, e.playhead, e.retryAt = time.Now(), 0, time.Time{}
	missing := e.size - e.bytes
	c.mu.Unlock()
	c.kick()
	return startDelay(missing, duration, speed)
}

// startDelay is how long playback of a video lasting duration seconds
// should wait for its missing bytes, arriving at speed bits per second:
// the time they take, with holdHeadroom for a VPN that varies, less the
// duration. 0 when it is not positive or unknown.
func startDelay(missing int64, duration, speed float64) time.Duration {
	if missing <= 0 || duration <= 0 || speed <= 0 {
		return 0
	}
	wait := float64(missing)*8*holdHeadroom/speed - duration
	if wait <= 0 {
		return 0
	}
	return time.Duration(wait * float64(time.Second))
}

// Stats returns the bytes of video in the cache and how many videos are
// complete.
func (c *Cache) Stats() (cached int64, ready int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range c.files {
		if e.complete() {
			ready++
		}
	}
	return c.total, ready
}

// save writes the entries that changed: data first, then the bitmap that
// says it is there.
func (c *Cache) save() {
	type pending struct {
		e   *entry
		rec record
	}
	c.mu.Lock()
	var list []pending
	for _, e := range c.files {
		if !e.dirty || e.gone {
			continue
		}
		e.dirty = false
		list = append(list, pending{e, record{
			ID: e.id, Size: e.size, Header: e.header, Title: e.title, Next: e.next,
			Have: e.have.encode(), Used: e.used, Finished: e.finished,
		}})
	}
	c.mu.Unlock()
	for _, item := range list {
		if err := c.write(item.e, item.rec); err != nil {
			slog.Warn("save the relay cache", "id", item.e.id, "err", err)
		}
	}
}

func (c *Cache) write(e *entry, rec record) error {
	if err := e.file.Sync(); err != nil {
		return err
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp := c.path(e.id, ".json.tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, c.path(e.id, ".json"))
}

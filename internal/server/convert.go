package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"streambox/internal/media"
)

// Converted streams are for a relay's TVs when its VPN is slower than a
// file and the person pressing Play on TV asks for a lower quality rather
// than wait for the buffer (the relay's default): the video converted to
// H.264 and AAC in MPEG-TS at one quality level, made while it is sent.
// TCP back-pressure paces FFmpeg, so it runs only as far ahead as the
// buffers on the way. TVs seek by time (DLNA TimeSeekRange), which starts a
// new stream.

const (
	convertPrefix = "/convert/"
	// convertLimit is how many converted streams run at once; a seek
	// briefly overlaps the old stream and its replacement.
	convertLimit     = 2
	convertWait      = 5 * time.Second
	convertAudioBits = 160_000
	convertMIME      = "video/mpeg"
	// OP=10: time seek, no byte ranges; CI=1: converted content.
	convertFeatures = "DLNA.ORG_OP=10;DLNA.ORG_CI=1;DLNA.ORG_FLAGS=01700000000000000000000000000000"
	// convertHeadroom: the original plays without a wait when the link
	// carries this many times its bitrate, which leaves room for the link
	// to vary. The relays use the same margin for their buffer.
	convertHeadroom = 1.3
	// convertBudgetShare is the share of the link a converted level may use.
	convertBudgetShare = 0.7
	// convertProbeRetry is how long a file that ffprobe failed on is left
	// alone.
	convertProbeRetry = 10 * time.Minute
	timeSeekHeader    = "TimeSeekRange.dlna.org"
	// qualityLower asks /relay/media for the best level the relay's link
	// carries.
	qualityLower = "lower"
)

var errBadTimeSeek = errors.New("invalid TimeSeekRange")

// convertLevelFor picks the level to convert a file to for a link of the
// given speed in bits per second. It converts only when the original does
// not fit with convertHeadroom; then it picks the best level that fits in
// convertBudgetShare of the link, is smaller than the original and not
// taller than its picture, or the lowest level when none fits.
func convertLevelFor(info playbackInfo, speed float64) (playbackLevel, bool) {
	if speed <= 0 || info.Bitrate <= 0 || info.Duration <= 0 || speed >= convertHeadroom*info.Bitrate {
		return playbackLevel{}, false
	}
	lowest := playbackLevels[len(playbackLevels)-1]
	for _, level := range playbackLevels {
		bits := float64(level.Bits + convertAudioBits)
		taller := info.Video.Height > 0 && level.Height > info.Video.Height && level != lowest
		if !taller && bits <= speed*convertBudgetShare && bits < info.Bitrate {
			return level, true
		}
	}
	if float64(lowest.Bits+convertAudioBits) < info.Bitrate {
		return lowest, true
	}
	return playbackLevel{}, false
}

// convertNote tells the person who pressed Play on TV why the TV gets a
// converted stream.
func convertNote(level playbackLevel, info playbackInfo, speed float64) string {
	return fmt.Sprintf("Playing at %s: the connection carries %.1f Mbps and the original needs %.1f Mbps.",
		level.Name, speed/1e6, info.Bitrate/1e6)
}

// parseTimeSeek returns the start of a DLNA TimeSeekRange header,
// npt=START-[END], with START in seconds or as H:MM:SS(.sss).
func parseTimeSeek(header string) (float64, error) {
	spec, ok := strings.CutPrefix(strings.TrimSpace(header), "npt=")
	if !ok {
		return 0, errBadTimeSeek
	}
	start, _, ok := strings.Cut(spec, "-")
	if !ok {
		return 0, errBadTimeSeek
	}
	seconds := 0.0
	parts := strings.Split(strings.TrimSpace(start), ":")
	if len(parts) != 1 && len(parts) != 3 {
		return 0, errBadTimeSeek
	}
	for _, part := range parts {
		value, err := strconv.ParseFloat(part, 64)
		if err != nil || value < 0 {
			return 0, errBadTimeSeek
		}
		seconds = seconds*60 + value
	}
	return seconds, nil
}

func formatNPT(seconds float64) string { return strconv.FormatFloat(seconds, 'f', 3, 64) }

// didlDuration formats a duration for a DIDL-Lite res element, H:MM:SS.mmm.
func didlDuration(seconds float64) string {
	ms := int64(seconds*1000 + 0.5)
	return fmt.Sprintf("%d:%02d:%02d.%03d", ms/3_600_000, ms/60_000%60, ms/1000%60, ms%1000)
}

// serveConverted serves /convert/<level>/<id>.
func (s *Server) serveConverted(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	levelName, id, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, convertPrefix), "/")
	level, ok := findPlaybackLevel(levelName)
	obj, found := s.cfg.Library.Get(id)
	item, isItem := obj.(*media.Item)
	if !ok || levelName == "" || levelName == "original" || !found || !isItem {
		http.NotFound(w, r)
		return
	}
	noteFile(r, item.Path)
	if s.playback.ffmpeg == "" {
		http.Error(w, "Install FFmpeg on the server to convert videos.", http.StatusServiceUnavailable)
		return
	}
	info, err := s.playback.inspect(r.Context(), item.Path)
	if err != nil || info.Duration <= 0 {
		slog.Warn("converted stream: inspect video", "path", item.Path, "err", err)
		http.Error(w, "This video cannot be converted.", http.StatusInternalServerError)
		return
	}
	start := 0.0
	if header := r.Header.Get(timeSeekHeader); header != "" {
		if start, err = parseTimeSeek(header); err != nil || start >= info.Duration {
			http.Error(w, "invalid time seek", http.StatusRequestedRangeNotSatisfiable)
			return
		}
	}
	h := w.Header()
	h.Set("Content-Type", convertMIME)
	h.Set("contentFeatures.dlna.org", convertFeatures)
	h.Set("transferMode.dlna.org", "Streaming")
	h.Set("Accept-Ranges", "none")
	h.Set("availableSeekRange.dlna.org", "1 npt=0.000-"+formatNPT(info.Duration))
	if r.Header.Get(timeSeekHeader) != "" {
		h.Set(timeSeekHeader, fmt.Sprintf("npt=%s-%s/%s", formatNPT(start), formatNPT(info.Duration), formatNPT(info.Duration)))
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	wait := time.NewTimer(convertWait)
	defer wait.Stop()
	select {
	case s.converts <- struct{}{}:
		defer func() { <-s.converts }()
	case <-wait.C:
		http.Error(w, "The server is converting other videos; try again in a minute.", http.StatusServiceUnavailable)
		return
	case <-r.Context().Done():
		return
	}
	s.streamConverted(w, r, item, info, start, level)
}

// streamConverted tries VA-API, VA-API with software decoding, then
// software encoding, until one produces output; after that a failure only
// ends the stream.
func (s *Server) streamConverted(w http.ResponseWriter, r *http.Request, item *media.Item, info playbackInfo, start float64, level playbackLevel) {
	modes := []string{"software"}
	if s.playback.device != "" {
		modes = []string{"vaapi", "vaapi-upload", "software"}
	}
	credit := s.convertWatchCredit(r, item, info, start)
	var lastErr error
	for _, mode := range modes {
		started, err := s.runConvert(w, r, convertArgs(item.Path, s.playback.device, mode, info, start, level), credit)
		if started || r.Context().Err() != nil {
			if err != nil && r.Context().Err() == nil {
				slog.Warn("converted stream interrupted", "path", item.Path, "mode", mode, "err", err)
			}
			return
		}
		lastErr = err
		slog.Warn("converted stream attempt failed", "path", item.Path, "mode", mode, "err", err)
	}
	slog.Error("convert video", "path", item.Path, "err", lastErr)
	http.Error(w, "The server could not convert this video.", http.StatusInternalServerError)
}

// runConvert runs FFmpeg once and copies its output to w. It reports
// whether any output went out: before that, the caller may try another
// mode.
func (s *Server) runConvert(w http.ResponseWriter, r *http.Request, args []string, credit func(float64)) (bool, error) {
	cmd := exec.CommandContext(r.Context(), s.playback.ffmpeg, args...)
	progress := &convertProgress{onTime: credit}
	cmd.Stderr = progress
	out, err := cmd.StdoutPipe()
	if err != nil {
		return false, fmt.Errorf("converter output: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return false, fmt.Errorf("start converter: %w", err)
	}
	buf := make([]byte, 64<<10)
	n, readErr := io.ReadAtLeast(out, buf, 1)
	if n == 0 {
		_, _ = io.Copy(io.Discard, out)
		waitErr := cmd.Wait()
		addRequestCPU(r.Context(), cmd.ProcessState)
		return false, fmt.Errorf("converter produced nothing: %w: %s", errors.Join(readErr, waitErr), strings.TrimSpace(progress.log()))
	}
	w.WriteHeader(http.StatusOK)
	_, writeErr := w.Write(buf[:n])
	if writeErr == nil {
		_ = http.NewResponseController(w).Flush()
		_, writeErr = io.CopyBuffer(w, out, buf)
	}
	if writeErr != nil {
		// The TV went away or seeks elsewhere: stop converting for it.
		_ = cmd.Process.Kill()
		_, _ = io.Copy(io.Discard, out)
	}
	waitErr := cmd.Wait()
	addRequestCPU(r.Context(), cmd.ProcessState)
	if writeErr != nil || r.Context().Err() != nil {
		return true, nil
	}
	if waitErr != nil {
		return true, fmt.Errorf("converter: %w: %s", waitErr, strings.TrimSpace(progress.log()))
	}
	return true, nil
}

// convertWatchCredit returns a function that credits converted playback
// to the watch tracker as if the TV had read the original file: FFmpeg's
// output position, which back-pressure keeps near the TV's, maps to the
// same share of the file.
func (s *Server) convertWatchCredit(r *http.Request, item *media.Item, info playbackInfo, start float64) func(float64) {
	if s.cfg.History == nil && s.cfg.Marks == nil {
		return func(float64) {}
	}
	stat, err := os.Stat(item.Path)
	if err != nil || info.Duration <= 0 {
		return func(float64) {}
	}
	size, client := stat.Size(), remoteIP(r)
	var mu sync.Mutex
	position := start
	return func(elapsed float64) {
		mu.Lock()
		defer mu.Unlock()
		now := min(start+elapsed, info.Duration)
		if now <= position {
			return
		}
		offset := int64(position / info.Duration * float64(size))
		n := int64((now-position)/info.Duration*float64(size)) + 1
		position = now
		s.creditWatching(r, item, client, size, offset, n)
	}
}

// creditWatching counts n bytes of a file from offset towards the client
// watching it, and records it in the history and as watched to the end
// when it crosses those thresholds.
func (s *Server) creditWatching(r *http.Request, item *media.Item, client string, size, offset, n int64) {
	started, finished := s.watching.add(client, item.ID, size, offset, n, time.Now())
	if started && s.cfg.History != nil {
		s.cfg.History.Record(item)
		s.audit(r, activityWatched, item.Path)
	}
	if finished {
		s.markWatched(r, item)
	}
}

// convertArgs builds the FFmpeg command for a converted stream.
func convertArgs(path, device, mode string, info playbackInfo, start float64, level playbackLevel) []string {
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-progress", "pipe:2", "-stats_period", "1"}
	if mode == "vaapi" || mode == "vaapi-upload" {
		args = append(args, "-vaapi_device", device)
	}
	if mode == "vaapi" {
		args = append(args, "-hwaccel", "vaapi", "-hwaccel_output_format", "vaapi")
	}
	if start > 0 {
		args = append(args, "-ss", formatNPT(start))
	}
	args = append(args, "-threads", playbackCPUThreads, "-i", path,
		"-map", fmt.Sprintf("0:%d", info.Video.Index), "-sn", "-dn", "-map_metadata", "-1")
	if info.Audio != nil {
		args = append(args, "-map", fmt.Sprintf("0:%d", info.Audio.Index))
		if info.Audio.Codec == "aac" && info.Audio.Profile == "LC" {
			args = append(args, "-c:a", "copy")
		} else {
			args = append(args, "-c:a", "aac", "-b:a", "160k", "-ac", "2")
		}
	}
	switch mode {
	case "vaapi", "vaapi-upload":
		filter := fmt.Sprintf("scale_vaapi=w='min(%d,iw)':h='min(%d,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2:format=nv12", level.Width, level.Height)
		if mode == "vaapi-upload" {
			filter = "format=nv12,hwupload," + filter
		}
		args = append(args, "-vf", filter, "-c:v", "h264_vaapi", "-profile:v", "high", "-b:v", level.Bitrate,
			"-maxrate", level.MaxRate, "-bufsize", level.BufferSize, "-bf", "0")
	default:
		filter := fmt.Sprintf("scale=w='min(%d,iw)':h='min(%d,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2,setsar=1", level.Width, level.Height)
		args = append(args, "-vf", filter, "-c:v", "libx264", "-preset", "superfast", "-profile:v", "high", "-level:v", "4.1",
			"-b:v", level.Bitrate, "-maxrate", level.MaxRate, "-bufsize", level.BufferSize, "-pix_fmt", "yuv420p",
			"-threads", playbackCPUThreads, "-filter_threads", "1")
	}
	// A keyframe every two seconds: TVs start and seek quickly.
	args = append(args, "-force_key_frames", "expr:gte(t,n_forced*2)",
		"-f", "mpegts", "-muxdelay", "0", "-muxpreload", "0", "pipe:1")
	return args
}

// convertProgress reads FFmpeg's stderr: -progress lines report the output
// position, everything else is kept for error messages.
type convertProgress struct {
	mu      sync.Mutex
	partial []byte
	errors  processLog
	onTime  func(float64)
}

func (p *convertProgress) Write(data []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.partial = append(p.partial, data...)
	for {
		line, rest, ok := bytes.Cut(p.partial, []byte("\n"))
		if !ok {
			break
		}
		p.partial = rest
		key, value, isProgress := strings.Cut(strings.TrimSpace(string(line)), "=")
		switch {
		case key == "out_time_us":
			if us, err := strconv.ParseInt(value, 10, 64); err == nil && us >= 0 && p.onTime != nil {
				p.onTime(float64(us) / 1e6)
			}
		case isProgress && !strings.Contains(key, " "):
			// Another progress key.
		default:
			_, _ = p.errors.Write(append(line, '\n'))
		}
	}
	if len(p.partial) > processLogLimit {
		p.partial = p.partial[len(p.partial)-processLogLimit:]
	}
	return len(data), nil
}

func (p *convertProgress) log() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.errors.String()
}

// cached returns a file's probed metadata when it is known and current,
// without probing.
func (m *browserPlayback) cached(path string) (playbackInfo, bool) {
	stat, err := os.Stat(path)
	if err != nil {
		return playbackInfo{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	probe, ok := m.probes[path]
	if !ok || probe.size != stat.Size() || !probe.modTime.Equal(stat.ModTime()) {
		return playbackInfo{}, false
	}
	return probe.info, true
}

// shouldProbe reports whether a file is worth probing: it has not failed
// within convertProbeRetry.
func (m *browserPlayback) shouldProbe(path string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	failed, ok := m.probeFailures[path]
	return !ok || time.Since(failed) > convertProbeRetry
}

func (m *browserPlayback) probeFailed(path string, err error) {
	slog.Debug("probe video for converted streams", "path", path, "err", err)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.probeFailures == nil || len(m.probeFailures) >= playbackProbeLimit {
		m.probeFailures = make(map[string]time.Time)
	}
	m.probeFailures[path] = time.Now()
}

// probeLater queues a file to be probed in the background, one at a time.
func (m *browserPlayback) probeLater(path string) {
	if m.ffprobe == "" || !m.shouldProbe(path) {
		return
	}
	m.mu.Lock()
	if m.closed || m.probeQueue[path] || len(m.probeQueue) >= playbackProbeLimit {
		m.mu.Unlock()
		return
	}
	if m.probeQueue == nil {
		m.probeQueue = make(map[string]bool)
	}
	m.probeQueue[path] = true
	start := !m.probing
	m.probing = true
	m.mu.Unlock()
	if start {
		go m.probeQueued()
	}
}

func (m *browserPlayback) probeQueued() {
	for {
		m.mu.Lock()
		path := ""
		for queued := range m.probeQueue {
			path = queued
			break
		}
		if path == "" || m.closed {
			m.probing = false
			m.mu.Unlock()
			return
		}
		m.mu.Unlock()
		if _, err := m.inspect(context.Background(), path); err != nil {
			m.probeFailed(path, err)
		}
		m.mu.Lock()
		delete(m.probeQueue, path)
		m.mu.Unlock()
	}
}

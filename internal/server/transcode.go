package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"streambox/internal/loglevel"
)

const (
	playbackProbeTimeout = 10 * time.Second
	playbackStartTimeout = 30 * time.Second
	playbackIdleTimeout  = time.Minute
	playbackPollInterval = 100 * time.Millisecond
	playbackPaceEvery    = 10 // poll intervals between pacing checks
	playbackSessionLimit = 2
	playbackProbeLimit   = 256
	playbackCPUThreads   = "2"
	processLogLimit      = 8 * 1024
	playbackSegmentTime  = "2"
	playbackPlaylistName = "index.m3u8"
	playbackInitName     = "init.mp4"
	playbackDirPattern   = "streambox-playback-"

	// The encoder runs as fast as it can until it is playbackLeadMax seconds
	// of video ahead of what the player has fetched, or holds
	// playbackDiskLimit bytes of segments, then waits until the lead falls
	// below playbackLeadMin. Segments more than playbackKeepBehind seconds
	// behind the player are deleted, so short rewinds stay instant.
	playbackLeadMax    = 300.0
	playbackLeadMin    = 180.0
	playbackDiskLimit  = 1 << 30
	playbackKeepBehind = 120.0
	// A paused session stays for playbackPausedLimit, kept alive by the
	// player's heartbeat, and gives up its slot to a new session first.
	playbackPausedLimit = 15 * time.Minute
)

var errPlaybackBusy = errors.New("another video is being converted; stop it before starting this one")

// playbackLevel is one step of the quality ladder. The empty level,
// "original", copies compatible H.264 and otherwise encodes like 1080p.
type playbackLevel struct {
	Name          string
	Width, Height int
	Bitrate       string // average video bitrate for hardware encoding
	MaxRate       string
	BufferSize    string
	Bits          int // average video bits per second, for the player
}

var playbackLevels = []playbackLevel{
	{Name: "1080p", Width: 1920, Height: 1080, Bitrate: "6M", MaxRate: "8M", BufferSize: "16M", Bits: 6_000_000},
	{Name: "720p", Width: 1280, Height: 720, Bitrate: "3M", MaxRate: "4M", BufferSize: "8M", Bits: 3_000_000},
	{Name: "480p", Width: 854, Height: 480, Bitrate: "1200k", MaxRate: "1600k", BufferSize: "3200k", Bits: 1_200_000},
}

// findPlaybackLevel returns the named level; "" and "original" give 1080p
// for when the original cannot be copied.
func findPlaybackLevel(name string) (playbackLevel, bool) {
	if name == "" || name == "original" {
		return playbackLevels[0], true
	}
	for _, level := range playbackLevels {
		if level.Name == name {
			return level, true
		}
	}
	return playbackLevel{}, false
}

type processLog struct{ data []byte }

func (log *processLog) Write(data []byte) (int, error) {
	n := len(data)
	if len(data) > processLogLimit {
		data = data[len(data)-processLogLimit:]
	}
	if overflow := len(log.data) + len(data) - processLogLimit; overflow > 0 {
		log.data = log.data[overflow:]
	}
	log.data = append(log.data, data...)
	return n, nil
}

func (log *processLog) String() string { return string(log.data) }

type videoStream struct {
	Index       int    `json:"index"`
	CodecType   string `json:"codec_type"`
	Codec       string `json:"codec_name"`
	PixelFormat string `json:"pix_fmt"`
	Profile     string `json:"profile"`
	Level       int    `json:"level"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	Duration    string `json:"duration"`
	Disposition struct {
		AttachedPicture int `json:"attached_pic"`
	} `json:"disposition"`
}

type playbackInfo struct {
	Duration    float64
	Bitrate     float64 // bits per second of the whole file, 0 when unknown
	SourceStart float64
	Video       videoStream
	Audio       *videoStream
	DirectType  string
}

func (info playbackInfo) copyVideo() bool {
	return info.Video.Codec == "h264" &&
		(info.Video.PixelFormat == "yuv420p" || info.Video.PixelFormat == "yuvj420p")
}

func directMediaType(path string, info playbackInfo) string {
	var video, audio string
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4", ".m4v", ".mov":
		if !info.copyVideo() {
			return ""
		}
		profile := 100
		switch info.Video.Profile {
		case "Baseline", "Constrained Baseline":
			profile = 66
		case "Main":
			profile = 77
		}
		level := info.Video.Level
		if level <= 0 || level > 255 {
			level = 41
		}
		video = fmt.Sprintf("avc1.%02x00%02x", profile, level)
		if info.Audio != nil {
			switch info.Audio.Codec {
			case "aac":
				if info.Audio.Profile != "LC" {
					return ""
				}
				audio = ",mp4a.40.2"
			case "mp3":
				audio = ",mp4a.40.34"
			default:
				return ""
			}
		}
		// Firefox does not reliably play the QuickTime container.
		if strings.EqualFold(filepath.Ext(path), ".mov") {
			return ""
		}
		return `video/mp4; codecs="` + video + audio + `"`
	case ".webm":
		switch info.Video.Codec {
		case "vp8":
			video = "vp8"
		case "vp9":
			if info.Video.PixelFormat != "yuv420p" {
				return ""
			}
			video = "vp9"
		default:
			return ""
		}
		if info.Audio != nil {
			switch info.Audio.Codec {
			case "opus", "vorbis":
				audio = "," + info.Audio.Codec
			default:
				return ""
			}
		}
		return `video/webm; codecs="` + video + audio + `"`
	}
	return ""
}

type probedVideo struct {
	size    int64
	modTime time.Time
	info    playbackInfo
}

type browserPlayback struct {
	mu       sync.Mutex
	ffmpeg   string
	ffprobe  string
	device   string
	root     string // directory for session buffers; "" means the system temp directory
	probes   map[string]probedVideo
	sessions map[string]*playbackSession
	closed   bool

	// Background probing for converted streams (convert.go).
	probeQueue    map[string]bool
	probing       bool
	probeFailures map[string]time.Time
}

// newBrowserPlayback finds FFmpeg and the video hardware. Session buffers
// go in root, where buffers left by an earlier run are removed; an empty
// root uses the system temp directory.
func newBrowserPlayback(root string) *browserPlayback {
	m := &browserPlayback{root: root, probes: make(map[string]probedVideo), sessions: make(map[string]*playbackSession)}
	if root != "" {
		if err := os.MkdirAll(root, 0o700); err != nil {
			slog.Warn("create playback buffer directory; using the temp directory", "dir", root, "err", err)
			m.root = ""
		} else if old, err := filepath.Glob(filepath.Join(root, playbackDirPattern+"*")); err == nil {
			for _, dir := range old {
				if err := os.RemoveAll(dir); err != nil {
					slog.Warn("remove old playback buffer", "dir", dir, "err", err)
				}
			}
		}
	}
	for name, dest := range map[string]*string{"ffmpeg": &m.ffmpeg, "ffprobe": &m.ffprobe} {
		path, err := exec.LookPath(name)
		if err != nil {
			slog.Warn("browser conversion unavailable: install FFmpeg and restart streambox", "tool", name, "err", err)
			continue
		}
		*dest = path
	}
	devices, err := filepath.Glob("/dev/dri/renderD*")
	if err != nil {
		slog.Warn("detect video hardware", "err", err)
	}
	if len(devices) > 0 {
		m.device = devices[0]
	}
	return m
}

func (m *browserPlayback) inspect(ctx context.Context, path string) (playbackInfo, error) {
	if m.ffprobe == "" {
		return playbackInfo{}, errors.New("install FFmpeg (including ffprobe) on the server to enable browser conversion")
	}
	info, err := os.Stat(path)
	if err != nil {
		return playbackInfo{}, fmt.Errorf("stat playback source: %w", err)
	}
	m.mu.Lock()
	cached, ok := m.probes[path]
	m.mu.Unlock()
	if ok && cached.size == info.Size() && cached.modTime.Equal(info.ModTime()) {
		return cached.info, nil
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return playbackInfo{}, fmt.Errorf("resolve playback source: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, playbackProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, m.ffprobe, "-v", "error", "-threads", "1", "-show_entries",
		"format=duration,start_time,bit_rate:stream=index,codec_type,codec_name,pix_fmt,profile,level,width,height,duration:stream_disposition=attached_pic", "-of", "json", absPath)
	var stderr processLog
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	addRequestCPU(ctx, cmd.ProcessState)
	if err != nil {
		return playbackInfo{}, fmt.Errorf("inspect video: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	var probe struct {
		Format struct {
			Duration string `json:"duration"`
			Start    string `json:"start_time"`
			Bitrate  string `json:"bit_rate"`
		} `json:"format"`
		Streams []videoStream `json:"streams"`
	}
	if err := json.Unmarshal(output, &probe); err != nil {
		return playbackInfo{}, fmt.Errorf("decode video metadata: %w", err)
	}
	result := playbackInfo{}
	// Some containers lack duration metadata but still support direct playback.
	if duration, err := strconv.ParseFloat(probe.Format.Duration, 64); err == nil {
		result.Duration = duration
	}
	if start, err := strconv.ParseFloat(probe.Format.Start, 64); err == nil {
		result.SourceStart = start
	}
	if bitrate, err := strconv.ParseFloat(probe.Format.Bitrate, 64); err == nil && bitrate > 0 {
		result.Bitrate = bitrate
	}
	for _, stream := range probe.Streams {
		if stream.CodecType == "video" && stream.Disposition.AttachedPicture == 0 && result.Video.Codec == "" {
			result.Video = stream
			if result.Duration <= 0 {
				if duration, err := strconv.ParseFloat(stream.Duration, 64); err == nil {
					result.Duration = duration
				}
			}
		}
		if stream.CodecType == "audio" && result.Audio == nil {
			copy := stream
			result.Audio = &copy
		}
	}
	if result.Video.Codec == "" {
		return playbackInfo{}, errors.New("no playable video stream found")
	}
	result.DirectType = directMediaType(path, result)
	if math.IsNaN(result.Duration) || math.IsInf(result.Duration, 0) {
		result.Duration = 0
	}
	if result.Bitrate == 0 && result.Duration > 0 {
		result.Bitrate = float64(info.Size()) * 8 / result.Duration
	}
	m.mu.Lock()
	if len(m.probes) >= playbackProbeLimit {
		clear(m.probes)
	}
	m.probes[path] = probedVideo{size: info.Size(), modTime: info.ModTime(), info: result}
	m.mu.Unlock()
	return result, nil
}

type playbackSession struct {
	token  string
	path   string // source video, named in access log lines
	dir    string
	start  float64
	copy   bool
	level  playbackLevel
	source playbackInfo
	cancel context.CancelFunc
	done   chan struct{}
	ready  chan error
	timer  *time.Timer // protected by browserPlayback.mu
	mu     sync.Mutex
	err    error

	// Usage for the Activity page, protected by mu.
	mode    string        // conversion mode of the current or last attempt
	pid     int           // running FFmpeg process, 0 when none runs
	cpu     time.Duration // CPU time of finished FFmpeg attempts
	started time.Time
	ended   time.Time
	sent    int64

	// Pacing state, protected by mu. Times are seconds of the session's own
	// timeline, which starts at 0 at the session's start position.
	fetched     int     // highest segment number the player fetched, -1 before the first
	playhead    float64 // the player's position, from its heartbeat
	pausedSince time.Time
	held        bool    // FFmpeg is stopped with SIGSTOP
	kept        float64 // start of the oldest segment still on disk
	encoded     float64 // end of the newest segment
	complete    bool    // the playlist has its end tag
	pruned      int     // segments at the start of the playlist already deleted
	sizes       map[string]int64
}

// bufferState is what the player needs to decide whether a seek can stay
// in the current session.
type bufferState struct {
	Kept     float64 `json:"kept"`
	Encoded  float64 `json:"encoded"`
	Complete bool    `json:"complete"`
}

func (s *playbackSession) buffer() bufferState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return bufferState{Kept: s.kept, Encoded: s.encoded, Complete: s.complete}
}

// noteFetched records that the player fetched a segment.
func (s *playbackSession) noteFetched(number int) {
	s.mu.Lock()
	s.fetched = max(s.fetched, number)
	s.mu.Unlock()
}

// heartbeat records the player's position and whether it is paused, and
// reports false once the session has been paused for longer than
// playbackPausedLimit.
func (s *playbackSession) heartbeat(at float64, paused bool, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !math.IsNaN(at) && !math.IsInf(at, 0) && at >= 0 {
		s.playhead = at
	}
	switch {
	case !paused:
		s.pausedSince = time.Time{}
	case s.pausedSince.IsZero():
		s.pausedSince = now
	case now.Sub(s.pausedSince) > playbackPausedLimit:
		return false
	}
	return true
}

// sessionUsage is what a conversion session has done so far.
type sessionUsage struct {
	mode    string
	cpu     time.Duration // all attempts, including the running one
	running time.Duration // the running FFmpeg process alone
	started time.Time
	ended   time.Time
	sent    int64
	failed  bool
}

func (s *playbackSession) usage() sessionUsage {
	s.mu.Lock()
	usage := sessionUsage{mode: s.mode, cpu: s.cpu, started: s.started, ended: s.ended, sent: s.sent, failed: s.err != nil}
	pid := s.pid
	s.mu.Unlock()
	if pid != 0 {
		usage.running = runningCPU(pid)
		usage.cpu += usage.running
	}
	return usage
}

func (s *playbackSession) addSent(n int64) {
	s.mu.Lock()
	s.sent += n
	s.mu.Unlock()
}

// start begins converting path at start seconds into a new session. force
// encodes video that could be copied; levelName picks a step of the quality
// ladder ("" or "original" copies when it can).
func (m *browserPlayback) start(ctx context.Context, path string, info playbackInfo, start float64, force bool, levelName string) (*playbackSession, error) {
	if m.ffmpeg == "" {
		return nil, errors.New("install FFmpeg on the server to enable browser conversion")
	}
	if math.IsNaN(start) || math.IsInf(start, 0) || start < 0 || info.Duration <= 0 ||
		math.IsNaN(info.Duration) || math.IsInf(info.Duration, 0) || start >= info.Duration {
		return nil, errors.New("invalid playback position or unavailable video duration")
	}
	level, ok := findPlaybackLevel(levelName)
	if !ok {
		return nil, fmt.Errorf("unknown playback quality %q", levelName)
	}
	original := levelName == "" || levelName == "original"
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve conversion source: %w", err)
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, fmt.Errorf("create playback token: %w", err)
	}
	sessionCtx, cancel := context.WithCancel(context.Background())
	session := &playbackSession{token: hex.EncodeToString(token[:]), path: path, start: start, source: info,
		copy: info.copyVideo() && !force && original, level: level, cancel: cancel, done: make(chan struct{}),
		ready: make(chan error, 1), started: time.Now(), fetched: -1, sizes: make(map[string]int64)}
	if session.copy && start > 0 {
		keyframe, err := m.keyframeStart(ctx, path, info, start)
		if err != nil {
			slog.Debug("seek requires video encoding", "err", err)
			session.copy = false
		} else {
			session.start = keyframe
		}
	}
	if err := m.admit(session); err != nil {
		cancel()
		return nil, err
	}
	dir, err := os.MkdirTemp(m.root, playbackDirPattern)
	if err != nil {
		m.mu.Unlock()
		cancel()
		return nil, fmt.Errorf("create playback buffer: %w", err)
	}
	session.dir = dir
	m.sessions[session.token] = session
	go session.run(sessionCtx, m.ffmpeg, m.device, path, info)
	m.mu.Unlock()
	ctx, stopWaiting := context.WithTimeout(ctx, playbackStartTimeout)
	defer stopWaiting()
	select {
	case err := <-session.ready:
		if err != nil {
			m.stop(session.token)
			return nil, err
		}
	case <-ctx.Done():
		m.stop(session.token)
		return nil, fmt.Errorf("prepare browser playback: %w", ctx.Err())
	case <-session.done:
		select {
		case err := <-session.ready:
			if err != nil {
				m.stop(session.token)
				return nil, err
			}
		default:
			m.stop(session.token)
			return nil, errors.New("playback stopped during startup")
		}
	}
	m.mu.Lock()
	if _, exists := m.sessions[session.token]; !exists {
		m.mu.Unlock()
		return nil, errors.New("playback stopped during startup")
	}
	session.timer = time.AfterFunc(playbackIdleTimeout, func() { m.stop(session.token) })
	m.mu.Unlock()
	return session, nil
}

// Stream copying seeks to a keyframe. Returning its real position lets the
// browser skip the preroll instead of showing an earlier scene at a wrong time.
func (m *browserPlayback) keyframeStart(ctx context.Context, path string, info playbackInfo, start float64) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, playbackProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, m.ffprobe, "-v", "error", "-select_streams", strconv.Itoa(info.Video.Index),
		"-read_intervals", fmt.Sprintf("%.3f%%+#1", start+info.SourceStart), "-show_packets", "-show_entries", "packet=pts_time,flags", "-of", "json", path)
	output, err := cmd.Output()
	addRequestCPU(ctx, cmd.ProcessState)
	if err != nil {
		return 0, fmt.Errorf("find seek keyframe: %w", err)
	}
	var result struct {
		Packets []struct {
			PTS   string `json:"pts_time"`
			Flags string `json:"flags"`
		} `json:"packets"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		return 0, fmt.Errorf("decode seek keyframe: %w", err)
	}
	if len(result.Packets) != 1 || !strings.Contains(result.Packets[0].Flags, "K") {
		return 0, errors.New("no seek keyframe found")
	}
	pts, err := strconv.ParseFloat(result.Packets[0].PTS, 64)
	if err != nil {
		return 0, fmt.Errorf("parse seek keyframe: %w", err)
	}
	pts -= info.SourceStart
	if math.IsNaN(pts) || math.IsInf(pts, 0) || pts > start || pts < 0 {
		return 0, errors.New("invalid seek keyframe")
	}
	return pts, nil
}

// admit returns with m.mu held once session fits within the session
// limits, stopping paused sessions, longest paused first, to make room.
func (m *browserPlayback) admit(session *playbackSession) error {
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return errPlaybackBusy
		}
		busy := len(m.sessions) >= playbackSessionLimit
		for _, active := range m.sessions {
			if !session.copy && !active.copy {
				busy = true
			}
		}
		if !busy {
			return nil
		}
		var victim *playbackSession
		var victimSince time.Time
		for _, active := range m.sessions {
			active.mu.Lock()
			since := active.pausedSince
			active.mu.Unlock()
			if since.IsZero() {
				continue
			}
			if victim == nil || since.Before(victimSince) {
				victim, victimSince = active, since
			}
		}
		m.mu.Unlock()
		if victim == nil {
			return errPlaybackBusy
		}
		slog.Debug("paused browser playback gives up its slot", "session", victim.token)
		m.stop(victim.token)
	}
}

func (m *browserPlayback) get(token string) (*playbackSession, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	session, ok := m.sessions[token]
	if ok && session.timer != nil {
		session.timer.Reset(playbackIdleTimeout)
	}
	return session, ok
}

func (m *browserPlayback) stop(token string) {
	m.mu.Lock()
	session, ok := m.sessions[token]
	if ok {
		delete(m.sessions, token)
		if session.timer != nil {
			session.timer.Stop()
		}
	}
	m.mu.Unlock()
	if !ok {
		return
	}
	session.cancel()
	<-session.done
	if err := os.RemoveAll(session.dir); err != nil {
		slog.Warn("remove playback buffer", "err", err)
	}
	slog.Debug("browser playback stopped", "session", token)
}

func (m *browserPlayback) close() {
	m.mu.Lock()
	m.closed = true
	tokens := make([]string, 0, len(m.sessions))
	for token := range m.sessions {
		tokens = append(tokens, token)
	}
	m.mu.Unlock()
	for _, token := range tokens {
		m.stop(token)
	}
}

func (s *playbackSession) run(ctx context.Context, ffmpeg, device, path string, info playbackInfo) {
	defer close(s.done)
	defer func() {
		s.mu.Lock()
		s.ended = time.Now()
		s.mu.Unlock()
	}()
	modes := []string{"software"}
	if s.copy {
		modes = []string{"copy"}
	} else if device != "" {
		modes = []string{"vaapi", "vaapi-upload", "software"}
	}
	var lastErr error
	for _, mode := range modes {
		ready, err := s.runAttempt(ctx, ffmpeg, mode, playbackArgs(path, s.dir, device, mode, info, s.start, s.level))
		if ctx.Err() != nil {
			return
		}
		if ready {
			if err != nil {
				s.mu.Lock()
				s.err = err
				s.mu.Unlock()
				slog.Warn("browser playback interrupted", "mode", mode, "err", err)
			}
			return
		}
		lastErr = err
		slog.Warn("browser conversion attempt failed", "mode", mode, "err", err)
		if err := os.RemoveAll(s.dir); err != nil {
			lastErr = fmt.Errorf("reset playback buffer: %w", err)
			break
		}
		if err := os.Mkdir(s.dir, 0o700); err != nil {
			lastErr = fmt.Errorf("recreate playback buffer: %w", err)
			break
		}
	}
	s.ready <- fmt.Errorf("could not prepare browser video: %w", lastErr)
}

func (s *playbackSession) runAttempt(ctx context.Context, ffmpeg, mode string, args []string) (bool, error) {
	cmd := exec.CommandContext(ctx, ffmpeg, args...)
	var stderr processLog
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return false, fmt.Errorf("start browser conversion: %w", err)
	}
	s.mu.Lock()
	s.mode, s.pid = mode, cmd.Process.Pid
	s.mu.Unlock()
	defer func() {
		// Wait has returned by now, so ProcessState holds the final usage.
		s.mu.Lock()
		s.pid = 0
		s.cpu += processCPU(cmd.ProcessState)
		s.mu.Unlock()
	}()
	finished := make(chan error, 1)
	go func() { finished <- cmd.Wait() }()
	ticker := time.NewTicker(playbackPollInterval)
	defer ticker.Stop()
	ready, ticks := false, 0
	markReady := func() {
		if ready {
			return
		}
		playlist, err := os.ReadFile(filepath.Join(s.dir, playbackPlaylistName))
		if err == nil && bytes.Contains(playlist, []byte("#EXTINF:")) {
			ready = true
			s.ready <- nil
			slog.Debug("browser stream ready", "session", s.token, "start", s.start, "copy_video", s.copy)
		}
	}
	for {
		select {
		case <-ticker.C:
			markReady()
			if ticks++; ready && ticks%playbackPaceEvery == 0 {
				s.pace(cmd.Process)
			}
		case err := <-finished:
			markReady()
			if ready {
				s.pace(nil)
			}
			if err != nil {
				return ready, fmt.Errorf("convert browser video: %w: %s", err, strings.TrimSpace(stderr.String()))
			}
			if !ready {
				return false, errors.New("conversion produced no video segments")
			}
			return true, nil
		}
	}
}

// hlsSegment is one media segment listed in a session's playlist.
type hlsSegment struct {
	name       string
	number     int
	start, end float64
}

// readPlaylist returns the segments an FFmpeg HLS playlist lists, with
// their times on the session's timeline, and whether it has its end tag.
func readPlaylist(data []byte) ([]hlsSegment, bool) {
	var segments []hlsSegment
	duration, at, complete := 0.0, 0.0, false
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "#EXTINF:"):
			value, _, _ := strings.Cut(strings.TrimPrefix(line, "#EXTINF:"), ",")
			duration, _ = strconv.ParseFloat(value, 64)
		case line == "#EXT-X-ENDLIST":
			complete = true
		case line != "" && !strings.HasPrefix(line, "#"):
			number, ok := segmentNumber(line)
			if !ok {
				continue
			}
			segments = append(segments, hlsSegment{name: line, number: number, start: at, end: at + duration})
			at += duration
		}
	}
	return segments, complete
}

// segmentNumber returns the number in a segment file name such as
// segment000012.m4s.
func segmentNumber(name string) (int, bool) {
	if !playbackSegmentName.MatchString(name) {
		return 0, false
	}
	number, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, "segment"), ".m4s"))
	return number, err == nil
}

// pace deletes segments far behind the player and stops or resumes FFmpeg
// so that it stays between playbackLeadMin and playbackLeadMax seconds
// ahead of the player without holding more than playbackDiskLimit bytes.
// A nil process means FFmpeg has finished: pace then only deletes.
func (s *playbackSession) pace(process *os.Process) {
	data, err := os.ReadFile(filepath.Join(s.dir, playbackPlaylistName))
	if err != nil {
		return
	}
	segments, complete := readPlaylist(data)
	if len(segments) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	reached := s.playhead
	for _, segment := range segments {
		if segment.number == s.fetched {
			reached = max(reached, segment.end)
		}
	}
	horizon := s.playhead - playbackKeepBehind
	for s.pruned < len(segments)-1 && segments[s.pruned].end < horizon {
		name := segments[s.pruned].name
		if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("delete played segment", "err", err)
			break
		}
		delete(s.sizes, name)
		s.pruned++
	}
	var stored int64
	for _, segment := range segments[s.pruned:] {
		size, ok := s.sizes[segment.name]
		if !ok {
			if info, err := os.Stat(filepath.Join(s.dir, segment.name)); err == nil {
				size = info.Size()
				s.sizes[segment.name] = size
			}
		}
		stored += size
	}
	s.kept, s.encoded, s.complete = segments[s.pruned].start, segments[len(segments)-1].end, complete
	if process == nil {
		return
	}
	lead := s.encoded - reached
	switch {
	case !s.held && (lead > playbackLeadMax || stored > playbackDiskLimit):
		if err := process.Signal(syscall.SIGSTOP); err != nil {
			slog.Debug("pause browser conversion", "err", err)
			return
		}
		s.held = true
		slog.Log(context.Background(), loglevel.LevelTrace, "browser conversion waits for the player", "session", s.token, "lead", lead, "bytes", stored)
	case s.held && lead < playbackLeadMin && stored <= playbackDiskLimit:
		if err := process.Signal(syscall.SIGCONT); err != nil {
			slog.Debug("resume browser conversion", "err", err)
			return
		}
		s.held = false
		slog.Log(context.Background(), loglevel.LevelTrace, "browser conversion resumes", "session", s.token, "lead", lead, "bytes", stored)
	}
}

func playbackArgs(path, dir, device, mode string, info playbackInfo, start float64, level playbackLevel) []string {
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}
	if mode == "vaapi" || mode == "vaapi-upload" {
		args = append(args, "-vaapi_device", device)
	}
	if mode == "vaapi" {
		args = append(args, "-hwaccel", "vaapi", "-hwaccel_output_format", "vaapi")
	}
	// No -readrate: the encoder runs ahead and pace holds it back.
	args = append(args, "-ss", strconv.FormatFloat(start, 'f', 3, 64), "-threads", playbackCPUThreads, "-i", path,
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
	case "copy":
		args = append(args, "-c:v", "copy")
	case "vaapi", "vaapi-upload":
		filter := fmt.Sprintf("scale_vaapi=w='min(%d,iw)':h='min(%d,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2:format=nv12", level.Width, level.Height)
		if mode == "vaapi-upload" {
			filter = "format=nv12,hwupload," + filter
		}
		args = append(args, "-vf", filter, "-c:v", "h264_vaapi", "-profile:v", "high", "-b:v", level.Bitrate, "-maxrate", level.MaxRate, "-bufsize", level.BufferSize, "-bf", "0")
	default:
		filter := fmt.Sprintf("scale=w='min(%d,iw)':h='min(%d,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2,setsar=1", level.Width, level.Height)
		args = append(args, "-vf", filter,
			"-c:v", "libx264", "-preset", "ultrafast", "-crf", "23", "-pix_fmt", "yuv420p", "-maxrate", level.MaxRate, "-bufsize", level.BufferSize, "-threads", playbackCPUThreads, "-filter_threads", "1")
	}
	if mode != "copy" {
		args = append(args, "-force_key_frames", "expr:gte(t,n_forced*"+playbackSegmentTime+")", "-flags", "+cgop")
	}
	// An EVENT playlist keeps every segment listed, so the player can seek
	// back into what is still on disk; pace deletes old segments instead of
	// FFmpeg. A seek beyond the encoder starts a new session.
	args = append(args, "-f", "hls", "-hls_segment_type", "fmp4", "-hls_time", playbackSegmentTime,
		"-hls_playlist_type", "event", "-hls_list_size", "0", "-hls_flags", "temp_file",
		"-hls_fmp4_init_filename", playbackInitName, "-hls_segment_filename", filepath.Join(dir, "segment%06d.m4s"), filepath.Join(dir, playbackPlaylistName))
	return args
}

package server

import (
	"context"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"streambox/internal/loglevel"
)

const (
	// activityLimit is how many events the Activity page keeps. Older events
	// remain in the journal.
	activityLimit = 1000

	// deviceLimit bounds how many devices the Activity page remembers; the
	// least recently seen device is forgotten first.
	deviceLimit = 256

	// conversionLimit bounds how many browser conversions the page lists.
	conversionLimit = 100

	// hostnameTTL is how long a device's reverse DNS name is trusted before
	// its next request looks it up again; hostnameTimeout bounds a lookup.
	hostnameTTL     = time.Hour
	hostnameTimeout = 2 * time.Second

	// transferSearch is how many recent events served searches for the
	// watched or downloaded event that a video request's bytes belong to.
	transferSearch = 100
)

// activityKind is something a person did through a device.
type activityKind string

const (
	activityWatched    activityKind = "watched"
	activityFinished   activityKind = "finished"
	activityDownloaded activityKind = "downloaded"
	activityDeleted    activityKind = "deleted"
	activityRestart    activityKind = "restart"
)

// activityMessages are the journal messages of each kind. The README's
// "Access log" section documents them for journalctl searches.
var activityMessages = map[activityKind]string{
	activityWatched:    "watched",
	activityFinished:   "watched to the end",
	activityDownloaded: "file downloaded",
	activityDeleted:    "file deleted",
	activityRestart:    "service restart requested",
}

// activityActions are the labels the Activity page shows for each kind.
var activityActions = map[activityKind]string{
	activityWatched:    "Watched",
	activityFinished:   "Finished",
	activityDownloaded: "Downloaded",
	activityDeleted:    "Deleted",
	activityRestart:    "Restarted",
}

// activityEvent is one audit event. format and sent change after it is
// recorded, under activityLog.mu.
type activityEvent struct {
	time      time.Time
	kind      activityKind
	remote    string
	client    clientKind
	userAgent string
	path      string
	size      int64
	format    string
	sent      int64 // bytes of the original file
	converted int64 // bytes of browser-converted video
}

type activityDevice struct {
	remote     string
	client     clientKind
	userAgent  string
	hostname   string
	resolvedAt time.Time
	lastSeen   time.Time
	requests   int64
	sent       int64
	videoSent  int64
	cpu        time.Duration // helper processes run for its requests
}

// liveStream is a file request in progress.
type liveStream struct {
	remote    string
	client    clientKind
	userAgent string
	note      *accessNote
	rec       *recordingWriter
	started   time.Time
	download  bool
}

// activityConversion is a browser conversion session and who started it.
type activityConversion struct {
	remote    string
	client    clientKind
	userAgent string
	path      string
	session   *playbackSession
}

// activityLog keeps recent audit events, the devices that sent requests,
// streams in progress and browser conversions, in memory only, for the
// Activity page. It starts empty on every run; the journal keeps the full
// history.
type activityLog struct {
	mu          sync.Mutex
	started     time.Time
	events      []*activityEvent
	devices     map[string]*activityDevice
	streams     map[*liveStream]struct{}
	conversions []*activityConversion

	// lookupAddr finds a device's hostname by reverse DNS; nil disables it.
	lookupAddr func(ctx context.Context, addr string) ([]string, error)
	// arpPath is the kernel's ARP table, which maps IPv4 addresses on the
	// local network to MAC addresses.
	arpPath string
}

func (a *activityLog) add(event *activityEvent) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.events) == activityLimit {
		copy(a.events, a.events[1:])
		a.events = a.events[:activityLimit-1]
	}
	a.events = append(a.events, event)
}

// seen records a request from remote. A device keeps the last User-Agent and
// client family it sent, because TVs leave the User-Agent out of some
// requests. A new device, or one whose hostname is older than hostnameTTL,
// gets a reverse DNS lookup in the background.
func (a *activityLog) seen(remote string, client clientKind, userAgent string, now time.Time) {
	a.mu.Lock()
	device := a.devices[remote]
	if device == nil {
		if a.devices == nil {
			a.devices = make(map[string]*activityDevice)
		}
		if len(a.devices) >= deviceLimit {
			a.forgetOldestDevice()
		}
		device = &activityDevice{remote: remote, client: clientUnknown}
		a.devices[remote] = device
	}
	device.lastSeen = now
	device.requests++
	if userAgent != "" {
		device.userAgent = userAgent
	}
	if client != clientUnknown {
		device.client = client
	}
	lookup := a.lookupAddr != nil && now.Sub(device.resolvedAt) > hostnameTTL
	if lookup {
		device.resolvedAt = now
	}
	a.mu.Unlock()
	if lookup {
		go a.resolve(remote)
	}
}

func (a *activityLog) resolve(remote string) {
	ctx, cancel := context.WithTimeout(context.Background(), hostnameTimeout)
	defer cancel()
	names, err := a.lookupAddr(ctx, remote)
	if err != nil || len(names) == 0 {
		slog.Log(ctx, loglevel.LevelTrace, "reverse DNS lookup", "remote", remote, "err", err)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if device := a.devices[remote]; device != nil {
		device.hostname = strings.TrimSuffix(names[0], ".")
	}
}

// forgetOldestDevice removes the least recently seen device. The caller
// holds a.mu.
func (a *activityLog) forgetOldestDevice() {
	var oldest *activityDevice
	for _, device := range a.devices {
		if oldest == nil || device.lastSeen.Before(oldest.lastSeen) {
			oldest = device
		}
	}
	if oldest != nil {
		delete(a.devices, oldest.remote)
	}
}

// served credits a finished request to its device: the bytes sent, whether
// they were video, and the CPU time of helper processes it ran. A video
// request's bytes also count towards the newest watched or downloaded event
// for the same device and file, so an event shows how much was sent;
// converted bytes are kept apart because they are not part of the file.
func (a *activityLog) served(remote, path string, sent int64, video, converted bool, cpu time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if device := a.devices[remote]; device != nil {
		device.sent += sent
		device.cpu += cpu
		if video {
			device.videoSent += sent
		}
	}
	if !video || sent == 0 {
		return
	}
	if event := a.transferEvent(remote, path); event != nil {
		if converted {
			event.converted += sent
		} else {
			event.sent += sent
		}
	}
}

// transferEvent returns the newest watched or downloaded event of remote for
// path, which the bytes of a video request belong to, or nil. The caller
// holds a.mu.
func (a *activityLog) transferEvent(remote, path string) *activityEvent {
	if path == "" {
		return nil
	}
	for i := len(a.events) - 1; i >= 0 && i >= len(a.events)-transferSearch; i-- {
		event := a.events[i]
		if event.remote == remote && event.path == path &&
			(event.kind == activityWatched || event.kind == activityDownloaded) {
			return event
		}
	}
	return nil
}

func (a *activityLog) startStream(remote string, client clientKind, userAgent string, note *accessNote, rec *recordingWriter, download bool) *liveStream {
	stream := &liveStream{remote: remote, client: client, userAgent: userAgent, note: note, rec: rec, started: time.Now(), download: download}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.streams == nil {
		a.streams = make(map[*liveStream]struct{})
	}
	a.streams[stream] = struct{}{}
	return stream
}

func (a *activityLog) endStream(stream *liveStream) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.streams, stream)
}

func (a *activityLog) addConversion(r *http.Request, client clientKind, path string, session *playbackSession) {
	conversion := &activityConversion{remote: remoteIP(r), client: client, userAgent: r.UserAgent(), path: path, session: session}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.conversions) == conversionLimit {
		copy(a.conversions, a.conversions[1:])
		a.conversions = a.conversions[:conversionLimit-1]
	}
	a.conversions = append(a.conversions, conversion)
}

// audit records something a person did: an INFO line in the journal and an
// event on the Activity page, both naming the device that did it.
func (s *Server) audit(r *http.Request, kind activityKind, path string) {
	event := &activityEvent{
		time:      time.Now(),
		kind:      kind,
		remote:    remoteIP(r),
		client:    s.clients.identify(r),
		userAgent: r.UserAgent(),
		path:      path,
	}
	var attrs []slog.Attr
	if path != "" {
		attrs = append(attrs, slog.String("path", path))
		event.format = containerName(path)
		if info, err := os.Stat(path); err == nil {
			event.size = info.Size()
		}
	}
	attrs = append(attrs,
		slog.String("remote", event.remote),
		slog.String("client", string(event.client)),
		slog.String("user_agent", event.userAgent))
	slog.LogAttrs(r.Context(), slog.LevelInfo, activityMessages[kind], attrs...)
	s.activity.add(event)
	if path != "" && (kind == activityWatched || kind == activityDownloaded) {
		go s.describeEvent(event)
	}
}

// describeEvent adds the codecs and resolution of an event's file, which
// ffprobe reads in the background so the request does not wait for it.
func (s *Server) describeEvent(event *activityEvent) {
	ctx, cancel := context.WithTimeout(context.Background(), playbackProbeTimeout)
	defer cancel()
	info, err := s.playback.inspect(ctx, event.path)
	if err != nil {
		slog.Log(ctx, loglevel.LevelTrace, "describe activity format", "path", event.path, "err", err)
		return
	}
	s.activity.mu.Lock()
	defer s.activity.mu.Unlock()
	event.format = describeFormat(event.path, info)
}

// codecNames are display names of ffprobe codec names.
var codecNames = map[string]string{
	"h264": "H.264", "hevc": "HEVC", "av1": "AV1", "vp8": "VP8", "vp9": "VP9",
	"mpeg4": "MPEG-4", "mpeg2video": "MPEG-2", "msmpeg4v3": "DivX 3", "wmv3": "WMV",
	"aac": "AAC", "ac3": "AC-3", "eac3": "E-AC-3", "dts": "DTS", "truehd": "TrueHD",
	"mp3": "MP3", "opus": "Opus", "vorbis": "Vorbis", "flac": "FLAC", "pcm_s16le": "PCM",
}

func codecName(codec string) string {
	if name, ok := codecNames[codec]; ok {
		return name
	}
	return strings.ToUpper(codec)
}

func containerName(path string) string {
	return strings.ToUpper(strings.TrimPrefix(filepath.Ext(path), "."))
}

// describeFormat summarises a video file, such as "MKV · HEVC 3840×2160 ·
// E-AC-3".
func describeFormat(path string, info playbackInfo) string {
	video := codecName(info.Video.Codec)
	if info.Video.Width > 0 && info.Video.Height > 0 {
		video += fmt.Sprintf(" %d×%d", info.Video.Width, info.Video.Height)
	}
	audio := "no audio"
	if info.Audio != nil {
		audio = codecName(info.Audio.Codec)
	}
	return strings.Join([]string{containerName(path), video, audio}, " · ")
}

// conversionVideo describes what a browser conversion mode does to video,
// briefly for a badge and fully for its row.
func conversionVideo(mode string) (badge, detail string) {
	switch mode {
	case "copy":
		return "Remux", "Video copied, not re-encoded"
	case "vaapi":
		return "GPU encode", "Video decoded and encoded to H.264 on the GPU (VA-API)"
	case "vaapi-upload":
		return "GPU encode", "Video decoded on the CPU, encoded to H.264 on the GPU (VA-API)"
	case "software":
		return "CPU encode", "Video encoded to H.264 on the CPU (libx264)"
	default:
		return "Starting", "Starting the conversion"
	}
}

// conversionAudio describes what a browser conversion does to audio; it
// mirrors the audio arguments in playbackArgs.
func conversionAudio(info playbackInfo) string {
	switch {
	case info.Audio == nil:
		return "no audio"
	case info.Audio.Codec == "aac" && info.Audio.Profile == "LC":
		return "audio copied"
	default:
		return "audio converted from " + codecName(info.Audio.Codec) + " to AAC"
	}
}

type activityPage struct {
	Since       string
	SinceTitle  string
	Limit       int
	Refresh     bool
	Filter      string
	FilterLabel string
	Totals      activityTotals
	Live        []activityLiveRow
	Devices     []activityDeviceRow
	Conversions []activityConversionRow
	Events      []activityEventRow
}

type activityTotals struct {
	Sent        string
	VideoSent   string
	ServerCPU   string
	HelperCPU   string
	Conversions int
}

type activityLiveRow struct {
	Elapsed   string
	Badge     string
	BadgeKind string
	File      string
	Detail    string
	Remote    string
	Label     string
	UserAgent string
	started   time.Time
}

type activityDeviceRow struct {
	Remote        string
	Label         string
	Hostname      string
	MAC           string
	UserAgent     string
	LastSeen      string
	LastSeenTitle string
	Requests      string
	Summary       string
	Sent          string
	Selected      bool
	lastSeen      time.Time
}

type activityConversionRow struct {
	Time      string
	TimeTitle string
	Badge     string
	BadgeKind string
	File      string
	Source    string
	Video     string
	Audio     string
	Usage     string
	Remote    string
	Label     string
	UserAgent string
}

type activityEventRow struct {
	Time      string
	TimeTitle string
	Kind      string
	Action    string
	File      string
	Detail    string
	Remote    string
	Label     string
	UserAgent string
}

// page builds the Activity page: totals, streams in progress, devices by most
// recently seen, conversions and events newest first. When filter is set,
// streams, conversions and events are limited to the device with that IP
// address.
func (a *activityLog) page(ctx context.Context, filter string, now time.Time) activityPage {
	own, helpers := serverCPU(ctx)
	macs := readARP(ctx, a.arpPath)
	a.mu.Lock()
	defer a.mu.Unlock()
	page := activityPage{
		Since:      ago(now.Sub(a.started)),
		SinceTitle: a.started.Format(timeTitleLayout),
		Limit:      activityLimit,
		Filter:     filter,
		Totals: activityTotals{
			ServerCPU:   fmtCPU(own),
			Conversions: len(a.conversions),
		},
	}
	label := func(remote, userAgent string, client clientKind) string {
		if device := a.devices[remote]; device != nil {
			if userAgent == "" {
				userAgent = device.userAgent
			}
			if client == clientUnknown {
				client = device.client
			}
		}
		return deviceLabel(userAgent, client)
	}

	conversionCPU := make(map[string]time.Duration)
	usages := make([]sessionUsage, len(a.conversions))
	for i, conversion := range a.conversions {
		usages[i] = conversion.session.usage()
		conversionCPU[conversion.remote] += usages[i].cpu
		// The kernel counts a helper's CPU only once streambox waits for it.
		helpers += usages[i].running
	}
	page.Totals.HelperCPU = fmtCPU(helpers)
	// Streams in progress count towards what was sent, not only finished ones.
	liveSent := make(map[string]int64)
	liveEventSent := make(map[*activityEvent]int64)
	for stream := range a.streams {
		written := stream.rec.written.Load()
		liveSent[stream.remote] += written
		path, _, _ := stream.note.snapshot()
		if event := a.transferEvent(stream.remote, path); event != nil {
			liveEventSent[event] += written
		}
	}

	var sent, videoSent int64
	counts := make(map[string]map[activityKind]int)
	for _, event := range a.events {
		if counts[event.remote] == nil {
			counts[event.remote] = make(map[activityKind]int)
		}
		counts[event.remote][event.kind]++
	}
	for _, device := range a.devices {
		deviceSent := device.sent + liveSent[device.remote]
		deviceVideo := device.videoSent + liveSent[device.remote]
		sent += deviceSent
		videoSent += deviceVideo
		name := deviceLabel(device.userAgent, device.client)
		if device.remote == filter {
			page.FilterLabel = name
		}
		traffic := fmtSize(deviceSent) + " sent"
		if deviceVideo > 0 {
			traffic += ", " + fmtSize(deviceVideo) + " of it video"
		}
		if cpu := device.cpu + conversionCPU[device.remote]; cpu > 0 {
			traffic += " · " + fmtCPU(cpu) + " CPU"
		}
		page.Devices = append(page.Devices, activityDeviceRow{
			Remote:        device.remote,
			Label:         name,
			Hostname:      device.hostname,
			MAC:           macs[device.remote],
			UserAgent:     device.userAgent,
			LastSeen:      ago(now.Sub(device.lastSeen)),
			LastSeenTitle: device.lastSeen.Format(timeTitleLayout),
			Requests:      plural(int(device.requests), "request"),
			Summary:       summarize(counts[device.remote]),
			Sent:          traffic,
			Selected:      device.remote == filter,
			lastSeen:      device.lastSeen,
		})
	}
	page.Totals.Sent, page.Totals.VideoSent = fmtSize(sent), fmtSize(videoSent)
	sort.Slice(page.Devices, func(i, j int) bool {
		a, b := page.Devices[i], page.Devices[j]
		if !a.lastSeen.Equal(b.lastSeen) {
			return a.lastSeen.After(b.lastSeen)
		}
		return a.Remote < b.Remote
	})

	for stream := range a.streams {
		if filter != "" && stream.remote != filter {
			continue
		}
		path, _, _ := stream.note.snapshot()
		if path == "" {
			continue
		}
		elapsed := now.Sub(stream.started)
		badge, kind := "Direct", "direct"
		if stream.download {
			badge, kind = "Download", "downloaded"
		}
		page.Live = append(page.Live, activityLiveRow{
			Elapsed: fmtElapsed(elapsed), Badge: badge, BadgeKind: kind, File: filepath.Base(path),
			Detail: fmtTransfer(stream.rec.written.Load(), elapsed) + " · original file, no conversion",
			Remote: stream.remote, Label: label(stream.remote, stream.userAgent, stream.client),
			UserAgent: stream.userAgent, started: stream.started,
		})
	}
	for i := len(a.conversions) - 1; i >= 0; i-- {
		conversion, usage := a.conversions[i], usages[i]
		if filter != "" && conversion.remote != filter {
			continue
		}
		row, running := conversionRow(conversion, usage, now)
		row.Label = label(conversion.remote, conversion.userAgent, conversion.client)
		page.Conversions = append(page.Conversions, row)
		if running {
			wall := now.Sub(usage.started)
			page.Live = append(page.Live, activityLiveRow{
				Elapsed: fmtElapsed(wall), Badge: row.Badge, BadgeKind: row.BadgeKind, File: row.File,
				Detail: fmtTransfer(usage.sent, wall) + " · " + fmtCPU(usage.cpu) + " CPU" + coreShare(usage.cpu, wall),
				Remote: row.Remote, Label: row.Label, UserAgent: row.UserAgent, started: usage.started,
			})
		}
	}
	sort.Slice(page.Live, func(i, j int) bool { return page.Live[i].started.After(page.Live[j].started) })
	page.Refresh = len(page.Live) > 0

	for i := len(a.events) - 1; i >= 0; i-- {
		event := a.events[i]
		if filter != "" && event.remote != filter {
			continue
		}
		row := eventRow(event, liveEventSent[event], now)
		row.Label = label(event.remote, event.userAgent, event.client)
		page.Events = append(page.Events, row)
	}
	if filter != "" && page.FilterLabel == "" {
		page.FilterLabel = "a device no longer listed"
	}
	return page
}

// conversionRow describes a browser conversion and reports whether it is
// still running.
func conversionRow(conversion *activityConversion, usage sessionUsage, now time.Time) (activityConversionRow, bool) {
	badge, video := conversionVideo(usage.mode)
	badgeKind := "encode"
	if usage.mode == "copy" {
		badgeKind = "remux"
	}
	running := usage.ended.IsZero()
	end := usage.ended
	if running {
		end = now
	}
	wall := end.Sub(usage.started)
	status := "ran " + fmtElapsed(wall)
	switch {
	case running:
		status = "running " + fmtElapsed(wall)
	case usage.failed:
		status = "interrupted after " + fmtElapsed(wall)
	}
	source := conversion.session.source
	start := time.Duration(conversion.session.start * float64(time.Second))
	return activityConversionRow{
		Time:      clock(usage.started, now),
		TimeTitle: usage.started.Format(timeTitleLayout),
		Badge:     badge,
		BadgeKind: badgeKind,
		File:      filepath.Base(conversion.path),
		Source:    describeFormat(conversion.path, source) + " · from " + fmtElapsed(start),
		Video:     video,
		Audio:     conversionAudio(source),
		Usage:     status + " · " + fmtCPU(usage.cpu) + " CPU" + coreShare(usage.cpu, wall) + " · " + fmtSize(usage.sent) + " sent",
		Remote:    conversion.remote,
		UserAgent: conversion.userAgent,
	}, running
}

// eventRow describes an audit event: its file's format, and how much of the
// file was sent for a watched or downloaded event, including live bytes of
// requests still in progress.
func eventRow(event *activityEvent, live int64, now time.Time) activityEventRow {
	sent := event.sent + live
	file := "streambox service"
	if event.path != "" {
		file = filepath.Base(event.path)
	}
	var details []string
	if event.format != "" {
		details = append(details, event.format)
	}
	switch {
	case event.kind == activityDeleted && event.size > 0:
		details = append(details, fmtSize(event.size))
	case event.kind != activityWatched && event.kind != activityDownloaded:
	case event.converted > 0 && sent == 0:
		details = append(details, fmtSize(event.converted)+" of converted video sent")
	case event.size > 0:
		details = append(details, fmtSize(sent)+" of "+fmtSize(event.size)+" sent")
	default:
		details = append(details, fmtSize(sent)+" sent")
	}
	return activityEventRow{
		Time:      clock(event.time, now),
		TimeTitle: event.time.Format(timeTitleLayout),
		Kind:      string(event.kind),
		Action:    activityActions[event.kind],
		File:      file,
		Detail:    strings.Join(details, " · "),
		Remote:    event.remote,
		UserAgent: event.userAgent,
	}
}

// readARP returns the MAC address of each IPv4 address in the kernel's ARP
// table. Only devices on the local network appear there, and only on Linux.
func readARP(ctx context.Context, path string) map[string]string {
	macs := make(map[string]string)
	if path == "" {
		return macs
	}
	data, err := os.ReadFile(path)
	if err != nil {
		slog.Log(ctx, loglevel.LevelTrace, "read ARP table", "path", path, "err", err)
		return macs
	}
	lines := strings.Split(string(data), "\n")
	for _, line := range lines[1:] {
		// IP address, HW type, Flags, HW address, Mask, Device. Flags 0x0
		// marks an incomplete entry.
		fields := strings.Fields(line)
		if len(fields) >= 4 && fields[2] != "0x0" && fields[3] != "00:00:00:00:00:00" {
			macs[fields[0]] = fields[3]
		}
	}
	return macs
}

// summarize lists a device's non-zero event counts, such as "2 watched ·
// 1 deleted".
func summarize(counts map[activityKind]int) string {
	var parts []string
	for _, kind := range []activityKind{activityWatched, activityFinished, activityDownloaded, activityDeleted, activityRestart} {
		if n := counts[kind]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, strings.ToLower(activityActions[kind])))
		}
	}
	if len(parts) == 0 {
		return "browsing only"
	}
	return strings.Join(parts, " · ")
}

// plural formats a count with its noun, adding "s" unless the count is one.
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// fmtCPU formats CPU time: "0 s", "340 ms", "4.2 s" or "3m12s".
func fmtCPU(d time.Duration) string {
	switch {
	case d <= 0:
		return "0 s"
	case d < time.Second:
		return fmt.Sprintf("%d ms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%.1f s", d.Seconds())
	default:
		return d.Round(time.Second).String()
	}
}

// coreShare formats CPU time as a share of one core over a wall-clock span,
// such as " (85% of one core)"; it is empty when the span is zero.
func coreShare(cpu, wall time.Duration) string {
	if wall <= 0 {
		return ""
	}
	return fmt.Sprintf(" (%d%% of one core)", int(100*cpu/wall))
}

// fmtElapsed formats a duration as "0:42", "12:05" or "1:02:05".
func fmtElapsed(d time.Duration) string {
	seconds := max(int(d/time.Second), 0)
	if seconds >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
	}
	return fmt.Sprintf("%d:%02d", seconds/60, seconds%60)
}

// fmtTransfer formats bytes sent over a duration, with their average rate.
func fmtTransfer(sent int64, elapsed time.Duration) string {
	if elapsed < time.Second {
		return fmtSize(sent) + " sent"
	}
	return fmt.Sprintf("%s sent, %.1f Mbit/s", fmtSize(sent), float64(sent)*8/elapsed.Seconds()/1e6)
}

// timeTitleLayout is the full time shown when hovering a brief one.
const timeTitleLayout = "2006-01-02 15:04:05 MST"

// clock formats t briefly: the time alone today, with the date otherwise.
func clock(t, now time.Time) string {
	switch {
	case t.Year() == now.Year() && t.YearDay() == now.YearDay():
		return t.Format("15:04:05")
	case t.Year() == now.Year():
		return t.Format("Jan 2 15:04")
	default:
		return t.Format("2006-01-02 15:04")
	}
}

// ago formats a duration as "just now", "5 min ago", "3 h ago" or "2 days ago".
func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d/time.Minute))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d/time.Hour))
	default:
		return fmt.Sprintf("%d days ago", int(d/(24*time.Hour)))
	}
}

// deviceLabel names a device from its User-Agent so the Activity page reads
// "Firefox on Android" instead of a raw header. The raw header stays in the
// page as a tooltip and in the journal. The client family that streambox
// remembers per IP address names the device only when the header is missing,
// so a browser at an address once used by a TV is still named a browser.
func deviceLabel(userAgent string, client clientKind) string {
	switch {
	case userAgent == "" && client == clientSamsung:
		return "Samsung TV"
	case userAgent == "":
		return "Unknown device"
	case detectClient(userAgent) == clientSamsung:
		return "Samsung TV"
	case strings.Contains(userAgent, "LGE") || strings.Contains(userAgent, "Web0S") || strings.Contains(userAgent, "webOS"):
		return "LG TV"
	}
	browser := firstMatch(userAgent, [][2]string{
		{"Edg/", "Edge"}, {"OPR/", "Opera"}, {"Firefox/", "Firefox"}, {"Chrome/", "Chrome"}, {"Safari/", "Safari"},
	})
	if browser != "" {
		// iPhone and Android User-Agents also name Mac OS X and Linux.
		system := firstMatch(userAgent, [][2]string{
			{"Android", "Android"}, {"iPhone", "iPhone"}, {"iPad", "iPad"}, {"CrOS", "ChromeOS"},
			{"Windows", "Windows"}, {"Mac OS X", "Mac"}, {"Linux", "Linux"},
		})
		if system == "" {
			return browser
		}
		return browser + " on " + system
	}
	// Other clients usually start with their name: "VLC/3.0.20 LibVLC/3.0.20".
	name, _, _ := strings.Cut(userAgent, " ")
	name, _, _ = strings.Cut(name, "/")
	if runes := []rune(name); len(runes) > 32 {
		name = string(runes[:32]) + "…"
	}
	return name
}

// firstMatch returns the name of the first fragment that text contains.
func firstMatch(text string, fragments [][2]string) string {
	for _, fragment := range fragments {
		if strings.Contains(text, fragment[0]) {
			return fragment[1]
		}
	}
	return ""
}

func (s *Server) serveActivity(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(r) {
		http.Error(w, "Only devices on the home network can see the Activity page.", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	page := s.activity.page(r.Context(), r.URL.Query().Get("device"), time.Now())
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	logFprintErr(r.Context(), "ui: write activity page", activityTemplate.Execute(w, page))
}

var activityTemplate = template.Must(template.New("activity").Parse(`<!DOCTYPE html><html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
{{if .Refresh}}<meta http-equiv="refresh" content="10">{{end}}
<title>Activity · StreamBox</title>
<style>
  body{font-family:sans-serif;max-width:820px;margin:2em auto;padding:0 1em;background:#111;color:#eee}
  a{color:#8cc8ff}
  a.back{color:#aaa;text-decoration:none;font-size:.9em}
  a.back:hover{color:#fff}
  h1{font-size:1.4em;margin:.6em 0 .2em}
  .note{color:#777;font-size:.85em;margin:.2em 0 1em;line-height:1.5}
  .note code{background:#1d1d1d;padding:.1em .35em;border-radius:3px;color:#aaa}
  .tiles{display:grid;grid-template-columns:repeat(auto-fit,minmax(140px,1fr));gap:.6em;margin:1em 0}
  .tile{background:#1a1a1a;border:1px solid #262626;border-radius:6px;padding:.6em .8em}
  .tile b{display:block;font-size:1.25em;font-weight:600;font-variant-numeric:tabular-nums}
  .tile span{color:#888;font-size:.78em}
  h2{font-size:1.1em;margin:1.5em 0 .5em;color:#aaa;text-transform:uppercase;letter-spacing:.05em;display:flex;align-items:center;gap:.4em}
  .badge{background:#252525;color:#777;font-size:.7em;padding:.1em .45em;border-radius:10px;font-weight:normal;letter-spacing:0;text-transform:none}
  ul{list-style:none;padding:0;margin:0}
  li{display:flex;align-items:center;gap:.8em;padding:.55em .3em;border-bottom:1px solid #222}
  li.selected{background:#18202a}
  .main{flex:1;min-width:0;display:flex;flex-direction:column;gap:.15em}
  .primary,.secondary,.detail{overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
  .secondary{color:#777;font-size:.8em}
  .detail{color:#999;font-size:.8em}
  a.device{color:inherit;text-decoration:none}
  a.device.secondary{color:#777}
  a.device:hover{color:#fff;text-decoration:underline}
  .when{color:#888;font-size:.85em;white-space:nowrap;font-variant-numeric:tabular-nums;min-width:5.6em}
  .kind{font-size:.75em;padding:.15em .5em;border-radius:4px;border:1px solid;white-space:nowrap;min-width:6.5em;text-align:center}
  .kind-watched,.kind-finished,.kind-direct{color:#8cc8ff;border-color:#31506b;background:#17222c}
  .kind-downloaded{color:#8fd19e;border-color:#2f5a3a;background:#15241a}
  .kind-deleted{color:#f08080;border-color:#6b2a2a;background:#2a1515}
  .kind-restart,.kind-encode{color:#e0a83a;border-color:#6b4f00;background:#1c1400}
  .kind-remux{color:#c7a6ff;border-color:#4b3a6b;background:#1d1729}
  .counts{color:#888;font-size:.8em;text-align:right;line-height:1.5}
  .filter{color:#aaa;font-size:.9em;margin:.5em 0}
  p.empty{color:#555;font-size:.9em}
  @media(max-width:560px){.when{min-width:0}.kind{min-width:5.8em}ul.devices li{flex-wrap:wrap;gap:.2em}ul.devices .counts{text-align:left;width:100%}.detail{white-space:normal}}
</style></head><body>
<a class="back" href="/ui">← Library</a>
<h1>Activity</h1>
<p class="note">Since streambox started <span title="{{.SinceTitle}}">{{.Since}}</span>. This page keeps the last {{.Limit}} events and forgets them on restart; the journal keeps everything: <code>journalctl --user -u streambox</code></p>
<div class="tiles">
<div class="tile"><b>{{.Totals.Sent}}</b><span>sent to devices</span></div>
<div class="tile"><b>{{.Totals.VideoSent}}</b><span>of it video</span></div>
<div class="tile"><b>{{.Totals.Conversions}}</b><span>browser conversions</span></div>
<div class="tile"><b>{{.Totals.HelperCPU}}</b><span>CPU in FFmpeg</span></div>
<div class="tile"><b>{{.Totals.ServerCPU}}</b><span>CPU in streambox</span></div>
</div>
{{if .Filter}}<p class="filter">Showing {{.FilterLabel}} ({{.Filter}}) · <a href="/ui/activity">Show all devices</a></p>{{end}}
{{if .Live}}<h2>Streaming now <span class="badge">{{len .Live}}</span></h2>
<ul>{{range .Live}}
<li><span class="when">{{.Elapsed}}</span><span class="kind kind-{{.BadgeKind}}">{{.Badge}}</span><div class="main"><span class="primary" title="{{.File}}">{{.File}}</span><span class="detail">{{.Detail}}</span><a class="device secondary" href="/ui/activity?device={{.Remote}}" title="{{.UserAgent}}">{{.Label}} · {{.Remote}}</a></div></li>{{end}}
</ul>{{end}}
<h2>Devices <span class="badge">{{len .Devices}}</span></h2>
{{if .Devices}}<ul class="devices">{{range .Devices}}
<li{{if .Selected}} class="selected"{{end}}><div class="main"><a class="device primary" href="/ui/activity?device={{.Remote}}" title="{{.UserAgent}}">{{.Label}}{{if .Hostname}} · {{.Hostname}}{{end}}</a><span class="secondary">{{.Remote}}{{if .MAC}} · {{.MAC}}{{end}} · {{.Requests}}</span><span class="detail">{{.Sent}}</span></div><div class="counts">{{.Summary}}<br><span title="{{.LastSeenTitle}}">seen {{.LastSeen}}</span></div></li>{{end}}
</ul>{{else}}<p class="empty">No requests yet.</p>{{end}}
{{if .Conversions}}<h2>Browser conversions <span class="badge">{{len .Conversions}}</span></h2>
<ul>{{range .Conversions}}
<li><span class="when" title="{{.TimeTitle}}">{{.Time}}</span><span class="kind kind-{{.BadgeKind}}">{{.Badge}}</span><div class="main"><span class="primary" title="{{.File}}">{{.File}}</span><span class="detail">{{.Source}}</span><span class="detail">{{.Video}}; {{.Audio}}</span><span class="detail">{{.Usage}}</span><a class="device secondary" href="/ui/activity?device={{.Remote}}" title="{{.UserAgent}}">{{.Label}} · {{.Remote}}</a></div></li>{{end}}
</ul>{{end}}
<h2>Events <span class="badge">{{len .Events}}</span></h2>
{{if .Events}}<ul>{{range .Events}}
<li><span class="when" title="{{.TimeTitle}}">{{.Time}}</span><span class="kind kind-{{.Kind}}">{{.Action}}</span><div class="main"><span class="primary" title="{{.File}}">{{.File}}</span>{{if .Detail}}<span class="detail">{{.Detail}}</span>{{end}}<a class="device secondary" href="/ui/activity?device={{.Remote}}" title="{{.UserAgent}}">{{.Label}} · {{.Remote}}</a></div></li>{{end}}
</ul>{{else}}<p class="empty">Nothing watched, downloaded or deleted yet.</p>{{end}}
</body></html>
`))

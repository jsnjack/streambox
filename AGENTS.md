# AGENTS.md

> See [AGENTS.universal.md](./AGENTS.universal.md) and [AGENTS.go.md](./AGENTS.go.md) for universal conventions,
> and [AGENTS.android.md](./AGENTS.android.md) for the Android app in `android/`.
> Refresh: `make standards`

---

## Overview

`streambox` is a minimal DLNA/UPnP media server for local-network video
playback on TVs and tablets. It scans a directory, advertises itself via SSDP,
serves files over HTTP, and exposes a small web UI for managing the library
(watch history, delete, refresh, restart the systemd unit). The server holds
no persistent identity — every process start is a fresh device.

---

## Architecture

```
main.go                       Thin entry point — delegates to cmd.Execute.
cmd/
  root.go                     Root cobra command: loads config, wires server +
                              ssdp, handles signals.
  config.go                   `streambox config init` subcommand.
  relay.go                    `streambox relay` and `streambox relay pair`:
                              flags, pairing file, finding the server,
                              size parsing.
  logger.go                   slog setup; defines LevelTrace and initLogger.
                              Fan-out handler: stderr (INFO or DEBUG) and an
                              optional trace file at TRACE level, set
                              independently by --debug and --trace. Under
                              systemd, stderr lines get journal priorities.
internal/
  config/
    config.go                 TOML schema, defaults, loader. DefaultConfig is
                              the template written by `config init`;
                              AddRelaySecret, run at start.
  loglevel/
    loglevel.go               Exports the custom slog `LevelTrace` constant so
                              any subsystem can log at trace level without
                              importing cmd.
  media/
    library.go                Recursive scan, in-memory object index, title
                              cleaner, fsnotify-based change watcher.
    flatten.go                Optional watcher that moves video files out of
                              newly-detected subfolders into the root once
                              the subfolder's contents stop changing.
    history.go                Bounded watch history with undo buffer.
    marks.go                  Watched-to-the-end marks: a user.streambox.watched
                              extended attribute on the file, in memory where
                              the file refuses it.
  server/
    playback.go               Browser playback HTTP endpoints (info, start,
                              heartbeat, stop, finished), embedded player
                              page and asset serving, conversion shutdown.
    transcode.go              ffprobe metadata cache, quality levels,
                              VA-API/software H.264 conversion, HLS sessions
                              that run ahead under a SIGSTOP/SIGCONT pacer,
                              segment pruning and buffer cleanup.
    convert.go                Lower quality on request: /convert/<level>/<id>
                              as progressive MPEG-TS with DLNA time seek,
                              the level that fits a link, watch credit from
                              FFmpeg's position.
    static/                   Player JavaScript/CSS, tv.js/tv.css (Play on TV
                              menu and now-playing bar), vendored hls.js 1.7.3
                              with Apache 2.0 license and provenance.
    thumbnails.go             On-demand FFmpeg frame extraction, bounded
                              in-memory LRU cache, JPEG_TN HTTP endpoint.
    thumbnail_label.go        Draws the episode badge and the watched tick
                              onto a thumbnail, anti-aliased in Go Bold
                              (golang.org/x/image), inside the centre square
                              that TVs keep.
    clients.go                Client family detection (Samsung by User-Agent),
                              remembered per IP for requests without one.
    diagnostics.go            Request logging middleware: INFO access line
                              per request (trace adds headers, SOAP bodies,
                              chunking) and the root-Browse loop warning.
    watched.go                Decides when a client has played enough of a
                              file to record it in the watch history, and
                              when it has played the end to mark it watched.
    access.go                 Admins and viewers: admin networks (default:
                              this machine's networks), relayed-request
                              detection, POST + same-origin checks for admin
                              actions, Host-based base URL for DIDL links.
    activity.go               Audit events (watched, finished, downloaded,
                              deleted, restart) to the journal and an
                              in-memory log; per-device traffic, CPU,
                              hostname and MAC; live streams; conversions;
                              /ui/activity page.
    relay.go                  Relay support on the server: pairing codes and
                              HMAC tokens (RelaySecret), relayClients
                              (X-Forwarded-For from a paired relay becomes
                              RemoteAddr), per-relay name and UUID, hello,
                              state, played reports, speed test, media for
                              Play on TV, the ▶ Play next folder, disconnect.
    away.go                   /ui/away (QR code, pairing code, relays) and
                              /ui/library.json for apps.
    tv.go                     tvLibrary: Play on TV's view of the library
                              (DIDL metadata from buildDIDL, next video in
                              the folder).
    usage.go                  CPU time of helper processes (ProcessState,
                              /proc/<pid>/stat) and of streambox (getrusage).
    server.go                 UPnP device + service descriptors,
                              ContentDirectory SOAP, file serving,
                              event subscriptions, web UI templates,
                              auto-regen state machine.
  renderer/
    discovery.go              Finder: M-SEARCH for MediaRenderers on the SSDP
                              interfaces, device descriptions, no speakers,
                              30 s cache.
    control.go                Controller: AVTransport/RenderingControl SOAP
                              (play, pause, seek, stop, status, volume) and
                              the Samsung retry ladder in Play.
    api.go                    API: /ui/tv endpoints for the web UI, one
                              session per TV polled every second, next
                              episode on end. Library is the server (or
                              relay) side: media URLs and next video.
  gena/
    gena.go                   UPnP event subscriptions (SUBSCRIBE, renew,
                              UNSUBSCRIBE, NOTIFY), shared by the server and
                              the relay.
  relay/
    pairing.go                Pairing (relay.json, 0600), pair-link parsing,
                              Pair: code (or none at home) → id + token.
    discover.go               FindServers: SSDP search for StreamBox
                              servers, relays left out.
    upstream.go               Requests to the server as a paired relay:
                              token, name and measured link speed headers;
                              /relay/state round trip; speed probe.
    cache.go                  Read-ahead cache: sparse file + 1 MiB block
                              bitmap per video, 4 workers, priority (waited
                              block, index, 16 MiB ahead, rest, next
                              episode), TVs held until data arrives, LRU,
                              records on disk, played ranges.
    network.go                Picks the TVs' network (default route, not the
                              VPN), clash check, User-Agent device names.
    relay.go                  Relay: SSDP announce under the server's relay
                              UUID, allow-list, reverse proxy that keeps
                              Host, local events and /ui/tv, state/hello/
                              played loops, status lines.
  ssdp/
    ssdp.go                   SSDP multicast discovery: NOTIFY broadcasts on
                              all physical IPv4 interfaces, M-SEARCH replies,
                              10s alive cadence, byebye-on-shutdown, Search
                              from port 1900.
android/                      The Android app (Kotlin, android/README.md):
  core/                       The relay in plain Kotlin, JVM-tested: HTTP,
                              XML, SSDP, GENA, read-ahead cache, TV control,
                              /ui/tv, Relay.
  platform/                   Foreground service, settings, networks,
                              auto-share, Quick Settings tile.
  ui/                         Compose: Share, Library (WebView), Take with
                              you, pairing.
```

---

## Key Flows

1. **Startup** — `runServe` loads defaults, overlays the TOML file (if any),
   then overlays CLI flags. Scans the media directory. Generates a fresh
   random UUID for this run and seeds `SystemUpdateID` from
   `time.Now().Unix()` (spec-compliant baseline — a returning client that
   cached a value can't mistake it for "nothing changed"). Starts HTTP + SSDP
   goroutines, blocks on SIGINT/SIGTERM.
2. **DLNA browse** — TV sends SOAP `Browse` to `/contentdirectory/control`.
   `Server.browse` walks `media.Library`, builds a DIDL-Lite XML fragment, and
   returns it wrapped in a SOAP envelope. An empty ObjectID means the root.
   Samsung TVs also call `X_GetFeatureList`, answered with a
   `samsung.com_BASICVIEW` list that points every media type at the root,
   and `X_SetBookmark`, accepted and ignored.
3. **File playback** — TV fetches `/files/<id>`. `serveFile` resolves the ID
   and streams the file with `http.ServeContent` (range support, MIME, DLNA
   headers). It records the file in `WatchHistory` once one client has
   received 32 MiB of it, or half of a smaller file, within 10 minutes, so
   HEAD requests, browse previews and index reads do not count. It marks the
   file watched to the end (`WatchMarks`) once the client has received 32 MiB
   of the file's last tenth, or half of it for a small file; `countingWriter`
   takes each write's file offset from the reply's `Content-Range`. File IDs
   are stable hashes of the on-disk path — survive restarts so partial
   playback can resume.
4. **Library invalidation + auto-regen** — fsnotify create/remove/rename
   events debounced 2 s. On fire: `Library.Reload` rescans, `BumpUpdateID`
   increments `SystemUpdateID` and (a) NOTIFYs subscribers, (b) marks an
   auto-regen pending. A background ticker (every 5 s) fires the pending
   regen once a 30 s cooldown has elapsed: byebye-old + alive-new over SSDP,
   new in-memory UUID. TVs then see a brand-new device on their next
   discovery and fetch a fresh state.
5. **Web UI delete** — `/ui/delete` removes the file from disk and reloads
   the library for an immediate UI refresh. The fsnotify-driven bump above
   handles TV notifications ~2 s later (deduplicated single event).
6. **UPnP eventing** — TVs SUBSCRIBE to `/contentdirectory/events` and
   `/connectionmanager/events`. Each SUBSCRIBE with a CALLBACK header creates
   a SID; an unknown-SID renewal returns 412 so the control point must
   re-SUBSCRIBE; failed NOTIFYs evict the subscription on first failure
   (no 30-min ghost callbacks).

---

## Build & Run

```bash
make check                            # full validation gate (fmt+vet+build+test+lint)
make android-check                    # APK, JVM tests, lint (android/README.md)
make screenshots                      # app screens in bin/screenshots
make lock                             # rewrite Gradle lockfiles
make build                            # multi-arch binaries under bin/
./streambox                           # INFO+ on stderr
./streambox --debug                   # DEBUG+ on stderr
./streambox --trace                   # INFO+ on stderr AND TRACE+ in /tmp/streambox.log
./streambox --debug --trace           # DEBUG+ on stderr AND TRACE+ in /tmp/streambox.log
./streambox --media ~/Videos          # override media dir
./streambox --version                 # print stamped version
./streambox config init               # write default config to UserConfigDir
```

`--debug` and `--trace` are independent: stderr level reflects `--debug`,
the trace file (truncated on every start) reflects `--trace`. The "ready"
line `streambox ready url=… name=…` is always emitted at INFO so the
terminal shows readiness regardless of where logs go.

`--trace` records every HTTP request with its headers, both SOAP bodies
(capped at 16 KB), the reply status and size, and whether the reply was
chunked, so one session with a new TV is enough to diagnose it. Media bodies
are not logged. A client that sends four root `BrowseMetadata` requests
within 10 s without browsing children logs a WARN at any level: that is how
a TV behaves when it cannot parse the Browse reply.

Smoke test: from another host, `curl http://<host>:8080/ui` lists the videos.

---

## Configuration

- File location: `os.UserConfigDir()/streambox/config.toml`
  (typically `~/.config/streambox/config.toml`, respects `$XDG_CONFIG_HOME`).
- Format: TOML. Schema in `internal/config/config.go` (`Config` struct).
- Override order (lowest → highest): defaults → TOML file → CLI flags.
- `--config` / `-c` overrides the auto-detected file location.

No persistent state files. Identity (UUID, SystemUpdateID) is regenerated
on every process start. Watched marks are extended attributes on the media
files themselves, not state files.

---

## Design Decisions

- **Browser playback preserves 1080p.** Browser-compatible MP4/WebM files play
  directly; compatible H.264 is remuxed, with AAC conversion only when needed.
  Other video uses VA-API hardware decoding/scaling/encoding when a Linux render
  device is present, then software decode + hardware encode, then two-thread
  `libx264` ultrafast. Encoding fits within the chosen level (1080p 6M,
  720p 3M, 480p 1.2M; "original" copies when it can, else 1080p) without
  upscaling. HLS uses fragmented MP4 in an EVENT playlist and locally embedded
  hls.js. There is no `-readrate`: `playbackSession.pace` runs every second,
  SIGSTOPs FFmpeg when it is more than 5 minutes ahead of the newest fetched
  segment (or holds 1 GiB) and SIGCONTs it below 3 minutes, and deletes
  segments more than 2 minutes behind the playhead the player reports in its
  15 s heartbeat (`/ui/playback/heartbeat`, which answers with the kept and
  encoded range). The player seeks inside that range without a new session;
  copy seeks report the real keyframe position so the player can skip preroll
  accurately. Pause keeps the session (15-minute limit); page exit stops it;
  idle sessions expire after 1 minute. At most one video encode and two
  converted sessions run concurrently; paused sessions are evicted first.
  Buffers live in `Config.PlaybackDir` (`~/.cache/streambox/playback`, old
  `streambox-playback-*` dirs removed at start; tests use the temp dir).
  `Server.Close` cancels conversions and removes buffers on process
  shutdown. Browser resume positions, volume and the quality choice live in
  localStorage, not in server state files. The player (player.js) never
  changes quality by itself. A stall after 2 s of playback pauses it until
  the buffer holds a goal (20 s, doubling per stall up to 240 s) or stops
  growing for 8 s with 5 s in it. After 2 stalls, a **Lower quality**
  button starts the next level down at the same position. hls.js buffers
  120 s ahead on TVs and 600 s elsewhere.

- **Playback integration checks.** `go test -tags integration ./internal/server`
  requires FFmpeg/ffprobe and generates synthetic videos to check JPEG frames,
  codec copying, audio conversion, seeking, 1080p scaling, hardware fallback,
  HTTP streaming, and cleanup. `make check` does not require FFmpeg.

- **On-demand thumbnails.** If FFmpeg is on PATH, `/thumbnails/<id>` extracts
  a frame at five seconds (falling back to the start for short clips) as a
  JPEG_TN image bounded to 160×160, padding frames wider than 16:9 to 16:9.
  The cache holds plain frames; `badgeThumbnail` draws badges on every
  request in Go, anti-aliased, with Go Bold from `golang.org/x/image`
  (compiled into the binary), so it needs neither FFmpeg's drawtext filter
  nor server fonts. `x/image` stays at v0.24.0, the last release that
  supports the module's `go 1.21`. It draws the episode code
  (`media.EpisodeCode`: `S01E02`, `s1e2`, `1x02`) as `S01`/`E02` on a
  rounded badge, and for a watched file a darker frame and a white tick on
  a green disc. LG crops thumbnails to their centre square and
  draws a play icon on its top-right quarter and the title on its bottom
  fifth, so badges stay inside the square and out of those zones; the 16:9
  padding keeps the square at least 90 pixels. A watched file's thumbnail
  URL ends in `/watched` so TVs that cache by URL refetch it; both URLs
  serve the current state, and no Last-Modified is sent because a mark does
  not change the file's mtime. The ETag carries `thumbnailVersion` and the
  watched state; bump the version when the image content changes so
  browsers drop stale copies. The web UI loads images lazily and DIDL advertises
  `upnp:albumArtURI`. One FFmpeg process runs at a time with a 20 s timeout
  including queueing. A 256-entry in-memory LRU is keyed by path, size,
  and modification time; failures are cached for one minute. No persistent
  cache files or watch history entries are created. Missing FFmpeg disables
  thumbnails without affecting browsing or playback.

- **No persistent identity.** The server has no `uuid` or `updateid` file.
  Every start gets a fresh random UUID; `SystemUpdateID` is seeded from
  `time.Now().Unix()`. This is paired with auto-regen, which churns the UUID
  on library changes anyway — persistent identity would be dead weight.
  TVs simply see "the StreamBox is a new device" each time, do fresh
  discovery + subscription, and end up with current state.
- **Watched marks as extended attributes.** Marking a file watched to the
  end sets `user.streambox.watched` (an RFC 3339 time) on the file, so marks
  survive restarts, follow renames and vanish with the file, without a state
  file. A file that refuses it (FAT, some shares, another owner) is marked
  in memory until restart, with a WARN. Setting the attribute changes ctime,
  not mtime, so cached thumbnail frames stay valid, and fsnotify reports it
  as Chmod, which the library watcher ignores. The browser player reports
  finishing to `/ui/playback/finished` because HLS segments do not show the
  file position. Marking does not bump `SystemUpdateID`: a regen during the
  credits could interrupt playback.
- **Auto-regen on library change.** A bump (fsnotify-driven) marks
  `regenPending=true`; a background ticker fires `OnAutoRegen` after a 30 s
  cooldown. `OnAutoRegen` calls `ssdp.UpdateIdentity`, which multicasts
  ssdp:byebye for the old UUID and ssdp:alive for the new one. SSDP alives
  also continue at the regular 10 s cadence, so a TV that wakes within
  ~10 s of the alive burst still picks up the new device.
- **fsnotify with 2 s debounce.** Bulk file operations fire many events;
  one rescan covers a burst.
- **All physical IPv4 interfaces for SSDP.** Virtual interfaces (docker,
  veth, virbr, tun/tap) are filtered — they cause spurious NOTIFY traffic and
  occasional TV duplicate-device bugs.
- **LG TV cache workaround (`recent_buckets`).** LG TVs cache directory
  listings aggressively per-container-ID. Auto-regen helps via fresh device
  identity, but if a TV stays on a folder it has already cached, it won't
  re-Browse it. Setting `recent_buckets = N` creates `Recent 1`, `Recent 2`,
  …, each a distinct container ID — navigating to an unvisited bucket forces
  a fresh fetch.
- **Manual "Regenerate UUID" button.** Auto-regen by hand, for stuck clients.
- **Play on TV (DMC).** `renderer.API` is mounted at `/ui/tv` and is
  viewer-allowed. The media URL handed to a TV uses the local address the
  routing table picks for the TV's host and `cfg.Port`; the metadata is the
  item's own `buildDIDL` output with the same base, because Samsung checks
  it against what it accepts when browsing. `Controller.Play` retries
  714/402/501/600 with `video/x-mkv` (Matroska) and then empty metadata,
  stops and retries on 705/701, retries `Play` on 701, and maps HTTP
  401/403 and UPnP 606 to `ErrNotAllowed` (Samsung's Allow prompt). The
  session poller ends a session 10 s after the TV stops, or plays
  `Library.Next` when it stopped within 30 s of the end. Watching is
  tracked by the TV's own `/files` requests, as for browsing. TV searches
  go out from the SSDP socket (`ssdp.Server.Search`): TVs answer to the
  M-SEARCH's port, and a firewall open only for UDP 1900 drops answers to
  a random one. Renderers whose `GetProtocolInfo` sink has no `video/`
  (Sonos) are left out.
- **Admins and viewers.** Delete, rescan, restart, regenerate UUID and the
  Activity page are admin-only (`Server.adminAction`: POST, same origin,
  `isAdmin`). A request is an admin's when its remote IP is in
  `AdminNetworks` (nil: loopback plus every up interface's network, re-read
  each minute) and it is not `relayed`: no `X-StreamBox-Relay`,
  `X-Forwarded-For` or `Forwarded` header, and a `Host` that is a name or
  the address the request arrived on. So a relay or port forward on an
  admin network still makes its users viewers. `newTestServer` makes tests
  admins (192.0.2.0/24) unless they set `AdminNetworks`.
- **Host-based DIDL links.** `buildDIDL` takes `requestBase(r)`: `http://`
  plus the request's validated `Host` (port from the connection when
  missing), falling back to `cfg.IP:Port`. A relay that keeps the TV's
  `Host` header therefore needs no rewriting of Browse replies. SSDP
  `LOCATION` still uses `cfg.IP`.
- **Fan-out logging via `slog`.** A single multi-handler dispatches each
  record to stderr (INFO or DEBUG depending on `--debug`) and, if
  `--trace` is set, also to `/tmp/streambox.log` at TRACE level. Both
  destinations are filtered independently. When `JOURNAL_STREAM` matches
  stderr's device and inode, stderr lines start with a syslog priority
  (`<6>`) and drop `time=`, because the journal stamps them.
- **Access log for auditing.** `logRequests` writes one INFO `access` line
  per request after the reply: remote IP, client family, method, URI,
  status, bytes, duration, User-Agent, and the video's file name. Handlers
  name the file with `noteFile(r, path)`, because URLs carry only hashed
  IDs. `Server.audit` writes `watched`, `file downloaded`, `file deleted`
  and `service restart requested` as separate INFO lines and adds them to
  the Activity page; the restart line is written before the restart because
  the process may stop before its access line.
- **Activity page in memory only.** `/ui/activity` lists the last 1000
  audit events, 100 browser conversions and up to 256 devices (least
  recently seen forgotten first). Nothing is persisted, matching "no
  persistent state files"; the journal is the long-term record. Device
  names come from the User-Agent; the per-IP client family is used only
  when the header is missing. Hostnames come from a background reverse DNS
  lookup (once per device per hour) and MACs from `/proc/net/arp`;
  `newTestServer` disables both. CPU time: `addRequestCPU` credits FFmpeg
  and ffprobe runs to the request (thumbnails, probes) and so to its
  device; conversion sessions track their own FFmpeg CPU, live from `/proc`
  while running. The FFmpeg total adds running conversions to
  `RUSAGE_CHILDREN`, which counts a process only once it is waited for.

- **Relay (StreamBox Away).** `streambox relay` shows the server on
  another network through a VPN that only the relay's machine has. The
  server builds links from `Host`, and the relay keeps the TV's `Host`, so
  Browse replies need no rewriting. The relay answers SUBSCRIBE itself
  (`gena`) and NOTIFYs when `/relay/state` (polled every 5 s) shows a new
  SystemUpdateID; a new UUID gets byebye + alive. Its UUID is derived from
  the server's UUID and the relay ID, so it changes with every regen. A
  paired relay's `X-Forwarded-For` replaces RemoteAddr in `relayClients`,
  so the Activity page, Samsung detection and watch thresholds see the
  TV; the relay header keeps such requests viewers'. Read-ahead downloads
  carry `X-StreamBox-Prefetch` and do not count as watching; the relay
  posts what TVs read to `/relay/played` every 10 s, and the answer lists
  videos marked watched, which the cache drops after 30 idle minutes.
  Prepare (before Play on TV) waits up to 15 s for the first and last
  block, because Samsung answers 716 when the first bytes are slow, and
  posts `/relay/play-next`. A relay reports played ranges once more when
  it stops.
- **Buffer first, lower quality on request.** A slow link gets the
  original after a longer wait, never a lower quality by itself, because
  the wait keeps full quality and the server (a small NUC) encodes slowly.
  Browse lists only `/files/` links. Play on TV through a relay (Go and
  Kotlin) calls `Hold`: the cache downloads the whole video and returns
  `startDelay`, the time the rest needs at the measured speed with 1.3 ×
  headroom, less the video's duration, so playback never overtakes the
  download. A wait of 15 s or more keeps the session BUFFERING with
  `startsIn`, rechecked every 5 polls; the TV gets nothing until it ends.
  The bar's `start` and `lower` actions play the original or a converted
  stream now; `stop` ends the wait. The app's Take with you badges use the
  same formula. `/relay/media?quality=lower` picks the best level that
  fits 70% of the link (`X-StreamBox-Link-Speed`), is smaller than the
  original and not taller than the source, and says why in `note`.
  `/convert/<level>/<id>` is MPEG-TS with `DLNA.ORG_OP=10` (time seek, no
  byte ranges); FFmpeg writes to the reply, so TCP back-pressure paces it.
  At most 2 run; a third waits 5 s, then 503. Watch credit maps FFmpeg's
  output time to the same share of the file. The relay's cache asks with
  `quality=original`, because it keeps the original.
- **Android app: the same relay in Kotlin, not the Go binary.** Native
  code keeps the APK small (3.2 MB) and lets the core use Android's
  networks directly. Change the protocol in both: `internal/relay` and
  `android/.../core`, whose JVM tests and the opt-in `InteropTest` (a
  real server) cover it. The core has its own HTTP/1.1 client and server
  because HttpURLConnection refuses SUBSCRIBE and NOTIFY, rewrites Host
  and unzips replies. Sockets to TVs are bound to the Wi-Fi network
  (`Network.bindSocket`), since a VPN may take all traffic. While the
  server is away, Play on TV uses the DIDL description the cache kept.
  The server's pairing page links `streambox://pair?server=…&code=…`.
- **relay_secret added at start.** When the config has no
  `relay_secret`, `config.AddRelaySecret` adds one at start (before any
  TOML table, the file made 0600; a missing file becomes DefaultConfig),
  so relays need no editing. It never writes through a symbolic link,
  which may lead into a dotfiles repository; the Away page then shows the
  line. `relay_secret = ""` keeps relays off.
- **Pairing without a code at home.** `pairsWithoutCode` lets a request
  pair with an empty code when it is an admin's (`isAdmin`), carries
  `X-StreamBox-Pair` (a page on another site cannot send it without a CORS
  preflight, which the server never answers) and names the server by IP
  (a name could be DNS rebinding). Such a device could delete files anyway.
  `streambox relay pair` and the app's pairing screen search by SSDP for
  MediaServers made by StreamBox, skipping relays (" (via "). They also
  ask each address of the /24, as multicast may not reach the server,
  which therefore rejoins its group every 2 minutes (`joinGroup`).

---

## Gotchas

- `Library.Reload` constructs a fresh `Library` and copies its fields under
  the write lock — callers keep their `*Library` pointer.
- `Watch` returns once watchers are wired and runs the loop in a goroutine.
  An error from `fsnotify` after startup logs and continues (the function
  has already returned).
- The `Recent` virtual folder reuses item IDs from `All`. `parentCtx` in
  DIDL output is the *container being browsed*, not the item's real parent,
  so back-navigation from inside `Recent` works on TVs.
- `flatten` mode only watches direct children of the media root. Events for
  deeper paths are ignored on purpose.
- Auto-regen uses `regenCheckInterval = 5 s` ticker + `regenCooldown = 30 s`;
  worst-case latency from a library change to actual regen is
  ~`debounce + cooldown + checkInterval` ≈ 37 s.
- The auto-regen `OnAutoRegen` callback is nil-checked rather than asserted —
  tests construct a `Server` without it.
- DLNA XML must never contain numeric character references such as `&#34;`:
  Samsung TVs then list the server but show its folders as empty. Escape
  with `escXML`, which writes the five named entities; never use
  `xml.EscapeText`. The replay tests in `samsung_test.go` check every reply.

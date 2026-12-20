streambox
==============

`streambox` is a minimal DLNA media server that makes your video files visible
to TVs, tablets and other UPnP/DLNA clients on your local network.
It is known to work on **Samsung and LG smart TVs**, and follows the
standard DLNA/UPnP spec, so it should work on other compatible clients too.

### Description
```
Minimal DLNA media server for video files

Usage:
  streambox [flags]
  streambox [command]

Available Commands:
  completion  Generate the autocompletion script for the specified shell
  config      Manage streambox configuration
  help        Help about any command

Flags:
  -c, --config string   Path to TOML config file
  -d, --debug           DEBUG-level logging on stderr
  -h, --help            help for streambox
  -i, --iface string    Network interface for SSDP (default: auto-detect)
  -m, --media string    Directory to serve video files from
  -n, --name string     Friendly device name shown on the TV (default "StreamBox")
  -p, --port int        HTTP port (default 8080)
      --trace           TRACE-level logs to /tmp/streambox.log (truncated each run)
```

`--debug` and `--trace` can be combined — they control stderr and the trace
file independently.

Streambox generates clean, human-readable titles from filenames automatically:
- `The.Dark.Knight.2008.1080p.BluRay.x264.mkv` → **The Dark Knight**
- `Breaking.Bad.S03E07.720p.mkv` → **Breaking Bad S03E07**
- `some.movie.name.mkv` → **Some Movie Name**

### Details
When you run `streambox` it will:
 - scan the media directory recursively for video files
 - advertise itself on the local network via SSDP/UPnP so DLNA clients discover it automatically
 - serve virtual folders: **All** (every video, flat list) and one or more **Recent** folders (files modified within the last N days)
 - keep file IDs stable across restarts, so your TV can resume playback of the same file
 - generate clean, human-readable titles from filenames
 - regenerate its UPnP UUID automatically when files change, so the TV picks up new content without manual intervention

### Browser playback

Open `http://<host>:8080/ui` and select a video. The browser player includes a
full-video seek bar, volume controls, fullscreen, keyboard shortcuts, and resume
positions saved in that browser. Press Space to pause, the arrow keys to skip
10 seconds, M to mute, and F for fullscreen. A TV remote's play, pause, fast
forward and rewind keys work too. A light band under the seek bar shows how
far ahead the browser has buffered.

Install **FFmpeg and ffprobe** on the server for automatic format conversion.
Browser-compatible MP4 and WebM files play directly. H.264 video in other
containers is copied into an HLS stream without video encoding; incompatible
audio is converted to AAC. Other video formats are converted on demand to
H.264/AAC at **up to 1920×1080**, preserving smaller source resolutions.

On Linux, Streambox automatically tries a `/dev/dri/renderD*` graphics device
for VA-API hardware decoding, scaling, and H.264 encoding. This uses the Intel
media hardware on N200 systems when the appropriate drivers are installed and
the service has access to the render device. If hardware decoding fails, it
tries software decoding with hardware encoding, then falls back to a fast
software encoder limited to two threads. Actual real-time performance depends
on the source video and server hardware.

Converted playback uses locally bundled hls.js; no CDN or JavaScript package
installation is needed. Playback favours smoothness over saving traffic: the
converter runs as fast as it can until it is five minutes ahead of the player,
then waits until the lead falls below three minutes, and the browser buffers
up to ten minutes ahead (two on a TV's browser, which has less memory).
Buffers live in
`~/.cache/streambox/playback` (up to 1 GiB per session, cleared when
streambox starts); segments more than two minutes behind the player are
deleted. Pausing keeps the session for up to 15 minutes, so resuming and
rewinding are instant, and seeking inside what is already converted needs no
new conversion; a seek further ahead or more than two minutes back starts a
new one. Leaving the page or shutting down the server stops conversion and
removes its buffer; abandoned sessions expire after one minute without
requests. One video transcode and up to two converted playback sessions may be
active at a time, and a paused session gives up its slot when another video
needs it. Direct browser and DLNA playback do not use these conversion slots.

The quality menu offers **Original** (the default), 1080p (6 Mbps), 720p
(3 Mbps) and 480p (1.2 Mbps). The player never lowers the quality by
itself: when the connection cannot keep up, it pauses to build a longer
buffer, 20 seconds after the first stall and twice as long after each
further one, up to four minutes. After two stalls it also offers a
**Lower quality** button, which goes on at the next level down from the
same position. Network errors are retried with backoff for up to a minute
without progress.

### Play on TV

Every video in the web UI has a **▶ TV** button (and the player page a
**Play on TV** button) that lists the TVs on the network which accept
commands: UPnP MediaRenderers, which LG and Samsung TVs are. Pick one and
the TV plays the original file with its own player, so you can choose an
episode on your phone instead of with the TV remote. A bar at the bottom of
the page then shows what the TV is playing, with pause, ±10 seconds,
volume, stop and **Next episode**, which starts the next video in the same
folder when this one ends. The bar follows the TV by asking it for its
position every second.

The search for TVs goes out from the SSDP port, UDP 1900, so the TVs
answer to that port: a firewall that lets SSDP in (such as
`firewall-cmd --add-port=1900/udp`) lets their answers in too. Speakers
that play no video, such as Sonos, are left out of the list.

Samsung TVs ask once whether to allow the device: choose **Allow** with the
remote. To stop the question, set Settings → General → External Device
Manager → Device Connection Manager → Access Notification to **First time
only**. When a TV refuses the description of a Matroska file, streambox
retries as `video/x-mkv` (older Samsung models) and then without a
description. If a TV still refuses, play the video from the TV's own media
app, which uses only browsing.

### Watch elsewhere: the relay

A **relay** shows streambox to the TVs at another place, such as a friend's
flat, when only your laptop (or Android tablet) has a VPN back home. The
TVs there need no VPN and no app: their media app lists
"StreamBox (via laptop)" and plays from it. The relay announces the server
on that Wi-Fi, forwards the TVs' requests through the VPN, and answers the
TVs' event subscriptions itself, because the server cannot reach them.

1. Nothing to set up on the server: when its config has no `relay_secret`,
   streambox adds one when it starts (`relay_secret = ""` keeps relays
   off). It does not write into a config file that is a symbolic link; the
   Away page then shows the line to add.
2. Pair the laptop once, at home:

   ```bash
   streambox relay pair
   ```

   It finds the server on the home network and pairs without a code,
   because devices there are admins anyway. Over a VPN that ends on the
   server, give its address instead: `streambox relay pair --server
   10.8.0.1:8080`. From any other network, open **Away** in the web UI on
   a device at home and run the command it shows, with a code that works
   for 15 minutes. The pairing is kept in `~/.config/streambox/relay.json`.
3. At her flat, with the VPN up:

   ```console
   $ streambox relay
   ✓ Home server   http://10.8.0.1:8080       24 ms · 38.0 Mbps
   ✓ This network  wlp2s0 192.168.0.23/24     no address clash with home
   ✓ Sharing       "StreamBox (via laptop)" with 192.168.0.0/24, read-only
     TV browser    http://192.168.0.23:8080
   21:02  LG TV  192.168.0.40  browsing
   21:03  LG TV  192.168.0.40  playing Show S01E03 · 38.0 Mbps
   21:47  Show S01E03  watched to the end ✓
   ```

Videos go through a **read-ahead cache** (`~/.cache/streambox/relay`, at
most 16 GB, least recently used out first): the relay downloads ahead of
the TV over four connections, so a VPN that stalls or drops for a while
costs nothing once a few minutes are cached, and a seek back plays at
Wi-Fi speed. A TV that asks for bytes not yet downloaded waits for them
rather than getting an error. When an episode is complete, the next one in
its folder downloads too, and a watched episode leaves the cache. These
downloads do not count as watching: the relay reports what the TV actually
played, so Recently Watched and the watched ticks stay right. Flags:
`--iface` picks the TVs' network, `--port` the port (8080), `--name` the
name after "via", `--cache-size 0` turns the cache off.

When the VPN is slower than a video needs, it still plays at full quality,
after a longer wait. Play on TV holds the video until the rest of it can
download before the TV gets there: the time the rest needs at the measured
speed, with 30% to spare, less the video's length. Meanwhile the bar shows
**Buffering · starts in N min**, with **Play now** (the original, which may
pause to buffer) and **Lower quality now**. Lower quality needs FFmpeg on
the server, which converts the video to H.264 at 1080p, 720p or 480p,
whichever fits in 70% of the measured speed; the TV can still seek in it,
and at most two converted streams run at once. A TV playing from its own
media app always gets the original, with the cache reading ahead of it.

Relayed devices are always viewers: they cannot delete anything, and the
relay refuses requests from outside its own network. The web UI works
through the relay too, at the **TV browser** address: Play on TV lists the
TVs at her flat, and a video sent that way also goes to a **▶ Play next**
folder at the top of the relay's listing, so a TV that refuses the command
can still play it from its media app. The web player there also plays the
original and buffers longer when the VPN is slow. The Away page lists the
relays that reported in the last 10 minutes, with their speed, cache and
TVs, and a **Disconnect** button; changing `relay_secret` revokes every pairing.

#### On an Android phone or tablet

The **StreamBox** app (Android 10 or later) is the same relay, built for
the device you carry. Install `streambox.apk` from the latest release (the
Away page links it) and open it at home: it lists the server on your Wi-Fi,
and one tap on **Pair** pairs it, without a code. From elsewhere, scan the
Away page's QR code and press **Open in the StreamBox app**. At her flat,
with the VPN up:

- **Share** checks the home server, the VPN and the Wi-Fi, then one switch
  shares with the TVs on that Wi-Fi. The notification shows how many TVs
  watch and the VPN's speed. Turn on **Share automatically on this Wi-Fi**
  and it starts by itself next time; a Quick Settings tile does the same.
- **Library** is the web UI through the relay, with Play on TV.
- **Take with you**: tick episodes to keep on the device. They download at
  once (at full speed at home) and play on her TV even with the VPN down.
  While sharing, each episode says whether it is **Ready** (on the device),
  **Plays now**, or **Starts in N min, at full quality**: the wait Play on
  TV would hold it for.

Building it, its permissions and its tests: [android/README.md](android/README.md).

### Thumbnails

Install [FFmpeg](https://ffmpeg.org/download.html) on the server and ensure
`ffmpeg` is on its PATH. Streambox automatically shows video frame thumbnails
in the web UI and advertises them to DLNA clients that display album art.

Thumbnails are generated when requested, using a frame five seconds into the
video (or the first frame for short clips). TV episodes get their season and
episode on two lines, such as `S03` over `E07`, so you can tell episodes
apart at a glance. Streambox reads the code from the file name and recognises
`S03E07`, `s3e7`, `S03 E07` and `3x07`. TV menus such as LG's show
thumbnails in square tiles cut from the middle of the image, so the badges
sit inside that middle square, clear of the TV's play icon and title.
Frames wider than 16:9, such as 2.39:1 films, get black bars to make them
16:9, so the square is large enough for the badges. Generation runs one video at a time
with a 20-second timeout. Up to 256 thumbnails are cached in memory; replacing
or modifying a video invalidates its cached frame. No images are written into
your media directory, and thumbnail requests do not record watch history.

Without FFmpeg, browsing and playback continue with text listings. A video that
cannot be decoded shows an empty thumbnail in the web UI; failed generation is
retried after one minute. Whether a TV displays the supplied thumbnail depends
on its DLNA client.

### Watched videos

A video you have watched to the end gets a green tick on its thumbnail and a
darker frame, on the TV and in the web UI, where its entry also says
**✓ Watched**. A video counts as watched to the end once one device has
streamed about a minute of its last tenth: 32 MiB of it over DLNA, or 60
seconds in the browser player. Stopping during the closing credits still
counts; an episode you stopped halfway does not, and short reads of a file's
index by a TV do not either.

Streambox stores the mark on the video file itself, as the extended
attribute `user.streambox.watched`, so it survives restarts, stays with the
file when you rename it and disappears when you delete it. No state file is
written. To remove a mark:

```bash
setfattr -x user.streambox.watched "Show.S03E07.mkv"
getfattr -d "Show.S03E07.mkv"        # list the marks on a file
```

Ext4, Btrfs and XFS support these attributes. On FAT, exFAT or a network
share that refuses them, and for files streambox cannot write to, the mark
lasts until streambox restarts, and a warning says so. Without FFmpeg there
are no thumbnails, so only the web UI shows the mark.

A watched video's thumbnail has a different URL, so a TV fetches the new
image when it next loads the folder. An LG TV that shows a cached listing
may show the tick only after the next library change, a restart or
**Regenerate UUID** (see below).

### LG TV: stale folder content

LG TVs aggressively cache DLNA folder listings and often ignore standard
UPnP cache-invalidation signals (`SystemUpdateID` changes, SSDP alive
notifications). Streambox handles this in two ways:

**1. Auto-regen on library change (built in, automatic)**

Whenever a file is added or removed, streambox waits a brief cooldown then
regenerates its UPnP device UUID. It multicasts `ssdp:byebye` for the old
identity and `ssdp:alive` for the new one. The TV treats this as a brand-new
device on its next discovery, so it fetches a fresh listing instead of using
its cache. No restart, no manual action, no daemon required.

**2. Multiple Recent folders (`recent_buckets`)**

If the TV stays on a folder it has already cached (e.g. it's currently
displaying `Recent` when content changes), it may not re-fetch even after
auto-regen. Setting `recent_buckets = 3` in the config exposes **Recent 1**,
**Recent 2**, **Recent 3**, … — each a distinct container ID showing the
same recently-added files. Because LG fetches each container fresh on first
open, you can force a live view by navigating to a bucket you haven't
visited yet.

**3. Manual "Regenerate UUID" button**

Same effect as auto-regen but on demand. Open the web UI
(`http://<host>:8080/ui`) and click **Regenerate UUID**. Useful when a TV
is stuck and you want to force the change immediately rather than waiting
for the next library event.

### Access log

Streambox writes one `access` line for every HTTP request, so you can check
who used the server and when. Streambox has no logins, so "who" is a device:
its IP address, its User-Agent, and its client family when streambox
recognises it (Samsung TVs show `client=samsung`). Give your TVs and tablets
fixed addresses in your router so an address keeps naming the same device.

```
level=INFO msg=access remote=192.168.1.20 client=samsung method=GET uri=/files/1154… status=206 bytes=734003200 duration=41m12s file=Show.S03E07.mkv user_agent=samsung-agent/1.1
```

| Field | Meaning |
|-------|---------|
| `remote` | IP address of the device |
| `client` | Recognised client family, or `unknown` |
| `method`, `uri` | What the device asked for |
| `status`, `bytes`, `duration` | The reply: HTTP status, body bytes sent, time taken |
| `file` | The video a file, thumbnail, playback or web UI request concerned |
| `cpu` | CPU time of FFmpeg or ffprobe run for the request, such as making a thumbnail (only when any ran) |
| `user_agent` | The device's User-Agent header |

The line is written when the reply finishes, so a long stream appears at its
end. Five events are logged as their own lines, with the device that caused
them:

- `watched`: a device played enough of a file to add it to the watch history
  (32 MiB, or half of a smaller file), or started it in the browser player.
  It is logged once per device and file within 10 minutes, so seeking does
  not repeat it.
- `watched to the end`: a device played the end of a file, which marked it
  as watched (see [Watched videos](#watched-videos)). It is logged once per
  file.
- `file downloaded`: a device started downloading a file from the web UI.
- `file deleted`: a file was deleted from the web UI.
- `service restart requested`: someone pressed **Restart Service**.

The **Activity** button in the web UI shows what happened since streambox
started:

- **Totals**: data sent to devices and how much of it was video, browser
  conversions, and CPU time used by FFmpeg and by streambox itself.
- **Streaming now**: files being sent and browser conversions running, with
  data sent and average rate. The page refreshes every 10 seconds while
  anything streams.
- **Devices**: every device that sent a request, named from its User-Agent,
  with its hostname (reverse DNS), MAC address (Linux, local network only),
  requests, data sent and the CPU time spent for it, which counts the
  thumbnails, probes and conversions it caused.
- **Browser conversions**: the source format, whether the video was copied
  or encoded to H.264 on the GPU (VA-API) or the CPU, what happened to the
  audio, and FFmpeg's CPU time. TVs play the original file over DLNA, so
  they cause no conversion.
- **Events**: the same events as the journal, with each file's format and
  how much of it was sent.

Select a device to see only its streams, conversions and events. The page
keeps the last 1000 events and 100 conversions in memory and starts empty
when streambox restarts; the journal keeps the full history.

When streambox runs as a systemd service, these lines go to the journal with
syslog priorities, so `-p warning` shows only warnings and errors, and the
journal adds the timestamp. For the user service that the **Restart Service**
button controls:

```bash
journalctl --user -u streambox -g 'msg=access' --since today  # every request today
journalctl --user -u streambox -g 'msg=watched'               # who watched what
journalctl --user -u streambox -g 'msg="watched to the end"'  # who finished what
journalctl --user -u streambox -g 'remote=192.168.1.20 '      # one device
journalctl --user -u streambox -g 'file (deleted|downloaded)|restart requested'
journalctl --user -u streambox -p warning                     # problems only
```

How long the journal keeps lines depends on `journald.conf` (`SystemMaxUse`,
`MaxRetentionSec`); keep it persistent (`/var/log/journal` exists) if you
need an audit trail across reboots. Expect many lines: every thumbnail is a
request, and browser playback that needs conversion fetches a segment every
few seconds.

### Configuration
Create a default config file with:
```bash
streambox config init
```

Then edit `~/.config/streambox/config.toml`:

```toml
# Path to the directory containing your video files (required).
media_dir = "~/Videos"

# HTTP port the server listens on.
port = 8080

# Friendly name shown on the TV's media source list.
name = "StreamBox"

# Files modified within this many days appear in the "Recent" folder.
# Set to 0 to disable the Recent folder.
recent_days = 14

# Number of "Recent" folders exposed via DLNA.
# Set to 2 or more to work around LG TV folder caching (see above).
recent_buckets = 1

# Enable verbose debug logging (SSDP discovery, UPnP events, browser playback).
# Every HTTP request is logged at INFO level regardless; see "Access log".
debug = false

# Networks whose devices may delete, rescan, restart, regenerate the UUID and
# see the Activity page (see "Admins and viewers").
# admin_networks = ["192.168.178.0/24", "10.8.0.0/24"]

# Signs the tokens of paired relays (see "Watch elsewhere"). Changing it
# revokes every relay. `config init` writes a random one, and streambox
# adds one when it starts without; set it to "" to turn relays off.
relay_secret = "…"
```

### Admins and viewers

Devices on the **admin networks** see the full web UI: Delete, the Activity
page and the Advanced panel (Rescan Library, Restart Service, Regenerate
UUID). Everyone else is a **viewer**: they browse, play, download and mark
videos watched, but do not see those controls, and the server refuses the
actions with 403. By default the admin networks are this machine's own
networks (the home LAN, and a VPN that ends on this machine) plus loopback;
`admin_networks` replaces that list.

A request that came through a relay or a port forward is always a viewer's,
even when the relay itself is on an admin network: it carries forwarding
headers, or its `Host` names an address other than the one streambox
received it on. The admin actions only accept `POST` from a StreamBox page,
so a link on another website cannot delete a file.

Links in DLNA listings (videos and thumbnails) use the address the TV
connected to, taken from its `Host` header, so a TV that reaches streambox
through a forward gets links that go through the same forward.

### Installation
 - Using [grm](https://github.com/jsnjack/grm)
    ```bash
    grm install jsnjack/streambox
    ```
 - Download binary from [Releases](https://github.com/jsnjack/streambox/releases/latest/) page
 - One liner:
   ```bash
   curl -s https://api.github.com/repos/jsnjack/streambox/releases/latest | jq -r .assets[0].browser_download_url | xargs curl -LOs && chmod +x streambox && sudo mv streambox /usr/local/bin/
   ```

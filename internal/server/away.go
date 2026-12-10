package server

import (
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"rsc.io/qr"

	"streambox/internal/config"
	"streambox/internal/media"
)

// serveAway is the admin page for watching elsewhere: a QR code and code
// to pair a relay, the downloads, and the relays connected now.
func (s *Server) serveAway(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(r) {
		http.Error(w, "Only devices on the home network can open the Away page.", http.StatusForbidden)
		return
	}
	data := struct {
		Enabled    bool
		NewSecret  string
		Code       string
		Expires    string
		Link       string
		QR         template.HTML
		Relays     []relayStatus
		Downloads  string
		ServerName string
	}{Enabled: len(s.cfg.RelaySecret) > 0, Downloads: "https://github.com/jsnjack/streambox/releases/latest", ServerName: s.cfg.Name}
	if data.Enabled {
		code, expires := s.pairCode()
		data.Code, data.Expires = code, expires.Format("15:04")
		data.Link = s.requestBase(r) + "/relay/pair?code=" + code
		data.QR = qrSVG(data.Link)
		data.Relays = s.relaysSeen()
	} else {
		data.NewSecret, _ = config.NewRelaySecret()
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := awayTemplate.Execute(w, data); err != nil {
		slog.Debug("write Away page", "err", err)
	}
}

// qrSVG draws text as a QR code in SVG, black on white with a quiet zone.
func qrSVG(text string) template.HTML {
	code, err := qr.Encode(text, qr.M)
	if err != nil {
		slog.Warn("make pairing QR code", "err", err)
		return ""
	}
	const quiet = 4
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" shape-rendering="crispEdges" role="img" aria-label="Pairing QR code"><rect width="100%%" height="100%%" fill="#fff"/><path fill="#000" d="`, code.Size+2*quiet, code.Size+2*quiet)
	for y := 0; y < code.Size; y++ {
		for x := 0; x < code.Size; {
			if !code.Black(x, y) {
				x++
				continue
			}
			run := 1
			for x+run < code.Size && code.Black(x+run, y) {
				run++
			}
			fmt.Fprintf(&b, "M%d %dh%dv1h-%dz", x+quiet, y+quiet, run, run)
			x += run
		}
	}
	b.WriteString(`"/></svg>`)
	return template.HTML(b.String()) //nolint:gosec // built from numbers only
}

func formatSpeed(bits float64) string {
	if bits <= 0 {
		return "unknown"
	}
	return fmt.Sprintf("%.1f Mbps", bits/1e6)
}

func seenAgo(t time.Time) string { return ago(time.Since(t)) }

func gib(bytes int64) string { return fmt.Sprintf("%.1f GB", float64(bytes)/1e9) }

var awayTemplate = template.Must(template.New("away").Funcs(template.FuncMap{"speed": formatSpeed, "ago": seenAgo, "gib": gib}).Parse(`<!DOCTYPE html><html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1"><title>Away · StreamBox</title>
<style>
body{font-family:system-ui,sans-serif;max-width:760px;margin:2em auto;padding:0 1.2em;background:#111;color:#eee;line-height:1.5}
a{color:#8cc8ff}h1{font-size:1.5em;margin:.2em 0 .6em}h2{font-size:1.05em;color:#aaa;text-transform:uppercase;letter-spacing:.05em;margin:1.8em 0 .6em}
.pair{display:flex;gap:1.6em;align-items:flex-start;flex-wrap:wrap}.qr{width:220px;height:220px;border-radius:8px;overflow:hidden;flex-shrink:0}.qr svg{width:100%;height:100%}
.code{font-size:2em;font-weight:700;letter-spacing:.08em;margin:.1em 0}code{background:#222;padding:.15em .4em;border-radius:4px;word-break:break-all}
.muted{color:#999;font-size:.9em}table{border-collapse:collapse;width:100%;font-size:.92em}td,th{text-align:left;padding:.5em .4em;border-bottom:1px solid #2a2a2a;vertical-align:top}
th{color:#888;font-weight:600}button{font:inherit;color:#f08080;background:#2a1515;border:1px solid #6b2a2a;border-radius:6px;padding:.35em .7em;cursor:pointer}
ol li{margin:.3em 0}.back{color:#999;text-decoration:none;font-size:.9em}
</style></head><body>
<a class="back" href="/ui">← Library</a>
<h1>Watch elsewhere</h1>
<p>A <strong>relay</strong> shows {{.ServerName}} to the TVs at another place, such as a friend's flat, through your VPN. It runs on an Android tablet or phone (the StreamBox app) or on a laptop (<code>streambox relay</code>). The TVs there only browse and play; they cannot delete anything.</p>
{{if .Enabled}}
<h2>Pair a device</h2>
<p><strong>At home, no code is needed.</strong> On a phone or tablet on this Wi-Fi, open the StreamBox app and tap <strong>Pair</strong> under {{.ServerName}}. On a laptop, run <code>streambox relay pair</code>. Over a VPN that ends on this machine, enter this server's VPN address in the app instead, or pass it to <code>streambox relay pair --server</code>.</p>
<p><a href="{{.Downloads}}">Download the Android app (APK) and the streambox binary</a></p>
<h2>Pair from another network</h2>
<div class="pair"><div class="qr">{{.QR}}</div><div>
<p>On Android: scan the code with the camera, open the link and press <strong>Open in the StreamBox app</strong>, or enter this code in the app:</p>
<p class="code">{{.Code}}</p>
<p>On a laptop: <code>streambox relay pair '{{.Link}}'</code></p>
<p class="muted">The code works until {{.Expires}}. The device must reach this server, over the VPN for instance.</p>
</div></div>
<h2>Connected relays</h2>
{{if .Relays}}<table><tr><th>Relay</th><th>Network</th><th>Link</th><th>TVs</th><th></th></tr>
{{range .Relays}}<tr><td><strong>{{.Name}}</strong><br><span class="muted">{{.Version}} · {{ago .Seen}}</span></td>
<td>{{.Network}}<br><span class="muted">TV browser: http://{{.Address}}</span></td>
<td>{{speed .Speed}}<br><span class="muted">{{printf "%.0f" .Latency}} ms · {{gib .Cached}} cached · {{.Ready}} ready</span></td>
<td>{{range .TVs}}{{.Name}} <span class="muted">{{.Address}}</span>{{if .Playing}}<br><span class="muted">▶ {{.Playing}}</span>{{end}}<br>{{else}}<span class="muted">none yet</span>{{end}}</td>
<td><form method="post" action="/ui/away/disconnect?id={{.ID}}"><button type="submit">Disconnect</button></form></td></tr>{{end}}
</table><p class="muted">Disconnect lasts until streambox restarts. To revoke every paired device for good, change <code>relay_secret</code> in the config and restart.</p>
{{else}}<p class="muted">No relay has reported in the last 10 minutes.</p>{{end}}
{{else}}
<h2>Turn relays on</h2>
<p>Relays are off: the config sets <code>relay_secret = ""</code>, or streambox could not add a secret to it when it started (its log says why).</p>
<ol><li>Put this line in <code>~/.config/streambox/config.toml</code>:<br><code>relay_secret = "{{.NewSecret}}"</code></li>
<li>Restart streambox, then open this page again.</li></ol>
<p class="muted">Relays prove they were paired with a token signed by this secret. Changing it later revokes every paired relay.</p>
{{end}}
</body></html>`))

// libraryEntry is one video in /ui/library.json, for apps that show the
// library natively.
type libraryEntry struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Folder    string `json:"folder"`
	Episode   string `json:"episode,omitempty"`
	Size      int64  `json:"size"`
	MIMEType  string `json:"mime"`
	Watched   bool   `json:"watched"`
	Thumbnail string `json:"thumbnail,omitempty"`
	// Bitrate (bits per second) and Duration (seconds) are known once the
	// file was probed; the first request queues the probes.
	Bitrate  float64 `json:"bitrate,omitempty"`
	Duration float64 `json:"duration,omitempty"`
}

// serveLibraryJSON lists every video with its folder, episode code,
// watched mark, and bitrate and duration where known.
func (s *Server) serveLibraryJSON(w http.ResponseWriter, r *http.Request) {
	if !playbackMethod(w, r, http.MethodGet) {
		return
	}
	items := s.cfg.Library.AllItems()
	entries := make([]libraryEntry, 0, len(items))
	for _, item := range items {
		watched := s.cfg.Marks.Marked(item.Path)
		entry := libraryEntry{ID: item.ID, Title: item.Title, Size: item.Size, MIMEType: item.MIMEType, Watched: watched,
			Episode: media.EpisodeCode(item.Path)}
		if parent, ok := s.cfg.Library.Get(item.ParentID); ok {
			entry.Folder = parent.GetTitle()
		}
		if s.thumbnails != nil {
			entry.Thumbnail = thumbnailPath(item, watched)
		}
		if info, ok := s.playback.cached(item.Path); ok {
			entry.Bitrate, entry.Duration = info.Bitrate, info.Duration
		} else {
			s.playback.probeLater(item.Path)
		}
		entries = append(entries, entry)
	}
	writePlayerJSON(w, r, struct {
		Name   string         `json:"name"`
		Videos []libraryEntry `json:"videos"`
	}{s.cfg.Name, entries})
}

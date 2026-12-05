package config

import "github.com/BurntSushi/toml"

// DefaultConfig is the template written by `streambox config init`.
const DefaultConfig = `# streambox configuration
# Edit this file, then run: streambox --config ~/.config/streambox/config.toml

# Path to the directory containing your video files (required).
media_dir = "~/Videos"

# HTTP port the server listens on.
port = 8080

# Friendly name shown on the TV's media source list.
name = "StreamBox"

# Files modified within this many days appear in the "Recent" folder.
# Set to 0 to disable the Recent folder.
recent_days = 14

# Number of "Recent" folders exposed via DLNA. LG TVs cache folder listings
# aggressively; having multiple lets you switch to an unvisited folder to force
# a fresh fetch and see newly-added files without restarting the server.
# recent_buckets = 1

# Enable verbose debug logging (SSDP discovery, UPnP events, browser playback).
# Every HTTP request is logged at INFO level regardless; see "Access log".
# Equivalent to passing --debug on the command line.
debug = false

# When enabled, streambox watches for new subfolders inside media_dir.
# Once a subfolder's contents are stable (no changes for 5 seconds),
# all video files are moved into media_dir and the subfolder is removed.
# Useful when a download client places each release in its own folder.
# flatten = false

# Networks whose devices may delete files, rescan the library, restart the
# service, regenerate the UUID and see the Activity page. Everyone else,
# and everyone behind a relay, can only browse, play and download.
# Default: this machine's own networks (the home LAN, and a VPN that ends on
# this machine) and loopback.
# admin_networks = ["192.168.178.0/24", "10.8.0.0/24"]

# Secret that signs the tokens of paired relays (the Android app or
# "streambox relay" at another place; see the Away page). Keep it private.
# Changing it revokes every paired relay. Remove it to turn relays off.
relay_secret = "%s"
`

// Config holds all streambox settings.
type Config struct {
	MediaDir      string `toml:"media_dir"`
	Port          int    `toml:"port"`
	Name          string `toml:"name"`
	RecentDays    int    `toml:"recent_days"`
	RecentBuckets int    `toml:"recent_buckets"`
	Debug         bool   `toml:"debug"`
	// Flatten moves video files from newly-detected subfolders into the root
	// media_dir and removes the now-empty subfolder. Useful when a downloader
	// puts each release in its own directory. The folder is only processed once
	// its contents stop changing (5-second stability window).
	Flatten       bool     `toml:"flatten"`
	AdminNetworks []string `toml:"admin_networks"`
	RelaySecret   string   `toml:"relay_secret"`
}

// Defaults returns a Config populated with sensible defaults.
func Defaults() Config {
	return Config{
		MediaDir:      "~/Videos",
		Port:          8080,
		Name:          "StreamBox",
		RecentDays:    14,
		RecentBuckets: 1,
	}
}

// Load reads a TOML file and returns the merged config (defaults + file values).
func Load(path string) (Config, error) {
	cfg := Defaults()
	if _, err := toml.DecodeFile(path, &cfg); err != nil {
		return cfg, err
	}
	return cfg, nil
}

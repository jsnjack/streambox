package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
)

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

` + relaySecretBlock

// relaySecretBlock is the relay_secret setting with its comment, in
// DefaultConfig and as AddRelaySecret adds it.
const relaySecretBlock = `# Secret that signs the tokens of paired relays (the Android app or
# "streambox relay" at another place; see the Away page). Keep it private.
# Changing it revokes every paired relay. Set it to "" to turn relays off.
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

var (
	relaySecretKey = regexp.MustCompile(`(?m)^[ \t]*relay_secret[ \t]*=`)
	tableHeader    = regexp.MustCompile(`(?m)^[ \t]*\[\[?[^\]\n]+\]\]?[ \t]*(#.*)?$`)
)

// NewRelaySecret returns a random relay secret: 24 bytes as hex.
func NewRelaySecret() (string, error) {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("make a relay secret: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

// AddRelaySecret gives the config file at path a relay_secret, so that
// relays work without editing it by hand. A missing file becomes
// DefaultConfig, as "config init" writes it. An existing file gets the
// setting before its first table, which would otherwise own it, or at its
// end, and becomes readable by its owner only, since it now holds a
// secret. A file that sets relay_secret, even to "", is left alone, and so
// is a symbolic link, which may lead into a dotfiles repository. It
// returns the secret it wrote, or "" when it wrote none.
func AddRelaySecret(path string) (string, error) {
	data, err := os.ReadFile(path)
	missing := errors.Is(err, os.ErrNotExist)
	if err != nil && !missing {
		return "", err
	}
	if relaySecretKey.Match(data) {
		return "", nil
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%s is a link, so streambox does not write a secret into it: add relay_secret yourself (the Away page shows the line)", path)
	}
	secret, err := NewRelaySecret()
	if err != nil {
		return "", err
	}
	var text string
	switch block := fmt.Sprintf(relaySecretBlock, secret); {
	case missing:
		text = fmt.Sprintf(DefaultConfig, secret)
	default:
		text = string(data)
		if at := tableHeader.FindStringIndex(text); at != nil {
			text = text[:at[0]] + block + "\n" + text[at[0]:]
		} else {
			if text != "" && !strings.HasSuffix(text, "\n") {
				text += "\n"
			}
			if text != "" {
				text += "\n"
			}
			text += block
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(text), 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return secret, nil
}

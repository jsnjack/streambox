package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func TestAddRelaySecret(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	load := func(path string) Config {
		t.Helper()
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("load %s: %v", path, err)
		}
		return cfg
	}

	// A flat file gets the setting at its end, and becomes private.
	path := write("flat.toml", "media_dir = \"/srv/videos\"\nport = 9000")
	secret, err := AddRelaySecret(path)
	if err != nil || len(secret) != 48 {
		t.Fatalf("AddRelaySecret = %q, %v", secret, err)
	}
	if cfg := load(path); cfg.RelaySecret != secret || cfg.MediaDir != "/srv/videos" || cfg.Port != 9000 {
		t.Errorf("after adding: %+v", cfg)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", info.Mode().Perm())
	}
	if again, err := AddRelaySecret(path); again != "" || err != nil {
		t.Errorf("a second call wrote %q, %v", again, err)
	}

	// Before a table, so that the table does not own it.
	path = write("table.toml", "port = 9000\n\n[extra]\nkey = 1\n")
	secret, _ = AddRelaySecret(path)
	var raw map[string]any
	if _, err := toml.DecodeFile(path, &raw); err != nil || raw["relay_secret"] != secret {
		t.Errorf("relay_secret is not top-level: %v, %v", raw, err)
	}

	// relay_secret = "" keeps relays off.
	path = write("off.toml", "port = 9000\nrelay_secret = \"\"\n")
	if secret, err := AddRelaySecret(path); secret != "" || err != nil {
		t.Errorf("relays turned on against relay_secret = \"\": %q, %v", secret, err)
	}

	// A missing file becomes the template.
	path = filepath.Join(dir, "new", "config.toml")
	secret, err = AddRelaySecret(path)
	if cfg := load(path); err != nil || cfg.RelaySecret != secret || cfg.Port != 8080 {
		t.Errorf("new file: %+v, %v", cfg, err)
	}

	// A link may lead into a dotfiles repository: no secret goes there.
	target := write("dotfiles.toml", "port = 9000\n")
	link := filepath.Join(dir, "link.toml")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := AddRelaySecret(link); err == nil || !strings.Contains(err.Error(), "link") {
		t.Errorf("wrote through a link: %v", err)
	}
	if data, _ := os.ReadFile(target); strings.Contains(string(data), "relay_secret") {
		t.Errorf("the link's target got a secret: %s", data)
	}
}

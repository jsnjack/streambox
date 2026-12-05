package cmd

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExpandHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"bare tilde", "~", home},
		{"tilde slash", "~/", home},
		{"tilde with subpath", "~/Videos", filepath.Join(home, "Videos")},
		{"absolute path untouched", "/var/data", "/var/data"},
		{"relative path untouched", "relative/path", "relative/path"},
		{"empty stays empty", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := expandHome(c.in); got != c.want {
				t.Fatalf("expandHome(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestParseNetworks(t *testing.T) {
	networks, err := parseNetworks([]string{"192.168.1.7/24", "10.8.0.2", "fd00::/8"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"192.168.1.0/24", "10.8.0.2/32", "fd00::/8"}
	for i, network := range networks {
		if network.String() != want[i] {
			t.Errorf("network %d = %s, want %s", i, network, want[i])
		}
	}
	if networks, err := parseNetworks(nil); networks != nil || err != nil {
		t.Errorf("empty list = %v, %v; want nil for the default", networks, err)
	}
	if _, err := parseNetworks([]string{"home"}); err == nil {
		t.Error("accepted a network that is not one")
	}
}

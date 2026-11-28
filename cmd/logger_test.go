package cmd

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestJournalWriter(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"error is priority 3", "level=ERROR msg=failed\n", "<3>level=ERROR msg=failed\n"},
		{"warning is priority 4", "level=WARN msg=slow\n", "<4>level=WARN msg=slow\n"},
		{"info is priority 6", "level=INFO msg=access\n", "<6>level=INFO msg=access\n"},
		{"debug is priority 7", "level=DEBUG msg=detail\n", "<7>level=DEBUG msg=detail\n"},
		{"line without a level passes through", "msg=plain\n", "msg=plain\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var output bytes.Buffer
			n, err := (&journalWriter{w: &output}).Write([]byte(c.in))
			if err != nil || n != len(c.in) {
				t.Fatalf("Write = %d, %v; want %d, nil", n, err, len(c.in))
			}
			if output.String() != c.want {
				t.Fatalf("output = %q, want %q", output.String(), c.want)
			}
		})
	}
}

func TestNewStderrHandler(t *testing.T) {
	cases := []struct {
		name    string
		journal bool
		prefix  string
		hasTime bool
	}{
		{"terminal keeps the time", false, "time=", true},
		{"journal gets a priority and no time", true, "<4>level=WARN msg=slow", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var output bytes.Buffer
			slog.New(newStderrHandler(&output, slog.LevelInfo, c.journal)).Warn("slow", "remote", "192.0.2.1")
			got := output.String()
			if !strings.HasPrefix(got, c.prefix) {
				t.Errorf("line %q does not start with %q", got, c.prefix)
			}
			if strings.Contains(got, "time=") != c.hasTime {
				t.Errorf("line %q: has time = %v, want %v", got, !c.hasTime, c.hasTime)
			}
			if !strings.Contains(got, "remote=192.0.2.1") {
				t.Errorf("line %q lost its attributes", got)
			}
		})
	}
}

func TestConnectedToJournal(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	stat := info.Sys().(*syscall.Stat_t)
	cases := []struct {
		name   string
		stream string
		want   bool
	}{
		{"stream matches stderr", fmt.Sprintf("%d:%d", stat.Dev, stat.Ino), true},
		{"inherited stream of another file", fmt.Sprintf("%d:%d", stat.Dev, stat.Ino+1), false},
		{"not started by systemd", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := connectedToJournal(f, c.stream); got != c.want {
				t.Fatalf("connectedToJournal(%q) = %v, want %v", c.stream, got, c.want)
			}
		})
	}
}

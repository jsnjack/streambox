package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"syscall"

	"streambox/internal/loglevel"
)

// LevelTrace is re-exported here for backward compatibility within the cmd
// package. New callers should reference loglevel.LevelTrace directly.
const LevelTrace = loglevel.LevelTrace

// L is the package-wide structured logger configured by initLogger.
var L *slog.Logger

// initLogger wires up a fan-out logger:
//   - stderr always receives INFO+ (or DEBUG+ when debugStderr is true).
//     Under systemd it is written for the journal (see newStderrHandler).
//   - If tracePath is non-empty, an additional sink at LevelTrace writes to
//     that file (truncated each run).
//
// --debug and --trace are independent: both can be enabled together.
// Returns a cleanup func that closes the trace file (if any).
func initLogger(tracePath string, debugStderr bool) func() {
	stderrLevel := slog.LevelInfo
	if debugStderr {
		stderrLevel = slog.LevelDebug
	}
	handlers := []slog.Handler{
		newStderrHandler(os.Stderr, stderrLevel, connectedToJournal(os.Stderr, os.Getenv("JOURNAL_STREAM"))),
	}

	cleanup := func() {}
	if tracePath != "" {
		f, err := os.OpenFile(tracePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err == nil {
			handlers = append(handlers, slog.NewTextHandler(f, &slog.HandlerOptions{Level: LevelTrace}))
			cleanup = func() {
				if cerr := f.Close(); cerr != nil {
					slog.Log(context.Background(), LevelTrace, "trace file close", "err", cerr)
				}
			}
		}
	}

	h := handlers[0]
	if len(handlers) > 1 {
		h = &fanoutHandler{handlers: handlers}
	}
	L = slog.New(h)
	slog.SetDefault(L)
	return cleanup
}

// fanoutHandler dispatches each record to every wrapped handler that accepts
// the record's level. Each child enforces its own level threshold, so stderr
// can run at INFO/DEBUG while a trace file runs at LevelTrace.
type fanoutHandler struct {
	handlers []slog.Handler
}

func (m *fanoutHandler) Enabled(ctx context.Context, level slog.Level) bool {
	for _, h := range m.handlers {
		if h.Enabled(ctx, level) {
			return true
		}
	}
	return false
}

func (m *fanoutHandler) Handle(ctx context.Context, r slog.Record) error {
	for _, h := range m.handlers {
		if !h.Enabled(ctx, r.Level) {
			continue
		}
		if err := h.Handle(ctx, r.Clone()); err != nil {
			return err
		}
	}
	return nil
}

func (m *fanoutHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	nh := make([]slog.Handler, len(m.handlers))
	for i, h := range m.handlers {
		nh[i] = h.WithAttrs(attrs)
	}
	return &fanoutHandler{handlers: nh}
}

func (m *fanoutHandler) WithGroup(name string) slog.Handler {
	nh := make([]slog.Handler, len(m.handlers))
	for i, h := range m.handlers {
		nh[i] = h.WithGroup(name)
	}
	return &fanoutHandler{handlers: nh}
}

// newStderrHandler returns the text handler for stderr. When stderr goes to
// the systemd journal, each line starts with a syslog priority such as "<4>"
// so `journalctl -p warning` filters by level, and the time is left out
// because the journal stamps every line itself.
func newStderrHandler(w io.Writer, level slog.Level, journal bool) slog.Handler {
	if !journal {
		return slog.NewTextHandler(w, &slog.HandlerOptions{Level: level})
	}
	return slog.NewTextHandler(&journalWriter{w: w}, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	})
}

// connectedToJournal reports whether f is the stream systemd connected to the
// journal. systemd sets JOURNAL_STREAM to that stream's "device:inode"; a
// child whose stderr was redirected elsewhere inherits the variable, so the
// identity of f must match it.
func connectedToJournal(f *os.File, journalStream string) bool {
	if journalStream == "" {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino) == journalStream
}

// journalPriorities maps slog's level names to syslog priorities (sd-daemon(3)).
var journalPriorities = []struct {
	prefix   []byte
	priority string
}{
	{[]byte("level=ERROR"), "<3>"},
	{[]byte("level=WARN"), "<4>"},
	{[]byte("level=INFO"), "<6>"},
	{[]byte("level=DEBUG"), "<7>"},
}

// journalWriter prefixes each line from slog.TextHandler with the syslog
// priority of its level. TextHandler writes one record per Write call, and
// with the time removed every record starts with "level=".
type journalWriter struct {
	w io.Writer
}

func (j *journalWriter) Write(p []byte) (int, error) {
	for _, level := range journalPriorities {
		if bytes.HasPrefix(p, level.prefix) {
			line := make([]byte, 0, len(level.priority)+len(p))
			line = append(append(line, level.priority...), p...)
			if _, err := j.w.Write(line); err != nil {
				return 0, fmt.Errorf("write journal line: %w", err)
			}
			return len(p), nil
		}
	}
	n, err := j.w.Write(p)
	if err != nil {
		return n, fmt.Errorf("write journal line: %w", err)
	}
	return n, nil
}

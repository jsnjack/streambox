package server

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"streambox/internal/loglevel"
)

// clockTicks is USER_HZ, the unit of the CPU times in /proc/<pid>/stat.
// Linux fixes it at 100 on all common architectures.
const clockTicks = 100

// processCPU returns the CPU time, user plus system, of a finished process.
func processCPU(state *os.ProcessState) time.Duration {
	if state == nil {
		return 0
	}
	return state.UserTime() + state.SystemTime()
}

// runningCPU returns the CPU time a running process has used so far. It reads
// /proc, so it returns 0 on systems without one.
func runningCPU(pid int) time.Duration {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	return procStatCPU(string(data))
}

// procStatCPU extracts utime + stime from a /proc/<pid>/stat line. The
// command name in field 2 may contain spaces, so fields are counted from its
// closing parenthesis: utime and stime are fields 14 and 15.
func procStatCPU(stat string) time.Duration {
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return 0
	}
	fields := strings.Fields(stat[end+1:])
	if len(fields) < 13 {
		return 0
	}
	user, err := strconv.ParseInt(fields[11], 10, 64)
	if err != nil {
		return 0
	}
	system, err := strconv.ParseInt(fields[12], 10, 64)
	if err != nil {
		return 0
	}
	return time.Duration(user+system) * time.Second / clockTicks
}

// serverCPU returns the CPU time used by streambox itself and by the helper
// processes it has waited for: FFmpeg and ffprobe.
func serverCPU(ctx context.Context) (own, helpers time.Duration) {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		slog.Log(ctx, loglevel.LevelTrace, "read own CPU usage", "err", err)
	} else {
		own = time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
	}
	if err := syscall.Getrusage(syscall.RUSAGE_CHILDREN, &usage); err != nil {
		slog.Log(ctx, loglevel.LevelTrace, "read helper CPU usage", "err", err)
	} else {
		helpers = time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
	}
	return own, helpers
}

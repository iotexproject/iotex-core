package recovery

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCrashLog(t *testing.T) {
	require := require.New(t)
	heapdumpDir := t.TempDir()
	require.NoError(SetCrashlogDir(heapdumpDir))

	t.Run("index out of range", func(t *testing.T) {
		defer Recover()
		strs := make([]string, 2)
		strs[0] = "a"
		strs[1] = "b"
		strs[2] = "c"
	})
	t.Run("invaled memory address or nil pointer", func(t *testing.T) {
		defer Recover()
		var i *int
		*i = 1
	})
	t.Run("divide by zero", func(t *testing.T) {
		defer Recover()
		a, b := 10, 0
		a = a / b
	})
}

// resetHeapDumpCooldown clears the last-dump time and sets the cooldown for the
// duration of the test, restoring the package state afterwards.
func resetHeapDumpCooldown(t *testing.T, cooldown time.Duration) {
	prevCooldown, prevDir := _heapDumpCooldown, _crashlogDir
	_heapDumpMu.Lock()
	prevLast := _lastHeapDump
	_lastHeapDump = time.Time{}
	_heapDumpMu.Unlock()
	_heapDumpCooldown = cooldown
	t.Cleanup(func() {
		_heapDumpMu.Lock()
		_lastHeapDump = prevLast
		_heapDumpMu.Unlock()
		_heapDumpCooldown = prevCooldown
		_crashlogDir = prevDir
	})
}

func countHeapDumps(t *testing.T, dir string) int {
	files, err := filepath.Glob(filepath.Join(dir, "heapdump_*.out"))
	require.NoError(t, err)
	return len(files)
}

func TestLogCrashHeapDumpCooldown(t *testing.T) {
	require := require.New(t)
	resetHeapDumpCooldown(t, time.Hour)
	dir := t.TempDir()
	require.NoError(SetCrashlogDir(dir))

	// a burst of crashes within the cooldown window writes a single heap dump
	for i := 0; i < 5; i++ {
		LogCrash("crash")
	}
	require.Equal(1, countHeapDumps(t, dir))

	// once the cooldown has elapsed, the next crash dumps again, and only once
	_heapDumpMu.Lock()
	_lastHeapDump = time.Now().Add(-2 * time.Hour)
	_heapDumpMu.Unlock()
	LogCrash("crash")
	LogCrash("crash")
	require.Equal(2, countHeapDumps(t, dir))
}

func TestAllowHeapDump(t *testing.T) {
	require := require.New(t)
	resetHeapDumpCooldown(t, 5*time.Minute)

	now := time.Now()
	require.True(allowHeapDump(now))
	require.False(allowHeapDump(now))
	require.False(allowHeapDump(now.Add(5*time.Minute - time.Nanosecond)))
	require.True(allowHeapDump(now.Add(5 * time.Minute)))
	// a rejected attempt must not extend the window
	require.False(allowHeapDump(now.Add(6 * time.Minute)))
	require.True(allowHeapDump(now.Add(10 * time.Minute)))
}

func TestPrintInfo(t *testing.T) {
	printInfo("test", func() (interface{}, error) {
		return nil, errors.New("make error")
	})
}

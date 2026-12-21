// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqkey

import (
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/sysinfo"
)

func fakeDetect(f sysinfo.Features) func() sysinfo.HostInfo {
	return func() sysinfo.HostInfo { return sysinfo.Analyze(f) }
}

func fastBench(algID uint16) (time.Duration, time.Duration, error) {
	return 3 * time.Millisecond, 1500 * time.Microsecond, nil
}

func TestHostCheckHumanOutput(t *testing.T) {
	cases := []struct {
		name     string
		features sysinfo.Features
		contains []string
		absent   []string
	}{
		{
			name:     "accelerated amd64",
			features: sysinfo.Features{GOOS: "linux", GOARCH: "amd64", NumCPU: 8, X86Probe: true, X86SHA: true, X86AVX: true, X86AVX2: true, X86SSE41: true, X86SSSE3: true},
			contains: []string{"linux/amd64", "Logical CPUs:     8", "SHA-2 hw accel:   yes", "sha_ni (x86):     yes", "sha2 (arm64):     n/a",
				"ML-DSA-65", "sign 3.00 ms, verify 1.50 ms", "SLH-DSA-SHA2-192s"},
			absent: []string{"Warning", "Note"},
		},
		{
			name:     "no acceleration",
			features: sysinfo.Features{GOOS: "linux", GOARCH: "amd64", NumCPU: 2, X86Probe: true},
			contains: []string{"SHA-2 hw accel:   no", "Warning: no SHA-2 hardware acceleration"},
		},
		{
			name:     "unknown is not reported as missing",
			features: sysinfo.Features{GOOS: "linux", GOARCH: "arm64", NumCPU: 4},
			contains: []string{"SHA-2 hw accel:   unknown", "Note: SHA-2 acceleration could not be determined"},
			absent:   []string{"Warning"},
		},
		{
			name:     "arm64",
			features: sysinfo.Features{GOOS: "darwin", GOARCH: "arm64", NumCPU: 10, ARM64ASIMD: true, ARM64SHA2: true, ARM64SHA3: true},
			contains: []string{"darwin/arm64", "sha2 (arm64):     yes", "sha3 (arm64):     yes", "sha_ni (x86):     n/a"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, _, err := runCLI(t, cmdOptions{hostCheck: hostCheckHooks{detect: fakeDetect(c.features), bench: fastBench}}, "host-check")
			require.NoError(t, err)
			for _, s := range c.contains {
				require.Contains(t, out, s)
			}
			for _, s := range c.absent {
				require.NotContains(t, out, s)
			}
		})
	}
}

func TestHostCheckJSONFields(t *testing.T) {
	// Not parallel: touches the global output.Format.
	orig := output.Format
	output.Format = "json"
	t.Cleanup(func() { output.Format = orig })

	opts := cmdOptions{hostCheck: hostCheckHooks{
		detect: fakeDetect(sysinfo.Features{GOOS: "linux", GOARCH: "amd64", NumCPU: 4, X86Probe: true, X86SHA: true, X86AVX: true, X86AVX2: true, X86SSE41: true, X86SSSE3: true}),
		bench:  fastBench,
	}}
	out, _, err := runCLI(t, opts, "host-check", "--timeout", "30s")
	require.NoError(t, err)

	var env struct {
		MessageType string          `json:"messageType"`
		Message     json.RawMessage `json:"message"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &env))
	require.Equal(t, "result", env.MessageType)

	var m map[string]any
	require.NoError(t, json.Unmarshal(env.Message, &m))
	for _, k := range []string{"os", "arch", "num_cpu", "sha_ni", "avx2", "arm_sha2", "arm_sha3", "sha2_accel",
		"timeout_ms", "timed_out", "total_ms", "timings"} {
		require.Contains(t, m, k)
	}
	require.Equal(t, "yes", m["sha2_accel"])
	require.EqualValues(t, 30000, m["timeout_ms"])
	require.Equal(t, false, m["timed_out"])

	timings := m["timings"].([]any)
	require.Len(t, timings, 2)
	first := timings[0].(map[string]any)
	require.Equal(t, "ML-DSA-65", first["scheme"])
	require.Equal(t, "ok", first["status"])
	require.EqualValues(t, 3, first["sign_ms"])
	require.EqualValues(t, 1.5, first["verify_ms"])
	require.Equal(t, "SLH-DSA-SHA2-192s", timings[1].(map[string]any)["scheme"])
}

// fakeClock is a manually advanced clock; bench fakes advance it to simulate
// elapsed time without sleeping.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Now()} }
func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func hooksWith(c *fakeClock, detect func() sysinfo.HostInfo, bench func(uint16) (time.Duration, time.Duration, error)) hostCheckHooks {
	return hostCheckHooks{detect: detect, bench: bench, now: c.now}
}

var amdNoSHA = fakeDetect(sysinfo.Features{GOOS: "linux", GOARCH: "amd64", NumCPU: 2, X86Probe: true})

func statuses(r *hostCheckResult) []string {
	out := make([]string, len(r.Timings))
	for i, t := range r.Timings {
		out[i] = t.Status
	}
	return out
}

func TestHostCheckTimeoutReturnsPartialResult(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	slow := func(algID uint16) (time.Duration, time.Duration, error) {
		if algID == pqcrypto.AlgSLHDSASHA2192s {
			<-release // simulates a signature that outlives the limit
		}
		return time.Millisecond, time.Millisecond, nil
	}
	opts := cmdOptions{hostCheck: hostCheckHooks{detect: amdNoSHA, bench: slow}}

	start := time.Now()
	out, _, err := runCLI(t, opts, "host-check", "--timeout", "200ms")
	require.ErrorIs(t, err, errHostCheckIncomplete, "an incomplete check must exit non-zero")
	require.Less(t, time.Since(start), 5*time.Second, "command must return near the limit, not wait for the signer")
	require.Contains(t, out, "ML-DSA-65")
	require.Contains(t, out, "sign 1.00 ms")
	require.Contains(t, out, "not finished within the time limit")
	require.Contains(t, out, "runs to completion in the background and its result is discarded")

	res := runHostCheck(opts.hostCheck, time.Now(), 100*time.Millisecond)
	require.True(t, res.TimedOut)
	require.Equal(t, []string{statusOK, statusTimeout}, statuses(res))
	require.Nil(t, res.Timings[1].SignMs)
	require.NotEmpty(t, res.Note)
}

func TestHostCheckTimeoutBeforeFirstScheme(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	stuck := func(uint16) (time.Duration, time.Duration, error) {
		<-release
		return 0, 0, nil
	}
	res := runHostCheck(hostCheckHooks{detect: amdNoSHA, bench: stuck}, time.Now(), 50*time.Millisecond)
	require.True(t, res.TimedOut)
	require.Equal(t, []string{statusTimeout, statusNotRun}, statuses(res))
}

// Detection time counts against the deadline: if it alone exhausts the budget,
// nothing is started.
func TestHostCheckDetectionCountsAgainstDeadline(t *testing.T) {
	c := newFakeClock()
	var calls int32
	bench := func(uint16) (time.Duration, time.Duration, error) {
		atomic.AddInt32(&calls, 1)
		return time.Millisecond, time.Millisecond, nil
	}
	slowDetect := func() sysinfo.HostInfo {
		c.advance(3 * time.Second)
		return amdNoSHA()
	}
	res := runHostCheck(hooksWith(c, slowDetect, bench), c.now(), 2*time.Second)
	require.True(t, res.TimedOut)
	require.Equal(t, []string{statusNotRun, statusNotRun}, statuses(res))
	require.Zero(t, atomic.LoadInt32(&calls), "no scheme may start after the deadline")
	require.Empty(t, res.Note, "nothing was running, so there is nothing to discard")
}

// A result is kept iff it completed no later than the deadline.
func TestHostCheckResultAtDeadlineBoundary(t *testing.T) {
	const limit = time.Second
	run := func(finishAfter time.Duration) *hostCheckResult {
		c := newFakeClock()
		start := c.now()
		bench := func(uint16) (time.Duration, time.Duration, error) {
			c.advance(finishAfter) // each scheme "takes" finishAfter
			return time.Millisecond, time.Millisecond, nil
		}
		return runHostCheck(hooksWith(c, amdNoSHA, bench), start, limit)
	}

	// first scheme completes exactly at the deadline: kept; second then must not start
	res := run(limit)
	require.Equal(t, []string{statusOK, statusNotRun}, statuses(res))
	require.True(t, res.TimedOut)
	require.Empty(t, res.Note)

	// one nanosecond late: discarded
	res = run(limit + time.Nanosecond)
	require.Equal(t, []string{statusTimeout, statusNotRun}, statuses(res))
	require.NotEmpty(t, res.Note)

	// comfortably early: both kept, not timed out
	res = run(limit / 4)
	require.Equal(t, []string{statusOK, statusOK}, statuses(res))
	require.False(t, res.TimedOut)
}

func TestHostCheckNoNextSchemeAfterDeadline(t *testing.T) {
	c := newFakeClock()
	var started []uint16
	var mu sync.Mutex
	bench := func(algID uint16) (time.Duration, time.Duration, error) {
		mu.Lock()
		started = append(started, algID)
		mu.Unlock()
		c.advance(2 * time.Second) // first scheme overruns the 1s limit
		return time.Millisecond, time.Millisecond, nil
	}
	res := runHostCheck(hooksWith(c, amdNoSHA, bench), c.now(), time.Second)
	require.Equal(t, []string{statusTimeout, statusNotRun}, statuses(res))
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []uint16{pqcrypto.AlgMLDSA65}, started, "the next scheme must not be started once the deadline passed")
}

func TestHostCheckBenchErrorExitsNonZero(t *testing.T) {
	failing := func(uint16) (time.Duration, time.Duration, error) { return 0, 0, pqcrypto.ErrVerifyFailed }
	opts := cmdOptions{hostCheck: hostCheckHooks{detect: amdNoSHA, bench: failing}}
	out, _, err := runCLI(t, opts, "host-check")
	require.ErrorIs(t, err, errHostCheckIncomplete)
	require.Contains(t, out, "failed: ")
	res := runHostCheck(opts.hostCheck, time.Now(), time.Second)
	require.False(t, res.TimedOut)
	for _, tm := range res.Timings {
		require.Equal(t, statusError, tm.Status)
		require.Contains(t, tm.Error, "verification failed")
	}
}

func TestHostCheckJSONIncompleteIsSingleEnvelope(t *testing.T) {
	orig := output.Format
	output.Format = "json"
	t.Cleanup(func() { output.Format = orig })
	failing := func(uint16) (time.Duration, time.Duration, error) { return 0, 0, pqcrypto.ErrVerifyFailed }
	out, errOut, err := runCLI(t, cmdOptions{hostCheck: hostCheckHooks{detect: amdNoSHA, bench: failing}}, "host-check")
	require.ErrorIs(t, err, errHostCheckIncomplete)
	require.Empty(t, errOut)
	var env map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &env), "stdout must be exactly one JSON document")
	require.Equal(t, "result", env["messageType"])
}

func TestHostCheckTimeoutFlagValidation(t *testing.T) {
	for _, v := range []string{"0s", "-1s", "bogus", "500us", "1500us", ""} {
		_, _, err := runCLI(t, cmdOptions{}, "host-check", "--timeout", v)
		require.Error(t, err, v)
	}
	// valid whole-millisecond values parse
	for v, want := range map[string]time.Duration{"1500ms": 1500 * time.Millisecond, "10s": 10 * time.Second, "1ms": time.Millisecond} {
		got, err := parseHostCheckTimeout(v)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}

	// parse errors use the same structured error output as other errors
	orig := output.Format
	output.Format = "json"
	t.Cleanup(func() { output.Format = orig })
	for _, v := range []string{"bogus", "0s", "500us"} {
		out, _, err := runCLI(t, cmdOptions{}, "host-check", "--timeout", v)
		require.Error(t, err)
		var env map[string]any
		require.NoError(t, json.Unmarshal([]byte(out), &env), v)
		require.Equal(t, "error", env["messageType"])
	}
}

// TestHostCheckRealBench exercises the real keygen/sign/verify path once.
func TestHostCheckRealBench(t *testing.T) {
	if testing.Short() {
		t.Skip("signs with SLH-DSA-SHA2-192s, slow without SHA-NI")
	}
	res := runHostCheck(hostCheckHooks{}, time.Now(), 60*time.Second)
	require.False(t, res.TimedOut)
	for _, tm := range res.Timings {
		require.Equal(t, statusOK, tm.Status, tm.Error)
		require.NotNil(t, tm.SignMs)
	}
}

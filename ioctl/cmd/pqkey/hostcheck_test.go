// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqkey

import (
	"encoding/json"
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
			features: sysinfo.Features{GOOS: "linux", GOARCH: "amd64", NumCPU: 8, ProbeOK: true, X86SHA: true, X86AVX2: true},
			contains: []string{"linux/amd64", "CPU cores:        8", "SHA-2 hw accel:   yes", "sha_ni (x86):     yes", "sha2 (arm64):     n/a",
				"ML-DSA-65", "sign 3.00 ms, verify 1.50 ms", "SLH-DSA-SHA2-192s"},
			absent: []string{"Warning", "Note"},
		},
		{
			name:     "no acceleration",
			features: sysinfo.Features{GOOS: "linux", GOARCH: "amd64", NumCPU: 2, ProbeOK: true},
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
			features: sysinfo.Features{GOOS: "darwin", GOARCH: "arm64", NumCPU: 10, ProbeOK: true, ARM64SHA2: true, ARM64SHA3: true},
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
		detect: fakeDetect(sysinfo.Features{GOOS: "linux", GOARCH: "amd64", NumCPU: 4, ProbeOK: true, X86SHA: true, X86AVX2: true}),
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

func TestHostCheckTimeoutReturnsPartialResult(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	slow := func(algID uint16) (time.Duration, time.Duration, error) {
		if algID == pqcrypto.AlgSLHDSASHA2192s {
			<-release // simulates a signature that outlives the limit
		}
		return time.Millisecond, time.Millisecond, nil
	}
	opts := cmdOptions{hostCheck: hostCheckHooks{
		detect: fakeDetect(sysinfo.Features{GOOS: "linux", GOARCH: "amd64", NumCPU: 2, ProbeOK: true}),
		bench:  slow,
	}}

	start := time.Now()
	out, _, err := runCLI(t, opts, "host-check", "--timeout", "200ms")
	require.NoError(t, err)
	require.Less(t, time.Since(start), 5*time.Second, "command must return near the limit, not wait for the signer")
	require.Contains(t, out, "ML-DSA-65")
	require.Contains(t, out, "sign 1.00 ms")
	require.Contains(t, out, "SLH-DSA-SHA2-192s")
	require.Contains(t, out, "not finished within the time limit")

	res := runHostCheck(opts.hostCheck.withDefaults(), 100*time.Millisecond)
	require.True(t, res.TimedOut)
	require.Equal(t, []string{statusOK, statusTimeout}, []string{res.Timings[0].Status, res.Timings[1].Status})
	require.Nil(t, res.Timings[1].SignMs)
}

func TestHostCheckTimeoutBeforeFirstScheme(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	stuck := func(uint16) (time.Duration, time.Duration, error) {
		<-release
		return 0, 0, nil
	}
	res := runHostCheck(hostCheckHooks{
		detect: fakeDetect(sysinfo.Features{GOARCH: "amd64"}),
		bench:  stuck,
	}, 50*time.Millisecond)
	require.True(t, res.TimedOut)
	require.Equal(t, statusTimeout, res.Timings[0].Status)
	require.Equal(t, statusNotRun, res.Timings[1].Status)
}

func TestHostCheckBenchError(t *testing.T) {
	failing := func(uint16) (time.Duration, time.Duration, error) { return 0, 0, pqcrypto.ErrVerifyFailed }
	res := runHostCheck(hostCheckHooks{detect: fakeDetect(sysinfo.Features{GOARCH: "amd64"}), bench: failing}, time.Second)
	require.False(t, res.TimedOut)
	for _, tm := range res.Timings {
		require.Equal(t, statusError, tm.Status)
		require.Contains(t, tm.Error, "verification failed")
	}
}

func TestHostCheckRejectsNonPositiveTimeout(t *testing.T) {
	_, _, err := runCLI(t, cmdOptions{}, "host-check", "--timeout", "0s")
	require.Error(t, err)
}

// TestHostCheckRealBench exercises the real keygen/sign/verify path once.
func TestHostCheckRealBench(t *testing.T) {
	if testing.Short() {
		t.Skip("signs with SLH-DSA-SHA2-192s, slow without SHA-NI")
	}
	res := runHostCheck(hostCheckHooks{}.withDefaults(), 60*time.Second)
	require.False(t, res.TimedOut)
	for _, tm := range res.Timings {
		require.Equal(t, statusOK, tm.Status, tm.Error)
		require.NotNil(t, tm.SignMs)
	}
}

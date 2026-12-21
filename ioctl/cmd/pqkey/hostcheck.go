// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqkey

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/sysinfo"
)

var _hostCheckCmdShorts = map[config.Language]string{
	config.English: "Check whether this host is fast enough for post-quantum signing (CPU flags and sign/verify timing)",
	config.Chinese: "检查本机是否适合后量子签名（CPU 特性与签名/验签耗时）",
}

// defaultHostCheckTimeout bounds the whole self-test. SLH-DSA-SHA2-192s signs in
// roughly 1.7s per signature without SHA-NI, so this leaves room for a slow host
// to finish one sign+verify of each scheme while still returning promptly.
const defaultHostCheckTimeout = 10 * time.Second

// Per-scheme self-test status values (stable JSON).
const (
	statusOK      = "ok"
	statusTimeout = "timeout"
	statusError   = "error"
	statusNotRun  = "not_run"
)

// hostCheckSchemes are timed in this order, fastest first, so a slow host still
// reports the cheap scheme before the time limit is reached.
var hostCheckSchemes = []struct {
	name  string
	algID uint16
}{
	{"ML-DSA-65", pqcrypto.AlgMLDSA65},
	{"SLH-DSA-SHA2-192s", pqcrypto.AlgSLHDSASHA2192s},
}

// hostCheckHooks lets tests inject fake CPU features and fake (slow) signing.
type hostCheckHooks struct {
	detect func() sysinfo.HostInfo
	// bench times one sign and one verify of algID. It runs on its own goroutine.
	bench func(algID uint16) (sign, verify time.Duration, err error)
}

func (h hostCheckHooks) withDefaults() hostCheckHooks {
	if h.detect == nil {
		h.detect = sysinfo.Detect
	}
	if h.bench == nil {
		h.bench = benchScheme
	}
	return h
}

// benchScheme times one sign and one verify with a fresh random in-memory key.
// The key never leaves this function: it is not written, printed or returned.
func benchScheme(algID uint16) (sign, verify time.Duration, err error) {
	pub, priv, err := pqcrypto.GenerateKey(algID, nil)
	if err != nil {
		return 0, 0, err
	}
	defer clear(priv)
	msg := []byte("iotex pqkey host-check")

	start := time.Now()
	sig, err := pqcrypto.Sign(algID, priv, msg, nil)
	sign = time.Since(start)
	if err != nil {
		return 0, 0, err
	}
	start = time.Now()
	err = pqcrypto.Verify(algID, pub, msg, nil, sig)
	verify = time.Since(start)
	return sign, verify, err
}

type schemeTiming struct {
	Scheme   string   `json:"scheme"`
	Status   string   `json:"status"`
	SignMs   *float64 `json:"sign_ms,omitempty"`
	VerifyMs *float64 `json:"verify_ms,omitempty"`
	Error    string   `json:"error,omitempty"`
}

type hostCheckResult struct {
	sysinfo.HostInfo
	TimeoutMs int64          `json:"timeout_ms"`
	TimedOut  bool           `json:"timed_out"`
	TotalMs   float64        `json:"total_ms"`
	Timings   []schemeTiming `json:"timings"`
}

func ms(d time.Duration) *float64 {
	v := float64(d.Microseconds()) / 1000
	return &v
}

func (m *hostCheckResult) String() string {
	if output.Format != "" {
		return output.FormatString(output.Result, m)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Host readiness for post-quantum signing\n")
	fmt.Fprintf(&b, "  OS/Arch:          %s/%s\n", m.OS, m.Arch)
	fmt.Fprintf(&b, "  CPU cores:        %d\n", m.NumCPU)
	fmt.Fprintf(&b, "  SHA-2 hw accel:   %s\n", m.SHA2Accel)
	fmt.Fprintf(&b, "  sha_ni (x86):     %s\n", m.SHANI)
	fmt.Fprintf(&b, "  avx2 (x86):       %s\n", m.AVX2)
	fmt.Fprintf(&b, "  sha2 (arm64):     %s\n", m.ARMSHA2)
	fmt.Fprintf(&b, "  sha3 (arm64):     %s\n", m.ARMSHA3)
	fmt.Fprintf(&b, "Self-test (random in-memory keys, 1 sign + 1 verify each, limit %s):\n",
		time.Duration(m.TimeoutMs)*time.Millisecond)
	for _, t := range m.Timings {
		switch t.Status {
		case statusOK:
			fmt.Fprintf(&b, "  %-18s sign %.2f ms, verify %.2f ms\n", t.Scheme, *t.SignMs, *t.VerifyMs)
		case statusTimeout:
			fmt.Fprintf(&b, "  %-18s not finished within the time limit\n", t.Scheme)
		case statusError:
			fmt.Fprintf(&b, "  %-18s failed: %s\n", t.Scheme, t.Error)
		default:
			fmt.Fprintf(&b, "  %-18s not run (time limit reached)\n", t.Scheme)
		}
	}
	fmt.Fprintf(&b, "Total: %.0f ms", m.TotalMs)
	switch m.SHA2Accel {
	case sysinfo.No:
		fmt.Fprintf(&b, "\nWarning: no SHA-2 hardware acceleration detected; %s", sysinfo.Advice)
	case sysinfo.Unknown:
		fmt.Fprintf(&b, "\nNote: SHA-2 acceleration could not be determined on this platform; rely on the timings above")
	}
	return b.String()
}

func newHostCheckCmd(opts cmdOptions) *cobra.Command {
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "host-check [--timeout <duration>]",
		Short: config.TranslateInLang(_hostCheckCmdShorts, config.UILanguage),
		Long: "Report CPU core count and SHA-2 / AVX2 hardware flags, and time one local sign and one verify\n" +
			"of ML-DSA-65 and SLH-DSA-SHA2-192s with throwaway in-memory keys (nothing is written or printed).\n\n" +
			"The whole check is bounded by --timeout; schemes that do not finish in time are reported as such.",
		Example: "  ioctl pqkey host-check\n  ioctl pqkey host-check --timeout 20s --output-format json",
		Args:    cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			if timeout <= 0 {
				return handleCmdError(cmd, output.NewError(output.FlagError, "--timeout must be positive", nil))
			}
			res := runHostCheck(opts.hostCheck.withDefaults(), timeout)
			return handleCmdError(cmd, writeFormattedOutput(cmd.OutOrStdout(), res))
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", defaultHostCheckTimeout, "upper bound for the whole self-test")
	return cmd
}

// runHostCheck runs the self-test on one worker goroutine and stops waiting when
// the limit passes. Signing cannot be interrupted, so a timed-out worker is left
// to finish in the background; the process exits right after the command anyway.
func runHostCheck(h hostCheckHooks, timeout time.Duration) *hostCheckResult {
	start := time.Now()
	res := &hostCheckResult{
		HostInfo:  h.detect(),
		TimeoutMs: timeout.Milliseconds(),
	}

	done := make(chan schemeTiming, len(hostCheckSchemes)) // buffered: the worker never blocks
	go func() {
		for _, s := range hostCheckSchemes {
			t := schemeTiming{Scheme: s.name, Status: statusOK}
			sign, verify, err := h.bench(s.algID)
			if err != nil {
				t.Status, t.Error = statusError, err.Error()
			} else {
				t.SignMs, t.VerifyMs = ms(sign), ms(verify)
			}
			done <- t
		}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for i, s := range hostCheckSchemes {
		select {
		case t := <-done:
			res.Timings = append(res.Timings, t)
		case <-timer.C:
			res.TimedOut = true
			res.Timings = append(res.Timings, schemeTiming{Scheme: s.name, Status: statusTimeout})
			for _, rest := range hostCheckSchemes[i+1:] {
				res.Timings = append(res.Timings, schemeTiming{Scheme: rest.name, Status: statusNotRun})
			}
			res.TotalMs = float64(time.Since(start).Microseconds()) / 1000
			return res
		}
	}
	res.TotalMs = float64(time.Since(start).Microseconds()) / 1000
	return res
}

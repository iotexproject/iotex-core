// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqkey

import (
	"errors"
	"fmt"
	"strings"
	"sync"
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

// defaultHostCheckTimeout bounds the whole command, measured from its start.
// SLH-DSA-SHA2-192s signs in roughly 1.7s per signature without SHA-NI, so this
// leaves room for a slow host to finish one sign+verify of each scheme while
// still returning promptly.
const defaultHostCheckTimeout = "10s"

// errHostCheckIncomplete is returned (after the result is printed) when a
// scheme timed out, was not run, or failed, so scripts can rely on the exit status.
var errHostCheckIncomplete = errors.New("host-check did not complete for every scheme (timed out or failed)")

const timeoutNote = "the signature in progress when the time limit passed cannot be cancelled: it runs to completion in the background and its result is discarded"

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

// hostCheckHooks lets tests inject fake CPU features, fake (slow) signing and a
// fake clock.
type hostCheckHooks struct {
	detect func() sysinfo.HostInfo
	// bench times one sign and one verify of algID. It runs on its own goroutine.
	bench func(algID uint16) (sign, verify time.Duration, err error)
	now   func() time.Time
}

func (h hostCheckHooks) withDefaults() hostCheckHooks {
	if h.detect == nil {
		h.detect = sysinfo.Detect
	}
	if h.bench == nil {
		h.bench = benchScheme
	}
	if h.now == nil {
		h.now = time.Now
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

// hostCheckResult is the command output. HostInfo's num_cpu is the number of
// logical CPUs available to the process; sha2_accel is the derived verdict and
// the other flags are the raw CPU capabilities (see pkg/sysinfo).
type hostCheckResult struct {
	sysinfo.HostInfo
	// TimeoutMs is the whole-command limit, measured from command start.
	TimeoutMs int64 `json:"timeout_ms"`
	// TimedOut is true when any scheme did not finish before the deadline or was not run.
	TimedOut bool           `json:"timed_out"`
	TotalMs  float64        `json:"total_ms"`
	Timings  []schemeTiming `json:"timings"`
	Note     string         `json:"note,omitempty"`
}

func ms(d time.Duration) *float64 {
	v := float64(d.Microseconds()) / 1000
	return &v
}

// incomplete reports whether any scheme is not "ok".
func (m *hostCheckResult) incomplete() bool {
	for _, t := range m.Timings {
		if t.Status != statusOK {
			return true
		}
	}
	return false
}

func (m *hostCheckResult) String() string {
	if output.Format != "" {
		return output.FormatString(output.Result, m)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Host readiness for post-quantum signing\n")
	fmt.Fprintf(&b, "  OS/Arch:          %s/%s\n", m.OS, m.Arch)
	fmt.Fprintf(&b, "  Logical CPUs:     %d\n", m.NumCPU)
	fmt.Fprintf(&b, "  SHA-2 hw accel:   %s\n", m.SHA2Accel)
	fmt.Fprintf(&b, "  sha_ni (x86):     %s\n", m.SHANI)
	fmt.Fprintf(&b, "  avx2 (x86):       %s\n", m.AVX2)
	fmt.Fprintf(&b, "  sha2 (arm64):     %s\n", m.ARMSHA2)
	fmt.Fprintf(&b, "  sha3 (arm64):     %s\n", m.ARMSHA3)
	fmt.Fprintf(&b, "Self-test (random in-memory keys, 1 sign + 1 verify each, limit %s from command start):\n",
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
	if m.Note != "" {
		fmt.Fprintf(&b, "\nNote: %s", m.Note)
	}
	switch m.SHA2Accel {
	case sysinfo.No:
		fmt.Fprintf(&b, "\nWarning: no SHA-2 hardware acceleration in use")
		if m.SHA2AccelNote != "" {
			fmt.Fprintf(&b, " (%s)", m.SHA2AccelNote)
		}
		fmt.Fprintf(&b, "; %s", sysinfo.Advice)
	case sysinfo.Unknown:
		fmt.Fprintf(&b, "\nNote: SHA-2 acceleration could not be determined on this platform")
		if m.SHA2AccelNote != "" {
			fmt.Fprintf(&b, " (%s)", m.SHA2AccelNote)
		}
		fmt.Fprintf(&b, "; rely on the timings above")
	}
	return b.String()
}

// parseHostCheckTimeout accepts a positive whole number of milliseconds.
func parseHostCheckTimeout(v string) (time.Duration, error) {
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, output.NewError(output.FlagError, fmt.Sprintf("invalid --timeout %q: %v", v, err), nil)
	}
	if d <= 0 {
		return 0, output.NewError(output.FlagError, "--timeout must be positive", nil)
	}
	if d%time.Millisecond != 0 {
		return 0, output.NewError(output.FlagError, "--timeout must be a whole number of milliseconds", nil)
	}
	return d, nil
}

func newHostCheckCmd(opts cmdOptions) *cobra.Command {
	var timeoutFlag string
	cmd := &cobra.Command{
		Use:   "host-check [--timeout <duration>]",
		Short: config.TranslateInLang(_hostCheckCmdShorts, config.UILanguage),
		Long: "Report the logical CPU count and SHA-2 / AVX2 hardware flags, and time one local sign and one verify\n" +
			"of ML-DSA-65 and SLH-DSA-SHA2-192s with throwaway in-memory keys (nothing is written or printed).\n\n" +
			"The whole command is bounded by --timeout (a whole number of milliseconds, default " + defaultHostCheckTimeout + "),\n" +
			"measured from command start, so CPU detection counts against it. No further scheme is started after the\n" +
			"limit, and a result is kept only if it finished before the limit. A signature already running when the\n" +
			"limit passes cannot be cancelled: it runs to completion in the background and its result is discarded.\n\n" +
			"Exit status: 0 when every scheme was measured; non-zero when any scheme timed out, was not run or failed\n" +
			"(the single result is still printed on stdout, in JSON too).",
		Example: "  ioctl pqkey host-check\n  ioctl pqkey host-check --timeout 20s --output-format json",
		Args:    cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			h := opts.hostCheck.withDefaults()
			start := h.now()
			timeout, err := parseHostCheckTimeout(timeoutFlag)
			if err != nil {
				return handleCmdError(cmd, err)
			}
			res := runHostCheck(h, start, timeout)
			if err := writeFormattedOutput(cmd.OutOrStdout(), res); err != nil {
				return handleCmdError(cmd, err)
			}
			if res.incomplete() {
				// The result is already on stdout; keep the JSON stream to one envelope.
				cmd.SilenceErrors = output.Format != ""
				return errHostCheckIncomplete
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&timeoutFlag, "timeout", defaultHostCheckTimeout,
		"upper bound for the whole command, from its start (whole milliseconds, e.g. 10s, 1500ms)")
	return cmd
}

// hostCheckRun is the state shared by the worker goroutine and the collector.
type hostCheckRun struct {
	mu      sync.Mutex
	results []schemeTiming // completed before the deadline, in scheme order
	started int            // schemes whose bench was started
	stopped bool           // collector took its snapshot; nothing more is accepted
}

// runHostCheck runs the self-test on one worker goroutine under an absolute
// deadline of start+timeout. The worker starts a scheme only while the
// deadline has not passed, and a result counts only if it completed (by the
// injected clock, taken under the run lock) no later than the deadline. Signing
// cannot be interrupted, so an in-flight scheme is left to finish and discarded.
func runHostCheck(h hostCheckHooks, start time.Time, timeout time.Duration) *hostCheckResult {
	h = h.withDefaults()
	deadline := start.Add(timeout)
	res := &hostCheckResult{
		HostInfo:  h.detect(), // counts against the deadline
		TimeoutMs: timeout.Milliseconds(),
	}

	run := &hostCheckRun{}
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		for _, s := range hostCheckSchemes {
			run.mu.Lock()
			if run.stopped || !h.now().Before(deadline) { // no budget left to start anything
				run.mu.Unlock()
				return
			}
			run.started++
			run.mu.Unlock()

			t := schemeTiming{Scheme: s.name, Status: statusOK}
			sign, verify, err := h.bench(s.algID)
			if err != nil {
				t.Status, t.Error = statusError, err.Error()
			} else {
				t.SignMs, t.VerifyMs = ms(sign), ms(verify)
			}

			run.mu.Lock()
			if run.stopped || h.now().After(deadline) {
				run.mu.Unlock()
				return
			}
			run.results = append(run.results, t)
			run.mu.Unlock()
		}
	}()

	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-workerDone:
	case <-timer.C:
	}

	run.mu.Lock()
	run.stopped = true
	done, started := append([]schemeTiming(nil), run.results...), run.started
	run.mu.Unlock()

	for i, s := range hostCheckSchemes {
		switch {
		case i < len(done):
			res.Timings = append(res.Timings, done[i])
		case i < started:
			res.Timings = append(res.Timings, schemeTiming{Scheme: s.name, Status: statusTimeout})
		default:
			res.Timings = append(res.Timings, schemeTiming{Scheme: s.name, Status: statusNotRun})
		}
	}
	res.TimedOut = len(done) < len(hostCheckSchemes)
	if started > len(done) {
		res.Note = timeoutNote // a started scheme was cut off and is still running
	}
	res.TotalMs = float64(h.now().Sub(start).Microseconds()) / 1000
	return res
}

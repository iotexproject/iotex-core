// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// Package sysinfo reports host CPU capabilities that matter for hash-based
// post-quantum signatures (SLH-DSA-SHA2, XMSS-SHA2), which are dominated by
// SHA-256 throughput. It only reads what golang.org/x/sys/cpu (and, for the x86
// SHA bit, github.com/klauspost/cpuid/v2) already detected at process start: it
// never shells out, opens files itself, or prints.
//
// golang.org/x/sys/cpu has no x86 SHA field (cpu.X86.HasSHA does not exist as
// of v0.51.0), so sha_ni comes from klauspost/cpuid/v2, which is already a
// dependency of the node through libp2p and runs CPUID directly.
//
// The sha2_accel verdict is not just "the CPU has a SHA flag": it follows the
// back end the Go 1.26 standard library actually selects for SHA-256 (which is
// what SLH-DSA-SHA2 signing uses), see Analyze.
package sysinfo

import (
	"runtime"

	"github.com/klauspost/cpuid/v2"
	"golang.org/x/sys/cpu"
)

// Support is a tri-state (plus "not applicable") capability report. Unknown is
// distinct from No: it means this platform cannot tell, not that the feature is
// missing.
type Support string

const (
	// Yes means the feature was detected.
	Yes Support = "yes"
	// No means detection worked and the feature is absent.
	No Support = "no"
	// Unknown means detection is not possible or did not complete on this platform.
	Unknown Support = "unknown"
	// NotApplicable means the flag does not exist on this CPU architecture.
	NotApplicable Support = "n/a"
)

// Advice is the machine-selection hint attached to a "no acceleration" warning.
const Advice = "choose a host with SHA-2 CPU instructions (x86-64 with SHA-NI such as AMD Zen or Intel Ice Lake and newer, " +
	"or ARMv8 with the SHA2 extension such as AWS Graviton or Apple silicon)"

// Features is the raw capability input. CurrentFeatures fills it from the
// running process; tests inject their own values.
type Features struct {
	GOOS   string
	GOARCH string
	// NumCPU is the number of logical CPUs usable by the process (runtime.NumCPU).
	NumCPU int

	// X86Probe reports whether CPUID actually ran. It is false for builds
	// without the assembly implementation (noasm), where every x86 flag reads
	// as absent although nothing was probed.
	X86Probe bool
	X86SHA   bool
	X86AVX   bool
	X86AVX2  bool
	X86SSE41 bool
	X86SSSE3 bool

	// ARM64ASIMD is cpu.ARM64.HasASIMD. Every arm64 CPU has it and every
	// successful OS probe sets it, so on platforms that probe the OS at run time
	// (Linux, BSDs) false means the probe failed. (cpu.Initialized cannot serve
	// here: it stays false after a successful HWCAP read.)
	ARM64ASIMD bool
	ARM64SHA2  bool
	ARM64SHA3  bool
}

// HostInfo is the detection result. The JSON field names are stable. Each flag
// is the raw CPU capability; SHA2Accel is the derived verdict.
type HostInfo struct {
	OS   string `json:"os"`
	Arch string `json:"arch"`
	// NumCPU is the number of logical CPUs available to the process (runtime.NumCPU),
	// not physical cores: on SMT hosts it is up to twice the core count.
	NumCPU int `json:"num_cpu"`
	// SHANI is the x86 SHA extensions flag (sha_ni) as reported by CPUID.
	SHANI Support `json:"sha_ni"`
	// AVX2 is the x86 AVX2 flag.
	AVX2 Support `json:"avx2"`
	// ARMSHA2 is the ARMv8 SHA-256 instruction flag (sha2).
	ARMSHA2 Support `json:"arm_sha2"`
	// ARMSHA3 is the ARMv8.2 SHA-3 instruction flag (sha3). On macOS "no" cannot
	// be told apart from a failed sysctl, so it is reported as unknown.
	ARMSHA3 Support `json:"arm_sha3"`
	// SHA2Accel is the overall verdict: whether the Go standard library will run
	// SHA-256 on dedicated CPU instructions on this host. It can be "no" even when
	// the raw flag is "yes"; SHA2AccelNote then says why.
	SHA2Accel     Support `json:"sha2_accel"`
	SHA2AccelNote string  `json:"sha2_accel_note,omitempty"`
}

// CurrentFeatures reads the capabilities of the running process's CPU.
func CurrentFeatures() Features {
	return Features{
		GOOS:       runtime.GOOS,
		GOARCH:     runtime.GOARCH,
		NumCPU:     runtime.NumCPU(),
		X86Probe:   runtime.GOARCH == "amd64" && cpuid.CPU.VendorString != "",
		X86SHA:     runtime.GOARCH == "amd64" && cpuid.CPU.Supports(cpuid.SHA),
		X86AVX:     cpu.X86.HasAVX,
		X86AVX2:    cpu.X86.HasAVX2,
		X86SSE41:   cpu.X86.HasSSE41,
		X86SSSE3:   cpu.X86.HasSSSE3,
		ARM64ASIMD: cpu.ARM64.HasASIMD,
		ARM64SHA2:  cpu.ARM64.HasSHA2,
		ARM64SHA3:  cpu.ARM64.HasSHA3,
	}
}

// Detect reports the capabilities of the running host.
func Detect() HostInfo {
	return Analyze(CurrentFeatures())
}

func yesNo(b bool) Support {
	if b {
		return Yes
	}
	return No
}

// goUsesARMSHA2 reports whether Go 1.26's internal/cpu fills ARM64.HasSHA2 on
// goos, which is what makes crypto/sha256 take the hardware path. Elsewhere
// (notably windows/arm64) it never does, even though x/sys/cpu can see the flag.
func goUsesARMSHA2(goos string) bool {
	switch goos {
	case "linux", "android", "freebsd", "openbsd", "darwin":
		return true
	}
	return false
}

// Analyze turns raw features into a report. It is pure.
//
// amd64: CPUID is reliable on every OS. Go 1.26 selects its SHA-NI SHA-256
// back end only if the CPU has SHA, AVX, SSE4.1 and SSSE3, so a VM that keeps
// the SHA bit but masks AVX gets sha_ni=yes and sha2_accel=no. Builds without
// the CPUID assembly (noasm) are unknown.
//
// arm64: flags come from the OS (HWCAP on Linux, sysctl on macOS,
// IsProcessorFeaturePresent on Windows). macOS and Windows set the baseline
// themselves, so their SHA2 flag is always trustworthy; elsewhere a clear ASIMD
// flag means the probe failed and the SHA flags are unknown. Go does not use
// ARM SHA2 on every OS (see goUsesARMSHA2), which makes sha2_accel "no".
//
// Other architectures are unknown.
func Analyze(f Features) HostInfo {
	h := HostInfo{
		OS:        f.GOOS,
		Arch:      f.GOARCH,
		NumCPU:    f.NumCPU,
		SHANI:     NotApplicable,
		AVX2:      NotApplicable,
		ARMSHA2:   NotApplicable,
		ARMSHA3:   NotApplicable,
		SHA2Accel: Unknown,
	}
	switch f.GOARCH {
	case "amd64":
		h.AVX2 = yesNo(f.X86AVX2)
		if !f.X86Probe {
			h.SHANI = Unknown
			h.SHA2AccelNote = "CPUID is not available in this build, so SHA-NI cannot be detected"
			break
		}
		h.SHANI = yesNo(f.X86SHA)
		switch {
		case !f.X86SHA:
			h.SHA2Accel = No
		case f.X86AVX && f.X86SSE41 && f.X86SSSE3:
			h.SHA2Accel = Yes
		default:
			h.SHA2Accel = No
			h.SHA2AccelNote = "CPU reports SHA-NI but Go's SHA-256 also requires AVX, SSE4.1 and SSSE3, which are missing (typical of a restricted VM CPU model)"
		}
	case "arm64":
		reliable := f.GOOS == "darwin" || f.GOOS == "windows" || f.ARM64ASIMD
		if !reliable {
			h.ARMSHA2, h.ARMSHA3 = Unknown, Unknown
			h.SHA2AccelNote = "the OS did not report CPU features, so ARM SHA flags are unknown"
			break
		}
		h.ARMSHA2 = yesNo(f.ARM64SHA2)
		h.ARMSHA3 = yesNo(f.ARM64SHA3)
		if f.GOOS == "darwin" && !f.ARM64SHA3 {
			h.ARMSHA3 = Unknown
		}
		switch {
		case !f.ARM64SHA2:
			h.SHA2Accel = No
		case !goUsesARMSHA2(f.GOOS):
			h.SHA2Accel = No
			h.SHA2AccelNote = "CPU reports ARM SHA2 but Go 1.26's standard library does not use it on " + f.GOOS + "/arm64, so SHA-256 runs in generic code"
		default:
			h.SHA2Accel = Yes
		}
	default:
		h.SHA2AccelNote = "SHA-2 acceleration is not probed on " + f.GOARCH
	}
	return h
}

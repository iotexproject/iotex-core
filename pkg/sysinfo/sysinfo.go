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

// Features is the raw capability input. Detect fills it from
// golang.org/x/sys/cpu; tests inject their own values.
type Features struct {
	GOOS   string
	GOARCH string
	NumCPU int
	// ProbeOK reports whether the arm64 feature read evidently worked. It is
	// derived from cpu.ARM64.HasASIMD, which every arm64 CPU has and every
	// successful probe sets; false means the OS interface (HWCAP, sysctl, ...)
	// could not be read, so absent flags are not evidence of absent hardware.
	// (cpu.Initialized cannot be used: it stays false on a successful read.)
	ProbeOK   bool
	X86SHA    bool
	X86AVX2   bool
	ARM64SHA2 bool
	ARM64SHA3 bool
}

// HostInfo is the detection result. The JSON field names are stable.
type HostInfo struct {
	OS     string `json:"os"`
	Arch   string `json:"arch"`
	NumCPU int    `json:"num_cpu"`
	// SHANI is x86 SHA extensions (sha_ni).
	SHANI Support `json:"sha_ni"`
	// AVX2 is x86 AVX2.
	AVX2 Support `json:"avx2"`
	// ARMSHA2 is the ARMv8 SHA-256 instructions (sha2).
	ARMSHA2 Support `json:"arm_sha2"`
	// ARMSHA3 is the ARMv8.2 SHA-3 instructions (sha3).
	ARMSHA3 Support `json:"arm_sha3"`
	// SHA2Accel is the overall verdict: whether SHA-256 runs on dedicated CPU
	// instructions (sha_ni on amd64, sha2 on arm64).
	SHA2Accel Support `json:"sha2_accel"`
}

// CurrentFeatures reads the capabilities of the running process's CPU.
func CurrentFeatures() Features {
	return Features{
		GOOS:      runtime.GOOS,
		GOARCH:    runtime.GOARCH,
		NumCPU:    runtime.NumCPU(),
		ProbeOK:   runtime.GOARCH != "arm64" || cpu.ARM64.HasASIMD,
		X86SHA:    runtime.GOARCH == "amd64" && cpuid.CPU.Supports(cpuid.SHA),
		X86AVX2:   cpu.X86.HasAVX2,
		ARM64SHA2: cpu.ARM64.HasSHA2,
		ARM64SHA3: cpu.ARM64.HasSHA3,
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

// Analyze turns raw features into a report. It is pure.
//
// amd64 is probed with CPUID, which is reliable on every OS. arm64 is read
// from the OS (HWCAP on Linux, sysctl on macOS, IsProcessorFeaturePresent on
// Windows); on platforms where that read can fail, ProbeOK=false yields
// Unknown instead of a false "no". Other architectures are Unknown.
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
		h.SHANI = yesNo(f.X86SHA)
		h.AVX2 = yesNo(f.X86AVX2)
		h.SHA2Accel = h.SHANI
	case "arm64":
		if !f.ProbeOK {
			h.ARMSHA2, h.ARMSHA3, h.SHA2Accel = Unknown, Unknown, Unknown
			break
		}
		h.ARMSHA2 = yesNo(f.ARM64SHA2)
		h.ARMSHA3 = yesNo(f.ARM64SHA3)
		h.SHA2Accel = h.ARMSHA2
	}
	return h
}

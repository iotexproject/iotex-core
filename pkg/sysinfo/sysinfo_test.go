// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package sysinfo

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAnalyze(t *testing.T) {
	cases := []struct {
		name string
		in   Features
		want HostInfo
	}{
		{
			name: "amd64 with sha_ni",
			in:   Features{GOOS: "linux", GOARCH: "amd64", NumCPU: 8, ProbeOK: true, X86SHA: true, X86AVX2: true},
			want: HostInfo{OS: "linux", Arch: "amd64", NumCPU: 8, SHANI: Yes, AVX2: Yes, ARMSHA2: NotApplicable, ARMSHA3: NotApplicable, SHA2Accel: Yes},
		},
		{
			name: "amd64 without sha_ni",
			in:   Features{GOOS: "linux", GOARCH: "amd64", NumCPU: 2, ProbeOK: true, X86AVX2: true},
			want: HostInfo{OS: "linux", Arch: "amd64", NumCPU: 2, SHANI: No, AVX2: Yes, ARMSHA2: NotApplicable, ARMSHA3: NotApplicable, SHA2Accel: No},
		},
		{
			name: "windows amd64 without sha_ni and avx2",
			in:   Features{GOOS: "windows", GOARCH: "amd64", NumCPU: 4, ProbeOK: true},
			want: HostInfo{OS: "windows", Arch: "amd64", NumCPU: 4, SHANI: No, AVX2: No, ARMSHA2: NotApplicable, ARMSHA3: NotApplicable, SHA2Accel: No},
		},
		{
			name: "linux arm64 with sha2 and sha3",
			in:   Features{GOOS: "linux", GOARCH: "arm64", NumCPU: 4, ProbeOK: true, ARM64SHA2: true, ARM64SHA3: true},
			want: HostInfo{OS: "linux", Arch: "arm64", NumCPU: 4, SHANI: NotApplicable, AVX2: NotApplicable, ARMSHA2: Yes, ARMSHA3: Yes, SHA2Accel: Yes},
		},
		{
			name: "darwin arm64 sha2 only",
			in:   Features{GOOS: "darwin", GOARCH: "arm64", NumCPU: 10, ProbeOK: true, ARM64SHA2: true},
			want: HostInfo{OS: "darwin", Arch: "arm64", NumCPU: 10, SHANI: NotApplicable, AVX2: NotApplicable, ARMSHA2: Yes, ARMSHA3: No, SHA2Accel: Yes},
		},
		{
			name: "arm64 without sha2",
			in:   Features{GOOS: "linux", GOARCH: "arm64", NumCPU: 4, ProbeOK: true},
			want: HostInfo{OS: "linux", Arch: "arm64", NumCPU: 4, SHANI: NotApplicable, AVX2: NotApplicable, ARMSHA2: No, ARMSHA3: No, SHA2Accel: No},
		},
		{
			name: "arm64 probe failed is unknown, not no",
			in:   Features{GOOS: "linux", GOARCH: "arm64", NumCPU: 4},
			want: HostInfo{OS: "linux", Arch: "arm64", NumCPU: 4, SHANI: NotApplicable, AVX2: NotApplicable, ARMSHA2: Unknown, ARMSHA3: Unknown, SHA2Accel: Unknown},
		},
		{
			name: "unsupported architecture is unknown",
			in:   Features{GOOS: "linux", GOARCH: "riscv64", NumCPU: 4, ProbeOK: true},
			want: HostInfo{OS: "linux", Arch: "riscv64", NumCPU: 4, SHANI: NotApplicable, AVX2: NotApplicable, ARMSHA2: NotApplicable, ARMSHA3: NotApplicable, SHA2Accel: Unknown},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.want, Analyze(c.in))
		})
	}
}

func TestHostInfoJSONFields(t *testing.T) {
	b, err := json.Marshal(Analyze(Features{GOOS: "linux", GOARCH: "amd64", NumCPU: 2, ProbeOK: true, X86SHA: true}))
	require.NoError(t, err)
	require.JSONEq(t, `{"os":"linux","arch":"amd64","num_cpu":2,"sha_ni":"yes","avx2":"no","arm_sha2":"n/a","arm_sha3":"n/a","sha2_accel":"yes"}`, string(b))
}

func TestDetectDoesNotPanic(t *testing.T) {
	h := Detect()
	require.NotEmpty(t, h.Arch)
	require.Positive(t, h.NumCPU)
	require.Contains(t, []Support{Yes, No, Unknown}, h.SHA2Accel)
}

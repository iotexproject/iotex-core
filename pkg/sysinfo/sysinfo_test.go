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

func x86(sha, avx, avx2, sse41, ssse3 bool) Features {
	return Features{GOOS: "linux", GOARCH: "amd64", NumCPU: 4, X86Probe: true,
		X86SHA: sha, X86AVX: avx, X86AVX2: avx2, X86SSE41: sse41, X86SSSE3: ssse3}
}

func TestAnalyzeAMD64(t *testing.T) {
	cases := []struct {
		name     string
		in       Features
		sha, avx Support
		accel    Support
		note     bool
	}{
		{"sha_ni with full go requirements", x86(true, true, true, true, true), Yes, Yes, Yes, false},
		{"no sha_ni", x86(false, true, true, true, true), No, Yes, No, false},
		// VM keeps the SHA bit but masks AVX: Go falls back to generic code.
		{"sha_ni but no avx (restricted VM)", x86(true, false, false, true, true), Yes, No, No, true},
		{"sha_ni but no sse4.1", x86(true, true, true, false, true), Yes, Yes, No, true},
		{"sha_ni but no ssse3", x86(true, true, true, true, false), Yes, Yes, No, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := Analyze(c.in)
			require.Equal(t, c.sha, h.SHANI, "raw sha_ni flag is preserved")
			require.Equal(t, c.avx, h.AVX2)
			require.Equal(t, c.accel, h.SHA2Accel)
			require.Equal(t, c.note, h.SHA2AccelNote != "")
			require.Equal(t, NotApplicable, h.ARMSHA2)
			require.Equal(t, NotApplicable, h.ARMSHA3)
		})
	}

	t.Run("windows amd64", func(t *testing.T) {
		f := x86(false, true, false, true, true)
		f.GOOS = "windows"
		h := Analyze(f)
		require.Equal(t, "windows", h.OS)
		require.Equal(t, No, h.SHA2Accel)
		require.Equal(t, No, h.AVX2)
	})

	t.Run("noasm build cannot probe sha_ni", func(t *testing.T) {
		f := x86(false, true, true, true, true)
		f.X86Probe = false
		h := Analyze(f)
		require.Equal(t, Unknown, h.SHANI)
		require.Equal(t, Unknown, h.SHA2Accel)
		require.NotEmpty(t, h.SHA2AccelNote)
		require.Equal(t, Yes, h.AVX2, "independent fields stay reported")
	})
}

func arm(goos string, asimd, sha2, sha3 bool) Features {
	return Features{GOOS: goos, GOARCH: "arm64", NumCPU: 4, ARM64ASIMD: asimd, ARM64SHA2: sha2, ARM64SHA3: sha3}
}

func TestAnalyzeARM64(t *testing.T) {
	cases := []struct {
		name         string
		in           Features
		sha2, sha3   Support
		accel        Support
		wantNoteText bool
	}{
		{"linux sha2+sha3", arm("linux", true, true, true), Yes, Yes, Yes, false},
		{"linux sha2 only", arm("linux", true, true, false), Yes, No, Yes, false},
		{"linux no sha2", arm("linux", true, false, false), No, No, No, false},
		{"linux probe failed", arm("linux", false, false, false), Unknown, Unknown, Unknown, true},
		{"darwin sha2, sha3 present", arm("darwin", true, true, true), Yes, Yes, Yes, false},
		// a false sysctl result cannot be told from a sysctl error
		{"darwin sha3 false is unknown", arm("darwin", true, true, false), Yes, Unknown, Yes, false},
		// GODEBUG=cpu.asimd=off must not hide the hard-wired Apple SHA2 flag
		{"darwin asimd disabled", arm("darwin", false, true, true), Yes, Yes, Yes, false},
		// x/sys sees the flag, Go's standard library does not use it on Windows/ARM64
		{"windows arm64 sha2", arm("windows", true, true, true), Yes, Yes, No, true},
		{"windows arm64 no sha2", arm("windows", true, false, false), No, No, No, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := Analyze(c.in)
			require.Equal(t, c.sha2, h.ARMSHA2)
			require.Equal(t, c.sha3, h.ARMSHA3)
			require.Equal(t, c.accel, h.SHA2Accel)
			require.Equal(t, c.wantNoteText, h.SHA2AccelNote != "")
			require.Equal(t, NotApplicable, h.SHANI)
			require.Equal(t, NotApplicable, h.AVX2)
		})
	}
}

func TestAnalyzeUnsupportedArch(t *testing.T) {
	h := Analyze(Features{GOOS: "linux", GOARCH: "riscv64", NumCPU: 4})
	require.Equal(t, Unknown, h.SHA2Accel)
	require.Equal(t, NotApplicable, h.SHANI)
	require.NotEmpty(t, h.SHA2AccelNote)
}

func TestHostInfoJSONFields(t *testing.T) {
	b, err := json.Marshal(Analyze(x86(true, true, false, true, true)))
	require.NoError(t, err)
	require.JSONEq(t, `{"os":"linux","arch":"amd64","num_cpu":4,"sha_ni":"yes","avx2":"no","arm_sha2":"n/a","arm_sha3":"n/a","sha2_accel":"yes"}`, string(b))

	b, err = json.Marshal(Analyze(x86(true, false, false, true, true)))
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(b, &m))
	require.Equal(t, "yes", m["sha_ni"])
	require.Equal(t, "no", m["sha2_accel"])
	require.Contains(t, m, "sha2_accel_note")
}

func TestDetectDoesNotPanic(t *testing.T) {
	h := Detect()
	require.NotEmpty(t, h.Arch)
	require.Positive(t, h.NumCPU)
	require.Contains(t, []Support{Yes, No, Unknown}, h.SHA2Accel)
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package sysinfo

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestLogStartup(t *testing.T) {
	amd := func(sha bool) HostInfo {
		return Analyze(Features{GOOS: "linux", GOARCH: "amd64", NumCPU: 2, X86Probe: true, X86AVX: true, X86SSE41: true, X86SSSE3: true, X86SHA: sha})
	}
	unknown := Analyze(Features{GOOS: "linux", GOARCH: "arm64", NumCPU: 2}) // OS probe failed
	cases := []struct {
		name        string
		info        HostInfo
		participant bool
		level       zapcore.Level
	}{
		{"accelerated producer", amd(true), true, zapcore.InfoLevel},
		{"accelerated full node", amd(true), false, zapcore.InfoLevel},
		{"no acceleration, producer", amd(false), true, zapcore.WarnLevel},
		{"no acceleration, full node", amd(false), false, zapcore.InfoLevel},
		{"unknown, producer", unknown, true, zapcore.InfoLevel},
		{"unknown, full node", unknown, false, zapcore.InfoLevel},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			LogStartup(zap.New(core), c.info, c.participant)
			require.Equal(t, 1, logs.Len())
			e := logs.All()[0]
			require.Equal(t, c.level, e.Level)
			m := e.ContextMap()
			require.Equal(t, string(c.info.SHA2Accel), m["sha2Accel"])
			require.Equal(t, c.participant, m["consensusParticipant"])
			if c.level == zapcore.WarnLevel {
				require.Contains(t, e.Message, "Recommendation")
			}
		})
	}
}

func TestLogStartupNilLogger(t *testing.T) {
	require.NotPanics(t, func() { LogStartup(nil, HostInfo{}, true) })
}

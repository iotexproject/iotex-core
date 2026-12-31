// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package itx

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/iotexproject/iotex-core/v2/config"
)

func TestHasConfiguredProducerKey(t *testing.T) {
	const (
		key1 = "82a1556b2dbd0e3615e367edf5d3b90ce04346ec4d12ed71f67c70920ef9ac90"
		key2 = "a000000000000000000000000000000000000000000000000000000000000000"
	)
	mk := func(scheme string, active bool, key, keyRange string) config.Config {
		cfg := config.Default
		cfg.Consensus.Scheme = scheme
		cfg.System.Active = active
		cfg.Chain.ProducerPrivKey = key
		cfg.Chain.ProducerPrivKeyRange = keyRange
		return cfg
	}
	rd := config.RollDPoSScheme
	require.True(t, hasConfiguredProducerKey(mk(rd, true, key1, "")))
	require.True(t, hasConfiguredProducerKey(mk(rd, true, key1+","+key2, "[1:2]")))
	require.True(t, hasConfiguredProducerKey(mk(rd, true, key1+","+key2, "[:1]")))
	require.True(t, hasConfiguredProducerKey(mk(rd, true, key1+","+key2, "[1:]")))
	// range selects no key: nothing is handed to consensus
	require.False(t, hasConfiguredProducerKey(mk(rd, true, key1, "[0:0]")))
	require.False(t, hasConfiguredProducerKey(mk(rd, true, key1+","+key2, "[1:1]")))
	// malformed or out-of-bounds range
	for _, r := range []string{"bogus", "[a:b]", "[0:5]", "[2:1]", "[-1:1]", "[1]"} {
		require.False(t, hasConfiguredProducerKey(mk(rd, true, key1+","+key2, r)), r)
	}
	// full node: RollDPoS but only the generated default key
	require.False(t, hasConfiguredProducerKey(mk(rd, true, config.Default.Chain.ProducerPrivKey, "")))
	require.False(t, hasConfiguredProducerKey(mk(rd, true, "", "")))
	require.False(t, hasConfiguredProducerKey(mk(rd, false, key1, "")))
	require.False(t, hasConfiguredProducerKey(mk(config.StandaloneScheme, true, key1, "")))
}

// An invalid producer key must neither panic nor leak any part of its text into
// the diagnostic log (the key resolver in blockchain.Config logs and panics with
// the raw input, so the diagnostic must not call it).
func TestLogHostReadinessInvalidKeyLeaksNothing(t *testing.T) {
	const secret = "SECRETKEYMATERIAL-zzzz-0123456789abcdef"
	cfg := config.Default
	cfg.Consensus.Scheme = config.RollDPoSScheme
	cfg.System.Active = true
	cfg.Chain.ProducerPrivKey = secret
	cfg.Chain.ProducerPrivKeyRange = "[" + secret + "]"

	core, logs := observer.New(zapcore.DebugLevel)
	prev := zap.L()
	zap.ReplaceGlobals(zap.New(core)) // what LogHostReadiness (log.L()) writes to
	t.Cleanup(func() { zap.ReplaceGlobals(prev) })

	require.NotPanics(t, func() { LogHostReadiness(cfg) })
	cfg.Chain.ProducerPrivKeyRange = ""
	require.NotPanics(t, func() { LogHostReadiness(cfg) })
	require.NotPanics(t, func() { logHostReadiness(zap.New(core), cfg) })

	require.NotZero(t, logs.Len())
	for _, e := range logs.All() {
		require.NotContains(t, e.Message, "SECRET")
		require.NotContains(t, fmt.Sprint(e.ContextMap()), "SECRET")
		require.NotContains(t, strings.ToLower(fmt.Sprint(e)), strings.ToLower(secret[:10]))
		require.NotEqual(t, zapcore.PanicLevel, e.Level)
	}
}

func TestLogHostReadinessDoesNotPanic(t *testing.T) {
	require.NotPanics(t, func() { LogHostReadiness(config.Default) })
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package itx

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/config"
)

func TestIsConsensusParticipant(t *testing.T) {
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
	require.True(t, isConsensusParticipant(mk(rd, true, key1, "")))
	require.True(t, isConsensusParticipant(mk(rd, true, key1+","+key2, "[1:2]")))
	// range selects no key: nothing is handed to consensus
	require.False(t, isConsensusParticipant(mk(rd, true, key1, "[0:0]")))
	require.False(t, isConsensusParticipant(mk(rd, true, key1+","+key2, "[1:1]")))
	// full node: RollDPoS but only the generated default key
	require.False(t, isConsensusParticipant(mk(rd, true, config.Default.Chain.ProducerPrivKey, "")))
	require.False(t, isConsensusParticipant(mk(rd, true, "", "")))
	require.False(t, isConsensusParticipant(mk(rd, false, key1, "")))
	require.False(t, isConsensusParticipant(mk(config.StandaloneScheme, true, key1, "")))
	// unusable key configuration must not panic
	require.False(t, isConsensusParticipant(mk(rd, true, "not-a-key", "")))
	require.False(t, isConsensusParticipant(mk(rd, true, key1, "bogus")))
}

func TestLogHostReadinessDoesNotPanic(t *testing.T) {
	require.NotPanics(t, func() { LogHostReadiness(config.Default) })
	cfg := config.Default
	cfg.Consensus.Scheme = config.RollDPoSScheme
	cfg.Chain.ProducerPrivKey = "not-a-key"
	require.NotPanics(t, func() { LogHostReadiness(cfg) })
}

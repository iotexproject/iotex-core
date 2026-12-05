// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package chainservice

import (
	"math"
	"testing"
	"time"

	"github.com/mohae/deepcopy"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// On a chain that never schedules the interval forks, their heights stay at
// MaxUint64. The estimate is then the block height plus the elapsed duration
// divided by the genesis block interval.
func TestEstimateTipHeightUnscheduledForks(t *testing.T) {
	cfg := deepcopy.Copy(config.Default).(config.Config)
	cfg.Genesis.DardanellesBlockHeight = math.MaxUint64
	cfg.Genesis.WakeBlockHeight = math.MaxUint64
	blk, err := block.NewBuilder(block.RunnableActions{}).SetHeight(100).SignAndBuild(identityset.PrivateKey(1))
	require.NoError(t, err)
	interval := cfg.Genesis.BlockInterval
	for _, d := range []time.Duration{0, interval, 10 * interval, 24 * time.Hour} {
		require.Equal(t, blk.Height()+uint64(d/interval), estimateTipHeight(&cfg, &blk, d), d)
	}
}

// A zero or negative block interval projects no blocks forward.
func TestEstimateTipHeightNonPositiveInterval(t *testing.T) {
	blk, err := block.NewBuilder(block.RunnableActions{}).SetHeight(100).SignAndBuild(identityset.PrivateKey(1))
	require.NoError(t, err)
	for i, set := range []func(*config.Config, time.Duration){
		func(c *config.Config, d time.Duration) { c.Genesis.BlockInterval = d },
		func(c *config.Config, d time.Duration) { c.DardanellesUpgrade.BlockInterval = d },
		func(c *config.Config, d time.Duration) { c.WakeUpgrade.BlockInterval = d },
	} {
		for _, d := range []time.Duration{0, -time.Second} {
			cfg := deepcopy.Copy(config.Default).(config.Config)
			cfg.Genesis.DardanellesBlockHeight = 1000
			cfg.Genesis.WakeBlockHeight = 2000
			set(&cfg, d)
			require.Equal(t, blk.Height(), estimateTipHeight(&cfg, &blk, time.Hour), "interval %d = %v", i, d)
		}
	}
}

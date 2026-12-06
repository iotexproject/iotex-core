// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package genesis

import (
	"encoding/hex"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/pkg/unit"
)

func TestDefaultConfig(t *testing.T) {
	// construct a config without overriding
	cfg, err := New("")
	require.NoError(t, err)
	// Validate blockchain
	assert.Equal(t, Default.BlockGasLimit, cfg.BlockGasLimit)
	assert.Equal(t, Default.ActionGasLimit, cfg.ActionGasLimit)
	assert.Equal(t, Default.NumSubEpochs, cfg.NumSubEpochs)
	assert.Equal(t, Default.NumDelegates, cfg.NumDelegates)
	// Validate rewarding protocol)
	assert.Equal(t, Default.BlockReward(), cfg.BlockReward())
	assert.Equal(t, Default.EpochReward(), cfg.EpochReward())
	assert.Equal(t, Default.FoundationBonus(), cfg.FoundationBonus())
}

func TestMainnetZanzibarSchedule(t *testing.T) {
	const activationHeight uint64 = 53533081

	require.Equal(t, activationHeight, Default.ZanzibarBlockHeight)
	require.Equal(t, activationHeight, Default.ZanzibarBetaBlockHeight)
	require.Equal(t, activationHeight, Default.ZanzibarGammaBlockHeight)
	require.Zero(t, (activationHeight-Default.YapBlockHeight)%1440)
}

func TestHash(t *testing.T) {
	require := require.New(t)
	cfg, err := New("")
	require.NoError(err)
	cfg.Timestamp = 1553558500
	cfg.NumSubEpochs = 15
	cfg.TimeBasedRotation = true
	cfg.GravityChainStartHeight = 7614500
	cfg.RegisterContractAddress = "0x95724986563028deb58f15c5fac19fa09304f32d"
	cfg.StakingContractAddress = "0x87c9dbff0016af23f5b1ab9b8e072124ab729193"
	cfg.VoteThreshold = "100000000000000000000"
	cfg.ScoreThreshold = "2000000000000000000000000"
	cfg.SelfStakingThreshold = "1200000000000000000000000"
	cfg.ProductivityThreshold = 85
	hash := cfg.Hash()
	require.Equal("b337983730981c2d50f114eed5da9dd20b83c8c5e130beefdb3001dc858cfe8b", hex.EncodeToString(hash[:]))
}
func TestAccount_InitBalances(t *testing.T) {
	require := require.New(t)
	InitBalanceMap := make(map[string]string, 0)
	InitBalanceMap["io1emxf8zzqckhgjde6dqd97ts0y3q496gm3fdrl6"] = "1"
	InitBalanceMap["io1mflp9m6hcgm2qcghchsdqj3z3eccrnekx9p0ms"] = "2"
	acc := Account{InitBalanceMap: InitBalanceMap}
	adds, balances := acc.InitBalances()
	require.Equal("io1emxf8zzqckhgjde6dqd97ts0y3q496gm3fdrl6", adds[0].String())
	require.Equal("io1mflp9m6hcgm2qcghchsdqj3z3eccrnekx9p0ms", adds[1].String())
	require.Equal(InitBalanceMap["io1emxf8zzqckhgjde6dqd97ts0y3q496gm3fdrl6"], balances[0].Text(10))
	require.Equal(InitBalanceMap["io1mflp9m6hcgm2qcghchsdqj3z3eccrnekx9p0ms"], balances[1].Text(10))
}

func TestTsunamiBlockGasLimit(t *testing.T) {
	r := require.New(t)

	cfg := Default
	for _, v := range []struct {
		height, gasLimit uint64
	}{
		{1, 20000000},
		{cfg.TsunamiBlockHeight - 1, 20000000},
		{cfg.TsunamiBlockHeight, 50000000},
		{cfg.WakeBlockHeight - 1, 50000000},
		{cfg.WakeBlockHeight, 25000000},
		{cfg.ToBeEnabledBlockHeight, 25000000},
	} {
		r.Equal(v.gasLimit, cfg.BlockGasLimitByHeight(v.height))
	}
}

func TestDeployerWhitelist(t *testing.T) {
	r := require.New(t)

	cases := []struct {
		addr   string
		expect bool
	}{
		{"0x3fab184622dc19b6109349b94811493bf2a45362", true},
		{"io18743s33zmsvmvyynfxu5sy2f80e2g5mzk3y5ue", true},
		{"0x3fab184622dc19b6109349b94811493bf2a45361", false},
		{"io18743s33zmsvmvyynfxu5sy2f80e2g5mpcz3zjx", false},
	}
	runTest := func(g *Genesis) {
		var (
			addr address.Address
			err  error
		)
		for _, c := range cases {
			if c.addr[:2] == "0x" {
				addr, err = address.FromHex(c.addr)
				r.NoError(err)
			} else {
				addr, err = address.FromString(c.addr)
				r.NoError(err)
			}
			r.Equal(c.expect, g.IsDeployerWhitelisted(addr))
		}
	}
	t.Run("0x address", func(t *testing.T) {
		runTest(&Default)
	})
	t.Run("io address", func(t *testing.T) {
		g := Default
		g.ReplayDeployerWhitelist = []string{"io18743s33zmsvmvyynfxu5sy2f80e2g5mzk3y5ue"}
		runTest(&g)
	})
}

func TestWakeBlockReward(t *testing.T) {
	r := require.New(t)
	wake := Default.WakeBlockReward()
	r.Equal(0, wake.Cmp(unit.ConvertIotxToRau(4)))
}

func TestGenesisMapEmpty(t *testing.T) {
	r := require.New(t)
	g := defaultConfig()
	// When merging configs, maps are merged instead of overwritten, which is not the behavior we want.
	// Therefore, the default map must be empty.
	r.Empty(g.Account.InitBalanceMap, "InitBalanceMap should be empty")
}

func TestIIP59EraDefaults(t *testing.T) {
	r := require.New(t)
	cfg, err := New("")
	r.NoError(err)
	r.Equal(uint64(24), cfg.Rewarding.EpochsPerRewardEra)
	r.Equal(uint64(256), cfg.Rewarding.VoterBudgetPerBlock)
	r.Equal([]string{
		"io19604a05s2p3mecam2zz7d27hcr6ndyw80wvkmh",
		"io12mgttmfa2ffn9uqvn0yn37f4nz43d248l2ga85",
	}, cfg.Rewarding.HermesRewardVaultAddresses)
}

// TestZanzibarHeightOrdering covers the two ordering rules in the Zanzibar
// family. Both are checked before the Greenland, Xingu and contract-address
// requirements, so a case that trips one of them needs nothing else set up.
func TestZanzibarHeightOrdering(t *testing.T) {
	r := require.New(t)
	withHeights := func(zanzibar, beta, gamma uint64) *Genesis {
		g := TestDefault()
		g.ZanzibarBlockHeight = zanzibar
		g.ZanzibarBetaBlockHeight = beta
		g.ZanzibarGammaBlockHeight = gamma
		return &g
	}

	t.Run("gamma may not precede beta", func(t *testing.T) {
		err := withHeights(100, 200, 150).validate()
		r.ErrorContains(err, "zanzibarGammaHeight 150 must not precede zanzibarBetaHeight 200")
	})

	t.Run("beta may not precede zanzibar", func(t *testing.T) {
		err := withHeights(200, 100, 300).validate()
		r.ErrorContains(err, "zanzibarBetaHeight 100 must not precede zanzibarHeight 200")
	})

	t.Run("equal heights clear both rules", func(t *testing.T) {
		// A chain that has activated none of them carries all three at one
		// height. validate goes on to the requirements this fixture does not
		// meet, so the assertion is that it got past the ordering rules.
		err := withHeights(100, 100, 100).validate()
		r.Error(err)
		r.NotContains(err.Error(), "zanzibarGammaHeight")
		r.NotContains(err.Error(), "zanzibarBetaHeight")
	})

	t.Run("unscheduled zanzibar skips the family", func(t *testing.T) {
		// Nothing below the gate is read, so any value has to be acceptable and
		// a node still has to start.
		g := TestDefault()
		r.EqualValues(uint64(math.MaxUint64), g.ZanzibarBlockHeight)
		r.EqualValues(uint64(math.MaxUint64), g.ZanzibarBetaBlockHeight)
		r.EqualValues(uint64(math.MaxUint64), g.ZanzibarGammaBlockHeight)
		r.NoError(g.validate())
		g.ZanzibarGammaBlockHeight = 1
		r.NoError(g.validate())
	})
}

func TestQConGates(t *testing.T) {
	g := defaultConfig()
	require.Equal(t, uint64(math.MaxUint64), g.QConStageABlockHeight)
	require.Equal(t, uint64(math.MaxUint64), g.QConDualBlockHeight)
	require.Equal(t, uint64(math.MaxUint64), g.QConPureBlockHeight)
	for _, tc := range []struct {
		a, b, c uint64
		valid   bool
	}{
		{math.MaxUint64, math.MaxUint64, math.MaxUint64, true}, {10, 20, 30, true}, {10, 10, 10, true}, {10, 9, 30, false}, {10, 20, 19, false}, {math.MaxUint64, 20, math.MaxUint64, false}, {10, math.MaxUint64, 30, false},
	} {
		g.QConStageABlockHeight, g.QConDualBlockHeight, g.QConPureBlockHeight = tc.a, tc.b, tc.c
		if tc.valid {
			require.NoError(t, g.validate())
		} else {
			require.Error(t, g.validate())
		}
	}
	g.QConStageABlockHeight, g.QConDualBlockHeight, g.QConPureBlockHeight = 10, 20, 30
	for _, tc := range []struct {
		height uint64
		gate   func(uint64) bool
	}{{10, g.IsQConStageA}, {20, g.IsQConDual}, {30, g.IsQConPure}} {
		require.False(t, tc.gate(tc.height-1))
		require.True(t, tc.gate(tc.height))
	}
}

func TestPairingSunsetGate(t *testing.T) {
	g := defaultConfig()
	require.Equal(t, uint64(math.MaxUint64), g.PairingSunsetBlockHeight)
	require.False(t, g.IsPairingSunset(0))
	require.False(t, g.IsPairingSunset(math.MaxUint64-1))

	g.PairingSunsetBlockHeight = 42
	require.False(t, g.IsPairingSunset(41))
	require.True(t, g.IsPairingSunset(42))
	require.True(t, g.IsPairingSunset(100))
}

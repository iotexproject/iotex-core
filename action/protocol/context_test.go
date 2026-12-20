// Copyright (c) 2024 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package protocol

import (
	"context"
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
)

func TestRegistryCtx(t *testing.T) {
	require := require.New(t)
	_, ok := GetRegistry(context.Background())
	require.False(ok)
	require.Panics(func() { MustGetRegistry(context.Background()) }, "Miss registry context")
	reg := &Registry{}
	ctx := WithRegistry(context.Background(), reg)
	require.NotNil(ctx)
	regFromCtx, ok := GetRegistry(ctx)
	require.True(ok)
	require.Equal(reg, regFromCtx)
	require.Equal(reg, MustGetRegistry(ctx))
}

func TestWithBlockchainCtx(t *testing.T) {
	require := require.New(t)
	bcCtx := BlockchainCtx{}
	require.NotNil(WithBlockchainCtx(context.Background(), bcCtx))
}

func TestGetBlockchainCtx(t *testing.T) {
	require := require.New(t)
	bcCtx := BlockchainCtx{
		Tip: TipInfo{
			Height:    1024,
			GasUsed:   21000,
			Hash:      hash.BytesToHash256([]byte{1, 2, 4}),
			Timestamp: time.Now(),
			BaseFee:   big.NewInt(100),
		},
		ChainID:      1,
		EvmNetworkID: 100,
	}
	ctx := WithBlockchainCtx(context.Background(), bcCtx)
	require.NotNil(ctx)
	bcCtx1, ok := GetBlockchainCtx(ctx)
	require.True(ok)
	require.Equal(bcCtx, bcCtx1)
}

func TestMustGetBlockchainCtx(t *testing.T) {
	require := require.New(t)
	bcCtx := BlockchainCtx{}
	ctx := WithBlockchainCtx(context.Background(), bcCtx)
	require.NotNil(ctx)
	// Case I: Normal
	ret := MustGetBlockchainCtx(ctx)
	require.NotNil(ret)
	// Case II: Panic
	require.Panics(func() { MustGetBlockchainCtx(context.Background()) }, "Miss blockchain context")
}

func TestWithBlockCtx(t *testing.T) {
	require := require.New(t)
	addr, err := address.FromString("io1mflp9m6hcgm2qcghchsdqj3z3eccrnekx9p0ms")
	require.NoError(err)
	blkCtx := BlockCtx{
		BlockHeight:    1111,
		BlockTimeStamp: time.Now(),
		GasLimit:       1,
		Producer:       addr,
	}
	require.NotNil(WithBlockCtx(context.Background(), blkCtx))
}

func TestGetBlockCtx(t *testing.T) {
	require := require.New(t)
	addr, err := address.FromString("io1mflp9m6hcgm2qcghchsdqj3z3eccrnekx9p0ms")
	require.NoError(err)
	blkCtx := BlockCtx{
		BlockHeight:    1111,
		BlockTimeStamp: time.Now(),
		GasLimit:       1,
		Producer:       addr,
	}
	ctx := WithBlockCtx(context.Background(), blkCtx)
	require.NotNil(ctx)
	ret, ok := GetBlockCtx(ctx)
	require.True(ok)
	require.Equal(uint64(1111), ret.BlockHeight)
}

func TestMustGetBlockCtx(t *testing.T) {
	require := require.New(t)
	addr, err := address.FromString("io1mflp9m6hcgm2qcghchsdqj3z3eccrnekx9p0ms")
	require.NoError(err)
	blkCtx := BlockCtx{
		BlockHeight:    1111,
		BlockTimeStamp: time.Now(),
		GasLimit:       1,
		Producer:       addr,
	}
	ctx := WithBlockCtx(context.Background(), blkCtx)
	require.NotNil(ctx)
	// Case I: Normal
	ret := MustGetBlockCtx(ctx)
	require.Equal(uint64(1111), ret.BlockHeight)
	// Case II: Panic
	require.Panics(func() { MustGetBlockCtx(context.Background()) }, "Miss block context")
}

func TestWithActionCtx(t *testing.T) {
	require := require.New(t)
	addr, err := address.FromString("io1mflp9m6hcgm2qcghchsdqj3z3eccrnekx9p0ms")
	require.NoError(err)
	actionCtx := ActionCtx{
		Caller:       addr,
		ActionHash:   hash.ZeroHash256,
		GasPrice:     nil,
		IntrinsicGas: 0,
		Nonce:        0,
	}
	require.NotNil(WithActionCtx(context.Background(), actionCtx))
}

func TestGetActionCtx(t *testing.T) {
	require := require.New(t)
	addr, err := address.FromString("io1mflp9m6hcgm2qcghchsdqj3z3eccrnekx9p0ms")
	require.NoError(err)
	actionCtx := ActionCtx{
		Caller:       addr,
		ActionHash:   hash.ZeroHash256,
		GasPrice:     nil,
		IntrinsicGas: 0,
		Nonce:        0,
	}
	ctx := WithActionCtx(context.Background(), actionCtx)
	require.NotNil(ctx)
	ret, ok := GetActionCtx(ctx)
	require.True(ok)
	require.Equal(hash.ZeroHash256, ret.ActionHash)
}

func TestMustGetActionCtx(t *testing.T) {
	require := require.New(t)
	addr, err := address.FromString("io1mflp9m6hcgm2qcghchsdqj3z3eccrnekx9p0ms")
	require.NoError(err)
	actionCtx := ActionCtx{
		Caller:       addr,
		ActionHash:   hash.ZeroHash256,
		GasPrice:     nil,
		IntrinsicGas: 0,
		Nonce:        0,
	}
	ctx := WithActionCtx(context.Background(), actionCtx)
	require.NotNil(ctx)
	// Case I: Normal
	ret := MustGetActionCtx(ctx)
	require.Equal(hash.ZeroHash256, ret.ActionHash)
	// Case II: Panic
	require.Panics(func() { MustGetActionCtx(context.Background()) }, "Miss action context")
}

func TestWithVMConfigCtx(t *testing.T) {
	require := require.New(t)
	require.NotNil(WithVMConfigCtx(context.Background(), vm.Config{}))
}

func TestGetVMConfigCtx(t *testing.T) {
	require := require.New(t)
	ctx := WithVMConfigCtx(context.Background(), vm.Config{NoBaseFee: true})
	require.NotNil(ctx)
	ret, ok := GetVMConfigCtx(ctx)
	require.True(ok)
	require.True(ret.NoBaseFee)
}

func TestIsEraBoundary(t *testing.T) {
	require := require.New(t)

	for _, c := range []struct {
		name         string
		epochNum     uint64
		epochsPerEra uint64
		want         bool
	}{
		{"epoch zero never boundary", 0, 24, false},
		{"epoch zero with disabled cadence", 0, 0, false},
		{"epochsPerEra zero disables boundaries", 100, 0, false},
		{"first live boundary at epoch = epochsPerEra", 24, 24, true},
		{"exact multiple", 48, 24, true},
		{"one before boundary", 23, 24, false},
		{"one after boundary", 25, 24, false},
		{"epochsPerEra of 1 makes every non-zero epoch a boundary", 1, 1, true},
		{"epochsPerEra of 1 also holds for arbitrary epochs", 12345, 1, true},
		{"large multiple", 24 * 30, 24, true},
		{"large non-multiple", 24*30 + 1, 24, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(c.want, IsEraBoundary(c.epochNum, c.epochsPerEra))
		})
	}
}

func TestEnablePQVerifierPrecompileFeatureCtx(t *testing.T) {
	g := genesis.TestDefault()
	// not scheduled: never active
	for _, height := range []uint64{0, 1, g.YapBlockHeight, math.MaxUint64 - 1} {
		ctx := WithFeatureCtx(WithBlockCtx(genesis.WithGenesisContext(context.Background(), g), BlockCtx{BlockHeight: height}))
		require.False(t, MustGetFeatureCtx(ctx).EnablePQVerifierPrecompile, height)
		require.False(t, MustGetFeatureCtx(ctx).EnablePQKeyRegistry, height)
	}
	const fork = 6
	g.ToBeEnabledBlockHeight = fork
	for _, height := range []uint64{1, fork - 1, fork, fork + 1} {
		ctx := WithFeatureCtx(WithBlockCtx(genesis.WithGenesisContext(context.Background(), g), BlockCtx{BlockHeight: height}))
		require.Equal(t, height >= fork, MustGetFeatureCtx(ctx).EnablePQVerifierPrecompile, height)
		require.Equal(t, height >= fork, MustGetFeatureCtx(ctx).EnablePQKeyRegistry, height)
	}
}

func TestDisablePairingPrecompilesFeatureCtx(t *testing.T) {
	g := genesis.TestDefault()
	g.ToBeEnabledBlockHeight = 6
	for _, height := range []uint64{1, 5, 6, 7} {
		f := MustGetFeatureCtx(WithFeatureCtx(WithBlockCtx(genesis.WithGenesisContext(context.Background(), g), BlockCtx{BlockHeight: height})))
		require.Equal(t, height >= 6, f.DisablePairingPrecompiles, height)
		require.Equal(t, g.IsToBeEnabled(height), f.DisablePairingPrecompiles, height)
	}
	// unscheduled, the precompiles stay enabled
	g = genesis.TestDefault()
	f := MustGetFeatureCtx(WithFeatureCtx(WithBlockCtx(genesis.WithGenesisContext(context.Background(), g), BlockCtx{BlockHeight: g.YapBlockHeight})))
	require.False(t, f.DisablePairingPrecompiles)
}

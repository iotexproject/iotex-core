// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package protocol

import (
	"context"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestQConFeatureGates(t *testing.T) {
	g := genesis.Default
	g.VanuatuBlockHeight = 1
	g.QConStageABlockHeight = 10
	g.QConDualBlockHeight = 20
	g.QConPureBlockHeight = 30
	for _, tc := range []struct {
		height  uint64
		a, b, c bool
	}{{9, false, false, false}, {10, true, false, false}, {19, true, false, false}, {20, true, true, false}, {29, true, true, false}, {30, true, true, true}} {
		ctx := genesis.WithGenesisContext(context.Background(), g)
		ctx = WithBlockCtx(ctx, BlockCtx{BlockHeight: tc.height})
		f := MustGetFeatureCtx(WithFeatureCtx(ctx))
		require.Equal(t, tc.a, f.EnableQConStageA)
		require.Equal(t, tc.b, f.EnableQConDual)
		require.Equal(t, tc.c, f.EnableQConPure)
		require.Equal(t, tc.a, f.DisableBlobAndKZG)
		require.Equal(t, !tc.a, f.EnableBlobTransaction)
	}
	require.NotZero(t, CalcExcessBlobGasForHeight(g.Blockchain, 9, 1_000_000, 393_216))
	require.Zero(t, CalcExcessBlobGasForHeight(g.Blockchain, 10, 1_000_000, 393_216))
	g.QConStageABlockHeight = 30
	g.QConDualBlockHeight = 20
	g.QConPureBlockHeight = 10
	ctx := genesis.WithGenesisContext(context.Background(), g)
	ctx = WithBlockCtx(ctx, BlockCtx{BlockHeight: 20})
	f := MustGetFeatureCtx(WithFeatureCtx(ctx))
	require.False(t, f.EnableQConStageA)
	require.False(t, f.EnableQConDual)
	require.False(t, f.EnableQConPure)
}

func TestBunkerNetAndPairingSunsetFeatureGates(t *testing.T) {
	t.Run("BunkerNet disables blobs, KZG, and pairings", func(t *testing.T) {
		g := genesis.TestDefault()
		g.VanuatuBlockHeight = 1
		g.BunkerNetBlockHeight = 10
		for _, tc := range []struct {
			height   uint64
			disabled bool
		}{
			{9, false},
			{10, true},
			{11, true},
		} {
			ctx := genesis.WithGenesisContext(context.Background(), g)
			ctx = WithBlockCtx(ctx, BlockCtx{BlockHeight: tc.height})
			f := MustGetFeatureCtx(WithFeatureCtx(ctx))
			require.Equal(t, tc.disabled, f.EnableBunkerNet)
			require.Equal(t, tc.disabled, f.DisableBlobAndKZG)
			require.Equal(t, !tc.disabled, f.EnableBlobTransaction)
			require.Equal(t, tc.disabled, f.DisablePairingPrecompiles)
		}
	})

	t.Run("PairingSunset disables pairings independently", func(t *testing.T) {
		g := genesis.TestDefault()
		g.VanuatuBlockHeight = 1
		g.PairingSunsetBlockHeight = 15
		for _, tc := range []struct {
			height   uint64
			disabled bool
		}{
			{14, false},
			{15, true},
			{16, true},
		} {
			ctx := genesis.WithGenesisContext(context.Background(), g)
			ctx = WithBlockCtx(ctx, BlockCtx{BlockHeight: tc.height})
			f := MustGetFeatureCtx(WithFeatureCtx(ctx))
			require.False(t, f.EnableBunkerNet)
			require.False(t, f.DisableBlobAndKZG)
			require.True(t, f.EnableBlobTransaction)
			require.Equal(t, tc.disabled, f.DisablePairingPrecompiles)
		}
	})
}

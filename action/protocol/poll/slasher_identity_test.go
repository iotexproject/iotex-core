// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package poll

import (
	"context"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/action/protocol/vote"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestCalculateUnproductiveDelegatesEmptyIdentityFallback(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	g.NumDelegates = 4
	g.NumCandidateDelegates = 4
	g.NumSubEpochs = 2
	g.DardanellesNumSubEpochs = 2
	g.WakeNumSubEpochs = 2
	g.ProductivityThreshold = 85
	g.YapBlockHeight = 1
	g.YapBetaBlockHeight = 1
	g.GreenlandBlockHeight = 1000
	g.QConStageABlockHeight = 8

	addr0 := identityset.Address(0).String()
	addr1 := identityset.Address(1).String()
	addr2 := identityset.Address(2).String()
	addr3 := identityset.Address(3).String()

	// Delegates from genesis have empty Identity when YapHeight == 1 > 0, while
	// YapBetaHeight == 1 makes CandidateWithoutIdentity(8) return false.
	delegates := state.CandidateList{
		{Address: addr0, Votes: big.NewInt(10)},
		{Address: addr1, Votes: big.NewInt(10)},
		{Address: addr2, Votes: big.NewInt(10)},
		{Address: addr3, Votes: big.NewInt(10)},
	}

	sh, err := NewSlasher(
		func(start, end uint64) (map[string]uint64, error) {
			return map[string]uint64{
				addr0: 2,
				addr1: 3, // +1 as current producer = 4 total
				addr2: 1, // expected 2 -> missed 1
				addr3: 0, // expected 2 -> missed 2
			}, nil
		},
		func(protocol.StateReader, uint64, bool, bool) ([]*state.Candidate, uint64, error) {
			return delegates, 0, nil
		},
		func(protocol.StateReader, bool) (*vote.ProbationList, uint64, error) {
			return &vote.ProbationList{IntensityRate: 90, ProbationInfo: map[string]uint32{}}, 0, nil
		},
		nil,
		nil,
		4, 4, 85, 1, 10, 90,
	)
	r.NoError(err)

	reg := protocol.NewRegistry()
	rp := rolldpos.NewProtocol(4, 4, 2)
	r.NoError(rp.Register(reg))

	ctx := genesis.WithGenesisContext(context.Background(), g)
	ctx = protocol.WithRegistry(ctx, reg)
	ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{
		Tip: protocol.TipInfo{Height: 7},
	})
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
		BlockHeight: 8,
		Producer:    identityset.Address(1),
	})
	ctx = protocol.WithFeatureCtx(ctx)
	ctx = protocol.WithFeatureWithHeightCtx(ctx)

	// Pre-QConStageA retains historical empty-identity mapping.
	gPre := g
	gPre.QConStageABlockHeight = 9
	ctxPre := genesis.WithGenesisContext(context.Background(), gPre)
	ctxPre = protocol.WithRegistry(ctxPre, reg)
	ctxPre = protocol.WithBlockchainCtx(ctxPre, protocol.BlockchainCtx{Tip: protocol.TipInfo{Height: 7}})
	ctxPre = protocol.WithBlockCtx(ctxPre, protocol.BlockCtx{BlockHeight: 8, Producer: identityset.Address(1)})
	ctxPre = protocol.WithFeatureCtx(ctxPre)
	ctxPre = protocol.WithFeatureWithHeightCtx(ctxPre)
	uqdPre, err := sh.calculateUnproductiveDelegates(ctxPre, emptyStateManager{})
	r.NoError(err)
	r.Len(uqdPre, 1)
	collidedMissed, hasEmptyPre := uqdPre[""]
	r.True(hasEmptyPre)
	r.Contains([]uint64{1, 2}, collidedMissed)

	// Post-QConStageA falls back to operator address and resolves ProbationInfo cleanly.
	for iter := 0; iter < 50; iter++ {
		uqd, err := sh.calculateUnproductiveDelegates(ctx, emptyStateManager{})
		r.NoError(err)
		r.Equal(map[string]uint64{
			addr2: 1,
			addr3: 2,
		}, uqd)
		_, hasEmpty := uqd[""]
		r.False(hasEmpty)
	}

	// filterCandidates pre-QConStageA keeps legacy lookup (`""` key when Identity is empty),
	// whereas post-QConStageA resolves ProbationInfo keyed by operator address.
	filteredPre, err := filterCandidates(delegates, &vote.ProbationList{
		IntensityRate: 50,
		ProbationInfo: map[string]uint32{addr3: 1},
	}, 9, false, false)
	r.NoError(err)
	for _, c := range filteredPre {
		r.Equal(big.NewInt(10), c.Votes)
	}

	filtered, err := filterCandidates(delegates, &vote.ProbationList{
		IntensityRate: 50,
		ProbationInfo: map[string]uint32{addr3: 1},
	}, 9, false, true)
	r.NoError(err)
	byAddr := make(map[string]*big.Int, len(filtered))
	for _, c := range filtered {
		byAddr[c.Address] = c.Votes
	}
	r.Equal(big.NewInt(10), byAddr[addr0])
	r.Equal(big.NewInt(5), byAddr[addr3])
}

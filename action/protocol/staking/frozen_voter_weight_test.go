// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"math/big"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/contractstaking"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

type weightCountingReader struct {
	protocol.StateReader
	reads   int
	readErr error
}

func (r *weightCountingReader) State(v interface{}, opts ...protocol.StateOption) (uint64, error) {
	r.reads++
	if r.readErr != nil {
		return 0, r.readErr
	}
	return r.StateReader.State(v, opts...)
}

func TestFrozenVoterWeightsByCandidateParity(t *testing.T) {
	ctx := forkGateCtx(eraTestFreezeHeight, true)
	sm := eraTestSM(t)
	csm := eraTestCSM(ctx, sm)
	cs := contractstaking.NewContractStakingStateManager(sm)
	voter := identityset.Address(2)
	contract := identityset.Address(20)
	p := &Protocol{
		config: Configuration{VoteWeightCalConsts: genesis.TestDefault().Staking.VoteWeightCalConsts},
		blocksToDurationFn: func(start, end, height uint64) time.Duration {
			require.Equal(t, eraTestFreezeHeight, height)
			return time.Duration(end-start) * time.Second
		},
	}
	for i, candidate := range []int{1, 3, 1, 4, 3} {
		b := NewVoteBucket(identityset.Address(candidate), voter, big.NewInt(int64(100+i)), 91, time.Unix(1, 0), i%2 == 0)
		if i == 4 {
			b.UnstakeStartTime = time.Unix(2, 0)
		}
		_, err := csm.putBucketAndIndex(b)
		require.NoError(t, err)
	}
	for i, candidate := range []int{1, 3, 1, 4, 3, 3} {
		b := eraTestContractBucket(2, candidate, int64(200+i))
		b.UnstakedAt = MaxDurationNumber
		b.UnlockedAt = MaxDurationNumber
		b.IsTimestampBased = i%2 == 0
		b.Muted = i == 4
		if i == 5 {
			b.UnstakedAt = 2
		}
		require.NoError(t, cs.UpsertBucket(ctx, contract, uint64(i+1), b))
	}
	require.NoError(t, cs.UpdateNumOfBuckets(contract, 6))
	require.NoError(t, BeginEraCOWWindow(ctx, sm, eraTestFreezeHeight))
	window, err := LoadEraCOWWindow(sm)
	require.NoError(t, err)

	// Frozen values remain available after live buckets change.
	updated := NewVoteBucket(identityset.Address(4), voter, big.NewInt(999), 1, time.Unix(3, 0), false)
	updated.Index = 0
	require.NoError(t, csm.updateBucket(0, updated, legacyAuth))
	require.NoError(t, cs.DeleteBucket(ctx, contract, 1))
	require.NoError(t, cs.UpsertBucket(ctx, contract, 7, eraTestContractBucket(2, 1, 999)))
	require.NoError(t, cs.UpdateNumOfBuckets(contract, 7))

	candidates := []int{1, 3, 5}
	for _, selfIndex := range []uint64{0, 2, NoSelfStakeBucketIndex} {
		requested := map[string]uint64{}
		for _, candidate := range candidates {
			requested[string(identityset.Address(candidate).Bytes())] = selfIndex
		}
		reader := &weightCountingReader{StateReader: sm}
		got, err := FrozenVoterWeightsByCandidate(reader, window, p, requested, voter, eraTestFreezeHeight)
		require.NoError(t, err)
		require.Positive(t, got[string(identityset.Address(1).Bytes())].Sign())
		batchReads := reader.reads
		for _, candidate := range candidates {
			reader.reads = 0
			addr := identityset.Address(candidate)
			want, err := FrozenVoterWeight(reader, window, p, addr, voter, selfIndex, eraTestFreezeHeight)
			require.NoError(t, err)
			weight := got[string(addr.Bytes())]
			if weight == nil {
				weight = new(big.Int)
			}
			require.Equal(t, want, weight)
			require.Equal(t, reader.reads, batchReads)
		}
		require.NotContains(t, got, string(identityset.Address(4).Bytes()))
	}
	readErr := errors.New("state read failed")
	_, err = FrozenVoterWeightsByCandidate(&weightCountingReader{StateReader: sm, readErr: readErr}, window, p,
		map[string]uint64{string(identityset.Address(1).Bytes()): 0}, voter, eraTestFreezeHeight)
	require.ErrorIs(t, err, readErr)
}

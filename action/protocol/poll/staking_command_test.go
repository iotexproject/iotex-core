// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package poll

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
)

type commandStateReader struct {
	protocol.StateReader
}

func (commandStateReader) Height() (uint64, error) { return 1, nil }

type commandPoll struct {
	Protocol
	result       map[string]uint64
	readStateErr error
}

func (p commandPoll) CalculateUnproductiveDelegates(context.Context, protocol.StateReader) (map[string]uint64, error) {
	return p.result, nil
}

func (p commandPoll) ReadState(context.Context, protocol.StateReader, []byte, ...[]byte) ([]byte, uint64, error) {
	if p.readStateErr != nil {
		return nil, 0, p.readStateErr
	}
	return []byte("ok"), 1, nil
}

func TestStakingCommandReadStatePropagatesV2ErrorInNativeMode(t *testing.T) {
	expectedErr := errors.New("v2 readstate failed")
	sc := &stakingCommand{
		stakingV1: nil,
		stakingV2: commandPoll{readStateErr: expectedErr},
	}
	g := genesis.TestDefault()
	ctx := protocol.WithFeatureWithHeightCtx(genesis.WithGenesisContext(context.Background(), g))

	_, _, err := sc.ReadState(ctx, commandStateReader{}, []byte("CandidatesByEpoch"))
	require.ErrorIs(t, err, expectedErr)
}

func TestStakingCommandUnproductiveDelegates(t *testing.T) {
	for _, fix := range []bool{false, true} {
		for _, withV1 := range []bool{false, true} {
			v1 := commandPoll{result: map[string]uint64{"v1": 1}}
			v2 := commandPoll{result: map[string]uint64{"v2": 2}}
			sc := &stakingCommand{stakingV2: v2}
			if withV1 {
				sc.stakingV1 = v1
			}
			g := genesis.TestDefault()
			g.FairbankBlockHeight = 0
			g.OkhotskBlockHeight = 2
			height := uint64(1)
			if fix {
				height = 2
			}
			ctx := protocol.WithBlockCtx(genesis.WithGenesisContext(context.Background(), g), protocol.BlockCtx{BlockHeight: height})
			ctx = protocol.WithFeatureCtx(protocol.WithFeatureWithHeightCtx(ctx))
			got, err := sc.CalculateUnproductiveDelegates(ctx, commandStateReader{})
			require.NoError(t, err)
			want := v2.result
			if withV1 && !fix {
				want = v1.result
			}
			require.Equal(t, want, got)
		}
	}
}

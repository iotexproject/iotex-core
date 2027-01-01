// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package poll

import (
	"context"
	"math/big"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/action/protocol/vote"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

func TestSlasherReadStateEpochMismatchOnIndexerMiss(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)

	indexer, err := NewCandidateIndexer(db.NewMemKVStore())
	r.NoError(err)

	rp := rolldpos.NewProtocol(2, 2, 2) // 8 blocks per epoch: epoch 1 -> 1..8, epoch 2 -> 9..16
	reg := protocol.NewRegistry()
	r.NoError(rp.Register(reg))

	g := genesis.TestDefault()
	g.EasterBlockHeight = 1
	ctx := genesis.WithGenesisContext(context.Background(), g)
	ctx = protocol.WithRegistry(ctx, reg)
	ctx = protocol.WithFeatureWithHeightCtx(ctx)

	// State reader sits at height 9 (epoch 3 for 2 delegates * 2 sub-epochs = 4 blocks/epoch).
	sr := mock_chainmanager.NewMockStateReader(ctrl)
	sr.EXPECT().Height().Return(uint64(9), nil).AnyTimes()
	r.EqualValues(3, rp.GetEpochNum(9))

	candList := []*state.Candidate{
		{Address: identityset.Address(1).String(), Votes: big.NewInt(100), Identity: identityset.Address(1).String()},
	}
	sh, err := NewSlasher(
		nil,
		func(protocol.StateReader, uint64, bool, bool) ([]*state.Candidate, uint64, error) {
			return candList, 9, nil
		},
		func(protocol.StateReader, bool) (*vote.ProbationList, uint64, error) {
			return vote.NewProbationList(90), 9, nil
		},
		nil,
		indexer,
		2, 2, 50, 1, 1, 90,
	)
	r.NoError(err)

	// Asking for epoch 5 (not in indexer, and != sr epoch 2) must error instead of returning epoch 2's state.
	for _, method := range []string{
		"CandidatesByEpoch",
		"BlockProducersByEpoch",
		"ActiveBlockProducersByEpoch",
		"ProbationListByEpoch",
	} {
		_, _, err := sh.ReadState(ctx, sr, indexer, []byte(method), []byte("5"))
		r.Error(err, "method=%s", method)
		r.True(errors.Is(err, ErrIndexerNotExist), "method=%s err=%v", method, err)
	}

	// Asking for epoch 3 (matches sr epoch 3) falls back to sr cleanly when indexer misses.
	for _, method := range []string{
		"CandidatesByEpoch",
		"BlockProducersByEpoch",
		"ActiveBlockProducersByEpoch",
	} {
		data, h, err := sh.ReadState(ctx, sr, indexer, []byte(method), []byte("3"))
		r.NoError(err, "method=%s", method)
		r.EqualValues(9, h, "method=%s", method)
		r.NotEmpty(data, "method=%s", method)
	}
}

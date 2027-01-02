// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package gasstation

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockchain"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockdao"
)

func TestSuggestGasPriceIgnoresMultipleSystemActions(t *testing.T) {
	r := require.New(t)

	makeSysAct := func(nonce uint64, rewardType int) *action.SealedEnvelope {
		grant := action.NewGrantReward(rewardType, nonce)
		elp := (&action.EnvelopeBuilder{}).SetNonce(nonce).SetAction(grant).Build()
		selp, err := action.Sign(elp, identityset.PrivateKey(0))
		r.NoError(err)
		r.True(action.IsSystemAction(selp))
		return selp
	}

	makeUserAct := func(nonce uint64, price uint64) *action.SealedEnvelope {
		selp, err := action.SignedTransfer(
			identityset.Address(1).String(),
			identityset.PrivateKey(1),
			nonce,
			big.NewInt(0),
			nil,
			20000,
			new(big.Int).SetUint64(price),
		)
		r.NoError(err)
		r.False(action.IsSystemAction(selp))
		return selp
	}

	t.Run("epoch-end block with two system actions does not inject zero sample", func(t *testing.T) {
		r := require.New(t)
		ctrl := gomock.NewController(t)
		bc := mock_blockchain.NewMockBlockchain(ctrl)
		dao := mock_blockdao.NewMockBlockDAO(ctrl)
		g := genesis.TestDefault()

		// Block 1: user tx with 5 Qev (gasConsumed between maxGas/5 and maxGas/2 -> no adjustment)
		// Block 2: epoch-end block with 2 system actions and 0 user actions
		blocks := map[uint64]*block.Block{
			1: {
				Body:     block.Body{Actions: []*action.SealedEnvelope{makeUserAct(1, uint64(unit.Qev)*5)}},
				Receipts: []*action.Receipt{{GasConsumed: 10000000}},
			},
			2: {
				Body:     block.Body{Actions: []*action.SealedEnvelope{makeSysAct(1, action.BlockReward), makeSysAct(2, action.EpochReward)}},
				Receipts: []*action.Receipt{{GasConsumed: 0}, {GasConsumed: 0}},
			},
		}

		cfg := DefaultConfig
		cfg.Percentile = 0 // pick the minimum sample — any injected 0 would immediately show up
		cfg.DefaultGas = uint64(unit.Qev)

		bc.EXPECT().TipHeight().Return(uint64(2)).Times(1)
		bc.EXPECT().Genesis().Return(g).Times(1)
		dao.EXPECT().GetBlockByHeight(gomock.Any()).DoAndReturn(func(h uint64) (*block.Block, error) {
			return blocks[h], nil
		}).AnyTimes()

		gp, err := NewGasStation(bc, dao, cfg).SuggestGasPrice()
		r.NoError(err)
		// 5 Qev (NOT DefaultGas from an injected 0 sample).
		r.Equal(uint64(unit.Qev)*5, gp)
	})

	t.Run("system action at index 0 does not poison block with user action at index 1", func(t *testing.T) {
		r := require.New(t)
		ctrl := gomock.NewController(t)
		bc := mock_blockchain.NewMockBlockchain(ctrl)
		dao := mock_blockdao.NewMockBlockDAO(ctrl)
		g := genesis.TestDefault()

		blk := &block.Block{
			Body: block.Body{
				Actions: []*action.SealedEnvelope{
					makeSysAct(1, action.BlockReward),
					makeUserAct(1, uint64(unit.Qev)*4),
				},
			},
			Receipts: []*action.Receipt{{GasConsumed: 0}, {GasConsumed: 10000000}},
		}

		cfg := DefaultConfig
		cfg.Percentile = 60
		cfg.DefaultGas = uint64(unit.Qev)

		bc.EXPECT().TipHeight().Return(uint64(1)).Times(1)
		bc.EXPECT().Genesis().Return(g).Times(1)
		dao.EXPECT().GetBlockByHeight(uint64(1)).Return(blk, nil).Times(1)

		gp, err := NewGasStation(bc, dao, cfg).SuggestGasPrice()
		r.NoError(err)
		// 4 Qev (NOT poisoned to 0 by system action at index 0).
		r.Equal(uint64(unit.Qev)*4, gp)
	})

	t.Run("all blocks contain only multiple system actions returns default gas", func(t *testing.T) {
		r := require.New(t)
		ctrl := gomock.NewController(t)
		bc := mock_blockchain.NewMockBlockchain(ctrl)
		dao := mock_blockdao.NewMockBlockDAO(ctrl)
		g := genesis.TestDefault()

		blk := &block.Block{
			Body: block.Body{
				Actions: []*action.SealedEnvelope{
					makeSysAct(1, action.BlockReward),
					makeSysAct(2, action.EpochReward),
				},
			},
		}

		cfg := DefaultConfig
		cfg.DefaultGas = uint64(unit.Qev) * 2

		bc.EXPECT().TipHeight().Return(uint64(1)).Times(1)
		bc.EXPECT().Genesis().Return(g).Times(1)
		dao.EXPECT().GetBlockByHeight(uint64(1)).Return(blk, nil).Times(1)

		gp, err := NewGasStation(bc, dao, cfg).SuggestGasPrice()
		r.NoError(err)
		r.Equal(cfg.DefaultGas, gp)
	})
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"context"
	"fmt"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

func newAdmissionTestPool(t *testing.T, g genesis.Genesis, height uint64, cfg Config) *actPool {
	t.Helper()
	sf := mock_chainmanager.NewMockStateReader(gomock.NewController(t))
	sf.EXPECT().Height().Return(height, nil).AnyTimes()
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(
		func(account interface{}, _ ...protocol.StateOption) (uint64, error) {
			require.NoError(t, account.(*state.Account).AddBalance(big.NewInt(maxBalance)))
			return 0, nil
		}).AnyTimes()
	pool, err := NewActPool(g, sf, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Stop(context.Background())) })
	return pool.(*actPool)
}

func TestActPool_BlockGasLimitAdmission(t *testing.T) {
	g := genesis.TestDefault()
	g.TsunamiBlockHeight = 100
	g.WakeBlockHeight = 200
	g.BlockGasLimit = 20000
	g.TsunamiBlockGasLimit = 30000
	g.WakeBlockGasLimit = 40000
	for _, height := range []uint64{99, 100, 199, 200} {
		for _, aboveLimit := range []bool{false, true} {
			t.Run(fmt.Sprintf("height_%d/above_limit_%t", height, aboveLimit), func(t *testing.T) {
				ap := newAdmissionTestPool(t, g, height-1, getActPoolCfg())
				gas := g.BlockGasLimitByHeight(height)
				if aboveLimit {
					gas++
				}
				act, err := action.SignedTransfer(_addr2, _priKey1, 1, big.NewInt(1), nil, gas, big.NewInt(1))
				require.NoError(t, err)
				err = ap.Add(context.Background(), act)
				if aboveLimit {
					require.ErrorIs(t, err, ErrGasTooHigh)
					require.Zero(t, ap.GetSize())
					require.Zero(t, ap.GetGasSize())
					h, hashErr := act.Hash()
					require.NoError(t, hashErr)
					_, err = ap.GetActionByHash(h)
					require.ErrorIs(t, err, action.ErrNotFound)
					return
				}
				require.NoError(t, err)
				require.EqualValues(t, 1, ap.GetSize())
			})
		}
	}
}

func TestActPool_GasCapacityEviction(t *testing.T) {
	for _, fee := range []int64{1, 10} {
		t.Run(fmt.Sprintf("fee_%d", fee), func(t *testing.T) {
			cfg := getActPoolCfg()
			cfg.MaxGasLimitPerPool = 40000
			ap := newAdmissionTestPool(t, genesis.TestDefault(), 1, cfg)
			for nonce := uint64(1); nonce <= 4; nonce++ {
				act, err := action.SignedTransfer(_addr2, _priKey1, nonce, big.NewInt(1), nil, 100000, big.NewInt(5))
				require.NoError(t, err)
				require.NoError(t, ap.Add(context.Background(), act))
			}
			act, err := action.SignedTransfer(_addr1, _priKey2, 1, big.NewInt(1), make([]byte, 200), 100000, big.NewInt(fee))
			require.NoError(t, err)
			gas, err := act.IntrinsicGas()
			require.NoError(t, err)
			require.EqualValues(t, 30000, gas)
			err = ap.Add(context.Background(), act)
			h, hashErr := act.Hash()
			require.NoError(t, hashErr)
			if fee == 1 {
				require.ErrorIs(t, err, action.ErrTxPoolOverflow)
				_, err = ap.GetActionByHash(h)
				require.ErrorIs(t, err, action.ErrNotFound)
				require.EqualValues(t, 4, ap.GetSize())
			} else {
				require.NoError(t, err)
				_, err = ap.GetActionByHash(h)
				require.NoError(t, err)
				require.EqualValues(t, 2, ap.GetSize())
			}
			require.Equal(t, cfg.MaxGasLimitPerPool, ap.GetGasSize())
			var total uint64
			for _, acts := range ap.PendingActionMap() {
				for _, act := range acts {
					gas, err := act.IntrinsicGas()
					require.NoError(t, err)
					total += gas
				}
			}
			require.Equal(t, total, ap.GetGasSize())
		})
	}
}

func TestActPool_ReplacementAtCapacity(t *testing.T) {
	cfg := getActPoolCfg()
	cfg.MaxNumActsPerPool = 2
	ap := newAdmissionTestPool(t, genesis.TestDefault(), 1, cfg)
	for nonce := uint64(1); nonce <= 2; nonce++ {
		act, err := action.SignedTransfer(_addr2, _priKey1, nonce, big.NewInt(1), nil, 100000, big.NewInt(1))
		require.NoError(t, err)
		require.NoError(t, ap.Add(context.Background(), act))
	}
	act, err := action.SignedTransfer(_addr2, _priKey1, 2, big.NewInt(1), nil, 100000, big.NewInt(10))
	require.NoError(t, err)
	require.NoError(t, ap.Add(context.Background(), act))
	require.EqualValues(t, 2, ap.GetSize())
	require.EqualValues(t, 20000, ap.GetGasSize())
}

func TestActPool_EvictedActionNonce(t *testing.T) {
	cfg := getActPoolCfg()
	cfg.MaxNumActsPerPool = 1
	ap := newAdmissionTestPool(t, genesis.TestDefault(), 1, cfg)
	first, err := action.SignedTransfer(_addr2, _priKey1, 1, big.NewInt(1), nil, 100000, big.NewInt(10))
	require.NoError(t, err)
	require.NoError(t, ap.Add(context.Background(), first))
	next, err := action.SignedTransfer(_addr2, _priKey1, 2, big.NewInt(1), nil, 100000, big.NewInt(1))
	require.NoError(t, err)
	require.ErrorIs(t, ap.Add(context.Background(), next), action.ErrTxPoolOverflow)
	require.EqualValues(t, 1, ap.GetSize())
	require.EqualValues(t, 10000, ap.GetGasSize())
	h, err := first.Hash()
	require.NoError(t, err)
	_, err = ap.GetActionByHash(h)
	require.NoError(t, err)
}

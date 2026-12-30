// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"context"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

// TestRound7_P2_7_KeepFrameTxOnRevalidationTimeout verifies that when Reset
// revalidation hits action.ErrFrameTxAdmissionTimeout, context.DeadlineExceeded,
// or context.Canceled, the FrameTx is kept in the pool (marked needsReval)
// rather than evicted.
func TestRound7_P2_7_KeepFrameTxOnRevalidationTimeout(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"ErrFrameTxAdmissionTimeout", errors.Wrap(action.ErrFrameTxAdmissionTimeout, "timed out")},
		{"DeadlineExceeded", context.DeadlineExceeded},
		{"Canceled", context.Canceled},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			ctrl := gomock.NewController(t)
			g := genesis.TestDefault()
			g.AtlanticBlockHeight = 1
			sf := mock_chainmanager.NewMockStateManager(ctrl)

			var (
				accounts sync.Map
				height   atomic.Uint64
			)
			height.Store(10)

			senderEth := common.BigToAddress(big.NewInt(int64(0x77000 + idx)))
			senderIo, err := address.FromBytes(senderEth.Bytes())
			r.NoError(err)

			rich := new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))
			putAcct := func(bal *big.Int) {
				acc, err := state.NewAccount()
				r.NoError(err)
				r.NoError(acc.AddBalance(bal))
				accounts.Store(string(senderIo.Bytes()), acc)
			}
			putAcct(rich)

			sf.EXPECT().Height().DoAndReturn(func() (uint64, error) {
				return height.Load(), nil
			}).AnyTimes()
			sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s any, opts ...protocol.StateOption) (uint64, error) {
				var cfg protocol.StateConfig
				for _, opt := range opts {
					opt(&cfg)
				}
				if raw, ok := accounts.Load(string(cfg.Key)); ok {
					data, err := raw.(*state.Account).Serialize()
					if err != nil {
						return height.Load(), err
					}
					return height.Load(), s.(*state.Account).Deserialize(data)
				}
				return height.Load(), state.ErrStateNotExist
			}).AnyTimes()

			var failWithTimeout atomic.Bool
			eval := round6Evaluator{
				evalFn: func(_ context.Context, selp *action.SealedEnvelope, onSnap func(protocol.StateReader, address.Address, []address.Address, []address.Address, bool, uint64)) (address.Address, *big.Int, error) {
					if failWithTimeout.Load() {
						return nil, nil, tc.err
					}
					if onSnap != nil {
						onSnap(sf, senderIo, []address.Address{senderIo}, nil, false, selp.Gas())
					}
					return senderIo, big.NewInt(1_000_000_000), nil
				},
			}

			cfg := getActPoolCfg()
			cfg.MinGasPriceStr = "0"
			apIface, err := NewActPool(g, sf, cfg, WithPrivateValidator(eval))
			r.NoError(err)
			ap := apIface.(*actPool)
			t.Cleanup(func() { _ = ap.Stop(context.Background()) })

			ftx := types.NewTx(&types.FrameTx{
				ChainID: uint256.NewInt(4689),
				Nonce:   1,
				Sender:  senderEth,
				Fees: types.Fees{
					MaxFee:               uint256.NewInt(1_000_000_000),
					MaxPriorityFeePerGas: uint256.NewInt(1),
				},
				Frames: []types.Frame{
					{
						Mode:      types.ModeVerify,
						Flags:     types.ApproveExecutionAndPayment,
						GasLimits: types.Limits{Execution: 50_000},
						Value:     new(uint256.Int),
					},
				},
			})
			selp, err := action.NewFrameTxSealedEnvelope(1, 4689, ftx)
			r.NoError(err)
			r.NoError(ap.Add(context.Background(), selp))
			selpHash, err := selp.Hash()
			r.NoError(err)

			// Trigger watched-state change so Reset revalidates selp, and return timeout error.
			height.Store(11)
			putAcct(new(big.Int).Sub(rich, big.NewInt(1_000)))
			failWithTimeout.Store(true)
			ap.Reset()

			// FrameTx must remain in pool and be marked needsReval for next block!
			got, err := ap.GetActionByHash(selpHash)
			r.NoError(err, "FrameTx must NOT be evicted when revalidation hits %s", tc.name)
			r.NotNil(got)
			res, ok := ap.framePayerReservationByHash(selpHash)
			r.True(ok)
			r.True(res.needsReval, "timed-out FrameTx must be marked needsReval for retry")

			// On the next block, when revalidation succeeds, needsReval clears and tx stays pooled.
			height.Store(12)
			failWithTimeout.Store(false)
			ap.Reset()
			_, err = ap.GetActionByHash(selpHash)
			r.NoError(err)
			res, ok = ap.framePayerReservationByHash(selpHash)
			r.True(ok)
			r.False(res.needsReval)
		})
	}
}

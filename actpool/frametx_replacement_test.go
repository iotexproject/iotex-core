// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"bytes"
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

func TestFrameTxReplacementAllowed(t *testing.T) {
	r := require.New(t)
	b := func(v int64) *big.Int { return big.NewInt(v) }
	huge := new(big.Int).Lsh(big.NewInt(1), 255)
	hugeBumped := new(big.Int).Div(new(big.Int).Add(new(big.Int).Mul(huge, b(110)), b(99)), b(100)) // ceil(1.1 x)
	for _, tc := range []struct {
		name                     string
		oldFee, oldTip, fee, tip *big.Int
		ok                       bool
	}{
		{"+10% on both", b(1_000_000), b(1_000), b(1_100_000), b(1_100), true},
		{"+10% on fee, tip unchanged", b(1_000_000), b(1_000), b(1_100_000), b(1_000), false},
		{"+10% on tip, fee unchanged", b(1_000_000), b(1_000), b(1_000_000), b(1_100), false},
		{"just under 10%", b(1_000_000), b(1_000), b(1_099_999), b(1_100), false},
		{"+5% on both", b(1_000_000), b(1_000), b(1_050_000), b(1_050), false},
		{"+1 wei", b(1_000_000), b(1_000), b(1_000_001), b(1_001), false},
		{"10% rounds to zero: still must be higher", b(5), b(5), b(5), b(5), false},
		{"10% rounds to zero, raised by one", b(5), b(5), b(6), b(6), true},
		{"zero tip must still be raised", b(1_000), b(0), b(1_100), b(0), false},
		{"zero tip raised", b(1_000), b(0), b(1_100), b(1), true},
		{"nil old counts as zero", nil, nil, b(1), b(1), true},
		{"large values", huge, huge, hugeBumped, hugeBumped, true},
		{"large values, one short", huge, huge, new(big.Int).Sub(hugeBumped, b(1)), hugeBumped, false},
	} {
		r.Equal(tc.ok, FrameTxReplacementAllowed(tc.oldFee, tc.oldTip, tc.fee, tc.tip), tc.name)
	}
	// the inputs are not modified
	old := b(1_000_000)
	FrameTxReplacementAllowed(old, old, b(2_000_000), b(2_000_000))
	r.Equal(int64(1_000_000), old.Int64())
}

func frameTxWithFees(t *testing.T, sender common.Address, nonce uint64, maxFee, tip uint64, data byte) *action.SealedEnvelope {
	t.Helper()
	selp, err := action.NewFrameTxSealedEnvelope(1, 4689, types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   nonce,
		Sender:  sender,
		Fees:    types.Fees{MaxFee: uint256.NewInt(maxFee), MaxPriorityFeePerGas: uint256.NewInt(tip)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, Value: new(uint256.Int), GasLimits: types.Limits{Execution: 50_000}, Data: []byte{data}},
		},
	}))
	require.NoError(t, err)
	return selp
}

// TestFrameTxPoolReplacementBump: in the pool, a FrameTx replaces another
// FrameTx at the same nonce only with both fee fields raised by 10%, at an
// executable and at a gapped nonce alike; other senders' FrameTxs and
// ordinary transfers are not affected.
func TestFrameTxPoolReplacementBump(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	sf := mock_chainmanager.NewMockStateReader(ctrl)
	sf.EXPECT().Height().Return(uint64(10), nil).AnyTimes()
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s interface{}, opts ...protocol.StateOption) (uint64, error) {
		acct, ok := s.(*state.Account)
		if !ok {
			return 0, state.ErrStateNotExist
		}
		cfg := &protocol.StateConfig{}
		for _, opt := range opts {
			opt(cfg)
		}
		for idx := 1; idx <= 4; idx++ {
			if bytes.Equal(cfg.Key, identityset.Address(idx).Bytes()) {
				r.NoError(acct.AddBalance(new(big.Int).Mul(big.NewInt(1_000), big.NewInt(1e18))))
				return 10, nil
			}
		}
		return 0, state.ErrStateNotExist
	}).AnyTimes()
	g := genesis.TestDefault()
	g.AtlanticBlockHeight = 5
	cfg := getActPoolCfg()
	cfg.MinGasPriceStr = "0"
	ap, err := NewActPool(g, sf, cfg)
	r.NoError(err)
	ctx := context.Background()

	sender := identityset.Address(1)
	senderEth := common.BytesToAddress(sender.Bytes())
	nonce, err := ap.GetPendingNonce(sender.String())
	r.NoError(err)
	const fee, tip = uint64(1_000_000_000_000_000), uint64(1_000_000_000)
	localPool := ap.(*actPool)
	for _, n := range []uint64{nonce, nonce + 2} { // executable, gapped
		r.NoError(ap.Add(ctx, frameTxWithFees(t, senderEth, n, fee, tip, 0)))
		for i, c := range []struct{ fee, tip uint64 }{
			{fee, tip},         // same fees
			{fee + 1, tip + 1}, // +1 wei
			{fee * 105 / 100, tip * 105 / 100},
			{fee * 110 / 100, tip}, // fee only
		} {
			replacement := frameTxWithFees(t, senderEth, n, c.fee, c.tip, byte(i+1))
			r.ErrorIs(localPool.CheckFrameTxReplacement(replacement), action.ErrReplaceUnderpriced)
			r.ErrorIs(localPool.CheckFrameTxAcceptable(ctx, replacement, sender, new(big.Int).SetUint64(c.fee)), action.ErrReplaceUnderpriced)
			err := ap.Add(ctx, replacement)
			r.ErrorIs(err, action.ErrReplaceUnderpriced, "nonce %d case %d", n, i)
		}
		repl := frameTxWithFees(t, senderEth, n, fee*110/100, tip*110/100, 9)
		r.NoError(localPool.CheckFrameTxReplacement(repl))
		r.NoError(localPool.CheckFrameTxAcceptable(ctx, repl, sender, new(big.Int).SetUint64(fee*110/100)))
		r.NoError(ap.Add(ctx, repl), "nonce %d: +10%% on both", n)
		h, _ := repl.Hash()
		_, err := ap.GetActionByHash(h)
		r.NoError(err)
	}

	// a first-time sender's single FrameTx is not affected
	other := identityset.Address(3)
	on, err := ap.GetPendingNonce(other.String())
	r.NoError(err)
	r.NoError(ap.Add(ctx, frameTxWithFees(t, common.BytesToAddress(other.Bytes()), on, fee, tip, 0)))

	// ordinary transfers keep their rule: a strictly higher gas price
	// replaces an executable one
	tsfSender := identityset.PrivateKey(4)
	tn, err := ap.GetPendingNonce(identityset.Address(4).String())
	r.NoError(err)
	t1, err := action.SignedTransfer(identityset.Address(2).String(), tsfSender, tn, big.NewInt(1), nil, 100_000, big.NewInt(1_000_000_000_000))
	r.NoError(err)
	r.NoError(ap.Add(ctx, t1))
	t2, err := action.SignedTransfer(identityset.Address(2).String(), tsfSender, tn, big.NewInt(2), nil, 100_000, big.NewInt(1_000_000_000_001))
	r.NoError(err)
	r.NoError(ap.Add(ctx, t2), "transfer replacement with a strictly higher gas price")
}

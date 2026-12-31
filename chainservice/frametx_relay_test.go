// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package chainservice

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
)

func sponsoredFrameTx(t *testing.T, sender, payer common.Address, nonce uint64, maxFee *uint256.Int) *action.SealedEnvelope {
	bob := common.HexToAddress("0x000000000000000000000000000000000000b0b0")
	selp, err := action.NewFrameTxSealedEnvelope(1, 4689, types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689), Nonce: nonce, Sender: sender,
		Fees: types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1_000_000_000_000)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecution, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int)},
			{Mode: types.ModeVerify, Target: &payer, Flags: types.ApprovePayment, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int)},
			{Mode: types.ModeSender, Target: &bob, GasLimits: types.Limits{Execution: 21_000}, Value: new(uint256.Int)},
		},
	}))
	require.NoError(t, err)
	return selp
}

// TestFrameTxRelayOnlyWhatThePoolKeeps: gossip validation of a FrameTx that
// passes its admission check but that this node's pool would not keep
// returns ErrFrameTxNotAcceptedByPool, so it is not relayed: sponsored
// transactions beyond what the payer's balance covers once the pool's
// reservations are counted, beyond the payer's cap of executable
// transactions, and gapped nonces beyond the per-account cap.
// First-time senders' transactions are relayed as before, and nothing is
// added to the pool by the check.
func TestFrameTxRelayOnlyWhatThePoolKeeps(t *testing.T) {
	r := require.New(t)
	n := newFrameNode(t)
	maxFee := new(uint256.Int).Mul(uint256.NewInt(6_000_000), uint256.NewInt(1_000_000_000_000))
	payer := n.deployApprovers(1, types.ApprovePayment, new(big.Int).Add(maxFee.ToBig(), big.NewInt(1)))[0]
	senders := n.deployApprovers(20, types.ApproveExecution, big.NewInt(0))
	richPayer := n.deployApprovers(1, types.ApprovePayment, new(big.Int).Mul(big.NewInt(1_000), big.NewInt(1e18)))[0]
	richSponsored := n.deployApprovers(18, types.ApproveExecution, big.NewInt(0))
	honest := n.deploySenders(6)
	n.mintAfter(2500 * time.Millisecond)
	ctx := context.Background()
	size := n.cs.ActionPool().GetSize()

	honestTx := func(i int) {
		tx := expiryFrameTx(t, honest[i], n.nonce(honest[i]), n.tipTime().Add(time.Hour))
		r.NoError(n.cs.ValidateFrameTxBroadcast(tx), "first-time sender relayed")
		r.NoError(n.cs.ActionPool().Add(ctx, tx))
	}
	honestTx(0)

	// the payer covers one transaction
	first := sponsoredFrameTx(t, senders[0], payer, n.nonce(senders[0]), maxFee)
	r.NoError(n.cs.ValidateFrameTxBroadcast(first))
	r.NoError(n.cs.ActionPool().Add(ctx, first))
	honestTx(1)
	size = n.cs.ActionPool().GetSize()
	for _, s := range senders[1:] {
		tx := sponsoredFrameTx(t, s, payer, n.nonce(s), maxFee)
		err := n.cs.ValidateFrameTxBroadcast(tx)
		r.ErrorIs(err, ErrFrameTxNotAcceptedByPool)
		r.ErrorIs(n.cs.ActionPool().Add(ctx, tx), action.ErrInsufficientFunds, "the pool turns it away too")
	}
	r.Equal(size, n.cs.ActionPool().GetSize(), "the check adds nothing")
	honestTx(2)

	// a payer with plenty of balance still has a cap of executable
	// transactions in the pool
	for i, s := range richSponsored {
		tx := sponsoredFrameTx(t, s, richPayer, n.nonce(s), maxFee)
		err := n.cs.ValidateFrameTxBroadcast(tx)
		if i < 16 {
			r.NoError(err, "within the payer cap")
			r.NoError(n.cs.ActionPool().Add(ctx, tx))
		} else {
			r.ErrorIs(err, ErrFrameTxNotAcceptedByPool)
		}
	}
	honestTx(3)

	// gapped nonces beyond the per-account cap of the pool
	g := honest[5]
	base := n.nonce(g)
	for i, gap := range []uint64{2, 3, 4} {
		tx := expiryFrameTx(t, g, base+gap, n.tipTime().Add(time.Hour))
		err := n.cs.ValidateFrameTxBroadcast(tx)
		if i < 2 {
			r.NoError(err, "within the gapped cap")
			r.NoError(n.cs.ActionPool().Add(ctx, tx))
		} else {
			r.ErrorIs(err, ErrFrameTxNotAcceptedByPool)
		}
	}
	honestTx(4)
}

func TestFrameTxRelayReusesPrefixAfterSameParentPoolRefusal(t *testing.T) {
	n := newFrameNode(t)
	maxFee := new(uint256.Int).Mul(uint256.NewInt(6_000_000), uint256.NewInt(1_000_000_000_000))
	payer := n.deployApprovers(1, types.ApprovePayment, new(big.Int).Add(maxFee.ToBig(), big.NewInt(1)))[0]
	senders := n.deployApprovers(2, types.ApproveExecution, big.NewInt(0))
	first := sponsoredFrameTx(t, senders[0], payer, n.nonce(senders[0]), maxFee)
	n.r.NoError(n.cs.ActionPool().Add(context.Background(), first))
	next := sponsoredFrameTx(t, senders[1], payer, n.nonce(senders[1]), maxFee)
	gas, err := n.cs.ValidateFrameTxBroadcastWithGas(next)
	n.r.ErrorIs(err, ErrFrameTxNotAcceptedByPool)
	n.r.Positive(gas, "the initial validation executed the prefix")
	parent := n.cs.Blockchain().TipHash()

	n.cs.ActionPool().DeleteAction(first.SenderAddress())
	gas, err = n.cs.ValidateFrameTxBroadcastWithGas(next)
	n.r.NoError(err)
	n.r.Zero(gas, "only the mutable pool decision was repeated")
	n.r.Equal(parent, n.cs.Blockchain().TipHash())
	n.r.NoError(n.cs.ActionPool().Add(context.Background(), next))
}

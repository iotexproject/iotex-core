// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package chainservice

import (
	"context"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_actpool"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockchain"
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

type stubRelayFrameTxValidator struct {
	gas   uint64
	payer address.Address
	cost  *big.Int
	err   error
}

func (s *stubRelayFrameTxValidator) Validate(context.Context, *action.SealedEnvelope) error {
	return s.err
}

func (s *stubRelayFrameTxValidator) ValidateForRelay(context.Context, *action.SealedEnvelope) (uint64, address.Address, *big.Int, error) {
	return s.gas, s.payer, s.cost, s.err
}

type stubFrameTxCheckPool struct {
	actpool.ActPool
	checkErr   error
	replaceErr error
}

func (p *stubFrameTxCheckPool) CheckFrameTxAcceptable(context.Context, *action.SealedEnvelope, address.Address, *big.Int) error {
	return p.checkErr
}

func (p *stubFrameTxCheckPool) CheckFrameTxReplacement(*action.SealedEnvelope) error {
	return p.replaceErr
}

func (p *stubFrameTxCheckPool) FrameTxRelayPoolVersion() (uint64, bool) {
	return 1, true
}

func TestValidateFrameTxBroadcastAt_PreservesStateChangedFromPoolCheck(t *testing.T) {
	r := require.New(t)
	n := newFrameNode(t)
	sender := common.HexToAddress("0x000000000000000000000000000000000000aa11")
	payer := common.HexToAddress("0x000000000000000000000000000000000000bb22")
	tx := sponsoredFrameTx(t, sender, payer, 0, uint256.NewInt(1_000_000_000))

	version, err := n.cs.FrameTxBroadcastState()
	r.NoError(err)

	stubPool := &stubFrameTxCheckPool{ActPool: n.cs.actpool}
	origPool := n.cs.actpool
	origAdmission := n.cs.frameTxAdmission
	defer func() {
		n.cs.actpool = origPool
		n.cs.frameTxAdmission = origAdmission
	}()
	n.cs.actpool = stubPool
	n.cs.frameTxAdmission = &stubRelayFrameTxValidator{
		gas:   42_000,
		payer: identityset.Address(1),
		cost:  big.NewInt(1_000_000),
	}

	version, err = n.cs.FrameTxBroadcastState()
	r.NoError(err)

	// action.ErrFrameTxStateChanged from CheckFrameTxAcceptable must be preserved directly.
	stubPool.checkErr = action.ErrFrameTxStateChanged
	gas, err := n.cs.ValidateFrameTxBroadcastAt(tx, version)
	r.Equal(uint64(42_000), gas)
	r.ErrorIs(err, action.ErrFrameTxStateChanged)
	r.NotErrorIs(err, ErrFrameTxNotAcceptedByPool)

	// action.ErrExistedInPool maps to ErrFrameTxAlreadySeen.
	stubPool.checkErr = action.ErrExistedInPool
	gas, err = n.cs.ValidateFrameTxBroadcastAt(tx, version)
	r.Equal(uint64(42_000), gas)
	r.ErrorIs(err, ErrFrameTxAlreadySeen)

	// Other pool refusals remain wrapped in ErrFrameTxNotAcceptedByPool while
	// preserving their underlying sentinel errors via %w wrapping.
	for _, tc := range []struct {
		name     string
		err      error
		sentinel error
	}{
		{"insufficient funds", action.ErrInsufficientFunds, action.ErrInsufficientFunds},
		{"underpriced", action.ErrUnderpriced, action.ErrUnderpriced},
		{"blacklisted address", errors.Wrap(action.ErrAddress, "action source address is blacklisted"), action.ErrAddress},
		{"nonce too high", action.ErrNonceTooHigh, action.ErrNonceTooHigh},
		{"nonce too low", action.ErrNonceTooLow, action.ErrNonceTooLow},
		{"pool overflow", errors.Wrap(action.ErrTxPoolOverflow, "payer limit"), action.ErrTxPoolOverflow},
		{"invalid action", errors.Wrap(action.ErrInvalidAct, "disabled"), action.ErrInvalidAct},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubPool.replaceErr = nil
			stubPool.checkErr = tc.err
			gas, err := n.cs.ValidateFrameTxBroadcastAt(tx, version)
			r.Equal(uint64(42_000), gas)
			r.ErrorIs(err, ErrFrameTxNotAcceptedByPool)
			r.ErrorIs(err, tc.sentinel)
		})
	}

	// CheckFrameTxReplacement errors also preserve both sentinels.
	stubPool.checkErr = nil
	stubPool.replaceErr = errors.Wrap(action.ErrReplaceUnderpriced, "fee bump too small")
	gas, err = n.cs.ValidateFrameTxBroadcastAt(tx, version)
	r.Zero(gas)
	r.ErrorIs(err, ErrFrameTxNotAcceptedByPool)
	r.ErrorIs(err, action.ErrReplaceUnderpriced)
}

func TestHandleAction_RetriesFrameTxOnStateChanged(t *testing.T) {
	sender := common.HexToAddress("0x000000000000000000000000000000000000cc33")
	payer := common.HexToAddress("0x000000000000000000000000000000000000dd44")
	tx := sponsoredFrameTx(t, sender, payer, 0, uint256.NewInt(1_000_000_000))
	pb := tx.Proto()

	newCS := func(t *testing.T, addFn func(context.Context, *action.SealedEnvelope) error) *ChainService {
		ctrl := gomock.NewController(t)
		chain := mock_blockchain.NewMockBlockchain(ctrl)
		chain.EXPECT().EvmNetworkID().Return(uint32(4689)).AnyTimes()
		chain.EXPECT().Genesis().Return(genesis.TestDefault()).AnyTimes()
		ap := mock_actpool.NewMockActPool(ctrl)
		ap.EXPECT().Add(gomock.Any(), gomock.Any()).DoAndReturn(addFn).AnyTimes()
		cs := &ChainService{
			chain:                chain,
			actpool:              ap,
			frameTxAddRetryDelay: 2 * time.Millisecond,
		}
		t.Cleanup(cs.stopFrameTxRetryWorker)
		return cs
	}

	t.Run("recovers asynchronously after transient state change", func(t *testing.T) {
		r := require.New(t)
		var attempts atomic.Int32
		cs := newCS(t, func(_ context.Context, _ *action.SealedEnvelope) error {
			if attempts.Add(1) <= 2 {
				return action.ErrFrameTxStateChanged
			}
			return nil
		})
		r.NoError(cs.HandleAction(context.Background(), pb))
		r.Eventually(func() bool {
			return attempts.Load() == 3
		}, time.Second, 2*time.Millisecond)
		r.Eventually(func() bool {
			cs.frameRetryMu.Lock()
			defer cs.frameRetryMu.Unlock()
			return len(cs.frameRetryQueue) == 0 && !cs.frameRetryRunning
		}, time.Second, 2*time.Millisecond)
	})

	t.Run("bounded attempts when state keeps changing", func(t *testing.T) {
		r := require.New(t)
		var attempts atomic.Int32
		cs := newCS(t, func(_ context.Context, _ *action.SealedEnvelope) error {
			attempts.Add(1)
			return action.ErrFrameTxStateChanged
		})
		r.NoError(cs.HandleAction(context.Background(), pb))
		r.Eventually(func() bool {
			cs.frameRetryMu.Lock()
			defer cs.frameRetryMu.Unlock()
			return attempts.Load() == int32(1+_frameTxHandleActionMaxRetries) && len(cs.frameRetryQueue) == 0 && !cs.frameRetryRunning
		}, time.Second, 2*time.Millisecond)
	})

	t.Run("does not retry non-state-changed error", func(t *testing.T) {
		r := require.New(t)
		var attempts atomic.Int32
		cs := newCS(t, func(_ context.Context, _ *action.SealedEnvelope) error {
			attempts.Add(1)
			return action.ErrInvalidAct
		})
		r.NoError(cs.HandleAction(context.Background(), pb))
		r.Equal(int32(1), attempts.Load())
		cs.frameRetryMu.Lock()
		r.Empty(cs.frameRetryQueue)
		cs.frameRetryMu.Unlock()
	})

	t.Run("honors context cancellation during backoff", func(t *testing.T) {
		r := require.New(t)
		ctx, cancel := context.WithCancel(context.Background())
		var attempts atomic.Int32
		cs := newCS(t, func(_ context.Context, _ *action.SealedEnvelope) error {
			if attempts.Add(1) == 1 {
				cancel()
			}
			return action.ErrFrameTxStateChanged
		})
		cs.frameTxAddRetryDelay = time.Second
		start := time.Now()
		r.NoError(cs.HandleAction(ctx, pb))
		r.Less(time.Since(start), 50*time.Millisecond)
		r.Equal(int32(1), attempts.Load())
		cs.frameRetryMu.Lock()
		r.Empty(cs.frameRetryQueue)
		cs.frameRetryMu.Unlock()
	})

	t.Run("returns immediately so ordinary transfers proceed concurrently", func(t *testing.T) {
		r := require.New(t)
		var (
			frameAttempts atomic.Int32
			transfersDone atomic.Int32
			allowFrame    atomic.Bool
		)
		cs := newCS(t, func(_ context.Context, act *action.SealedEnvelope) error {
			if act.TxType() == action.FrameTxType {
				frameAttempts.Add(1)
				if !allowFrame.Load() {
					return action.ErrFrameTxStateChanged
				}
				return nil
			}
			transfersDone.Add(1)
			return nil
		})
		// Use the production retry delay (50ms -> 200ms total if synchronous).
		cs.frameTxAddRetryDelay = _frameTxHandleActionRetryDelay

		start := time.Now()
		r.NoError(cs.HandleAction(context.Background(), pb))
		for i := uint64(1); i <= 10; i++ {
			tsf, err := action.SignedTransfer(
				identityset.Address(2).String(),
				identityset.PrivateKey(1),
				i,
				big.NewInt(1),
				nil,
				10_000,
				big.NewInt(1),
			)
			r.NoError(err)
			r.NoError(cs.HandleAction(context.Background(), tsf.Proto()))
		}
		elapsed := time.Since(start)
		r.Less(elapsed, 40*time.Millisecond, "HandleAction must return immediately without stalling ordinary transfers")
		r.Equal(int32(10), transfersDone.Load())
		r.Equal(int32(1), frameAttempts.Load())

		// Once the transient state change clears, the async worker admits the FrameTx.
		allowFrame.Store(true)
		r.Eventually(func() bool {
			return frameAttempts.Load() == 2
		}, time.Second, 5*time.Millisecond)
	})

	t.Run("deduplicates by hash, caps queue size, and stops cleanly", func(t *testing.T) {
		r := require.New(t)
		cs := newCS(t, func(_ context.Context, _ *action.SealedEnvelope) error {
			return action.ErrFrameTxStateChanged
		})
		cs.frameTxAddRetryDelay = time.Hour

		// Duplicate deliveries of the same hash occupy only one slot.
		r.NoError(cs.HandleAction(context.Background(), pb))
		r.NoError(cs.HandleAction(context.Background(), pb))
		cs.frameRetryMu.Lock()
		r.Len(cs.frameRetryQueue, 1)
		cs.frameRetryMu.Unlock()

		// Additional distinct transactions are bounded by _frameTxHandleActionRetryMaxQueue.
		var wg sync.WaitGroup
		for i := 1; i <= _frameTxHandleActionRetryMaxQueue+20; i++ {
			wg.Add(1)
			go func(nonce uint64) {
				defer wg.Done()
				other := sponsoredFrameTx(t, sender, payer, nonce, uint256.NewInt(1_000_000_000))
				_ = cs.HandleAction(context.Background(), other.Proto())
			}(uint64(i))
		}
		wg.Wait()

		cs.frameRetryMu.Lock()
		r.Equal(_frameTxHandleActionRetryMaxQueue, len(cs.frameRetryQueue))
		cs.frameRetryMu.Unlock()

		// Stop cancels and joins the background retry worker promptly.
		stopDone := make(chan struct{})
		go func() {
			cs.stopFrameTxRetryWorker()
			close(stopDone)
		}()
		select {
		case <-stopDone:
		case <-time.After(time.Second):
			t.Fatal("stopFrameTxRetryWorker did not complete promptly")
		}
		cs.frameRetryMu.Lock()
		r.Empty(cs.frameRetryQueue)
		r.False(cs.frameRetryRunning)
		cs.frameRetryMu.Unlock()
	})
}

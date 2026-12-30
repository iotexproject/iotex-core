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
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

func makeSelfPaidFrameSelp(t *testing.T, sender common.Address, nonce uint64, maxFee *big.Int) *action.SealedEnvelope {
	t.Helper()
	mf, overflow := uint256.FromBig(maxFee)
	require.False(t, overflow)
	ftx := types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   nonce,
		Sender:  sender,
		Fees: types.Fees{
			MaxFee:               mf,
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
	require.NoError(t, err)
	return selp
}

func setupWS2Pool(
	t *testing.T,
	eval frameTxAdmissionEvaluator,
) (*actPool, *sync.Map, func(address.Address, *big.Int), func(int) (address.Address, common.Address)) {
	t.Helper()
	r := require.New(t)
	ctrl := gomock.NewController(t)
	g := genesis.TestDefault()
	g.AtlanticBlockHeight = 1
	sf := mock_chainmanager.NewMockStateManager(ctrl)

	var accounts sync.Map
	makeAddr := func(idx int) (address.Address, common.Address) {
		eth := common.BigToAddress(big.NewInt(int64(0x71000 + idx)))
		ioA, err := address.FromBytes(eth.Bytes())
		r.NoError(err)
		return ioA, eth
	}
	putAcct := func(ioA address.Address, bal *big.Int) {
		acc, err := state.NewAccount()
		r.NoError(err)
		if bal.Sign() > 0 {
			r.NoError(acc.AddBalance(bal))
		}
		accounts.Store(string(ioA.Bytes()), acc)
	}
	sf.EXPECT().Height().Return(uint64(10), nil).AnyTimes()
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s any, opts ...protocol.StateOption) (uint64, error) {
		var cfg protocol.StateConfig
		for _, opt := range opts {
			opt(&cfg)
		}
		if raw, ok := accounts.Load(string(cfg.Key)); ok {
			data, err := raw.(*state.Account).Serialize()
			if err != nil {
				return 10, err
			}
			return 10, s.(*state.Account).Deserialize(data)
		}
		return 10, state.ErrStateNotExist
	}).AnyTimes()

	cfg := getActPoolCfg()
	cfg.MinGasPriceStr = "0"
	opts := []Option{}
	if eval != nil {
		opts = append(opts, WithPrivateValidator(eval.(action.SealedEnvelopeValidator)))
	}
	apIface, err := NewActPool(g, sf, cfg, opts...)
	r.NoError(err)
	ap := apIface.(*actPool)
	t.Cleanup(func() { _ = ap.Stop(context.Background()) })
	return ap, &accounts, putAcct, makeAddr
}

// TestFrameTx_PayerCumulativeBalanceAccounting verifies that a payer with 10 IOTX
// cannot be accepted for 12 IOTX across queued/pending FrameTxs (both self-paying
// gapped/pending FrameTxs and externally sponsored FrameTxs).
func TestFrameTx_PayerCumulativeBalanceAccounting(t *testing.T) {
	r := require.New(t)
	tenIOTX := new(big.Int).Mul(big.NewInt(10), big.NewInt(1e18))
	sixIOTX := new(big.Int).Mul(big.NewInt(6), big.NewInt(1e18))

	eval := round6Evaluator{
		evalFn: func(_ context.Context, selp *action.SealedEnvelope, _ func(protocol.StateReader, address.Address, []address.Address, []address.Address, bool, uint64)) (address.Address, *big.Int, error) {
			ethTx, err := selp.ToEthTx()
			if err != nil {
				return nil, nil, err
			}
			ftx, _ := ethTx.FrameTxData()
			var payerEth common.Address
			for _, f := range ftx.Frames {
				if f.Flags&types.ApprovePayment != 0 {
					payerEth = f.ResolvedTarget(ftx.Sender)
					break
				}
			}
			payerIo, err := address.FromBytes(payerEth.Bytes())
			if err != nil {
				return nil, nil, err
			}
			return payerIo, new(big.Int).Set(sixIOTX), nil
		},
	}

	ap, _, putAcct, makeAddr := setupWS2Pool(t, eval)

	// 1. Self-paying sender with 10 IOTX: two gapped FrameTxs costing 6 IOTX each (12 IOTX total).
	selfIo, selfEth := makeAddr(1)
	putAcct(selfIo, tenIOTX)
	r.NoError(ap.Add(context.Background(), makeSelfPaidFrameSelp(t, selfEth, 1, sixIOTX)))
	r.ErrorIs(ap.Add(context.Background(), makeSelfPaidFrameSelp(t, selfEth, 2, sixIOTX)), action.ErrInsufficientFunds,
		"second gapped self-paying FrameTx exceeding cumulative 10 IOTX balance must be rejected")
	// Even submitting nonce 0 (6 IOTX) after gapped nonce 1 (6 IOTX) would total 12 IOTX > 10 IOTX!
	r.ErrorIs(ap.Add(context.Background(), makeSelfPaidFrameSelp(t, selfEth, 0, sixIOTX)), action.ErrInsufficientFunds,
		"executable self-paying FrameTx exceeding remaining 4 IOTX after queued 6 IOTX must be rejected")

	// 2. External payer with 10 IOTX across two senders costing 6 IOTX each (12 IOTX total).
	pmIo, pmEth := makeAddr(2)
	s1Io, s1Eth := makeAddr(3)
	s2Io, s2Eth := makeAddr(4)
	putAcct(pmIo, tenIOTX)
	putAcct(s1Io, big.NewInt(0))
	putAcct(s2Io, big.NewInt(0))
	r.NoError(ap.Add(context.Background(), makeTestFrameSelp(t, s1Eth, pmEth, 0, sixIOTX)))
	r.ErrorIs(ap.Add(context.Background(), makeTestFrameSelp(t, s2Eth, pmEth, 1, sixIOTX)), action.ErrInsufficientFunds,
		"second externally-sponsored FrameTx exceeding payer's 10 IOTX balance must be rejected")
}

// TestFrameTx_NonceGapRefillLimit verifies that filling a nonce gap cannot promote
// queued FrameTxs past the 16 executable FrameTx limit (per account or per payer).
func TestFrameTx_NonceGapRefillLimit(t *testing.T) {
	r := require.New(t)
	rich := new(big.Int).Mul(big.NewInt(1_000), big.NewInt(1e18))
	fee := big.NewInt(1_000_000_000)

	eval := round6Evaluator{
		evalFn: func(_ context.Context, selp *action.SealedEnvelope, _ func(protocol.StateReader, address.Address, []address.Address, []address.Address, bool, uint64)) (address.Address, *big.Int, error) {
			ethTx, err := selp.ToEthTx()
			if err != nil {
				return nil, nil, err
			}
			ftx, _ := ethTx.FrameTxData()
			var payerEth common.Address
			for _, f := range ftx.Frames {
				if f.Flags&types.ApprovePayment != 0 {
					payerEth = f.ResolvedTarget(ftx.Sender)
					break
				}
			}
			payerIo, err := address.FromBytes(payerEth.Bytes())
			if err != nil {
				return nil, nil, err
			}
			return payerIo, new(big.Int).Set(fee), nil
		},
	}

	ap, _, putAcct, makeAddr := setupWS2Pool(t, eval)

	// 1. Per-account cap: 15 executable FrameTxs (nonces 0..14) + 1 gapped FrameTx (nonce 16).
	//    Filling nonce 15 with a FrameTx would yield 17 executable FrameTxs > 16 -> MUST reject!
	sKey := identityset.PrivateKey(1)
	sIo := identityset.Address(1)
	sEth := common.BytesToAddress(sIo.Bytes())
	putAcct(sIo, rich)

	for n := uint64(0); n < 15; n++ {
		r.NoError(ap.Add(context.Background(), makeSelfPaidFrameSelp(t, sEth, n, fee)))
	}
	r.NoError(ap.Add(context.Background(), makeSelfPaidFrameSelp(t, sEth, 16, fee)))
	r.ErrorIs(ap.Add(context.Background(), makeSelfPaidFrameSelp(t, sEth, 15, fee)), action.ErrTxPoolOverflow,
		"filling nonce gap to produce 17 executable FrameTxs must be rejected")

	// Also add a second gapped FrameTx (nonce 17) and try filling nonce 15 with an ordinary Transfer:
	// promoting nonces 16 & 17 would yield 17 executable FrameTxs > 16 -> MUST reject!
	r.NoError(ap.Add(context.Background(), makeSelfPaidFrameSelp(t, sEth, 17, fee)))
	gapTransfer, err := action.SignedTransfer(
		identityset.Address(2).String(), sKey, 15, big.NewInt(1), nil, 10_000, big.NewInt(1),
	)
	r.NoError(err)
	r.ErrorIs(ap.Add(context.Background(), gapTransfer), action.ErrTxPoolOverflow,
		"filling nonce gap with a transfer to promote 17 executable FrameTxs must be rejected")

	// 2. Per-payer cap across two senders sharing pmIo:
	//    senderA has 15 executable FrameTxs; senderB has 1 gapped FrameTx (nonce 1).
	//    senderB filling nonce 0 with a FrameTx would give pmIo 17 executable FrameTxs > 16 -> MUST reject!
	pmIo, pmEth := makeAddr(10)
	sAIo, sAEth := makeAddr(11)
	sBIo, sBEth := makeAddr(12)
	putAcct(pmIo, rich)
	putAcct(sAIo, big.NewInt(0))
	putAcct(sBIo, big.NewInt(0))

	for n := uint64(0); n < 15; n++ {
		r.NoError(ap.Add(context.Background(), makeTestFrameSelp(t, sAEth, pmEth, n, fee)))
	}
	r.NoError(ap.Add(context.Background(), makeTestFrameSelp(t, sBEth, pmEth, 1, fee)))
	r.ErrorIs(ap.Add(context.Background(), makeTestFrameSelp(t, sBEth, pmEth, 0, fee)), action.ErrTxPoolOverflow,
		"filling nonce gap across senders to exceed per-payer executable limit 16 must be rejected")

	// 3. Exact boundary (16): senderC has 14 executable + 1 gapped (nonce 15) -> filling nonce 14 yields 16 -> succeeds!
	sCIo, sCEth := makeAddr(20)
	putAcct(sCIo, rich)
	for n := uint64(0); n < 14; n++ {
		r.NoError(ap.Add(context.Background(), makeSelfPaidFrameSelp(t, sCEth, n, fee)))
	}
	r.NoError(ap.Add(context.Background(), makeSelfPaidFrameSelp(t, sCEth, 15, fee)))
	r.NoError(ap.Add(context.Background(), makeSelfPaidFrameSelp(t, sCEth, 14, fee)),
		"filling nonce gap to reach exact executable limit 16 must succeed")
}

// TestActQueue_RemoveNoncePreservesPendingBalance verifies that RemoveNonce does
// not delete the pending balance entering the removed nonce (balance after nonce-1).
func TestActQueue_RemoveNoncePreservesPendingBalance(t *testing.T) {
	r := require.New(t)
	sKey := identityset.PrivateKey(3)
	sAddr := identityset.Address(3).String()
	dst := identityset.Address(4).String()

	q := NewActQueue(nil, sAddr, 1, big.NewInt(100)).(*actQueue)

	// Nonce 1 costs 80 (amount=80, gasPrice=0).
	tx1, err := action.SignedTransfer(dst, sKey, 1, big.NewInt(80), nil, 10_000, big.NewInt(0))
	r.NoError(err)
	r.NoError(q.Put(tx1))
	r.Equal(uint64(2), q.PendingNonce())

	// Nonce 2 costs 20 (remaining balance = 20).
	tx2, err := action.SignedTransfer(dst, sKey, 2, big.NewInt(20), nil, 10_000, big.NewInt(0))
	r.NoError(err)
	r.NoError(q.Put(tx2))
	r.Equal(uint64(3), q.PendingNonce())

	// Remove nonce 2: pending balance entering nonce 2 must remain 20 (not reset to 100)!
	removed := q.RemoveNonce(2)
	r.NotNil(removed)
	r.Equal(uint64(2), q.PendingNonce())

	// Attempting to insert nonce 2 costing 50 must fail with ErrInsufficientFunds.
	tx2Over, err := action.SignedTransfer(dst, sKey, 2, big.NewInt(50), nil, 10_000, big.NewInt(0))
	r.NoError(err)
	r.ErrorIs(q.Put(tx2Over), action.ErrInsufficientFunds,
		"RemoveNonce(2) must not reset pending balance to full account balance")

	// Inserting nonce 2 costing 20 (exact remaining balance) succeeds.
	tx2Fit, err := action.SignedTransfer(dst, sKey, 2, big.NewInt(20), nil, 10_000, big.NewInt(0))
	r.NoError(err)
	r.NoError(q.Put(tx2Fit))
	r.Equal(uint64(3), q.PendingNonce())
}

// TestActPool_RemoveActionComparesHash verifies that deleteSingleAction /
// RemoveAction checks the action hash before removing so a stale removal cannot
// evict a newer replacement at the same nonce.
func TestActPool_RemoveActionComparesHash(t *testing.T) {
	r := require.New(t)
	rich := new(big.Int).Mul(big.NewInt(1_000), big.NewInt(1e18))
	sKey := identityset.PrivateKey(5)
	sIo := identityset.Address(5)
	dst := identityset.Address(6).String()

	ap, _, putAcct, _ := setupWS2Pool(t, nil)
	putAcct(sIo, rich)

	txOld, err := action.SignedTransfer(dst, sKey, 0, big.NewInt(10), nil, 10_000, big.NewInt(10))
	r.NoError(err)
	txNew, err := action.SignedTransfer(dst, sKey, 0, big.NewInt(10), nil, 10_000, big.NewInt(20))
	r.NoError(err)
	oldHash, err := txOld.Hash()
	r.NoError(err)
	newHash, err := txNew.Hash()
	r.NoError(err)
	r.NotEqual(oldHash, newHash)

	r.NoError(ap.Add(context.Background(), txOld))
	r.NoError(ap.Add(context.Background(), txNew))

	// Stale removal of txOld must NOT remove txNew!
	ap.deleteSingleAction(txOld)
	got, err := ap.GetActionByHash(newHash)
	r.NoError(err)
	r.NotNil(got, "newer replacement at same nonce must survive stale RemoveAction")

	// Removing txNew with its own hash removes it cleanly.
	ap.deleteSingleAction(txNew)
	_, err = ap.GetActionByHash(newHash)
	r.ErrorIs(err, action.ErrNotFound)
}

// TestFrameTx_RevalidationUpdatesSignerAndDependencyList verifies that Reset
// revalidation updates both ecrecoverSigners and watched dependencies on the
// pooled FrameTx reservation.
func TestFrameTx_RevalidationUpdatesSignerAndDependencyList(t *testing.T) {
	r := require.New(t)
	rich := new(big.Int).Mul(big.NewInt(1_000), big.NewInt(1e18))
	fee := big.NewInt(1_000_000_000)

	var (
		ap       *actPool
		putAcct  func(address.Address, *big.Int)
		makeAddr func(int) (address.Address, common.Address)
		phase    atomic.Int32
	)
	var signerAIo, signerBIo, pmIo address.Address

	eval := round6Evaluator{
		evalFn: func(_ context.Context, selp *action.SealedEnvelope, onSnap func(protocol.StateReader, address.Address, []address.Address, []address.Address, bool, uint64)) (address.Address, *big.Int, error) {
			if phase.Load() == 0 {
				if onSnap != nil {
					onSnap(ap.sf, pmIo, []address.Address{pmIo, signerAIo}, []address.Address{signerAIo}, false, selp.Gas())
				}
			} else {
				if onSnap != nil {
					onSnap(ap.sf, pmIo, []address.Address{pmIo, signerBIo}, []address.Address{signerBIo}, false, selp.Gas())
				}
			}
			return pmIo, new(big.Int).Set(fee), nil
		},
	}

	ap, _, putAcct, makeAddr = setupWS2Pool(t, eval)
	var pmEth, senderEth common.Address
	var senderIo address.Address
	pmIo, pmEth = makeAddr(30)
	signerAIo, _ = makeAddr(31)
	signerBIo, _ = makeAddr(32)
	senderIo, senderEth = makeAddr(33)
	putAcct(pmIo, rich)
	putAcct(signerAIo, big.NewInt(1))
	putAcct(signerBIo, big.NewInt(2))
	putAcct(senderIo, big.NewInt(0))

	selp := makeTestFrameSelp(t, senderEth, pmEth, 0, fee)
	h, err := selp.Hash()
	r.NoError(err)
	r.NoError(ap.Add(context.Background(), selp))

	res, ok := ap.framePayerReservationByHash(h)
	r.True(ok)
	r.Equal([]string{signerAIo.String()}, res.ecrecoverSigners)
	r.Contains(res.watched, signerAIo.String())

	// Mutate signerA state to trigger revalidation on Reset(), returning signerB.
	phase.Store(1)
	putAcct(signerAIo, big.NewInt(999))
	ap.Reset()

	res, ok = ap.framePayerReservationByHash(h)
	r.True(ok)
	r.Equal([]string{signerBIo.String()}, res.ecrecoverSigners, "revalidation must update ecrecoverSigners")
	r.Contains(res.watched, signerBIo.String(), "revalidation must update watched dependencies")
	r.NotContains(res.watched, signerAIo.String())
}

// TestFrameTx_ParentStateRecheckNonRevertDoesNotBlamePayer verifies that when
// VerifyFrameTxPrefixFresh fails for a non-revert reason (timeout / context
// error), the payer is NOT blamed or struck.
func TestFrameTx_ParentStateRecheckNonRevertDoesNotBlamePayer(t *testing.T) {
	r := require.New(t)
	rich := new(big.Int).Mul(big.NewInt(1_000), big.NewInt(1e18))
	fee := big.NewInt(1_000_000_000)

	type errHolder struct{ err error }
	var parentErr atomic.Value
	eval := round6Evaluator{
		evalFn: func(_ context.Context, selp *action.SealedEnvelope, _ func(protocol.StateReader, address.Address, []address.Address, []address.Address, bool, uint64)) (address.Address, *big.Int, error) {
			ethTx, err := selp.ToEthTx()
			if err != nil {
				return nil, nil, err
			}
			ftx, _ := ethTx.FrameTxData()
			payerEth := ftx.Frames[1].ResolvedTarget(ftx.Sender)
			payerIo, err := address.FromBytes(payerEth.Bytes())
			if err != nil {
				return nil, nil, err
			}
			return payerIo, new(big.Int).Set(fee), nil
		},
		parentFn: func(context.Context, *action.SealedEnvelope) error {
			if h, ok := parentErr.Load().(errHolder); ok {
				return h.err
			}
			return nil
		},
	}

	ap, _, putAcct, makeAddr := setupWS2Pool(t, eval)
	pmIo, pmEth := makeAddr(40)
	putAcct(pmIo, rich)

	nonRevertErrs := []error{
		errors.Wrap(action.ErrFrameTxAdmissionTimeout, "timed out"),
		context.DeadlineExceeded,
		context.Canceled,
		errors.New("failed to open read-only working set"),
	}
	pmRevertCause := errors.New("VERIFY frame 1 failed: execution reverted")
	for i, nre := range nonRevertErrs {
		sIo, sEth := makeAddr(50 + i)
		putAcct(sIo, big.NewInt(0))
		selp := makeTestFrameSelp(t, sEth, pmEth, 0, fee)
		r.NoError(ap.Add(context.Background(), selp))
		parentErr.Store(errHolder{err: nre})
		blamedPayer := ap.ReportFrameTxMintFailureWithCause(selp, 11, pmRevertCause, false)
		r.False(blamedPayer, "non-revert parent recheck error (%v) must NOT blame payer", nre)
		r.Equal(uint64(0), ap.FrameTxStrikes(pmIo, 11), "payer must have 0 strikes on non-revert parent error (%v)", nre)
	}
}

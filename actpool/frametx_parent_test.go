// Copyright (c) 2026 IoTeX Foundation
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"context"
	"errors"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

type frameTestStateReader struct {
	protocol.StateReader
	height *atomic.Uint64
}

func (r frameTestStateReader) TryFrameTxStateHeight() (uint64, bool) {
	return r.height.Load(), true
}

func signedParentTestTransfer(t *testing.T, signer int, nonce uint64) *action.SealedEnvelope {
	t.Helper()
	envelope := (&action.EnvelopeBuilder{}).SetChainID(1).SetNonce(nonce).SetGasLimit(10_000).
		SetGasPrice(big.NewInt(1000)).SetAction(action.NewTransfer(big.NewInt(1), identityset.Address(8).String(), nil)).Build()
	act, err := action.Sign(envelope, identityset.PrivateKey(signer))
	require.NoError(t, err)
	return act
}

type frameResetEvaluator struct {
	*stubFrameEvaluator
	eval func(context.Context) (address.Address, *big.Int, error)
}

func (v *frameResetEvaluator) EvaluateFrameTx(ctx context.Context, _ *action.SealedEnvelope) (address.Address, *big.Int, error) {
	return v.eval(ctx)
}

func TestFrameTxResetKeepsOrdinaryConfirmationAndRetriesAtSameParent(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	reader := mock_chainmanager.NewMockStateReader(gomock.NewController(t))
	var height atomic.Uint64
	height.Store(10)
	var unavailable atomic.Bool
	var temporaryRead atomic.Bool
	var confirmedNonce, frameConfirmedNonce uint64
	sender, payer, ordinary := identityset.Address(1), identityset.Address(2), identityset.Address(3)
	balance := big.NewInt(1_000_000_000_000_000_000)
	readFailed := make(chan struct{})
	reader.EXPECT().Height().DoAndReturn(func() (uint64, error) { return height.Load(), nil }).AnyTimes()
	reader.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(v any, opts ...protocol.StateOption) (uint64, error) {
		h := height.Load()
		var cfg protocol.StateConfig
		for _, opt := range opts {
			opt(&cfg)
		}
		if string(cfg.Key) == string(payer.Bytes()) && temporaryRead.CompareAndSwap(true, false) {
			close(readFailed)
			return h, errors.New("temporary account read")
		}
		acct := v.(*state.Account)
		if h == 11 && string(cfg.Key) == string(ordinary.Bytes()) {
			if err := acct.SetPendingNonce(confirmedNonce); err != nil {
				return h, err
			}
		}
		if h == 12 && string(cfg.Key) == string(sender.Bytes()) {
			if err := acct.SetPendingNonce(frameConfirmedNonce); err != nil {
				return h, err
			}
		}
		return h, acct.AddBalance(balance)
	}).AnyTimes()
	g := genesis.TestDefault()
	g.AtlanticBlockHeight, g.VanuatuBlockHeight = 5, 5
	parent := func() (protocol.TipInfo, error) {
		if unavailable.Load() {
			return protocol.TipInfo{}, action.ErrFrameTxStateChanged
		}
		h := height.Load()
		return protocol.TipInfo{Height: h, Hash: hash.Hash256{byte(h)}, BaseFee: big.NewInt(1_000), GasUsed: g.BlockGasLimitByHeight(h) / action.DefaultElasticityMultiplier}, nil
	}
	cfg := getActPoolCfg()
	cfg.MinGasPriceStr = "0"
	cost := big.NewInt(100_000)
	checking := make(chan struct{})
	finish := make(chan struct{})
	var evaluations atomic.Int32
	eval := &frameResetEvaluator{
		stubFrameEvaluator: &stubFrameEvaluator{payer: payer, maxCost: cost},
		eval: func(ctx context.Context) (address.Address, *big.Int, error) {
			if protocol.MustGetBlockchainCtx(ctx).Tip.Height == 12 {
				return nil, nil, action.ErrNonceTooLow
			}
			if evaluations.Add(1) == 2 {
				close(checking)
				select {
				case <-finish:
					return nil, nil, action.ErrFrameTxAdmissionTimeout
				case <-ctx.Done():
					return nil, nil, ctx.Err()
				}
			}
			return payer, cost, nil
		},
	}
	pool, err := NewActPool(g, frameTestStateReader{reader, &height}, cfg, WithFrameTxParent(parent), WithPrivateValidator(eval))
	r.NoError(err)
	ap := pool.(*actPool)
	defer func() { r.NoError(ap.Stop(ctx)) }()
	r.NoError(ap.Start(ctx))
	nonce, err := ap.GetPendingNonce(sender.String())
	r.NoError(err)
	frameConfirmedNonce = nonce + 1
	target := common.BytesToAddress(payer.Bytes())
	frame := buildTestFrameTx(t, common.BytesToAddress(sender.Bytes()), nonce, &target)
	tail := signedParentTestTransfer(t, 1, nonce+1)
	otherNonce, err := ap.GetPendingNonce(ordinary.String())
	r.NoError(err)
	confirmedNonce = otherNonce + 1
	r.NoError(ap.Add(ctx, frame))
	r.NoError(ap.Add(ctx, tail))
	r.NoError(ap.Add(ctx, signedParentTestTransfer(t, 3, otherNonce)))
	h, err := frame.Hash()
	r.NoError(err)
	ap.markFrameNeedsReval(h)
	height.Store(11)
	unavailable.Store(true)
	r.NoError(ap.ReceiveBlock(nil))
	r.Empty(ap.GetUnconfirmedActs(ordinary.String()), "ordinary confirmation does not depend on the parent observation")
	r.Equal([]*action.SealedEnvelope{frame, tail}, ap.GetUnconfirmedActs(sender.String()))
	temporaryRead.Store(true)
	unavailable.Store(false)
	select {
	case <-readFailed:
	case <-time.After(time.Second):
		t.Fatal("retry did not read the payer state")
	}
	select {
	case <-checking:
	case <-time.After(time.Second):
		t.Fatal("retry did not reach the evaluator on the same parent")
	}
	res, ok := ap.framePayerReservationByHash(h)
	r.True(ok)
	r.Equal(cost, res.cost)

	next := signedParentTestTransfer(t, 1, nonce+2)
	added := make(chan error, 1)
	go func() { added <- ap.Add(ctx, next) }()
	select {
	case err := <-added:
		r.NoError(err)
	case <-time.After(time.Second):
		t.Fatal("ordinary Add to the same queue waited for the FrameTx check")
	}
	close(finish)
	r.Eventually(func() bool {
		res, found := ap.framePayerReservationByHash(h)
		return evaluations.Load() == 3 && found && !res.needsReval && res.validatedHeight == 12
	}, 2*time.Second, 10*time.Millisecond)
	r.Equal([]*action.SealedEnvelope{frame, tail, next}, ap.GetUnconfirmedActs(sender.String()))

	// The next parent can become visible before the notification. A
	// confirmed FrameTx nonce is cleared without evicting later transfers.
	height.Store(12)
	selected, err := ap.frameTxContext(ctx)
	r.NoError(err)
	worker := ap.worker[ap.allocatedWorker(sender)]
	r.False(worker.revalidateFrameTxs(selected, false, nil))
	r.Equal([]*action.SealedEnvelope{tail, next}, ap.GetUnconfirmedActs(sender.String()))
	_, ok = ap.framePayerReservationByHash(h)
	r.False(ok)
}

type parentTestEvaluator struct {
	*stubFrameEvaluator
	replay func(context.Context) (uint64, error)
}

func (v *parentTestEvaluator) VerifyFrameTxPrefixFreshWithGas(ctx context.Context, _ *action.SealedEnvelope) (uint64, error) {
	return v.replay(ctx)
}

func TestInterruptedMintReplayPreservesQueueAndReservation(t *testing.T) {
	for _, mode := range []string{"canceled", "parent changes", "state unavailable", "completed payer rejection"} {
		t.Run(mode, func(t *testing.T) {
			r := require.New(t)
			reader := mock_chainmanager.NewMockStateReader(gomock.NewController(t))
			var height atomic.Uint64
			height.Store(10)
			reader.EXPECT().Height().DoAndReturn(func() (uint64, error) { return height.Load(), nil }).AnyTimes()
			reader.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(v any, _ ...protocol.StateOption) (uint64, error) {
				return height.Load(), v.(*state.Account).AddBalance(big.NewInt(1_000_000_000_000_000_000))
			}).AnyTimes()
			g := genesis.TestDefault()
			g.AtlanticBlockHeight, g.VanuatuBlockHeight = 5, 5
			cfg := getActPoolCfg()
			cfg.MinGasPriceStr = "0"
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			parent := func() (protocol.TipInfo, error) {
				h := height.Load()
				return protocol.TipInfo{Height: h, Hash: hash.Hash256{byte(h)}, BaseFee: big.NewInt(1_000)}, nil
			}
			sender, payer := identityset.Address(1), identityset.Address(2)
			cost := big.NewInt(100_000)
			failure := errors.New("VERIFY frame 1 failed: payment approval declined")
			eval := &parentTestEvaluator{stubFrameEvaluator: &stubFrameEvaluator{payer: payer, maxCost: cost}}
			replayCalls := 0
			eval.replay = func(ctx context.Context) (uint64, error) {
				replayCalls++
				r.Equal(hash.Hash256{10}, protocol.MustGetBlockchainCtx(ctx).Tip.Hash)
				switch mode {
				case "canceled":
					cancel(context.DeadlineExceeded)
				case "parent changes":
					height.Store(11)
				case "state unavailable":
					return 20_000, action.ErrFrameTxStateChanged
				}
				// Even a completed-looking VM rejection cannot be applied if
				// its deadline or parent was invalidated during replay.
				return 20_000, failure
			}
			pool, err := NewActPool(g, frameTestStateReader{reader, &height}, cfg, WithFrameTxParent(parent), WithPrivateValidator(eval))
			r.NoError(err)
			ap := pool.(*actPool)
			defer func() { r.NoError(ap.Stop(context.Background())) }()
			nonce, err := ap.GetPendingNonce(sender.String())
			r.NoError(err)
			target := common.BytesToAddress(payer.Bytes())
			frame := buildTestFrameTx(t, common.BytesToAddress(sender.Bytes()), nonce, &target)
			ordinary := signedParentTestTransfer(t, 1, nonce+1)
			r.NoError(ap.Add(context.Background(), frame))
			r.NoError(ap.Add(context.Background(), ordinary))
			key, err := frame.Hash()
			r.NoError(err)
			blame, gas, err := ap.ReportFrameTxMintFailureAt(ctx, frame, 11, failure, false)
			r.Equal(1, replayCalls)
			r.EqualValues(20_000, gas)
			if mode == "completed payer rejection" {
				r.NoError(err)
				r.True(blame)
				r.Equal([]*action.SealedEnvelope{ordinary}, ap.GetUnconfirmedActs(sender.String()))
				_, found := ap.framePayerReservationByHash(key)
				r.False(found)
				r.EqualValues(1, ap.FrameTxStrikes(payer, 11))
			} else {
				r.False(blame)
				if mode == "canceled" {
					r.ErrorIs(err, context.Canceled)
				} else {
					r.ErrorIs(err, action.ErrFrameTxStateChanged)
				}
				r.Equal([]*action.SealedEnvelope{frame, ordinary}, ap.GetUnconfirmedActs(sender.String()))
				res, found := ap.framePayerReservationByHash(key)
				r.True(found)
				r.Equal(cost, res.cost)
				r.Zero(ap.FrameTxStrikes(sender, 11))
				r.Zero(ap.FrameTxStrikes(payer, 11))
			}
		})
	}
}

func TestFrameTxBlockedConfirmationLeavesPoolResponsive(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		mode := "discard older generation"
		if shutdown {
			mode = "stop while backend is blocked"
		}
		t.Run(mode, func(t *testing.T) {
			r := require.New(t)
			ctx := context.Background()
			reader := mock_chainmanager.NewMockStateReader(gomock.NewController(t))
			var height atomic.Uint64
			height.Store(10)
			g := genesis.TestDefault()
			g.AtlanticBlockHeight, g.VanuatuBlockHeight = 5, 5
			sender := identityset.Address(1)
			var blockRead atomic.Bool
			var invalidOnce atomic.Bool
			started := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()
			reader.EXPECT().Height().DoAndReturn(func() (uint64, error) { return height.Load(), nil }).AnyTimes()
			reader.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(v any, opts ...protocol.StateOption) (uint64, error) {
				h := height.Load()
				var cfg protocol.StateConfig
				for _, opt := range opts {
					opt(&cfg)
				}
				if string(cfg.Key) == string(sender.Bytes()) && blockRead.CompareAndSwap(true, false) {
					close(started)
					<-release
				}
				return h, v.(*state.Account).AddBalance(big.NewInt(1_000_000_000_000_000_000))
			}).AnyTimes()
			cfg := getActPoolCfg()
			cfg.MinGasPriceStr = "0"
			cost := big.NewInt(100_000)
			eval := &frameResetEvaluator{stubFrameEvaluator: &stubFrameEvaluator{payer: sender, maxCost: cost}}
			eval.eval = func(context.Context) (address.Address, *big.Int, error) {
				if invalidOnce.CompareAndSwap(true, false) {
					blockRead.Store(true)
					return nil, nil, action.ErrInvalidAct
				}
				return sender, cost, nil
			}
			pool, err := NewActPool(g, frameTestStateReader{reader, &height}, cfg, WithPrivateValidator(eval), WithFrameTxParent(func() (protocol.TipInfo, error) {
				h := height.Load()
				return protocol.TipInfo{Height: h, Hash: hash.Hash256{byte(h)}, BaseFee: big.NewInt(1_000), GasUsed: g.BlockGasLimitByHeight(h) / action.DefaultElasticityMultiplier}, nil
			}))
			r.NoError(err)
			ap := pool.(*actPool)
			r.NoError(ap.Start(ctx))
			stopped := false
			t.Cleanup(func() {
				if !stopped {
					r.NoError(ap.Stop(ctx))
				}
			})
			nonce, err := ap.GetPendingNonce(sender.String())
			r.NoError(err)
			frame := buildTestFrameTx(t, common.BytesToAddress(sender.Bytes()), nonce, nil)
			r.NoError(ap.Add(ctx, frame))
			h, err := frame.Hash()
			r.NoError(err)
			ap.markFrameNeedsReval(h)
			invalidOnce.Store(true)
			r.NoError(ap.ReceiveBlock(nil))
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("FrameTx confirmation did not reach the blocked read")
			}

			signer := 2
			for ap.allocatedWorker(identityset.Address(signer)) == ap.allocatedWorker(sender) {
				signer++
			}
			otherNonce, err := ap.GetPendingNonce(identityset.Address(signer).String())
			r.NoError(err)
			tail := signedParentTestTransfer(t, 1, nonce+1)
			other := signedParentTestTransfer(t, signer, otherNonce)
			added := make(chan error, 2)
			go func() { added <- ap.Add(ctx, tail) }()
			go func() { added <- ap.Add(ctx, other) }()
			for range 2 {
				select {
				case err := <-added:
					r.NoError(err)
				case <-time.After(time.Second):
					t.Fatal("ordinary Add waited for FrameTx confirmation")
				}
			}
			pending := make(chan map[string][]*action.SealedEnvelope, 1)
			go func() { pending <- ap.PendingActionMap() }()
			select {
			case actions := <-pending:
				r.Contains(actions[sender.String()], frame)
				r.Equal([]*action.SealedEnvelope{other}, actions[identityset.Address(signer).String()])
			case <-time.After(time.Second):
				t.Fatal("pending snapshot waited for FrameTx confirmation")
			}
			if shutdown {
				stopResult := make(chan error, 1)
				stopped = true
				go func() { stopResult <- ap.Stop(ctx) }()
				select {
				case err := <-stopResult:
					r.NoError(err)
				case <-time.After(time.Second):
					t.Fatal("Stop waited for a non-context state read")
				}
			} else {
				height.Store(11)
				r.NoError(ap.ReceiveBlock(nil))
			}
			unblock()
			if shutdown {
				select {
				case <-ap.frameResetDone:
				case <-time.After(time.Second):
					t.Fatal("canceled revalidation did not drain")
				}
			} else {
				r.Eventually(func() bool {
					res, found := ap.framePayerReservationByHash(h)
					return found && res.validatedHeight == 12 && !res.needsReval
				}, 2*time.Second, 10*time.Millisecond)
			}
			r.ElementsMatch([]*action.SealedEnvelope{frame, tail}, ap.GetUnconfirmedActs(sender.String()))
			res, found := ap.framePayerReservationByHash(h)
			r.True(found)
			r.Equal(cost, res.cost)
		})
	}
}

func TestFrameTxApplicationsObserveCommittedStateBeforeReset(t *testing.T) {
	for _, apply := range []string{"replacement", "sender attribution", "payer attribution", "revalidation"} {
		t.Run(apply, func(t *testing.T) {
			r := require.New(t)
			ctx := context.Background()
			reader := mock_chainmanager.NewMockStateReader(gomock.NewController(t))
			var height atomic.Uint64
			height.Store(10)
			reader.EXPECT().Height().DoAndReturn(func() (uint64, error) { return height.Load(), nil }).AnyTimes()
			reader.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(v any, _ ...protocol.StateOption) (uint64, error) {
				h := height.Load()
				balance := int64(1_000_000_000_000_000_000)
				if h == 11 {
					balance = 1_000_000_000_000
				}
				return h, v.(*state.Account).AddBalance(big.NewInt(balance))
			}).AnyTimes()
			g := genesis.TestDefault()
			g.AtlanticBlockHeight, g.VanuatuBlockHeight = 5, 5
			var advanceAfter atomic.Int32
			parent := func() (protocol.TipInfo, error) {
				h := height.Load()
				if n := advanceAfter.Load(); n > 0 && advanceAfter.Add(-1) == 0 {
					// The slow observation was correct when it read the parent.
					// The commit then completes before the local writes, with
					// ordinary Reset notification deliberately withheld.
					height.Store(h + 1)
				}
				return protocol.TipInfo{
					Height: h, Hash: hash.Hash256{byte(h)}, BaseFee: big.NewInt(1_000),
					GasUsed: g.BlockGasLimitByHeight(h) / action.DefaultElasticityMultiplier,
				}, nil
			}
			sender, payer := identityset.Address(1), identityset.Address(2)
			senderETH := common.BytesToAddress(sender.Bytes())
			oldCost, newCost := big.NewInt(100_000), big.NewInt(2_000_000_000_000)
			var rejectOldParent bool
			eval := &frameResetEvaluator{stubFrameEvaluator: &stubFrameEvaluator{payer: sender, maxCost: oldCost}}
			eval.eval = func(ctx context.Context) (address.Address, *big.Int, error) {
				if rejectOldParent && protocol.MustGetBlockchainCtx(ctx).Tip.Height == 10 {
					return nil, nil, action.ErrInvalidAct
				}
				return sender, oldCost, nil
			}
			var validator action.SealedEnvelopeValidator = eval
			failure := action.ErrInvalidAct
			if apply == "payer attribution" {
				failure = errors.New("VERIFY frame 1 failed: payment approval declined")
				validator = &parentTestEvaluator{
					stubFrameEvaluator: &stubFrameEvaluator{payer: payer, maxCost: oldCost},
					replay: func(context.Context) (uint64, error) {
						return 20_000, failure
					},
				}
			}
			cfg := getActPoolCfg()
			cfg.MinGasPriceStr = "0"
			pool, err := NewActPool(g, frameTestStateReader{reader, &height}, cfg, WithFrameTxParent(parent), WithPrivateValidator(validator))
			r.NoError(err)
			ap := pool.(*actPool)
			defer func() { r.NoError(ap.Stop(ctx)) }()
			nonce, err := ap.GetPendingNonce(sender.String())
			r.NoError(err)
			old := frameTxWithFees(t, senderETH, nonce, 1_000_000_000_000_000, 100, 0)
			if apply == "payer attribution" {
				target := common.BytesToAddress(payer.Bytes())
				old = buildTestFrameTx(t, senderETH, nonce, &target)
			}
			replacement := frameTxWithFees(t, senderETH, nonce, 1_100_000_000_000_000, 110, 0)
			tail := signedParentTestTransfer(t, 1, nonce+1)
			r.NoError(ap.Add(ctx, old))
			r.NoError(ap.Add(ctx, tail))
			oldHash, err := old.Hash()
			r.NoError(err)
			newHash, err := replacement.Hash()
			r.NoError(err)
			generation := ap.resetGeneration.Load()
			worker := ap.worker[ap.allocatedWorker(sender)]

			switch apply {
			case "replacement":
				eval.eval = func(context.Context) (address.Address, *big.Int, error) { return sender, newCost, nil }
				advanceAfter.Store(2)
				r.ErrorIs(ap.Add(ctx, replacement), action.ErrFrameTxStateChanged)
			case "sender attribution", "payer attribution":
				advanceAfter.Store(2)
				_, _, err := ap.ReportFrameTxMintFailureAt(ctx, old, 11, failure, false)
				r.ErrorIs(err, action.ErrFrameTxStateChanged)
			case "revalidation":
				ap.markFrameNeedsReval(oldHash)
				selected, err := ap.frameTxContext(ctx)
				r.NoError(err)
				rejectOldParent = true
				advanceAfter.Store(1)
				r.True(worker.revalidateFrameTxs(selected, false, nil))
			}

			r.EqualValues(11, height.Load())
			r.Equal(generation, ap.resetGeneration.Load(), "no Reset ran before the stale result was refused")
			r.ElementsMatch([]*action.SealedEnvelope{old, tail}, ap.GetUnconfirmedActs(sender.String()))
			r.Zero(ap.FrameTxStrikes(sender, 11))
			r.Zero(ap.FrameTxStrikes(payer, 11))
			res, exists := ap.framePayerReservationByHash(oldHash)
			r.True(exists)
			r.Equal(oldCost, res.cost)
			_, exists = ap.framePayerReservationByHash(newHash)
			r.False(exists)

			r.NoError(ap.ReceiveBlock(nil))
			r.NotEqual(generation, ap.resetGeneration.Load())
			if apply == "replacement" {
				r.ErrorIs(ap.Add(ctx, replacement), action.ErrInsufficientFunds, "retry uses the now lower committed payer balance")
				height.Store(12)
				r.NoError(ap.ReceiveBlock(nil))
				r.NoError(ap.Add(ctx, replacement), "both fee fields meet the replacement bump with the funds restored")
				_, exists = ap.framePayerReservationByHash(oldHash)
				r.False(exists)
				res, exists = ap.framePayerReservationByHash(newHash)
				r.True(exists)
				r.Equal(newCost, res.cost)
				r.ElementsMatch([]*action.SealedEnvelope{replacement, tail}, ap.GetUnconfirmedActs(sender.String()))
			} else {
				ap.markFrameNeedsReval(oldHash)
				r.NoError(ap.Start(ctx))
				r.Eventually(func() bool {
					res, exists := ap.framePayerReservationByHash(oldHash)
					return exists && !res.needsReval && res.validatedHeight == 12
				}, time.Second, 10*time.Millisecond)
				r.ElementsMatch([]*action.SealedEnvelope{old, tail}, ap.GetUnconfirmedActs(sender.String()))
			}
		})
	}
}

func TestFrameTxLiveParentWithoutLocalObservationIsRetryable(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	reader := mock_chainmanager.NewMockStateReader(gomock.NewController(t))
	reader.EXPECT().Height().Return(uint64(10), nil).AnyTimes()
	reader.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(v any, _ ...protocol.StateOption) (uint64, error) {
		return 10, v.(*state.Account).AddBalance(big.NewInt(1_000_000_000_000_000_000))
	}).AnyTimes()
	g := genesis.TestDefault()
	g.AtlanticBlockHeight, g.VanuatuBlockHeight = 5, 5
	cfg := getActPoolCfg()
	cfg.MinGasPriceStr = "0"
	pool, err := NewActPool(g, reader, cfg, WithFrameTxParent(func() (protocol.TipInfo, error) {
		return protocol.TipInfo{Height: 10, Hash: hash.Hash256{10}, BaseFee: big.NewInt(1_000)}, nil
	}))
	r.NoError(err)
	defer func() { r.NoError(pool.Stop(ctx)) }()
	sender := identityset.Address(1)
	nonce, err := pool.GetPendingNonce(sender.String())
	r.NoError(err)
	ordinary := signedParentTestTransfer(t, 1, nonce)
	r.NoError(pool.Add(ctx, ordinary))
	frame := buildTestFrameTx(t, common.BytesToAddress(sender.Bytes()), nonce+1, nil)
	r.ErrorIs(pool.Add(ctx, frame), action.ErrFrameTxStateChanged)
	pool.Reset()
	r.Equal([]*action.SealedEnvelope{ordinary}, pool.GetUnconfirmedActs(sender.String()))
}

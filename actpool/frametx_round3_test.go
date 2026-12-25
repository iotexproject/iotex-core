// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"bytes"
	"context"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

// TestFrameTxRound3MempoolHardening covers:
//   - Must-Fix 1: Reset evicts FrameTx when nextBaseFee rises above maxFee/maxGas
//   - Must-Fix 3: gapped FrameTx caps (per-sender=2, global=64) and off-lock watched-account scanning
//   - Must-Fix 4: over-budget dirty FrameTxs stay in pool (NOT evicted!) and share budget fairly round-robin
//   - P2-9: per-payer queued FrameTx cap (16)
func TestFrameTxRound3MempoolHardening(t *testing.T) {
	t.Run("Reset evicts FrameTx when nextBaseFee rises above maxFee/maxGas", func(t *testing.T) {
		r := require.New(t)
		ctrl := gomock.NewController(t)
		sf := mock_chainmanager.NewMockStateReader(ctrl)
		sf.EXPECT().Height().Return(uint64(10), nil).AnyTimes()
		senderAddr := identityset.Address(1)
		senderEth := common.BytesToAddress(senderAddr.Bytes())
		sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s interface{}, opts ...protocol.StateOption) (uint64, error) {
			if acct, ok := s.(*state.Account); ok {
				r.NoError(acct.AddBalance(new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))))
				return 10, nil
			}
			return 0, state.ErrStateNotExist
		}).AnyTimes()

		var curBaseFee atomic.Int64
		curBaseFee.Store(1_000_000) // 1e6 rau: 100k gas * 1e6 = 1e11 <= MaxFee (1e15)

		g := genesis.TestDefault()
		g.AtlanticBlockHeight = 5
		cfg := getActPoolCfg()
		cfg.MinGasPriceStr = "0"
		ap, err := NewActPool(
			g,
			sf,
			cfg,
			WithBaseFeeFunc(func() *big.Int { return big.NewInt(curBaseFee.Load()) }),
			WithPrivateValidator(&snapshotStubEvaluator{
				sr:      sf,
				payer:   senderAddr,
				maxCost: big.NewInt(1_000_000_000_000_000),
			}),
		)
		r.NoError(err)

		nonce, err := ap.GetPendingNonce(senderAddr.String())
		r.NoError(err)
		selp := buildTestFrameTx(t, senderEth, nonce, nil)
		r.NoError(ap.Add(context.Background(), selp))
		r.Len(ap.PendingActionMap()[senderAddr.String()], 1)

		// Base fee spikes so maxGas (~71k+) * nextBaseFee > MaxFee (1e15) -> Reset evicts it!
		curBaseFee.Store(100_000_000_000) // 1e11 * 71k > 7e15 > 1e15
		ap.Reset()
		r.Empty(ap.PendingActionMap()[senderAddr.String()], "FrameTx whose MaxFee no longer covers maxGas*nextBaseFee must be evicted on Reset")
	})

	t.Run("gapped FrameTx per-sender cap and per-payer cap (16)", func(t *testing.T) {
		r := require.New(t)
		ctrl := gomock.NewController(t)
		sf := mock_chainmanager.NewMockStateReader(ctrl)
		sf.EXPECT().Height().Return(uint64(10), nil).AnyTimes()
		sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s interface{}, opts ...protocol.StateOption) (uint64, error) {
			if acct, ok := s.(*state.Account); ok {
				r.NoError(acct.AddBalance(new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18))))
				return 10, nil
			}
			return 0, state.ErrStateNotExist
		}).AnyTimes()

		g := genesis.TestDefault()
		g.AtlanticBlockHeight = 5
		cfg := getActPoolCfg()
		cfg.MinGasPriceStr = "0"
		paymasterAddr := identityset.Address(29)
		paymasterEth := common.BytesToAddress(paymasterAddr.Bytes())
		ap, err := NewActPool(
			g,
			sf,
			cfg,
			WithPrivateValidator(&snapshotStubEvaluator{
				sr:      sf,
				payer:   paymasterAddr,
				maxCost: big.NewInt(1_000_000_000_000_000),
			}),
		)
		r.NoError(err)

		// 1. Per-sender gapped FrameTx cap = 2 (nonce 0 missing, nonces 2 and 3 allowed, nonce 4 rejected).
		gappedSender := identityset.Address(1)
		gappedSenderEth := common.BytesToAddress(gappedSender.Bytes())
		pendingNonce, err := ap.GetPendingNonce(gappedSender.String())
		r.NoError(err)
		r.NoError(ap.Add(context.Background(), buildTestFrameTx(t, gappedSenderEth, pendingNonce+1, &paymasterEth)))
		r.NoError(ap.Add(context.Background(), buildTestFrameTx(t, gappedSenderEth, pendingNonce+2, &paymasterEth)))
		err = ap.Add(context.Background(), buildTestFrameTx(t, gappedSenderEth, pendingNonce+3, &paymasterEth))
		r.ErrorIs(err, action.ErrTxPoolOverflow, "3rd gapped FrameTx for same sender must be rejected")
		ap.DeleteAction(gappedSender)

		// 2. Per-payer queued FrameTx cap = 16 across distinct senders sharing one paymaster.
		for i := 1; i <= _maxFrameTxPerPayer; i++ {
			sAddr := identityset.Address(i)
			sEth := common.BytesToAddress(sAddr.Bytes())
			pn, err := ap.GetPendingNonce(sAddr.String())
			r.NoError(err)
			r.NoError(ap.Add(context.Background(), buildTestFrameTx(t, sEth, pn, &paymasterEth)))
		}
		extraAddr := identityset.Address(_maxFrameTxPerPayer + 1)
		extraEth := common.BytesToAddress(extraAddr.Bytes())
		pn, err := ap.GetPendingNonce(extraAddr.String())
		r.NoError(err)
		err = ap.Add(context.Background(), buildTestFrameTx(t, extraEth, pn, &paymasterEth))
		r.ErrorIs(err, action.ErrTxPoolOverflow, "17th queued FrameTx sharing same payer must be rejected")
	})

	t.Run("over-budget dirty FrameTxs are NOT evicted and fair sharing prevents starvation", func(t *testing.T) {
		r := require.New(t)
		ctrl := gomock.NewController(t)
		sf := mock_chainmanager.NewMockStateReader(ctrl)
		curHeight := uint64(10)
		sf.EXPECT().Height().DoAndReturn(func() (uint64, error) { return curHeight, nil }).AnyTimes()
		sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s interface{}, opts ...protocol.StateOption) (uint64, error) {
			if acct, ok := s.(*state.Account); ok {
				r.NoError(acct.AddBalance(new(big.Int).Mul(big.NewInt(1000), big.NewInt(1e18))))
				return curHeight, nil
			}
			return 0, state.ErrStateNotExist
		}).AnyTimes()

		g := genesis.TestDefault()
		g.AtlanticBlockHeight = 5
		cfg := getActPoolCfg()
		cfg.MinGasPriceStr = "0"

		var evalCount atomic.Int64
		var victimReval atomic.Int64
		var victimAddr address.Address

		// Pick 8 distinct senders that ALL map to the SAME queueWorker shard so we
		// can put 64 valid blockDep=true FrameTxs on a single worker (> 32 budget).
		apRaw, err := NewActPool(g, sf, cfg)
		r.NoError(err)
		apBase := apRaw.(*actPool)
		targetShard := apBase.allocatedWorker(identityset.Address(1))
		var shardSenders []address.Address
		for idx := 0; len(shardSenders) < 8; idx++ {
			var b [20]byte
			b[19] = byte(idx + 1)
			b[18] = byte((idx + 1) >> 8)
			a, err := address.FromBytes(b[:])
			r.NoError(err)
			if apBase.allocatedWorker(a) == targetShard {
				shardSenders = append(shardSenders, a)
			}
		}
		victimAddr = shardSenders[7]

		eval := &snapshotStubEvaluator{
			sr:       sf,
			payer:    shardSenders[0],
			maxCost:  big.NewInt(1_000_000_000_000_000),
			blockDep: true,
			onEval: func(_ context.Context, selp *action.SealedEnvelope) error {
				evalCount.Add(1)
				if address.Equal(selp.SenderAddress(), victimAddr) {
					victimReval.Add(1)
				}
				return nil
			},
		}
		// Give each sender itself as payer so per-payer cap (16) is not hit.
		selfPayerEval := &perSenderStubEvaluator{
			sr:       sf,
			maxCost:  big.NewInt(1_000_000_000_000_000),
			blockDep: true,
			onEval:   eval.onEval,
		}
		ap, err := NewActPool(g, sf, cfg, WithPrivateValidator(selfPayerEval))
		r.NoError(err)

		// Enqueue 8 FrameTxs per sender = 64 valid FrameTxs on ONE worker!
		for _, sAddr := range shardSenders {
			sEth := common.BytesToAddress(sAddr.Bytes())
			pn, err := ap.GetPendingNonce(sAddr.String())
			r.NoError(err)
			for k := uint64(0); k < 8; k++ {
				r.NoError(ap.Add(context.Background(), buildTestFrameTx(t, sEth, pn+k, nil)))
			}
		}
		r.Equal(uint64(64), ap.GetSize())

		// Advance block height -> all 64 are dirty (blockDep=true), budget is 32.
		// Reset MUST revalidate at most 32, include victim via round-robin, and
		// keep ALL 64 valid FrameTxs in the pool (ZERO evicted)!
		evalCount.Store(0)
		victimReval.Store(0)
		curHeight++
		ap.Reset()
		r.Equal(uint64(64), ap.GetSize(), "over-budget valid FrameTxs must NOT be evicted")
		r.Equal(int64(_maxFrameTxRevalidatePerBlock), evalCount.Load(), "Reset must respect per-block revalidation cap")
		r.GreaterOrEqual(victimReval.Load(), int64(4), "round-robin fair sharing must revalidate victim txs alongside other senders")
	})

	t.Run("Reset watched-account scan runs off-lock so PendingActionMap never blocks", func(t *testing.T) {
		r := require.New(t)
		ctrl := gomock.NewController(t)
		sf := mock_chainmanager.NewMockStateReader(ctrl)
		senderAddr := identityset.Address(1)
		senderEth := common.BytesToAddress(senderAddr.Bytes())
		watchedAddr := identityset.Address(9)

		var blockWatched atomic.Bool
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once

		sf.EXPECT().Height().Return(uint64(10), nil).AnyTimes()
		sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s interface{}, opts ...protocol.StateOption) (uint64, error) {
			cfg := &protocol.StateConfig{}
			for _, opt := range opts {
				opt(cfg)
			}
			if blockWatched.Load() && bytes.Equal(cfg.Key, watchedAddr.Bytes()) {
				once.Do(func() { close(entered) })
				<-release
			}
			if acct, ok := s.(*state.Account); ok {
				r.NoError(acct.AddBalance(new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))))
				return 10, nil
			}
			return 0, state.ErrStateNotExist
		}).AnyTimes()

		g := genesis.TestDefault()
		g.AtlanticBlockHeight = 5
		cfg := getActPoolCfg()
		cfg.MinGasPriceStr = "0"
		ap, err := NewActPool(g, sf, cfg, WithPrivateValidator(&customWatchedStubEvaluator{
			sr:      sf,
			payer:   senderAddr,
			maxCost: big.NewInt(1_000_000_000_000_000),
			watched: []address.Address{senderAddr, watchedAddr},
		}))
		r.NoError(err)

		pn, err := ap.GetPendingNonce(senderAddr.String())
		r.NoError(err)
		r.NoError(ap.Add(context.Background(), buildTestFrameTx(t, senderEth, pn, nil)))

		// Block the watched-account fingerprint read during Reset, then assert
		// PendingActionMap completes immediately without waiting for Reset!
		blockWatched.Store(true)
		resetDone := make(chan struct{})
		go func() {
			ap.Reset()
			close(resetDone)
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("Reset did not reach watched-account fingerprint read")
		}

		pendingDone := make(chan map[string][]*action.SealedEnvelope, 1)
		go func() {
			pendingDone <- ap.PendingActionMap()
		}()
		select {
		case m := <-pendingDone:
			r.Len(m[senderAddr.String()], 1)
		case <-time.After(1 * time.Second):
			close(release)
			t.Fatal("PendingActionMap blocked on Reset's watched-account scan (worker lock held during scan!)")
		}
		close(release)
		<-resetDone
		_ = errors.New
		_ = hash.ZeroHash256
	})
}

type perSenderStubEvaluator struct {
	sr       protocol.StateReader
	maxCost  *big.Int
	blockDep bool
	onEval   func(context.Context, *action.SealedEnvelope) error
}

func (s *perSenderStubEvaluator) Validate(ctx context.Context, selp *action.SealedEnvelope) error {
	_, _, err := s.EvaluateFrameTx(ctx, selp)
	return err
}

func (s *perSenderStubEvaluator) EvaluateFrameTx(ctx context.Context, selp *action.SealedEnvelope) (address.Address, *big.Int, error) {
	return s.EvaluateFrameTxWithSnapshot(ctx, selp, nil)
}

func (s *perSenderStubEvaluator) EvaluateFrameTxWithSnapshot(
	ctx context.Context,
	selp *action.SealedEnvelope,
	onSnapshot func(sr protocol.StateReader, payer address.Address, readAccounts []address.Address, blockDep bool),
) (address.Address, *big.Int, error) {
	if s.onEval != nil {
		if err := s.onEval(ctx, selp); err != nil {
			return nil, nil, err
		}
	}
	payer := selp.SenderAddress()
	if onSnapshot != nil {
		onSnapshot(s.sr, payer, []address.Address{payer}, s.blockDep)
	}
	return payer, new(big.Int).Set(s.maxCost), nil
}

type customWatchedStubEvaluator struct {
	sr      protocol.StateReader
	payer   address.Address
	maxCost *big.Int
	watched []address.Address
}

func (s *customWatchedStubEvaluator) Validate(ctx context.Context, selp *action.SealedEnvelope) error {
	_, _, err := s.EvaluateFrameTx(ctx, selp)
	return err
}

func (s *customWatchedStubEvaluator) EvaluateFrameTx(ctx context.Context, selp *action.SealedEnvelope) (address.Address, *big.Int, error) {
	return s.EvaluateFrameTxWithSnapshot(ctx, selp, nil)
}

func (s *customWatchedStubEvaluator) EvaluateFrameTxWithSnapshot(
	ctx context.Context,
	selp *action.SealedEnvelope,
	onSnapshot func(sr protocol.StateReader, payer address.Address, readAccounts []address.Address, blockDep bool),
) (address.Address, *big.Int, error) {
	if onSnapshot != nil {
		onSnapshot(s.sr, s.payer, s.watched, false)
	}
	return s.payer, new(big.Int).Set(s.maxCost), nil
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

type mintPrefixHook struct {
	*execution.Protocol
	onFrame func(context.Context, common.Address) error
}

func (p *mintPrefixHook) Handle(ctx context.Context, act action.Envelope, sm protocol.StateManager) (*action.Receipt, error) {
	if act.TxType() == action.FrameTxType {
		caller := common.BytesToAddress(protocol.MustGetActionCtx(ctx).Caller.Bytes())
		if err := p.onFrame(ctx, caller); err != nil {
			return nil, err
		}
	}
	return p.Protocol.Handle(ctx, act, sm)
}

func latePassFixture(t *testing.T, count int, onFrame func(context.Context, common.Address) error) (*round5MintHarness, []common.Address) {
	t.Helper()
	approve := []byte{byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE)}
	balance := new(big.Int).Exp(big.NewInt(10), big.NewInt(22), nil)
	type accountSpec = struct {
		code []byte
		bal  *big.Int
	}
	accounts := make(map[common.Address]accountSpec)
	senders := make([]common.Address, count)
	for i := range senders {
		senders[i] = common.BigToAddress(big.NewInt(int64(0x10000 + i)))
		accounts[senders[i]] = accountSpec{code: approve, bal: balance}
	}
	h := newRound5MintHarness(t, 0, accounts)
	reg := h.sf.(*stateDB).registry
	for _, p := range reg.All() {
		if ep, ok := p.(*execution.Protocol); ok {
			require.NoError(t, reg.ForceRegister(ep.Name(), &mintPrefixHook{Protocol: ep, onFrame: onFrame}))
			return h, senders
		}
	}
	t.Fatal("execution protocol missing from mint fixture")
	return nil, nil
}

func TestFrameTxLatePassCostlyFailures(t *testing.T) {
	r := require.New(t)
	const declared = uint64(100_000)
	const maxLateAttempts = int(_maxBlockDeferredFailedPrefixGas / (2 * declared))
	attempts := make(map[common.Address]int)
	var first common.Address
	h, senders := latePassFixture(t, maxLateAttempts+2, func(_ context.Context, sender common.Address) error {
		attempts[sender]++
		gas := declared
		if sender == first {
			gas = _maxBlockFirstPassFailedPrefixGas
		}
		return &evm.FrameTxPrefixFailureError{Err: errors.New("modeled prefix failure"), GasUsed: gas}
	})
	first = senders[0]
	h.sf.(*stateDB).lateFramePassSeed = func() [32]byte { return [32]byte{9} }
	for i, sender := range senders {
		tip := int64(100)
		if i == 0 {
			tip = 20_000
		}
		r.NoError(h.ap.Add(context.Background(), makeDeclaredGasFrameTx(t, sender, 1, declared, tip, nil)))
		r.NoError(h.ap.Add(context.Background(), makeDeclaredGasFrameTx(t, sender, 2, declared, tip, nil)))
	}
	h.mintBlock()
	r.Equal(maxLateAttempts+1, len(attempts), "the first pass exhausts its budget and the independent late budget fits exactly")
	for _, count := range attempts {
		r.Equal(1, count, "a failure closes both nonces of the modeled sender")
	}
}

func TestFrameTxLatePassUnderMintDeadline(t *testing.T) {
	r := require.New(t)
	var first, alreadyMined common.Address
	var lateCalls int
	h, senders := latePassFixture(t, 4, func(ctx context.Context, sender common.Address) error {
		switch sender {
		case alreadyMined:
			return nil
		case first:
			return &evm.FrameTxPrefixFailureError{Err: errors.New("modeled prefix failure"), GasUsed: _maxBlockFirstPassFailedPrefixGas}
		default:
			lateCalls++
			<-ctx.Done()
			return ctx.Err()
		}
	})
	first, alreadyMined = senders[0], senders[1]
	var included *action.SealedEnvelope
	for i, sender := range senders {
		tip := int64(100)
		if i == 0 {
			tip = 20_000
		}
		if i == 1 {
			tip = 30_000
		}
		tx := makeDeclaredGasFrameTx(t, sender, 1, 40_000, tip, nil)
		r.NoError(h.ap.Add(context.Background(), tx))
		if i == 1 {
			included = tx
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	blockCtx := h.nextBlockContext(ctx, h.tip.Timestamp.Add(time.Second))
	blk, err := h.sf.Mint(blockCtx, h.ap, identityset.PrivateKey(h.producer))
	r.NoError(err)
	r.Equal(1, lateCalls, "the deadline stops the remaining late senders")
	want, err := included.Hash()
	r.NoError(err)
	found := false
	for _, act := range blk.Actions {
		hash, err := act.Hash()
		r.NoError(err)
		found = found || hash == want
	}
	r.True(found, "the draft keeps the frame completed before the deadline")
}

type mintReplayDeadlineEvaluator struct {
	passThroughFrameEvaluator
	replay func(context.Context) (uint64, error)
}

func (v *mintReplayDeadlineEvaluator) VerifyFrameTxPrefixFreshWithGas(ctx context.Context, _ *action.SealedEnvelope) (uint64, error) {
	return v.replay(ctx)
}

func TestFrameTxMintReplayUsesRemainingDeadline(t *testing.T) {
	r := require.New(t)
	sender := identityset.Address(1)
	payer := identityset.Address(2)
	senderEth, payerEth := common.BytesToAddress(sender.Bytes()), common.BytesToAddress(payer.Bytes())
	rich := new(big.Int).Exp(big.NewInt(10), big.NewInt(22), nil)
	h := newRound5MintHarness(t, 0, map[common.Address]struct {
		code []byte
		bal  *big.Int
	}{
		senderEth: {bal: rich}, payerEth: {bal: rich},
	})
	failure := errors.New("VERIFY frame 1 failed: payment approval declined")
	registry := h.sf.(*stateDB).registry
	var hooked bool
	for _, registered := range registry.All() {
		if executionProtocol, ok := registered.(*execution.Protocol); ok {
			r.NoError(registry.ForceRegister(executionProtocol.Name(), &mintPrefixHook{
				Protocol: executionProtocol,
				onFrame: func(context.Context, common.Address) error {
					return &evm.FrameTxPrefixFailureError{Err: failure, GasUsed: 2_000}
				},
			}))
			hooked = true
			break
		}
	}
	r.True(hooked)
	cfg := actpool.DefaultConfig
	cfg.MinGasPriceStr = "0"
	var deadline time.Time
	calls := 0
	pool, err := actpool.NewActPool(h.cfg.Genesis, h.sf, cfg, actpool.WithPrivateValidator(&mintReplayDeadlineEvaluator{
		replay: func(ctx context.Context) (uint64, error) {
			calls++
			got, ok := ctx.Deadline()
			r.True(ok)
			r.Equal(deadline, got)
			<-ctx.Done()
			return 1_000, failure
		},
	}))
	r.NoError(err)
	defer func() { r.NoError(pool.Stop(context.Background())) }()
	nonce, err := pool.GetPendingNonce(sender.String())
	r.NoError(err)
	frame := makeMintFrameTx(t, senderEth, nonce, &payerEth, 25_000, nil, nil)
	envelope := (&action.EnvelopeBuilder{}).SetChainID(1).SetNonce(nonce + 1).SetGasLimit(10_000).
		SetGasPrice(big.NewInt(2 * action.InitialBaseFee)).
		SetAction(action.NewTransfer(big.NewInt(1), identityset.Address(3).String(), nil)).Build()
	ordinary, err := action.Sign(envelope, identityset.PrivateKey(1))
	r.NoError(err)
	r.NoError(pool.Add(context.Background(), frame))
	r.NoError(pool.Add(context.Background(), ordinary))
	gas := pool.GetGasSize()
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	deadline, _ = ctx.Deadline()
	blockCtx := h.nextBlockContext(ctx, h.tip.Timestamp.Add(time.Second))
	_, err = h.sf.Mint(blockCtx, pool, identityset.PrivateKey(h.producer))
	r.NoError(err)
	r.Equal(1, calls)
	r.ElementsMatch([]*action.SealedEnvelope{frame, ordinary}, pool.GetUnconfirmedActs(sender.String()))
	r.Equal(gas, pool.GetGasSize())
	mintPool := pool.(interface {
		FrameTxPayer(*action.SealedEnvelope) address.Address
		FrameTxStrikes(address.Address, uint64) uint64
	})
	r.True(address.Equal(payer, mintPool.FrameTxPayer(frame)))
	r.Zero(mintPool.FrameTxStrikes(sender, h.tip.Height+1))
	r.Zero(mintPool.FrameTxStrikes(payer, h.tip.Height+1))
}

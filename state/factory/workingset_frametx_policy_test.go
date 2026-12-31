// Copyright (c) 2026 IoTeX Foundation
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

type mintPrefixBudgetStub struct {
	*execution.Protocol
	failedSender common.Address
	attempted    []uint64
}

func (p *mintPrefixBudgetStub) Handle(ctx context.Context, elp action.Envelope, sm protocol.StateManager) (*action.Receipt, error) {
	if elp.TxType() == action.FrameTxType {
		caller := protocol.MustGetActionCtx(ctx).Caller
		if common.BytesToAddress(caller.Bytes()) == p.failedSender {
			p.attempted = append(p.attempted, elp.Nonce())
			return nil, &evm.FrameTxPrefixFailureError{Err: errors.New("modeled mint failure"), GasUsed: _maxBlockFirstPassFailedPrefixGas}
		}
	}
	return p.Protocol.Handle(ctx, elp, sm)
}

func TestFrameTxLatePassKeepsFirstTimeSenders(t *testing.T) {
	r := require.New(t)
	failed := common.BytesToAddress(identityset.Address(1).Bytes())
	ready := common.BytesToAddress(identityset.Address(2).Bytes())
	legacy := common.BytesToAddress(identityset.Address(3).Bytes())
	transferSender := common.BytesToAddress(identityset.Address(4).Bytes())
	fresh := common.BytesToAddress(identityset.Address(6).Bytes())
	approve := []byte{byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE)}
	rich := new(big.Int).Exp(big.NewInt(10), big.NewInt(22), nil)
	h := newRound5MintHarness(t, 0, map[common.Address]struct {
		code []byte
		bal  *big.Int
	}{
		failed: {approve, rich}, ready: {approve, rich}, legacy: {approve, rich}, transferSender: {nil, rich}, fresh: {approve, rich},
	})
	registry := h.sf.(*stateDB).registry
	var handler *mintPrefixBudgetStub
	for _, p := range registry.All() {
		if ep, ok := p.(*execution.Protocol); ok {
			handler = &mintPrefixBudgetStub{Protocol: ep, failedSender: failed}
			r.NoError(registry.ForceRegister(ep.Name(), handler))
			break
		}
	}
	r.NotNil(handler)

	nonce, err := h.ap.GetPendingNonce(identityset.Address(4).String())
	r.NoError(err)
	envelope := (&action.EnvelopeBuilder{}).SetChainID(1).SetNonce(nonce).SetGasLimit(10_000).
		SetGasPrice(big.NewInt(2 * action.InitialBaseFee)).
		SetAction(action.NewTransfer(big.NewInt(1), identityset.Address(5).String(), nil)).Build()
	transfer, err := action.Sign(envelope, identityset.PrivateKey(4))
	r.NoError(err)
	earlyTx := makeDeclaredGasFrameTx(t, ready, 1, 40_000, 60_000, nil)
	readyTx := makeDeclaredGasFrameTx(t, ready, 2, 100_000, 20_000, nil)
	readyTail := makeDeclaredGasFrameTx(t, ready, 3, 40_000, 90_000, nil)
	legacyTx := makeDeclaredGasFrameTx(t, legacy, 1, 100_001, 30_000, nil)
	freshTx := makeDeclaredGasFrameTx(t, fresh, 1, 40_000, 25_000, nil)
	freshTail := makeDeclaredGasFrameTx(t, fresh, 2, 40_000, 90_000, nil)
	for _, act := range []*action.SealedEnvelope{
		makeDeclaredGasFrameTx(t, failed, 1, 40_000, 50_000, nil),
		makeDeclaredGasFrameTx(t, failed, 2, 40_000, 50_000, nil),
		earlyTx, readyTx, readyTail, legacyTx, freshTx, freshTail, transfer,
	} {
		r.NoError(h.ap.Add(context.Background(), act))
	}
	block := h.mintBlock()
	transferHash, err := transfer.Hash()
	r.NoError(err)
	readyHash, err := readyTx.Hash()
	r.NoError(err)
	earlyHash, err := earlyTx.Hash()
	r.NoError(err)
	legacyHash, err := legacyTx.Hash()
	r.NoError(err)
	freshHash, err := freshTx.Hash()
	r.NoError(err)
	readyTailHash, err := readyTail.Hash()
	r.NoError(err)
	freshTailHash, err := freshTail.Hash()
	r.NoError(err)
	var included []hash.Hash256
	for _, act := range block.Actions {
		txHash, err := act.Hash()
		r.NoError(err)
		r.NotEqual(legacyHash, txHash, "a legacy declaration above the local cap is held back")
		if txHash == earlyHash || txHash == transferHash || txHash == readyHash || txHash == freshHash || txHash == readyTailHash || txHash == freshTailHash {
			included = append(included, txHash)
		}
	}
	r.Len(included, 6)
	r.Equal([]hash.Hash256{earlyHash, transferHash}, included[:2])
	r.ElementsMatch([][]hash.Hash256{{readyHash, readyTailHash}, {freshHash, freshTailHash}},
		[][]hash.Hash256{included[2:4], included[4:6]}, "both senders enter the late pass and preserve nonce order")
	r.Equal([]uint64{1}, handler.attempted)
}

func TestFrameTxLatePassOrderIgnoresFees(t *testing.T) {
	r := require.New(t)
	ws := &workingSet{lateFramePassSeed: func() [32]byte { return [32]byte{7} }}
	first := make(map[string][]*action.SealedEnvelope)
	second := make(map[string][]*action.SealedEnvelope)
	for i := 1; i <= 5; i++ {
		addr := identityset.Address(i)
		sender := common.BytesToAddress(addr.Bytes())
		first[addr.String()] = []*action.SealedEnvelope{makeDeclaredGasFrameTx(t, sender, 1, 40_000, int64(i), nil)}
		second[addr.String()] = []*action.SealedEnvelope{makeDeclaredGasFrameTx(t, sender, 1, 40_000, 6-int64(i), nil)}
	}
	r.Equal(ws.lateFramePassOrder(first), ws.lateFramePassOrder(second))
}

func TestFrameTxMintAtlanticUnset(t *testing.T) {
	r := require.New(t)
	g, err := genesis.New("")
	r.NoError(err)
	ctx := genesis.WithGenesisContext(context.Background(), g)
	ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: g.YapBlockHeight + 1}))
	sender := common.BytesToAddress(identityset.Address(1).Bytes())
	tx := makeDeclaredGasFrameTx(t, sender, 1, 40_000, 1, nil)
	ws := &workingSet{}
	pop, remove, receipt, decline, err := ws.validateAndRunWithDropErr(ctx, nil, tx, tx.Gas(), 0, 0, true)
	r.NoError(err)
	r.ErrorIs(decline, action.ErrInvalidAct)
	r.True(pop)
	r.True(remove)
	r.Nil(receipt)
}

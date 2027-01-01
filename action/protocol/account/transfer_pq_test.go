// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package account

import (
	"context"
	"errors"
	"math/big"
	"testing"

	libcommon "github.com/erigontech/erigon-lib/common"
	erigonstate "github.com/erigontech/erigon/core/state"
	"github.com/erigontech/erigon/core/types/accounts"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rewarding"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil/testdb"
)

func TestNativeTransferToEIP7851PQAccount(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	fork := g.YapBlockHeight + 10
	g.AtlanticBlockHeight = fork

	p := NewProtocol(rewarding.DepositGas)
	reward := rewarding.NewProtocol(g.Rewarding)
	registry := protocol.NewRegistry()
	r.NoError(reward.Register(registry))

	sender := identityset.Address(28)
	pq7851 := identityset.Address(29)
	eip7702 := identityset.Address(30)
	plainContract := identityset.Address(31)

	setupSM := func(t *testing.T) protocol.StateManager {
		t.Helper()
		sm := testdb.NewMockStateManager(gomock.NewController(t))
		initCtx := protocol.WithFeatureCtx(protocol.WithBlockCtx(
			genesis.WithGenesisContext(protocol.WithRegistry(context.Background(), registry), g),
			protocol.BlockCtx{},
		))
		r.NoError(reward.CreateGenesisStates(initCtx, sm))

		sAcct, err := state.NewAccount()
		r.NoError(err)
		r.NoError(sAcct.AddBalance(big.NewInt(1_000_000)))
		r.NoError(accountutil.StoreAccount(sm, sender, sAcct))

		storeWithCode := func(addrIdx int, code []byte) {
			addr := identityset.Address(addrIdx)
			ch := hash.Hash256b(code)
			acct, err := state.NewAccount()
			r.NoError(err)
			acct.CodeHash = ch[:]
			r.NoError(accountutil.StoreAccount(sm, addr, acct))
			_, err = sm.PutState(protocol.SerializableBytes(code), protocol.NamespaceOption(state.CodeKVNameSpace), protocol.KeyOption(ch[:]))
			r.NoError(err)
		}
		impl := identityset.Address(27).Bytes()
		// 23-byte 0xef0101 || impl (EIP-7851 permanent PQ delegation)
		storeWithCode(29, append([]byte{0xef, 0x01, 0x01}, impl...))
		// 23-byte 0xef0100 || impl (EIP-7702 revocable delegation)
		storeWithCode(30, append([]byte{0xef, 0x01, 0x00}, impl...))
		// Regular smart contract (STOP)
		storeWithCode(31, []byte{0x00})
		return sm
	}

	runTransfer := func(sm protocol.StateManager, height uint64, nonce uint64, to string, amt int64) *action.Receipt {
		tsf := action.NewTransfer(big.NewInt(amt), to, nil)
		elp := (&action.EnvelopeBuilder{}).SetNonce(nonce).SetGasLimit(10_000).SetGasPrice(big.NewInt(0)).SetAction(tsf).Build()
		ctx := genesis.WithGenesisContext(protocol.WithRegistry(context.Background(), registry), g)
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
			BlockHeight: height,
			Producer:    identityset.Address(27),
			GasLimit:    10_000_000,
		})
		ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{
			Caller:       sender,
			IntrinsicGas: 10_000,
			ActionHash:   hash.Hash256{byte(nonce)},
		})
		ctx = protocol.WithFeatureCtx(ctx)
		rcpt, err := p.Handle(ctx, elp, sm)
		r.NoError(err)
		return rcpt
	}

	// Pre-Atlantic (fork - 1): native transfer to 0xef0101 fails and does not credit recipient.
	preSM := setupSM(t)
	preRcpt := runTransfer(preSM, fork-1, 0, pq7851.String(), 500)
	r.Equal(uint64(iotextypes.ReceiptStatus_Failure), preRcpt.Status)
	preAcct, err := accountutil.LoadAccount(preSM, pq7851)
	r.NoError(err)
	r.Equal("0", preAcct.Balance.String())

	// Post-Atlantic (fork): native transfer to 0xef0101 succeeds and credits balance directly!
	postSM := setupSM(t)
	postRcpt := runTransfer(postSM, fork, 0, pq7851.String(), 500)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), postRcpt.Status)
	postAcct, err := accountutil.LoadAccount(postSM, pq7851)
	r.NoError(err)
	r.Equal("500", postAcct.Balance.String())

	// Post-Atlantic: regular contracts and 0xef0100 EIP-7702 contracts still fail native Transfer!
	r.Equal(uint64(iotextypes.ReceiptStatus_Failure), runTransfer(postSM, fork, 1, eip7702.String(), 500).Status)
	r.Equal(uint64(iotextypes.ReceiptStatus_Failure), runTransfer(postSM, fork, 2, plainContract.String(), 500).Status)

	// Post-Atlantic Erigon archive replay parity: ErigonWorkingSetStore does not
	// register CodeKVNameSpace (sm.State leaves code empty), so handleTransfer must
	// read code from Erigon's IntraBlockState when Erigon is primary.
	erigonBase := setupSM(t)
	// Wipe CodeKVNameSpace entry to reproduce ErigonWorkingSetStore.GetObject returning nil with empty code.
	pqAcct, err := accountutil.LoadAccount(erigonBase, pq7851)
	r.NoError(err)
	_, err = erigonBase.DelState(protocol.NamespaceOption(state.CodeKVNameSpace), protocol.KeyOption(pqAcct.CodeHash[:]))
	r.NoError(err)
	intra := erigonstate.New(emptyErigonReader{})
	impl := identityset.Address(27).Bytes()
	intra.CreateAccount(libcommon.BytesToAddress(pq7851.Bytes()), true)
	intra.SetCode(libcommon.BytesToAddress(pq7851.Bytes()), append([]byte{0xef, 0x01, 0x01}, impl...))
	erigonReplaySM := erigonPrimarySM{StateManager: erigonBase, intra: intra}
	erigonRcpt := runTransfer(erigonReplaySM, fork, 0, pq7851.String(), 777)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), erigonRcpt.Status)
	erigonGot, err := accountutil.LoadAccount(erigonReplaySM, pq7851)
	r.NoError(err)
	r.Equal("777", erigonGot.Balance.String())
}

type emptyErigonReader struct {
	erigonstate.StateReader
}

func (emptyErigonReader) ReadAccountData(libcommon.Address) (*accounts.Account, error) {
	return nil, nil
}

func (emptyErigonReader) ReadAccountIncarnation(libcommon.Address) (uint64, error) {
	return 0, nil
}

type erigonPrimarySM struct {
	protocol.StateManager
	intra *erigonstate.IntraBlockState
}

func (e erigonPrimarySM) Erigon() (*erigonstate.IntraBlockState, bool) {
	return e.intra, true
}

type failCodeReadSM struct {
	protocol.StateManager
	err error
}

func (f failCodeReadSM) State(s interface{}, opts ...protocol.StateOption) (uint64, error) {
	cfg := &protocol.StateConfig{}
	for _, opt := range opts {
		opt(cfg)
	}
	if cfg.Namespace == state.CodeKVNameSpace {
		return 0, f.err
	}
	return f.StateManager.State(s, opts...)
}

func TestNativeTransferCodeReadErrorPropagates(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	fork := g.YapBlockHeight + 10
	g.AtlanticBlockHeight = fork

	p := NewProtocol(rewarding.DepositGas)
	reward := rewarding.NewProtocol(g.Rewarding)
	registry := protocol.NewRegistry()
	r.NoError(reward.Register(registry))

	sm := testdb.NewMockStateManager(gomock.NewController(t))
	initCtx := protocol.WithFeatureCtx(protocol.WithBlockCtx(
		genesis.WithGenesisContext(protocol.WithRegistry(context.Background(), registry), g),
		protocol.BlockCtx{},
	))
	r.NoError(reward.CreateGenesisStates(initCtx, sm))

	sender := identityset.Address(28)
	pq7851 := identityset.Address(29)
	sAcct, err := state.NewAccount()
	r.NoError(err)
	r.NoError(sAcct.AddBalance(big.NewInt(1_000_000)))
	r.NoError(accountutil.StoreAccount(sm, sender, sAcct))

	code := append([]byte{0xef, 0x01, 0x01}, identityset.Address(27).Bytes()...)
	ch := hash.Hash256b(code)
	rAcct, err := state.NewAccount()
	r.NoError(err)
	rAcct.CodeHash = ch[:]
	r.NoError(accountutil.StoreAccount(sm, pq7851, rAcct))

	dbErr := errors.New("simulated local DB read failure")
	tsf := action.NewTransfer(big.NewInt(500), pq7851.String(), nil)
	elp := (&action.EnvelopeBuilder{}).SetNonce(0).SetGasLimit(10_000).SetGasPrice(big.NewInt(0)).SetAction(tsf).Build()
	ctx := genesis.WithGenesisContext(protocol.WithRegistry(context.Background(), registry), g)
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
		BlockHeight: fork,
		Producer:    identityset.Address(27),
		GasLimit:    10_000_000,
	})
	ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{
		Caller:       sender,
		IntrinsicGas: 10_000,
		ActionHash:   hash.Hash256{0xaa},
	})
	ctx = protocol.WithFeatureCtx(ctx)

	rcpt, err := p.Handle(ctx, elp, failCodeReadSM{StateManager: sm, err: dbErr})
	r.ErrorIs(err, dbErr, "non-ErrStateNotExist code read error must propagate rather than producing a failed receipt")
	r.Nil(rcpt)
}

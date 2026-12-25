// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"context"
	"math/big"
	"testing"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// TestWorkingSetLockedPQAccountCheck independently exercises WorkingSet's own
// EIP-7851 non-7702 code lock check in RunAction (P2-12 group 2) WITHOUT going
// through GenericValidator, proving removing the WorkingSet guard alone fails.
func TestWorkingSetLockedPQAccountCheck(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	fork := g.YapBlockHeight + 10
	g.AtlanticBlockHeight = fork

	reg := protocol.NewRegistry()
	baseCtx := protocol.WithRegistry(genesis.WithGenesisContext(context.Background(), g), reg)
	baseCtx = protocol.WithBlockchainCtx(baseCtx, protocol.BlockchainCtx{ChainID: 1, EvmNetworkID: 4689})

	sf, err := NewStateDB(DefaultConfig, db.NewMemKVStore(), SkipBlockValidationStateDBOption())
	r.NoError(err)
	r.NoError(sf.Start(baseCtx))
	defer func() { r.NoError(sf.Stop(baseCtx)) }()

	sender := identityset.Address(1)
	lockedCode := append([]byte{0xef, 0x01, 0x01}, identityset.Address(5).Bytes()...)
	lockedHash := hash.Hash256b(lockedCode)

	ecdsaElp := (&action.EnvelopeBuilder{}).
		SetNonce(0).
		SetGasLimit(100_000).
		SetGasPrice(big.NewInt(action.InitialBaseFee)).
		SetChainID(1).
		SetAction(action.NewTransfer(big.NewInt(1), identityset.Address(2).String(), nil)).
		Build()
	ecdsaSelp, err := action.Sign(ecdsaElp, identityset.PrivateKey(1))
	r.NoError(err)

	runAt := func(height uint64) error {
		ctx := protocol.WithBlockCtx(baseCtx, protocol.BlockCtx{
			BlockHeight: height,
			Producer:    identityset.Address(27),
			GasLimit:    50_000_000,
			BaseFee:     big.NewInt(action.InitialBaseFee),
		})
		ctx = protocol.WithFeatureCtx(ctx)
		ws, err := sf.(*stateDB).newWorkingSet(ctx, height)
		r.NoError(err)
		defer ws.Close()

		acc := &state.Account{Balance: new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))}
		acc.CodeHash = lockedHash[:]
		r.NoError(accountutil.StoreAccount(ws, sender, acc))
		_, err = ws.PutState(protocol.SerializableBytes(lockedCode), protocol.NamespaceOption(state.CodeKVNameSpace), protocol.KeyOption(lockedHash[:]))
		r.NoError(err)

		h, err := ecdsaSelp.Hash()
		r.NoError(err)
		intrinsic, err := ecdsaSelp.IntrinsicGas()
		r.NoError(err)
		ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{
			Caller:       sender,
			ActionHash:   h,
			GasPrice:     ecdsaSelp.GasPrice(),
			IntrinsicGas: intrinsic,
			Nonce:        ecdsaSelp.Nonce(),
		})
		_, err = ws.runAction(ctx, ecdsaSelp, false)
		return err
	}

	// Post-Atlantic: WorkingSet.runAction directly rejects ECDSA tx from 0xef0101 locked account!
	err = runAt(fork)
	r.ErrorIs(err, action.ErrInvalidSender, "WorkingSet must independently reject ECDSA tx from 0xef0101 locked account")

	// Pre-Atlantic: WorkingSet.runAction does NOT trigger the Atlantic lock rejection.
	errPre := runAt(fork - 1)
	r.NotErrorIs(errPre, action.ErrInvalidSender)
}

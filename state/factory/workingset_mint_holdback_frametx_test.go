// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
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

func TestMintHoldBackReasonFrameTx(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	g.ToBeEnabledBlockHeight = 10

	baseCtx := protocol.WithRegistry(genesis.WithGenesisContext(context.Background(), g), protocol.NewRegistry())
	sf, err := NewStateDB(DefaultConfig, db.NewMemKVStore(), SkipBlockValidationStateDBOption())
	r.NoError(err)
	r.NoError(sf.Start(baseCtx))
	defer func() { r.NoError(sf.Stop(baseCtx)) }()

	preCtx := protocol.WithFeatureCtx(protocol.WithBlockCtx(baseCtx, protocol.BlockCtx{BlockHeight: 9}))
	postCtx := protocol.WithFeatureCtx(protocol.WithBlockCtx(baseCtx, protocol.BlockCtx{BlockHeight: 10}))

	ws, err := sf.(*stateDB).newWorkingSet(postCtx, 10)
	r.NoError(err)
	defer ws.Close()

	sender := identityset.Address(1)
	acc := &state.Account{Balance: big.NewInt(0)}
	codeHash := hash.Hash256b(append([]byte{0xef, 0x01, 0x01}, identityset.Address(5).Bytes()...))
	acc.CodeHash = codeHash[:]
	r.NoError(accountutil.StoreAccount(ws, sender, acc))

	ethTx := types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   0,
		Sender:  common.BytesToAddress(sender.Bytes()),
		Fees: types.Fees{
			MaxFee:               uint256.NewInt(1_000_000),
			MaxPriorityFeePerGas: uint256.NewInt(1),
		},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, Value: new(uint256.Int), GasLimits: types.Limits{Execution: 50_000}},
		},
	})
	frameSelp, err := action.NewFrameTxSealedEnvelope(1, 4689, ethTx)
	r.NoError(err)
	ecdsaSelp, err := action.SignedTransfer(identityset.Address(2).String(), identityset.PrivateKey(1), 1, big.NewInt(1), nil, 100000, big.NewInt(0))
	r.NoError(err)

	// Pre-fork: both held back as delegated_sender.
	r.Equal("delegated_sender", ws.mintHoldBackReason(preCtx, frameSelp))
	r.Equal("delegated_sender", ws.mintHoldBackReason(preCtx, ecdsaSelp))

	// Post-fork: FrameTx from 0xef0101 account is NOT held back; ECDSA still is.
	r.Equal("", ws.mintHoldBackReason(postCtx, frameSelp))
	r.Equal("delegated_sender", ws.mintHoldBackReason(postCtx, ecdsaSelp))
}

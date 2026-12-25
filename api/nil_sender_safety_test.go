// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"math/big"
	"testing"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestValidateReplayDeployerNilSender(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()

	tsf := action.NewTransfer(big.NewInt(1), identityset.Address(1).String(), nil)
	elp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasLimit(100000).SetGasPrice(big.NewInt(1)).SetAction(tsf).Build()

	// Unprotected envelope without a sender public key must return InvalidArgument without panicking.
	unprotectedNilSender := action.FakeSealWithEncoding(elp, nil, iotextypes.Encoding_ETHEREUM_UNPROTECTED)
	r.False(unprotectedNilSender.Protected())
	r.Nil(unprotectedNilSender.SenderAddress())

	err := validateReplayDeployer(g, unprotectedNilSender)
	r.Error(err)
	r.Equal(codes.InvalidArgument, status.Code(err))
	r.ErrorContains(err, "replay deployer missing")

	// Protected envelope without a sender public key passes the replay-deployer check.
	protectedNilSender := action.FakeSeal(elp, nil)
	r.True(protectedNilSender.Protected())
	r.NoError(validateReplayDeployer(g, protectedNilSender))

	// Unprotected envelope with a non-whitelisted sender is rejected with its hex address.
	unprotectedSender := action.FakeSealWithEncoding(elp, identityset.PrivateKey(1).PublicKey(), iotextypes.Encoding_ETHEREUM_UNPROTECTED)
	err = validateReplayDeployer(g, unprotectedSender)
	r.Error(err)
	r.Equal(codes.InvalidArgument, status.Code(err))
	r.ErrorContains(err, "not whitelisted")
}

func TestResolveTraceCallerNilSender(t *testing.T) {
	r := require.New(t)
	tsf := action.NewTransfer(big.NewInt(1), identityset.Address(1).String(), nil)
	elp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasLimit(100000).SetGasPrice(big.NewInt(1)).SetAction(tsf).Build()

	nilSenderAct := action.FakeSeal(elp, nil)
	caller, err := resolveTraceCaller(nilSenderAct)
	r.Nil(caller)
	r.Error(err)
	r.Equal(codes.Internal, status.Code(err))
	r.ErrorContains(err, "failed to resolve transaction sender")

	validAct := action.FakeSeal(elp, identityset.PrivateKey(1).PublicKey())
	caller, err = resolveTraceCaller(validAct)
	r.NoError(err)
	r.Equal(identityset.Address(1).String(), caller.String())
}

func TestGetReceiptResultMarshalJSONNilSender(t *testing.T) {
	r := require.New(t)
	obj := &getReceiptResult{
		blockHash: _testBlkHash,
		receipt: &action.Receipt{
			Status:      1,
			BlockHeight: 1,
			ActionHash:  _testTxHash,
			GasConsumed: 21000,
			TxIndex:     0,
		},
		from: nil,
	}
	raw, err := obj.MarshalJSON()
	r.Nil(raw)
	r.ErrorIs(err, errInvalidObject)

	// Confirm non-nil sender marshals cleanly.
	obj.from = _testSenderIoAddr
	raw, err = obj.MarshalJSON()
	r.NoError(err)
	r.Contains(string(raw), _testSenderIoAddr.Hex())
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestFrameTxMintGasIncludesNativeProofAndFastVerify(t *testing.T) {
	r := require.New(t)
	const chainID = 4689
	const proofGas, approvalGas, expiryGas = 20_000, 40_000, 5_000
	expiry := time.Unix(1_800_000_000, 0)
	g := genesis.TestDefault()
	g.AtlanticBlockHeight = g.YapBlockHeight + 10
	height := g.AtlanticBlockHeight
	sm, err := initMockStateManager(gomock.NewController(t))
	r.NoError(err)
	sm.EXPECT().Height().Return(height, nil).AnyTimes()
	key, err := crypto.ToECDSA(common.LeftPadBytes([]byte{1}, 32))
	r.NoError(err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	senderAddr, err := address.FromBytes(sender.Bytes())
	r.NoError(err)
	acct, err := accountutil.LoadOrCreateAccount(sm, senderAddr)
	r.NoError(err)
	r.NoError(acct.AddBalance(big.NewInt(1_000_000_000_000)))
	r.NoError(accountutil.StoreAccount(sm, senderAddr, acct))

	ctx := genesis.WithGenesisContext(context.Background(), g)
	ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{EvmNetworkID: chainID})
	ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: senderAddr})
	ctx = WithHelperCtx(ctx, HelperContext{})
	blockContext := func(ts time.Time) context.Context {
		return protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, protocol.BlockCtx{
			BlockHeight: height, BlockTimeStamp: ts, Producer: identityset.Address(1), GasLimit: 50_000_000,
		}))
	}
	expiryVerifier := params.FrameTxExpiryVerifier
	expiryAddr, err := address.FromBytes(expiryVerifier.Bytes())
	r.NoError(err)
	r.NoError(DeploySystemContracts(blockContext(expiry), sm, []address.Address{expiryAddr}, [][]byte{params.FrameTxExpiryVerifierCode}))
	secp := params.Secp256k1VerifierAddress
	ftx := &types.FrameTx{
		ChainID: uint256.NewInt(chainID), Nonce: acct.PendingNonce(), Sender: sender,
		Fees: types.Fees{MaxFee: uint256.NewInt(1_000_000_000), MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &secp, GasLimits: types.Limits{Execution: proofGas}, Value: new(uint256.Int), Data: make([]byte, 129)},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: approvalGas}, Value: new(uint256.Int)},
			{Mode: types.ModeVerify, Target: &expiryVerifier, GasLimits: types.Limits{Execution: expiryGas}, Value: new(uint256.Int), Data: expiryData(expiry.Unix())},
		},
	}
	copy(ftx.Frames[0].Data, types.AddressClaimKey(sender).Bytes())
	sig, err := crypto.Sign(ftx.SigHash().Bytes(), key)
	r.NoError(err)
	ftx.Frames[0].Data[64] = sig[64]
	copy(ftx.Frames[0].Data[65:], sig[:64])
	act, err := action.NewFrameTxSealedEnvelope(1, chainID, types.NewTx(ftx))
	r.NoError(err)

	var observed uint64
	mintCtx := WithFrameTxMintGasObserver(WithBlockProductionCtx(blockContext(expiry.Add(time.Second))), func(gas uint64) { observed = gas })
	_, err = ExecuteFrameTx(mintCtx, sm, act.Envelope)
	r.ErrorIs(err, vm.ErrFrameTxVerifyFailed)
	charged, ok := FrameTxFailedPrefixGas(err)
	r.True(ok)
	r.Equal(charged, observed)

	// The same normal signed transaction succeeds before expiry. Its native
	// PROOF and fast VERIFY receipts are the completed stages of the failed run.
	receipt, err := ExecuteFrameTx(blockContext(expiry), sm, act.Envelope)
	r.NoError(err)
	r.EqualValues(proofGas, receipt.FrameReceipts[0].GasUsed)
	fast := receipt.FrameReceipts[1].GasUsed
	r.Positive(fast)
	r.Less(fast, uint64(approvalGas))
	r.Equal(proofGas+fast+expiryGas, charged, "the failed stage has no VM receipt and uses its declaration")

	observed = 0
	_, err = ExecuteFrameTx(mintCtx, sm, act.Envelope)
	r.ErrorIs(err, vm.ErrFrameTxNonceMismatch)
	_, ok = FrameTxFailedPrefixGas(err)
	r.False(ok, "pre-execution rejection did not start a frame")
	r.Zero(observed)
}

func TestFrameTxMintGasSaturatesAndIgnoresUnstartedFrames(t *testing.T) {
	r := require.New(t)
	fc := &vm.FrameContext{
		Frames: []types.Frame{
			{GasLimits: types.Limits{Execution: math.MaxUint64 - 9}},
			{GasLimits: types.Limits{Execution: 20}},
			{GasLimits: types.Limits{Execution: 30}},
		},
		Receipts: []types.FrameReceipt{{GasUsed: 10}},
	}
	r.EqualValues(30, mintFrameGas(fc, 1))
	r.EqualValues(10, mintFrameGas(fc, 0))
	fc.Receipts = nil
	r.EqualValues(uint64(math.MaxUint64), mintFrameGas(fc, 1))
}

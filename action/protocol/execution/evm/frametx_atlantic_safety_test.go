// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	libcommon "github.com/erigontech/erigon-lib/common"
	erigonstate "github.com/erigontech/erigon/core/state"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestAtlanticAtomicBatchRollbackAndCanSetDelegation(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	fork := g.YapBlockHeight + 10
	g.AtlanticBlockHeight = fork
	const evmChainID = uint64(4689)

	sm, err := initMockStateManager(gomock.NewController(t))
	r.NoError(err)
	sm.EXPECT().Height().Return(fork, nil).AnyTimes()

	deployer := identityset.Address(27)
	deployerAcc, err := accountutil.LoadOrCreateAccount(sm, deployer)
	r.NoError(err)
	r.NoError(deployerAcc.AddBalance(big.NewInt(1_000_000_000_000)))
	r.NoError(accountutil.StoreAccount(sm, deployer, deployerAcc))

	aliceECDSA, err := crypto.GenerateKey()
	r.NoError(err)
	aliceEth := crypto.PubkeyToAddress(aliceECDSA.PublicKey)
	aliceIo, err := address.FromBytes(aliceEth.Bytes())
	r.NoError(err)
	aliceAcc, err := accountutil.LoadOrCreateAccount(sm, aliceIo)
	r.NoError(err)
	r.NoError(aliceAcc.AddBalance(big.NewInt(100_000_000_000)))
	r.NoError(accountutil.StoreAccount(sm, aliceIo, aliceAcc))

	var guardErr error
	mkCtx := func(height uint64, caller address.Address, actHash hash.Hash256) context.Context {
		ctx := genesis.WithGenesisContext(context.Background(), g)
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
			BlockHeight:    height,
			BlockTimeStamp: time.Unix(1_760_000_000+int64(height)*3, 0),
			Producer:       identityset.Address(1),
			GasLimit:       50_000_000,
		})
		ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{EvmNetworkID: uint32(evmChainID)})
		ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{
			Caller:     caller,
			ActionHash: actHash,
			GasPrice:   big.NewInt(10),
			Nonce:      1,
		})
		ctx = WithHelperCtx(ctx, HelperContext{
			GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
			DepositGasFunc: func(context.Context, protocol.StateManager, *big.Int, ...protocol.DepositOption) ([]*action.TransactionLog, error) {
				return nil, nil
			},
			CanSetDelegation: func(_ context.Context, _ protocol.StateReader, _, _ common.Address) error {
				return guardErr
			},
		})
		return protocol.WithFeatureCtx(ctx)
	}

	postCtx := mkCtx(fork, deployer, hash.Hash256{0x01})
	adapterAddr := deployContractViaExecute(t, postCtx, sm, deployer, pq.MustDecodeHex(pq.PQProofVerifierAdapterBin))
	frameOpsAddr := deployContractViaExecute(t, postCtx, sm, deployer, pq.MustDecodeHex(pq.EIP8141FrameOpsBin))
	type keySpec struct {
		AlgID  uint16 `abi:"algID"`
		PubKey []byte `abi:"pubKey"`
	}
	accountABI := pq.IoTeXPQAccountABI()
	singletonArgs, err := accountABI.Pack("", adapterAddr, frameOpsAddr, keySpec{}, keySpec{}, false, uint64(0), []byte{}, []byte{})
	r.NoError(err)
	singletonAddr := deployContractViaExecute(t, postCtx, sm, deployer, append(pq.MustDecodeHex(pq.IoTeXPQAccountBin), singletonArgs...))

	signUpgrade := func(nonce uint64, target common.Address, initCalldata []byte, atomic bool) *types.FrameTx {
		setDelegateData := append(append([]byte(nil), types.FrameTxSetDelegateSelector...), target.Bytes()...)
		protoSecp := params.Secp256k1VerifierAddress
		var batchFlag uint64
		if atomic {
			batchFlag = types.AtomicBatchFlag
		}
		frames := []types.Frame{
			{Mode: types.ModeProof, Target: &protoSecp, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: make([]byte, 64+65)},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
			{Mode: types.ModeSender, Flags: batchFlag, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: setDelegateData},
		}
		if initCalldata != nil {
			frames = append(frames, types.Frame{
				Mode: types.ModeSender, GasLimits: types.Limits{Execution: 2_000_000}, Value: new(uint256.Int), Data: initCalldata,
			})
		}
		ftx := &types.FrameTx{
			ChainID: uint256.NewInt(evmChainID),
			Nonce:   nonce,
			Sender:  aliceEth,
			Fees:    types.Fees{MaxFee: uint256.NewInt(500_000_000), MaxPriorityFeePerGas: uint256.NewInt(2)},
			Frames:  frames,
		}
		copy(ftx.Frames[0].Data[:32], types.AddressClaimKey(aliceEth).Bytes())
		sig, err := crypto.Sign(ftx.SigHash().Bytes(), aliceECDSA)
		r.NoError(err)
		ftx.Frames[0].Data[64] = sig[64]
		copy(ftx.Frames[0].Data[65:129], sig[:64])
		return ftx
	}

	run := func(height uint64, ftx *types.FrameTx) (*action.Receipt, error) {
		selp, err := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), types.NewTx(ftx))
		r.NoError(err)
		h, err := selp.Hash()
		r.NoError(err)
		return ExecuteFrameTx(mkCtx(height, aliceIo, h), sm, selp.Envelope)
	}

	// (1) CanSetDelegation blocks SET_DELEGATE when account holds native staking/candidate/rewards.
	guardErr = errors.New("account owns active native staking buckets")
	rcpt, err := run(fork, signUpgrade(0, singletonAddr, nil, false))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Failure), rcpt.Status)
	code, err := ReadContractCode(postCtx, sm, aliceIo)
	r.NoError(err)
	r.Empty(code, "blocked account must remain codeless")

	// (2) Self-target and precompile-target SET_DELEGATE are always blocked even when guardErr == nil.
	guardErr = nil
	rcpt, err = run(fork+1, signUpgrade(1, aliceEth, nil, false))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Failure), rcpt.Status)
	code, err = ReadContractCode(postCtx, sm, aliceIo)
	r.NoError(err)
	r.Empty(code)

	rcpt, err = run(fork+2, signUpgrade(2, PQVerifierPrecompileAddr, nil, false))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Failure), rcpt.Status)
	code, err = ReadContractCode(postCtx, sm, aliceIo)
	r.NoError(err)
	r.Empty(code)

	// (3) AtomicBatchFlag: if initializeSingle reverts (bad PoP signature), the
	// 0xef0101 delegation from frame 2 MUST roll back atomically!
	mlPK, mlSK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	r.NoError(err)
	mlInfo, err := pqcrypto.Lookup(pqcrypto.AlgMLDSA65)
	r.NoError(err)
	deadline := uint64(2_000_000_000)
	badPop := make([]byte, mlInfo.SignatureSize)
	badInitData, err := accountABI.Pack("initializeSingle", uint16(pqcrypto.AlgMLDSA65), mlPK, deadline, badPop)
	r.NoError(err)
	rcpt, err = run(fork+3, signUpgrade(3, singletonAddr, badInitData, true))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Failure), rcpt.Status)
	code, err = ReadContractCode(postCtx, sm, aliceIo)
	r.NoError(err)
	r.Empty(code, "AtomicBatchFlag must roll back 0xef0101 when initializeSingle reverts")

	// (4) AtomicBatchFlag with valid PoP signature installs 0xef0101 + PQ key atomically!
	bHash := pqBundleHash(pqcrypto.AlgMLDSA65, mlPK, 0, nil)
	digest := pqInitDigest(evmChainID, aliceEth, bHash, false, 0, deadline)
	goodPop, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, mlSK, digest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
	r.NoError(err)
	goodInitData, err := accountABI.Pack("initializeSingle", uint16(pqcrypto.AlgMLDSA65), mlPK, deadline, goodPop)
	r.NoError(err)
	rcpt, err = run(fork+4, signUpgrade(4, singletonAddr, goodInitData, true))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)
	code, err = ReadContractCode(postCtx, sm, aliceIo)
	r.NoError(err)
	r.Equal(types.AddressToEIP7851Delegation(singletonAddr), code)
}

func TestErigonIncarnationForkGateAndSnapshotRollback(t *testing.T) {
	r := require.New(t)
	eoa := common.HexToAddress("0x2222222222222222222222222222222222222222")
	impl := common.HexToAddress("0x3333333333333333333333333333333333333333")
	delegation := types.AddressToEIP7851Delegation(impl)

	// Pre-Atlantic (enableHegotaPQ = false): SetCode leaves Erigon incarnation at 0.
	preSM, err := initMockStateManager(gomock.NewController(t))
	r.NoError(err)
	preIntra := erigonstate.New(emptyAccountReader{})
	preBase, err := NewStateDBAdapter(preSM, 5, hash.Hash256{0x10})
	r.NoError(err)
	preErigon := NewErigonStateDBAdapter(preBase, preIntra)
	preErigon.SetCode(eoa, delegation, tracing.CodeChangeUnspecified)
	r.Equal(uint64(0), preIntra.GetIncarnation(libcommon.Address(eoa)))

	// Post-Atlantic (enableHegotaPQ = true): SetCode bumps incarnation 0 -> 1,
	// and RevertToSnapshot restores incarnation back to 0 alongside code.
	postSM, err := initMockStateManager(gomock.NewController(t))
	r.NoError(err)
	postIntra := erigonstate.New(emptyAccountReader{})
	postBase, err := NewStateDBAdapter(postSM, 10, hash.Hash256{0x11}, EnableHegotaPQOption())
	r.NoError(err)
	postErigon := NewErigonStateDBAdapter(postBase, postIntra)

	snap := postErigon.Snapshot()
	postErigon.SetCode(eoa, delegation, tracing.CodeChangeUnspecified)
	r.Equal(uint64(1), postIntra.GetIncarnation(libcommon.Address(eoa)))
	r.Equal(delegation, postErigon.GetCode(eoa))

	postErigon.RevertToSnapshot(snap)
	r.Equal(uint64(0), postIntra.GetIncarnation(libcommon.Address(eoa)))
	r.Empty(postErigon.GetCode(eoa))
}

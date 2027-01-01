// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"math/big"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestParseFrameTxAdmissionMode(t *testing.T) {
	r := require.New(t)

	for _, tc := range []struct {
		raw  string
		want FrameTxAdmissionMode
	}{
		{"", FrameTxAdmissionModeAll},
		{"all", FrameTxAdmissionModeAll},
		{"ALL", FrameTxAdmissionModeAll},
		{"official", FrameTxAdmissionModeOfficial},
		{"Official", FrameTxAdmissionModeOfficial},
		{"off", FrameTxAdmissionModeOff},
		{" OFF ", FrameTxAdmissionModeOff},
	} {
		got, err := ParseFrameTxAdmissionMode(tc.raw)
		r.NoError(err, "raw=%q", tc.raw)
		r.Equal(tc.want, got)
	}

	for _, invalid := range []string{"none", "strict", "on", "paymaster"} {
		_, err := ParseFrameTxAdmissionMode(invalid)
		r.Error(err, "raw=%q", invalid)
	}
}

type countingWorkingSetProvider struct {
	sm    protocol.StateManager
	calls atomic.Int32
}

func (p *countingWorkingSetProvider) WorkingSet(context.Context) (protocol.StateManagerWithCloser, error) {
	p.calls.Add(1)
	return noopCloserSM{p.sm}, nil
}

func TestFrameTxAdmissionPolicyModes(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	fork := g.YapBlockHeight + 10
	g.AtlanticBlockHeight = fork
	const evmChainID = uint64(4689)

	sm, err := initMockStateManager(gomock.NewController(t))
	r.NoError(err)
	sm.EXPECT().Height().Return(fork, nil).AnyTimes()

	noopDeposit := func(context.Context, protocol.StateManager, *big.Int, ...protocol.DepositOption) ([]*action.TransactionLog, error) {
		return nil, nil
	}
	tipTime := time.Unix(1_800_000_000, 0)
	deployer := identityset.Address(27)
	deployerAcc, err := accountutil.LoadOrCreateAccount(sm, deployer)
	r.NoError(err)
	r.NoError(deployerAcc.AddBalance(big.NewInt(1_000_000_000_000)))
	r.NoError(accountutil.StoreAccount(sm, deployer, deployerAcc))

	setupCtx := buildHegotaTestCtx(g, fork, deployer, big.NewInt(10), noopDeposit)
	adapterAddr := deployContractViaExecute(t, setupCtx, sm, deployer, pq.MustDecodeHex(pq.PQProofVerifierAdapterBin))
	frameOpsAddr := deployContractViaExecute(t, setupCtx, sm, deployer, pq.MustDecodeHex(pq.EIP8141FrameOpsBin))

	type keySpec struct {
		AlgID  uint16 `abi:"algID"`
		PubKey []byte `abi:"pubKey"`
	}
	accountABI := pq.IoTeXPQAccountABI()
	singletonArgs, err := accountABI.Pack("", adapterAddr, frameOpsAddr, keySpec{}, keySpec{}, false, uint64(0), []byte{}, []byte{})
	r.NoError(err)
	singletonAddr := deployContractViaExecute(t, setupCtx, sm, deployer, append(pq.MustDecodeHex(pq.IoTeXPQAccountBin), singletonArgs...))

	// Generate ML-DSA-65 keypair and deploy a direct native IoTeXPQAccount via
	// IoTeXPQAccountFactory.deploySingle with a real PoP signature.
	mlPK, mlSK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	r.NoError(err)
	factoryABI := pq.IoTeXPQAccountFactoryABI()
	factoryArgs, err := factoryABI.Pack("", adapterAddr, frameOpsAddr)
	r.NoError(err)
	factoryAddr := deployContractViaExecute(t, setupCtx, sm, deployer, append(pq.MustDecodeHex(pq.IoTeXPQAccountFactoryBin), factoryArgs...))
	factoryIo, err := address.FromBytes(factoryAddr.Bytes())
	r.NoError(err)

	userSalt := common.HexToHash("0x0000000000000000000000000000000000000000000000000000000000000042")
	compCD, err := factoryABI.Pack("computeSingleAddress", uint16(pqcrypto.AlgMLDSA65), mlPK, userSalt)
	r.NoError(err)
	deployerAccNow, err := accountutil.LoadAccount(sm, deployer)
	r.NoError(err)
	compElp := (&action.EnvelopeBuilder{}).
		SetNonce(deployerAccNow.PendingNonceConsideringFreshAccount()).
		SetGasPrice(big.NewInt(20)).
		SetGasLimit(5_000_000).
		SetAction(action.NewExecution(factoryIo.String(), big.NewInt(0), compCD)).
		Build()
	compOut, compRec, err := ExecuteContract(setupCtx, sm, compElp)
	r.NoError(err)
	r.Equal(uint64(1), compRec.Status)
	compVals, err := factoryABI.Unpack("computeSingleAddress", compOut)
	r.NoError(err)
	directAccountAddr := compVals[0].(common.Address)

	directDeadline := fork + 100
	directBHash := pqBundleHash(pqcrypto.AlgMLDSA65, mlPK, 0, nil)
	directInitDigest := pqInitDigest(evmChainID, directAccountAddr, directBHash, false, 0, directDeadline)
	directPoP, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, mlSK, directInitDigest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
	r.NoError(err)
	deploySingleCD, err := factoryABI.Pack("deploySingle", uint16(pqcrypto.AlgMLDSA65), mlPK, directDeadline, directPoP, userSalt)
	r.NoError(err)
	deployerAccNow, err = accountutil.LoadAccount(sm, deployer)
	r.NoError(err)
	depSingleElp := (&action.EnvelopeBuilder{}).
		SetNonce(deployerAccNow.PendingNonceConsideringFreshAccount()).
		SetGasPrice(big.NewInt(20)).
		SetGasLimit(10_000_000).
		SetAction(action.NewExecution(factoryIo.String(), big.NewInt(0), deploySingleCD)).
		Build()
	depOut, depRec, err := ExecuteContract(setupCtx, sm, depSingleElp)
	r.NoError(err)
	r.Equal(uint64(1), depRec.Status)
	depVals, err := factoryABI.Unpack("deploySingle", depOut)
	r.NoError(err)
	r.Equal(directAccountAddr, depVals[0].(common.Address))

	fundAccount := func(ethAddr common.Address) address.Address {
		ioAddr, cerr := address.FromBytes(ethAddr.Bytes())
		r.NoError(cerr)
		acc, cerr := accountutil.LoadOrCreateAccount(sm, ioAddr)
		r.NoError(cerr)
		r.NoError(acc.AddBalance(big.NewInt(100_000_000_000)))
		r.NoError(accountutil.StoreAccount(sm, ioAddr, acc))
		return ioAddr
	}
	deployCode := func(ethAddr common.Address, code []byte) {
		ioAddr := fundAccount(ethAddr)
		r.NoError(DeploySystemContracts(setupCtx, sm, []address.Address{ioAddr}, [][]byte{code}))
	}
	fundAccount(directAccountAddr)

	// Initialize helper for delegated accounts via initializeSingle.
	initDelegatedPQAccount := func(acctEth common.Address, delegationCode []byte) {
		deployCode(acctEth, delegationCode)
		deadline := fork + 100
		bHash := pqBundleHash(pqcrypto.AlgMLDSA65, mlPK, 0, nil)
		initDigest := pqInitDigest(evmChainID, acctEth, bHash, false, 0, deadline)
		popSig, serr := pqcrypto.Sign(pqcrypto.AlgMLDSA65, mlSK, initDigest.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(serr)
		initCD, serr := accountABI.Pack("initializeSingle", uint16(pqcrypto.AlgMLDSA65), mlPK, deadline, popSig)
		r.NoError(serr)
		ioAddr, serr := address.FromBytes(acctEth.Bytes())
		r.NoError(serr)
		acc, serr := accountutil.LoadAccount(sm, ioAddr)
		r.NoError(serr)
		elp := (&action.EnvelopeBuilder{}).
			SetNonce(acc.PendingNonceConsideringFreshAccount()).
			SetGasPrice(big.NewInt(20)).
			SetGasLimit(5_000_000).
			SetAction(action.NewExecution(ioAddr.String(), big.NewInt(0), initCD)).
			Build()
		initCtx := buildHegotaTestCtx(g, fork, ioAddr, big.NewInt(10), noopDeposit)
		_, rec, serr := ExecuteContract(initCtx, sm, elp)
		r.NoError(serr)
		r.Equal(uint64(1), rec.Status)
	}

	// EIP-7702 (0xef0100) and EIP-7851 (0xef0101) delegated official IoTeXPQAccounts.
	deleg7702Eth := common.HexToAddress("0x0000000000000000000000000000000000007702")
	deleg7851Eth := common.HexToAddress("0x0000000000000000000000000000000000007851")
	initDelegatedPQAccount(deleg7702Eth, types.AddressToDelegation(singletonAddr))
	initDelegatedPQAccount(deleg7851Eth, types.AddressToEIP7851Delegation(singletonAddr))

	// Chained delegation: chainEth -> 0xef0100 || deleg7702Eth -> 0xef0100 || singletonAddr.
	chainedEth := common.HexToAddress("0x000000000000000000000000000000000000c111")
	deployCode(chainedEth, types.AddressToDelegation(deleg7702Eth))

	// Custom VERIFY contracts (self-approver, execution-only approver, payment-only approver).
	approveCode := func(scope uint64) []byte {
		return []byte{byte(vm.PUSH1), byte(scope), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE)}
	}
	customSelfEth := common.HexToAddress("0x000000000000000000000000000000000000c501")
	customExecEth := common.HexToAddress("0x000000000000000000000000000000000000c502")
	customPayerEth := common.HexToAddress("0x000000000000000000000000000000000000c503")
	deployCode(customSelfEth, approveCode(types.ApproveExecutionAndPayment))
	deployCode(customExecEth, approveCode(types.ApproveExecution))
	deployCode(customPayerEth, approveCode(types.ApprovePayment))

	// Tampered IoTeXPQAccount whose frameOps immutable points at a non-official contract.
	tamperedAccountEth := common.HexToAddress("0x000000000000000000000000000000000000bad1")
	deployCode(tamperedAccountEth, pq.IoTeXPQAccountRuntimeCodeWithImmutables(
		tamperedAccountEth,
		common.BytesToAddress(deployer.Bytes()),
		adapterAddr,
		customSelfEth,
	))

	// Fresh codeless EOA.
	eoaKey, err := crypto.GenerateKey()
	r.NoError(err)
	eoaEth := crypto.PubkeyToAddress(eoaKey.PublicKey)
	fundAccount(eoaEth)

	// Custom PROOF verifier contract (non-official target).
	customProofEth := common.HexToAddress("0x000000000000000000000000000000000000c504")
	deployCode(customProofEth, []byte{byte(vm.STOP)})

	validateCall, err := accountABI.Pack("validateFrame", uint8(types.ApproveExecutionAndPayment))
	r.NoError(err)
	validateExecOnlyCall, err := accountABI.Pack("validateFrame", uint8(types.ApproveExecution))
	r.NoError(err)
	mlInfo, err := pqcrypto.Lookup(pqcrypto.AlgMLDSA65)
	r.NoError(err)
	bobEth := common.HexToAddress("0x000000000000000000000000000000000000b0b9")

	signOfficialPQTx := func(sender common.Address, nonce uint64, extraFrames ...types.Frame) *action.SealedEnvelope {
		frames := []types.Frame{
			{
				Mode:      types.ModeProof,
				Target:    &adapterAddr,
				GasLimits: types.Limits{Execution: 300_000},
				Value:     new(uint256.Int),
				Data:      buildPQProofFrameData(pqcrypto.AlgMLDSA65, mlPK, make([]byte, mlInfo.SignatureSize)),
			},
			{
				Mode:      types.ModeVerify,
				Flags:     types.ApproveExecutionAndPayment,
				GasLimits: types.Limits{Execution: 100_000},
				Value:     new(uint256.Int),
				Data:      validateCall,
			},
			{
				Mode:      types.ModeSender,
				Target:    &bobEth,
				GasLimits: types.Limits{Execution: 50_000},
				Value:     uint256.NewInt(1),
			},
		}
		if len(extraFrames) > 0 {
			frames = extraFrames
		}
		ftx := &types.FrameTx{
			ChainID: uint256.NewInt(evmChainID),
			Nonce:   nonce,
			Sender:  sender,
			Fees:    types.Fees{MaxFee: uint256.NewInt(500_000_000), MaxPriorityFeePerGas: uint256.NewInt(2)},
			Frames:  frames,
		}
		if frames[0].Mode == types.ModeProof && frames[0].ResolvedTarget(sender) == adapterAddr {
			sig, serr := pqcrypto.Sign(pqcrypto.AlgMLDSA65, mlSK, ftx.SigHash().Bytes(), []byte("IoTeX-PQ-FrameTx-v1"))
			r.NoError(serr)
			ftx.Frames[0].Data = buildPQProofFrameData(pqcrypto.AlgMLDSA65, mlPK, sig)
		}
		selp, serr := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), types.NewTx(ftx))
		r.NoError(serr)
		return selp
	}

	signEOAFrameTx := func(bodyFrames ...types.Frame) *action.SealedEnvelope {
		secpV := params.Secp256k1VerifierAddress
		frames := []types.Frame{
			{Mode: types.ModeProof, Target: &secpV, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: make([]byte, 64+65)},
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
		}
		frames = append(frames, bodyFrames...)
		ftx := &types.FrameTx{
			ChainID: uint256.NewInt(evmChainID),
			Nonce:   0,
			Sender:  eoaEth,
			Fees:    types.Fees{MaxFee: uint256.NewInt(500_000_000), MaxPriorityFeePerGas: uint256.NewInt(2)},
			Frames:  frames,
		}
		copy(ftx.Frames[0].Data[:32], types.AddressClaimKey(eoaEth).Bytes())
		sig, serr := crypto.Sign(ftx.SigHash().Bytes(), eoaKey)
		r.NoError(serr)
		ftx.Frames[0].Data[64] = sig[64]
		copy(ftx.Frames[0].Data[65:129], sig[:64])
		selp, serr := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), types.NewTx(ftx))
		r.NoError(serr)
		return selp
	}

	makeCustomTx := func(sender common.Address, nonce uint64, payer *common.Address) *action.SealedEnvelope {
		frames := []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
			{Mode: types.ModeSender, Target: &bobEth, GasLimits: types.Limits{Execution: 21_000}, Value: new(uint256.Int)},
		}
		if payer != nil {
			frames = []types.Frame{
				{Mode: types.ModeVerify, Flags: types.ApproveExecution, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
				{Mode: types.ModeVerify, Target: payer, Flags: types.ApprovePayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
				{Mode: types.ModeSender, Target: &bobEth, GasLimits: types.Limits{Execution: 21_000}, Value: new(uint256.Int)},
			}
		}
		selp, serr := action.NewFrameTxSealedEnvelope(1, uint32(evmChainID), types.NewTx(&types.FrameTx{
			ChainID: uint256.NewInt(evmChainID),
			Nonce:   nonce,
			Sender:  sender,
			Fees:    types.Fees{MaxFee: uint256.NewInt(500_000_000), MaxPriorityFeePerGas: uint256.NewInt(2)},
			Frames:  frames,
		}))
		r.NoError(serr)
		return selp
	}

	admitCtx := protocol.WithFeatureCtx(protocol.WithBlockCtx(
		genesis.WithGenesisContext(context.Background(), g),
		protocol.BlockCtx{BlockHeight: fork, BlockTimeStamp: tipTime},
	))

	newVal := func(mode FrameTxAdmissionMode) (*countingWorkingSetProvider, interface {
		Validate(context.Context, *action.SealedEnvelope) error
		ValidateWithGas(context.Context, *action.SealedEnvelope) (uint64, error)
		FrameTxAdmissionMode() FrameTxAdmissionMode
	}) {
		prov := &countingWorkingSetProvider{sm: sm}
		v := NewFrameTxAdmissionValidator(
			prov,
			uint32(evmChainID),
			WithAdmissionBlockInfo(
				func() time.Time { return tipTime },
				func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
			),
			WithAdmissionMode(mode),
		)
		return prov, v.(interface {
			Validate(context.Context, *action.SealedEnvelope) error
			ValidateWithGas(context.Context, *action.SealedEnvelope) (uint64, error)
			FrameTxAdmissionMode() FrameTxAdmissionMode
		})
	}

	pendingNonce := func(ethAddr common.Address) uint64 {
		ioAddr, cerr := address.FromBytes(ethAddr.Bytes())
		r.NoError(cerr)
		acc, cerr := accountutil.LoadAccount(sm, ioAddr)
		r.NoError(cerr)
		return acc.PendingNonceConsideringFreshAccount()
	}

	deleg7702Tx := signOfficialPQTx(deleg7702Eth, pendingNonce(deleg7702Eth))
	deleg7851Tx := signOfficialPQTx(deleg7851Eth, pendingNonce(deleg7851Eth))
	directTx := signOfficialPQTx(directAccountAddr, pendingNonce(directAccountAddr))
	customSelfTx := makeCustomTx(customSelfEth, pendingNonce(customSelfEth), nil)
	customSponsoredTx := makeCustomTx(customExecEth, pendingNonce(customExecEth), &customPayerEth)

	// Official sender + external custom paymaster.
	officialSenderSponsoredTx := signOfficialPQTx(deleg7851Eth, pendingNonce(deleg7851Eth),
		types.Frame{
			Mode:      types.ModeProof,
			Target:    &adapterAddr,
			GasLimits: types.Limits{Execution: 300_000},
			Value:     new(uint256.Int),
			Data:      buildPQProofFrameData(pqcrypto.AlgMLDSA65, mlPK, make([]byte, mlInfo.SignatureSize)),
		},
		types.Frame{
			Mode:      types.ModeVerify,
			Flags:     types.ApproveExecution,
			GasLimits: types.Limits{Execution: 100_000},
			Value:     new(uint256.Int),
			Data:      validateExecOnlyCall,
		},
		types.Frame{
			Mode:      types.ModeVerify,
			Target:    &customPayerEth,
			Flags:     types.ApprovePayment,
			GasLimits: types.Limits{Execution: 50_000},
			Value:     new(uint256.Int),
		},
		types.Frame{
			Mode:      types.ModeSender,
			Target:    &bobEth,
			GasLimits: types.Limits{Execution: 21_000},
			Value:     new(uint256.Int),
		},
	)

	// Custom sender + official IoTeXPQAccount as external paymaster.
	customSenderOfficialPayerTx := makeCustomTx(customExecEth, pendingNonce(customExecEth), &directAccountAddr)

	// Chained delegation and tampered immutables.
	chainedTx := signOfficialPQTx(chainedEth, 0)
	tamperedTx := signOfficialPQTx(tamperedAccountEth, 0)

	// Non-official PROOF target with official sender.
	badProofData := make([]byte, 64)
	badProofData[31] = 1
	badProofTargetTx := signOfficialPQTx(directAccountAddr, 0,
		types.Frame{Mode: types.ModeProof, Target: &customProofEth, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: badProofData},
		types.Frame{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int), Data: validateCall},
	)

	// Codeless EOA FrameTxs: plain (rejected), SET_DELEGATE to official (accepted), SET_DELEGATE to custom (rejected).
	plainEOATx := signEOAFrameTx(types.Frame{Mode: types.ModeSender, Target: &bobEth, GasLimits: types.Limits{Execution: 21_000}, Value: uint256.NewInt(1)})
	officialUpgradeTx := signEOAFrameTx(types.Frame{
		Mode:      types.ModeSender,
		GasLimits: types.Limits{Execution: 50_000},
		Value:     new(uint256.Int),
		Data:      append(append([]byte(nil), types.FrameTxSetDelegateSelector...), singletonAddr.Bytes()...),
	})
	customUpgradeTx := signEOAFrameTx(types.Frame{
		Mode:      types.ModeSender,
		GasLimits: types.Limits{Execution: 50_000},
		Value:     new(uint256.Int),
		Data:      append(append([]byte(nil), types.FrameTxSetDelegateSelector...), customSelfEth.Bytes()...),
	})

	t.Run("off mode rejects every FrameTx without opening working set", func(t *testing.T) {
		r := require.New(t)
		prov, val := newVal(FrameTxAdmissionModeOff)
		r.Equal(FrameTxAdmissionModeOff, val.FrameTxAdmissionMode())
		for _, selp := range []*action.SealedEnvelope{deleg7702Tx, deleg7851Tx, directTx, customSelfTx, officialUpgradeTx} {
			gas, verr := val.ValidateWithGas(admitCtx, selp)
			r.ErrorIs(verr, action.ErrFrameTxAdmissionDisabled)
			r.Zero(gas)
		}
		r.Zero(prov.calls.Load(), "off mode must fail fast before opening working set")
	})

	t.Run("official mode accepts official self-paid accounts and rejects non-official or sponsored txs", func(t *testing.T) {
		r := require.New(t)
		prov, val := newVal(FrameTxAdmissionModeOfficial)
		r.Equal(FrameTxAdmissionModeOfficial, val.FrameTxAdmissionMode())

		// Accepted: EIP-7702 delegated, EIP-7851 locked, direct-deployed IoTeXPQAccount,
		// and atomic codeless-EOA SET_DELEGATE upgrade to official IoTeXPQAccount.
		for name, selp := range map[string]*action.SealedEnvelope{
			"eip7702_delegated":     deleg7702Tx,
			"eip7851_locked":        deleg7851Tx,
			"direct_deployed":       directTx,
			"official_set_delegate": officialUpgradeTx,
		} {
			r.NoError(CheckFrameTxAdmissionPolicy(context.Background(), FrameTxAdmissionModeOfficial, sm, selp), name)
			gas, verr := val.ValidateWithGas(admitCtx, selp)
			r.NoError(verr, name)
			r.Positive(gas, name)
		}

		// Statically rejected (third-party paymaster): zero working set opens, zero EVM gas.
		callsBefore := prov.calls.Load()
		for name, selp := range map[string]*action.SealedEnvelope{
			"custom_sponsored":             customSponsoredTx,
			"official_sender_custom_payer": officialSenderSponsoredTx,
			"custom_sender_official_payer": customSenderOfficialPayerTx,
		} {
			gas, verr := val.ValidateWithGas(admitCtx, selp)
			r.ErrorIs(verr, action.ErrFrameTxPolicyRejected, name)
			r.Zero(gas, name)
		}
		r.Equal(callsBefore, prov.calls.Load(), "third-party paymaster txs must fail statically before opening working set")

		// Statefully rejected (custom code, chained delegation, tampered deps,
		// non-official PROOF target, plain codeless EOA, SET_DELEGATE to custom):
		// zero EVM gas executed.
		for name, selp := range map[string]*action.SealedEnvelope{
			"custom_verify_contract": customSelfTx,
			"chained_delegation":     chainedTx,
			"tampered_dependencies":  tamperedTx,
			"bad_proof_target":       badProofTargetTx,
			"plain_codeless_eoa":     plainEOATx,
			"custom_set_delegate":    customUpgradeTx,
		} {
			r.ErrorIs(CheckFrameTxAdmissionPolicy(context.Background(), FrameTxAdmissionModeOfficial, sm, selp), action.ErrFrameTxPolicyRejected, name)
			gas, verr := val.ValidateWithGas(admitCtx, selp)
			r.ErrorIs(verr, action.ErrFrameTxPolicyRejected, name)
			r.Zero(gas, "stateful policy rejections must happen before EVM execution (%s)", name)
		}
	})

	t.Run("all mode preserves default behavior for custom and sponsored FrameTxs", func(t *testing.T) {
		r := require.New(t)
		_, val := newVal(FrameTxAdmissionModeAll)
		r.Equal(FrameTxAdmissionModeAll, val.FrameTxAdmissionMode())
		for name, selp := range map[string]*action.SealedEnvelope{
			"deleg7851":        deleg7851Tx,
			"direct":           directTx,
			"custom_self":      customSelfTx,
			"custom_sponsored": customSponsoredTx,
			"plain_eoa":        plainEOATx,
		} {
			r.NoError(val.Validate(admitCtx, selp), name)
		}
	})
}

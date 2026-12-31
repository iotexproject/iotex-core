// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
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

func setupRound5AdmissionEnv(t *testing.T) (
	*require.Assertions,
	genesis.Genesis,
	uint64,
	protocol.StateManager,
	context.Context,
	context.Context,
	func(ethAddr common.Address, code []byte, bal *big.Int) address.Address,
	action.SealedEnvelopeValidator,
) {
	t.Helper()
	r := require.New(t)
	g := genesis.TestDefault()
	fork := g.YapBlockHeight + 10
	g.AtlanticBlockHeight = fork
	const evmChainID = uint64(4689)

	sm, err := initMockStateManager(gomock.NewController(t))
	r.NoError(err)
	sm.EXPECT().Height().Return(fork-1, nil).AnyTimes()

	setupCtx := genesis.WithGenesisContext(context.Background(), g)
	setupCtx = protocol.WithBlockCtx(setupCtx, protocol.BlockCtx{
		BlockHeight:    fork,
		BlockTimeStamp: time.Unix(1_800_000_000, 0),
		Producer:       identityset.Address(1),
		GasLimit:       50_000_000,
		BaseFee:        big.NewInt(1_000_000_000),
	})
	setupCtx = protocol.WithBlockchainCtx(setupCtx, protocol.BlockchainCtx{EvmNetworkID: uint32(evmChainID)})
	setupCtx = protocol.WithActionCtx(setupCtx, protocol.ActionCtx{Caller: identityset.Address(1), ActionHash: hash.Hash256{0x55}})
	setupCtx = WithHelperCtx(setupCtx, HelperContext{
		GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
	})
	setupCtx = protocol.WithFeatureCtx(setupCtx)

	deployAt := func(ethAddr common.Address, code []byte, bal *big.Int) address.Address {
		ioAddr, cerr := address.FromBytes(ethAddr.Bytes())
		r.NoError(cerr)
		acc, cerr := accountutil.LoadOrCreateAccount(sm, ioAddr)
		r.NoError(cerr)
		if bal != nil && bal.Sign() > 0 {
			r.NoError(acc.AddBalance(bal))
		}
		r.NoError(accountutil.StoreAccount(sm, ioAddr, acc))
		if len(code) > 0 {
			r.NoError(DeploySystemContracts(setupCtx, sm, []address.Address{ioAddr}, [][]byte{code}))
		}
		return ioAddr
	}

	val := NewFrameTxAdmissionValidator(
		mockWorkingSetProvider{sm: sm},
		uint32(evmChainID),
		WithAdmissionBaseFee(func() *big.Int { return big.NewInt(1_000_000_000) }),
	)
	admitCtx := protocol.WithFeatureCtx(protocol.WithBlockCtx(
		genesis.WithGenesisContext(context.Background(), g),
		protocol.BlockCtx{BlockHeight: fork},
	))
	return r, g, fork, sm, setupCtx, admitCtx, deployAt, val
}

// TestRound5_P1_1_CoinbaseColdWarmOOGProbeAndOP012GasRule reproduces the cold-vs-warm
// EIP-2929 subcall OOG coinbase-probing attack (ERC-7562 OP-020) and verifies OP-012
// (GAS opcode allowed ONLY immediately before CALL/CALLCODE/DELEGATECALL/STATICCALL).
func TestRound5_P1_1_CoinbaseColdWarmOOGProbeAndOP012GasRule(t *testing.T) {
	r, g, fork, sm, _, admitCtx, deployAt, val := setupRound5AdmissionEnv(t)
	const evmChainID = uint32(4689)
	rich := new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))
	maxFee := uint256.MustFromBig(new(big.Int).Mul(big.NewInt(1), big.NewInt(1e18)))

	targetProducerIo := identityset.Address(7)
	targetProducerEth := common.BytesToAddress(targetProducerIo.Bytes())
	deployAt(targetProducerEth, nil, big.NewInt(1))

	// 1. Reproduce @envestcc's exact coinbase-probe attack:
	//    When CALLDATASIZE == 0 (outer VERIFY frame):
	//      self.staticcall{gas: 1000}(0x01)
	//      - At admission (Producer == 0x0): targetProducerEth is COLD (2,600 gas > 1,000 gas),
	//        so inner staticcall runs out of gas (RETURNDATASIZE == 0) -> outer executes APPROVE(3)!
	//      - At block build by targetProducerIo (Producer == targetProducerIo): StateDB.Prepare
	//        pre-warms Coinbase, so EXTCODESIZE(targetProducerEth) costs only 100 gas <= 1,000 gas
	//        and inner staticcall explicitly REVERTs with 1 byte (RETURNDATASIZE == 1) -> outer REVERTs!
	probeSender := common.HexToAddress("0x000000000000000000000000000000000000e101")
	var probeCode []byte
	// Outer vs inner branch:
	//   0x00: CALLDATASIZE (1)
	//   0x01: PUSH1 0x26   (2) -> jump to inner branch if CALLDATASIZE != 0
	//   0x03: JUMPI        (1)
	//   0x04: PUSH1 0x01   (2)
	//   0x06: PUSH0        (1)
	//   0x07: MSTORE8      (1)
	//   0x08: PUSH0        (1) retLen=0
	//   0x09: PUSH0        (1) retOff=0
	//   0x0a: PUSH1 0x01   (2) argsLen=1
	//   0x0c: PUSH0        (1) argsOff=0
	//   0x0d: ADDRESS      (1) to=self
	//   0x0e: PUSH2 0x03e8 (3) gas=1000
	//   0x11: STATICCALL   (1)
	//   0x12: POP          (1)
	//   0x13: RETURNDATASIZE (1)
	//   0x14: ISZERO       (1)
	//   0x15: PUSH1 0x1b   (2) -> if rds == 0 (inner OOG when cold), jump to APPROVE
	//   0x17: JUMPI        (1)
	//   0x18: PUSH0        (1)
	//   0x19: PUSH0        (1)
	//   0x1a: REVERT       (1)
	//   0x1b: JUMPDEST     (1)
	//   0x1c: PUSH1 0x03   (2)
	//   0x1e: PUSH0        (1)
	//   0x1f: PUSH0        (1)
	//   0x20: APPROVE      (1)
	//   0x21..0x25: STOP padding (5 bytes)
	//   0x26: JUMPDEST     (1)
	//   0x27: PUSH20 <targetProducerEth> (21)
	//   0x3c: EXTCODESIZE  (1)
	//   0x3d: POP          (1)
	//   0x3e: PUSH1 0x01   (2)
	//   0x40: PUSH0        (1)
	//   0x41: REVERT       (1)
	probeCode = append(probeCode,
		byte(vm.CALLDATASIZE),
		byte(vm.PUSH1), 0x26,
		byte(vm.JUMPI),
		byte(vm.PUSH1), 0x01,
		byte(vm.PUSH0),
		byte(vm.MSTORE8),
		byte(vm.PUSH0),
		byte(vm.PUSH0),
		byte(vm.PUSH1), 0x01,
		byte(vm.PUSH0),
		byte(vm.ADDRESS),
		byte(vm.PUSH2), 0x03, 0xe8,
		byte(vm.STATICCALL),
		byte(vm.POP),
		byte(vm.RETURNDATASIZE),
		byte(vm.ISZERO),
		byte(vm.PUSH1), 0x1b,
		byte(vm.JUMPI),
		byte(vm.PUSH0),
		byte(vm.PUSH0),
		byte(vm.REVERT),
		byte(vm.JUMPDEST),
		byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment),
		byte(vm.PUSH0),
		byte(vm.PUSH0),
		byte(vm.APPROVE),
		byte(vm.STOP), byte(vm.STOP), byte(vm.STOP), byte(vm.STOP), byte(vm.STOP),
		byte(vm.JUMPDEST),
		byte(vm.PUSH20),
	)
	probeCode = append(probeCode, targetProducerEth.Bytes()...)
	probeCode = append(probeCode,
		byte(vm.EXTCODESIZE),
		byte(vm.POP),
		byte(vm.PUSH1), 0x01,
		byte(vm.PUSH0),
		byte(vm.REVERT),
	)
	probeSenderIo := deployAt(probeSender, probeCode, rich)

	probeSelp, err := action.NewFrameTxSealedEnvelope(1, evmChainID, types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   1,
		Sender:  probeSender,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int)},
		},
	}))
	r.NoError(err)

	// Confirm the probe attack diverges at block build when targetProducerIo is Coinbase (reverts!).
	mintCtx := genesis.WithGenesisContext(context.Background(), g)
	mintCtx = protocol.WithBlockCtx(mintCtx, protocol.BlockCtx{
		BlockHeight:    fork,
		BlockTimeStamp: time.Unix(1_800_000_000, 0),
		Producer:       targetProducerIo,
		GasLimit:       50_000_000,
		BaseFee:        big.NewInt(1_000_000_000),
	})
	mintCtx = protocol.WithBlockchainCtx(mintCtx, protocol.BlockchainCtx{EvmNetworkID: evmChainID})
	mintCtx = protocol.WithActionCtx(mintCtx, protocol.ActionCtx{
		Caller:     probeSenderIo,
		ActionHash: hash.Hash256{0x91},
		GasPrice:   big.NewInt(1_000_000_000),
	})
	mintCtx = WithHelperCtx(mintCtx, HelperContext{
		GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
	})
	mintCtx = protocol.WithFeatureCtx(mintCtx)
	_, err = ExecuteFrameTx(mintCtx, sm, probeSelp.Envelope)
	r.Error(err)
	r.ErrorContains(err, "VERIFY frame 0 failed")

	// OP-020 MUST reject the cold-OOG subcall at admission!
	err = val.Validate(admitCtx, probeSelp)
	r.ErrorIs(err, action.ErrInvalidAct)
	r.ErrorContains(err, "frame tx admission prefix call ran out of gas")

	// 2. OP-012 tests:
	// (a) Standard Solidity external view call: GAS immediately before STATICCALL -> ACCEPTED!
	deployAt(pqAlgRegistryAddress, []byte{byte(vm.STOP)}, big.NewInt(0))
	var validGasCallCode []byte
	validGasCallCode = append(validGasCallCode,
		byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.PUSH0),
		byte(vm.PUSH20),
	)
	validGasCallCode = append(validGasCallCode, pqAlgRegistryAddress.Bytes()...)
	validGasCallCode = append(validGasCallCode,
		byte(vm.GAS), byte(vm.STATICCALL), byte(vm.POP),
		byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE),
	)
	goodGasSender := common.HexToAddress("0x000000000000000000000000000000000000e102")
	deployAt(goodGasSender, validGasCallCode, rich)
	goodGasSelp, err := action.NewFrameTxSealedEnvelope(1, evmChainID, types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   1,
		Sender:  goodGasSender,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int)},
		},
	}))
	r.NoError(err)
	r.NoError(val.Validate(admitCtx, goodGasSelp), "GAS immediately before STATICCALL must be accepted")

	// (b) GAS; POP and GAS; PUSH2 0x1000; GT -> REJECTED!
	approveBoth := []byte{
		byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment),
		byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE),
	}
	for idx, badPrefix := range [][]byte{
		{byte(vm.GAS), byte(vm.POP)},
		{byte(vm.GAS), byte(vm.PUSH2), 0x10, 0x00, byte(vm.GT), byte(vm.POP)},
	} {
		badSender := common.BigToAddress(big.NewInt(int64(0xe110 + idx)))
		deployAt(badSender, append(append([]byte(nil), badPrefix...), approveBoth...), rich)
		badSelp, cerr := action.NewFrameTxSealedEnvelope(1, evmChainID, types.NewTx(&types.FrameTx{
			ChainID: uint256.NewInt(4689),
			Nonce:   1,
			Sender:  badSender,
			Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
			Frames: []types.Frame{
				{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int)},
			},
		}))
		r.NoError(cerr)
		err = val.Validate(admitCtx, badSelp)
		r.ErrorIs(err, action.ErrInvalidAct)
		r.ErrorContains(err, "forbidden opcode GAS")
	}
}

// TestRound5_P2_8_EcrecoverThirdPartySignerAndSTO021ERC20Paymaster verifies:
//   - VERIFY frames recovering a third-party ECDSA signer via ecrecover (0x01) are admitted
//     and watch the recovered signer address, while EXTCODESIZE on an unrecovered EOA is rejected.
//   - ERC-20 paymasters reading token.balanceOf(tx.sender) and token.allowance(tx.sender, paymaster)
//     are admitted under ERC-7562 STO-021, while reading token.balanceOf(otherUser) or
//     token.totalSupply() (slot 2) is rejected.
func TestRound5_P2_8_EcrecoverThirdPartySignerAndSTO021ERC20Paymaster(t *testing.T) {
	r, _, fork, sm, _, admitCtx, deployAt, val := setupRound5AdmissionEnv(t)
	const evmChainID = uint32(4689)
	rich := new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))
	maxFee := uint256.MustFromBig(new(big.Int).Mul(big.NewInt(1), big.NewInt(1e18)))

	rse := val.(interface {
		EvaluateFrameTxWithReads(context.Context, *action.SealedEnvelope) (address.Address, *big.Int, []address.Address, error)
	})

	// 1. Third-party ECDSA guardian signer verified via ecrecover (0x01):
	//    guardianEOA is a fresh codeless EOA (NOT deployed, NOT sender, NOT payer).
	guardianPriv, err := crypto.GenerateKey()
	r.NoError(err)
	guardianEth := crypto.PubkeyToAddress(guardianPriv.PublicKey)
	guardianIo, err := address.FromBytes(guardianEth.Bytes())
	r.NoError(err)

	msgHash := crypto.Keccak256Hash([]byte("round5-guardian-approval"))
	sig, err := crypto.Sign(msgHash.Bytes(), guardianPriv)
	r.NoError(err)

	// Build 128-byte ecrecover precompile input: hash(32) || v(32) || r(32) || s(32)
	var ecrecInput [128]byte
	copy(ecrecInput[0:32], msgHash.Bytes())
	ecrecInput[63] = sig[64] + 27
	copy(ecrecInput[64:96], sig[0:32])
	copy(ecrecInput[96:128], sig[32:64])

	// Smart account VERIFY code copies 128B frame calldata to memory[0..128], calls ecrecover(0x01)
	// with GAS; STATICCALL, checks memory[0..32] == guardianEth, and calls APPROVE(3).
	var ecrecAccountCode []byte
	ecrecAccountCode = append(ecrecAccountCode,
		byte(vm.PUSH1), 128, byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.CALLDATACOPY),
		byte(vm.PUSH1), 32, // retLen
		byte(vm.PUSH0),      // retOff
		byte(vm.PUSH1), 128, // argsLen
		byte(vm.PUSH0),    // argsOff
		byte(vm.PUSH1), 1, // to = 0x01 (ecrecover)
		byte(vm.GAS),
		byte(vm.STATICCALL),
		byte(vm.ISZERO), byte(vm.PUSH1), 0x34, byte(vm.JUMPI),
		byte(vm.PUSH0), byte(vm.MLOAD),
		byte(vm.PUSH20),
	)
	ecrecAccountCode = append(ecrecAccountCode, guardianEth.Bytes()...)
	ecrecAccountCode = append(ecrecAccountCode,
		byte(vm.EQ),
		byte(vm.ISZERO), byte(vm.PUSH1), 0x34, byte(vm.JUMPI),
		byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE),
		byte(vm.JUMPDEST), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.REVERT),
	)
	r.Equal(byte(vm.JUMPDEST), ecrecAccountCode[0x34])

	ecrecSender := common.HexToAddress("0x000000000000000000000000000000000000e201")
	deployAt(ecrecSender, ecrecAccountCode, rich)
	ecrecSelp, err := action.NewFrameTxSealedEnvelope(1, evmChainID, types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   1,
		Sender:  ecrecSender,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{
				Mode:      types.ModeVerify,
				Flags:     types.ApproveExecutionAndPayment,
				GasLimits: types.Limits{Execution: 30_000}, // one ecrecover, ~6.2k used
				Value:     new(uint256.Int),
				Data:      ecrecInput[:],
			},
		},
	}))
	r.NoError(err)

	_, _, reads, err := rse.EvaluateFrameTxWithReads(admitCtx, ecrecSelp)
	r.NoError(err, "ecrecover third-party signer must be admitted")
	hasGuardianInReads := false
	for _, a := range reads {
		if address.Equal(a, guardianIo) {
			hasGuardianInReads = true
			break
		}
	}
	r.True(hasGuardianInReads, "recovered third-party EOA must be tracked in watched readAccounts")

	// Meanwhile, EXTCODESIZE on an unrecovered random EOA is still rejected!
	randomEOA := common.HexToAddress("0x000000000000000000000000000000000000e299")
	var badEOACode []byte
	badEOACode = append(badEOACode, byte(vm.PUSH20))
	badEOACode = append(badEOACode, randomEOA.Bytes()...)
	badEOACode = append(badEOACode,
		byte(vm.EXTCODESIZE), byte(vm.POP),
		byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE),
	)
	badEOASender := common.HexToAddress("0x000000000000000000000000000000000000e202")
	deployAt(badEOASender, badEOACode, rich)
	badEOASelp, err := action.NewFrameTxSealedEnvelope(1, evmChainID, types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   1,
		Sender:  badEOASender,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int)},
		},
	}))
	r.NoError(err)
	err = val.Validate(admitCtx, badEOASelp)
	r.ErrorIs(err, action.ErrInvalidAct)
	r.ErrorContains(err, "read unassociated account")

	// 2. ERC-7562 STO-021 ERC-20 Paymaster:
	//    Minimal ERC-20 contract at tokenAddr:
	//    - Calldata[0] == 0x01 (balanceOf(addr)): calldata = 1B selector + 32B padded addr
	//      mstore(0, calldataload(1)); mstore(32, 0); return sload(keccak256(0, 64))
	//    - Calldata[0] == 0x02 (allowance(owner, spender)): calldata = 1B selector + 32B owner + 32B spender
	//      mstore(0, calldataload(1)); mstore(32, 1); outer = keccak256(0, 64);
	//      mstore(0, calldataload(33)); mstore(32, outer); return sload(keccak256(0, 64))
	//    - Calldata[0] == 0x03 (totalSupply()):
	//      return sload(2)
	tokenAddr := common.HexToAddress("0x000000000000000000000000000000000000e210")
	var tokenCode []byte
	tokenCode = append(tokenCode,
		byte(vm.PUSH0), byte(vm.CALLDATALOAD), byte(vm.PUSH1), 248, byte(vm.SHR), // op = calldata[0]
		byte(vm.DUP1), byte(vm.PUSH1), 0x01, byte(vm.EQ), byte(vm.PUSH1),
	)
	j1Pos := len(tokenCode)
	tokenCode = append(tokenCode, 0x00, byte(vm.JUMPI),
		byte(vm.DUP1), byte(vm.PUSH1), 0x02, byte(vm.EQ), byte(vm.PUSH1),
	)
	j2Pos := len(tokenCode)
	tokenCode = append(tokenCode, 0x00, byte(vm.JUMPI),
		// 0x03 totalSupply -> sload(2):
		byte(vm.POP), byte(vm.PUSH1), 2, byte(vm.SLOAD), byte(vm.PUSH0), byte(vm.MSTORE), byte(vm.PUSH1), 32, byte(vm.PUSH0), byte(vm.RETURN),
	)
	tokenCode[j1Pos] = byte(len(tokenCode))
	tokenCode = append(tokenCode,
		// balanceOf(owner) at slot 0:
		byte(vm.JUMPDEST),
		byte(vm.POP),
		byte(vm.PUSH1), 1, byte(vm.CALLDATALOAD), byte(vm.PUSH0), byte(vm.MSTORE),
		byte(vm.PUSH0), byte(vm.PUSH1), 32, byte(vm.MSTORE),
		byte(vm.PUSH1), 64, byte(vm.PUSH0), byte(vm.KECCAK256), byte(vm.SLOAD),
		byte(vm.PUSH0), byte(vm.MSTORE), byte(vm.PUSH1), 32, byte(vm.PUSH0), byte(vm.RETURN),
	)
	tokenCode[j2Pos] = byte(len(tokenCode))
	tokenCode = append(tokenCode,
		// allowance(owner, spender) at slot 1:
		byte(vm.JUMPDEST),
		byte(vm.POP),
		byte(vm.PUSH1), 1, byte(vm.CALLDATALOAD), byte(vm.PUSH0), byte(vm.MSTORE),
		byte(vm.PUSH1), 1, byte(vm.PUSH1), 32, byte(vm.MSTORE),
		byte(vm.PUSH1), 64, byte(vm.PUSH0), byte(vm.KECCAK256),
		byte(vm.PUSH1), 32, byte(vm.MSTORE),
		byte(vm.PUSH1), 33, byte(vm.CALLDATALOAD), byte(vm.PUSH0), byte(vm.MSTORE),
		byte(vm.PUSH1), 64, byte(vm.PUSH0), byte(vm.KECCAK256), byte(vm.SLOAD),
		byte(vm.PUSH0), byte(vm.MSTORE), byte(vm.PUSH1), 32, byte(vm.PUSH0), byte(vm.RETURN),
	)
	tokenIo := deployAt(tokenAddr, tokenCode, big.NewInt(0))

	userSender := common.HexToAddress("0x000000000000000000000000000000000000e211")
	otherUser := common.HexToAddress("0x000000000000000000000000000000000000e212")
	erc20Paymaster := common.HexToAddress("0x000000000000000000000000000000000000e213")
	deployAt(userSender, []byte{
		byte(vm.PUSH1), byte(types.ApproveExecution), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE),
	}, big.NewInt(0))

	// Seed balanceOf[userSender] = 500 and allowance[userSender][erc20Paymaster] = 500 in tokenAddr!
	seedDB, err := NewStateDBAdapter(sm, fork, hash.Hash256{0x92}, EnableCancunEVMOption())
	r.NoError(err)
	balSlot := crypto.Keccak256Hash(common.LeftPadBytes(userSender.Bytes(), 32), make([]byte, 32))
	allowOuter := crypto.Keccak256Hash(common.LeftPadBytes(userSender.Bytes(), 32), common.LeftPadBytes([]byte{1}, 32))
	allowSlot := crypto.Keccak256Hash(common.LeftPadBytes(erc20Paymaster.Bytes(), 32), allowOuter.Bytes())
	seedDB.SetState(tokenAddr, balSlot, common.BigToHash(big.NewInt(500)))
	seedDB.SetState(tokenAddr, allowSlot, common.BigToHash(big.NewInt(500)))
	seedDB.SetState(tokenAddr, common.BigToHash(big.NewInt(2)), common.BigToHash(big.NewInt(1_000_000)))
	r.NoError(seedDB.CommitContracts())

	// ERC-20 paymaster dispatches on its frame Data[0]:
	//   mode 0: reads balanceOf(userSender) AND allowance(userSender, erc20Paymaster), requires both >= 100 -> APPROVE(payment)
	//   mode 1: reads balanceOf(otherUser) -> APPROVE(payment)
	//   mode 2: reads totalSupply() (slot 2) -> APPROVE(payment)
	buildPaymasterForTarget := func(queryOwner common.Address, readTotalSupply bool) []byte {
		var code []byte
		if readTotalSupply {
			code = append(code,
				byte(vm.PUSH1), 0x03, byte(vm.PUSH0), byte(vm.MSTORE8),
				byte(vm.PUSH1), 32, byte(vm.PUSH0), byte(vm.PUSH1), 1, byte(vm.PUSH0),
				byte(vm.PUSH20),
			)
			code = append(code, tokenAddr.Bytes()...)
			code = append(code,
				byte(vm.GAS), byte(vm.STATICCALL), byte(vm.POP),
				byte(vm.PUSH1), byte(types.ApprovePayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE),
			)
			return code
		}
		// Call 1: balanceOf(queryOwner) -> 0x01 || pad32(queryOwner) (33 bytes)
		code = append(code,
			byte(vm.PUSH1), 0x01, byte(vm.PUSH0), byte(vm.MSTORE8),
			byte(vm.PUSH20),
		)
		code = append(code, queryOwner.Bytes()...)
		code = append(code,
			byte(vm.PUSH1), 1, byte(vm.MSTORE),
			byte(vm.PUSH1), 32, byte(vm.PUSH1), 128, byte(vm.PUSH1), 33, byte(vm.PUSH0),
			byte(vm.PUSH20),
		)
		code = append(code, tokenAddr.Bytes()...)
		code = append(code,
			byte(vm.GAS), byte(vm.STATICCALL), byte(vm.ISZERO), byte(vm.PUSH1), 0x7f, byte(vm.JUMPI),
			byte(vm.PUSH1), 100, byte(vm.PUSH1), 128, byte(vm.MLOAD), byte(vm.LT), byte(vm.PUSH1), 0x7f, byte(vm.JUMPI),
		)
		// Call 2: allowance(queryOwner, ADDRESS) -> 0x02 || pad32(queryOwner) || pad32(ADDRESS) (65 bytes)
		code = append(code,
			byte(vm.PUSH1), 0x02, byte(vm.PUSH0), byte(vm.MSTORE8),
			byte(vm.PUSH20),
		)
		code = append(code, queryOwner.Bytes()...)
		code = append(code,
			byte(vm.PUSH1), 1, byte(vm.MSTORE),
			byte(vm.ADDRESS), byte(vm.PUSH1), 33, byte(vm.MSTORE),
			byte(vm.PUSH1), 32, byte(vm.PUSH1), 128, byte(vm.PUSH1), 65, byte(vm.PUSH0),
			byte(vm.PUSH20),
		)
		code = append(code, tokenAddr.Bytes()...)
		code = append(code,
			byte(vm.GAS), byte(vm.STATICCALL), byte(vm.ISZERO), byte(vm.PUSH1), 0x7f, byte(vm.JUMPI),
			byte(vm.PUSH1), 100, byte(vm.PUSH1), 128, byte(vm.MLOAD), byte(vm.LT), byte(vm.PUSH1), 0x7f, byte(vm.JUMPI),
			byte(vm.PUSH1), byte(types.ApprovePayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE),
		)
		for len(code) < 0x7f {
			code = append(code, byte(vm.STOP))
		}
		code = append(code, byte(vm.JUMPDEST), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.REVERT))
		return code
	}

	// (a) Legitimate ERC-20 paymaster reading balanceOf[tx.sender] and allowance[tx.sender][paymaster] -> ADMITTED!
	deployAt(erc20Paymaster, buildPaymasterForTarget(userSender, false), rich)
	erc20GoodSelp, err := action.NewFrameTxSealedEnvelope(1, evmChainID, types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   1,
		Sender:  userSender,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecution, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int)},
			{Mode: types.ModeVerify, Target: &erc20Paymaster, Flags: types.ApprovePayment, GasLimits: types.Limits{Execution: 60_000}, Value: new(uint256.Int)},
		},
	}))
	r.NoError(err)
	_, _, erc20Reads, err := rse.EvaluateFrameTxWithReads(admitCtx, erc20GoodSelp)
	r.NoError(err, "ERC-20 paymaster reading balanceOf(tx.sender) + allowance(tx.sender, paymaster) must be admitted")
	hasTokenInReads := false
	for _, a := range erc20Reads {
		if address.Equal(a, tokenIo) {
			hasTokenInReads = true
			break
		}
	}
	r.True(hasTokenInReads, "ERC-20 token contract must be tracked in watched readAccounts")

	// (b) Reading token.balanceOf(otherUser) -> REJECTED!
	badOtherUserPM := common.HexToAddress("0x000000000000000000000000000000000000e214")
	otherSlot := crypto.Keccak256Hash(common.LeftPadBytes(otherUser.Bytes(), 32), make([]byte, 32))
	otherAllowOuter := crypto.Keccak256Hash(common.LeftPadBytes(otherUser.Bytes(), 32), common.LeftPadBytes([]byte{1}, 32))
	otherAllowSlot := crypto.Keccak256Hash(common.LeftPadBytes(badOtherUserPM.Bytes(), 32), otherAllowOuter.Bytes())
	seedDB2, err := NewStateDBAdapter(sm, fork, hash.Hash256{0x93}, EnableCancunEVMOption())
	r.NoError(err)
	seedDB2.SetState(tokenAddr, otherSlot, common.BigToHash(big.NewInt(500)))
	seedDB2.SetState(tokenAddr, otherAllowSlot, common.BigToHash(big.NewInt(500)))
	r.NoError(seedDB2.CommitContracts())

	deployAt(badOtherUserPM, buildPaymasterForTarget(otherUser, false), rich)
	badOtherSelp, err := action.NewFrameTxSealedEnvelope(1, evmChainID, types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   1,
		Sender:  userSender,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecution, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int)},
			{Mode: types.ModeVerify, Target: &badOtherUserPM, Flags: types.ApprovePayment, GasLimits: types.Limits{Execution: 60_000}, Value: new(uint256.Int)},
		},
	}))
	r.NoError(err)
	err = val.Validate(admitCtx, badOtherSelp)
	r.ErrorIs(err, action.ErrInvalidAct)
	r.ErrorContains(err, "read storage of unassociated account")

	// (c) Reading token.totalSupply() (slot 2) -> REJECTED!
	badSupplyPM := common.HexToAddress("0x000000000000000000000000000000000000e215")
	deployAt(badSupplyPM, buildPaymasterForTarget(userSender, true), rich)
	badSupplySelp, err := action.NewFrameTxSealedEnvelope(1, evmChainID, types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   1,
		Sender:  userSender,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecution, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int)},
			{Mode: types.ModeVerify, Target: &badSupplyPM, Flags: types.ApprovePayment, GasLimits: types.Limits{Execution: 60_000}, Value: new(uint256.Int)},
		},
	}))
	r.NoError(err)
	err = val.Validate(admitCtx, badSupplySelp)
	r.ErrorIs(err, action.ErrInvalidAct)
	r.ErrorContains(err, "read storage of unassociated account")
}

// TestRound5_5129_PreDeploymentContractGuards covers #5129 items 2–4:
//   - lock() reverting with SetDelegateFailed when frameOps stub reverts
//   - recoverDisabledLattice deadline, 3 allowlists, and 2 new-key PoP checks
//   - rotateHybridBundle anchor allowlist
//   - 0x64000c oracle reverting or returning short data NOT enabling recovery
func TestRound5_5129_PreDeploymentContractGuards(t *testing.T) {
	const (
		chainID    = uint64(4689)
		blockNum   = uint64(100)
		deadline   = uint64(200)
		algMLDSA44 = uint16(0x0001)
		algMLDSA87 = uint16(0x0003)
		algSLH128s = uint16(0x0010)
		algSLH256s = uint16(0x0014)
	)
	type keySpec struct {
		AlgID  uint16 `abi:"algID"`
		PubKey []byte `abi:"pubKey"`
	}
	accountABI := pq.IoTeXPQAccountABI()
	oracleAddr := common.HexToAddress("0x000000000000000000000000000000000064000c")

	ml65PK, ml65SK, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	require.NoError(t, err)
	ml87Pub, ml87Priv, err := mldsa87.GenerateKey(nil)
	require.NoError(t, err)
	ml87PK, err := ml87Pub.MarshalBinary()
	require.NoError(t, err)
	signML87 := func(msg, ctx []byte) []byte {
		sig := make([]byte, mldsa87.SignatureSize)
		require.NoError(t, mldsa87.SignTo(ml87Priv, msg, ctx, false, sig))
		return sig
	}
	slh1PK, slh1SK, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, nil)
	require.NoError(t, err)
	slh2PK, slh2SK, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, nil)
	require.NoError(t, err)

	t.Run("lock_reverts_SetDelegateFailed_when_frameOps_reverts", func(t *testing.T) {
		r := require.New(t)
		deployer := common.BytesToAddress([]byte{0x81})
		adapterAddr := common.BytesToAddress([]byte{0x82})
		frameOpsAddr := common.BytesToAddress([]byte{0x83})
		eoa := common.BytesToAddress([]byte{0x84})

		machine, db, rules, fCtx := newTestPQContractEVM(t, true, blockNum)
		db.SetCode(adapterAddr, pq.MustDecodeHex(pq.PQProofVerifierAdapterRuntimeBin), tracing.CodeChangeUnspecified)
		db.SetCode(frameOpsAddr, pq.MustDecodeHex(pq.EIP8141FrameOpsRuntimeBin), tracing.CodeChangeUnspecified)
		db.Prepare(rules, deployer, common.Address{}, nil, activePrecompiles(rules, fCtx), nil)

		ctorArgs, err := accountABI.Pack("", adapterAddr, frameOpsAddr, keySpec{}, keySpec{}, false, uint64(0), []byte{}, []byte{})
		r.NoError(err)
		_, singletonAddr, _, err := machine.Create(deployer, append(pq.MustDecodeHex(pq.IoTeXPQAccountBin), ctorArgs...), vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)

		db.SetCode(eoa, db.GetCode(singletonAddr), tracing.CodeChangeUnspecified)
		bHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml65PK, 0, nil)
		dInit := pqInitDigest(chainID, eoa, bHash, false, 0, deadline)
		sInit, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, dInit.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		cdInit, err := accountABI.Pack("initializeSingle", pqcrypto.AlgMLDSA65, ml65PK, deadline, sInit)
		r.NoError(err)
		_, _, err = machine.Call(eoa, eoa, cdInit, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)

		// Replace frameOps with a reverting stub (PUSH0 PUSH0 REVERT): lock() MUST revert SetDelegateFailed.
		db.SetCode(frameOpsAddr, []byte{byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.REVERT)}, tracing.CodeChangeUnspecified)
		cdLock, err := accountABI.Pack("lock")
		r.NoError(err)
		ret, _, err := machine.Call(eoa, eoa, cdLock, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "SetDelegateFailed"), ret[:4])
	})

	t.Run("recoverDisabledLattice_deadline_allowlists_pops_rotateHybrid_anchor_and_malformed_oracle", func(t *testing.T) {
		r := require.New(t)
		acct := common.BytesToAddress([]byte{0x85})
		sponsor := common.BytesToAddress([]byte{0x86})
		machine, db, rules, fCtx := newTestPQContractEVM(t, true, blockNum)
		db.SetCode(acct, pq.MustDecodeHex(pq.IoTeXPQAccountRuntimeBin), tracing.CodeChangeUnspecified)
		db.Prepare(rules, sponsor, common.Address{}, &acct, activePrecompiles(rules, fCtx), nil)

		curBHash := pqBundleHash(pqcrypto.AlgMLDSA65, ml65PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK)
		dInit := pqInitDigest(chainID, acct, curBHash, true, 0, deadline)
		s1, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, dInit.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		s2, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dInit.Bytes(), []byte("IoTeX-PQ-Init-v1"))
		r.NoError(err)
		cdInit, err := accountABI.Pack("initializeHybrid", pqcrypto.AlgMLDSA65, ml65PK, pqcrypto.AlgSLHDSASHA2192s, slh1PK, true, deadline, s1, s2)
		r.NoError(err)
		_, _, err = machine.Call(acct, acct, cdInit, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)

		// 1. rotateHybridBundle allowlists: ML-DSA-44 primary -> InvalidAlgorithm;
		//    SLH-DSA-128s / SLH-DSA-256s secondary -> AnchorRequired.
		cdRotHyb44, err := accountABI.Pack(
			"rotateHybridBundle",
			keySpec{AlgID: algMLDSA44, PubKey: make([]byte, 1312)},
			keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
			true, deadline,
			ml65PK, slh1PK, s1, s2, s1, s2,
		)
		r.NoError(err)
		ret, _, err := machine.Call(sponsor, acct, cdRotHyb44, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "InvalidAlgorithm"), ret[:4])

		for _, badAnchor := range []uint16{algSLH128s, algSLH256s} {
			cdRotBadAnchor, cerr := accountABI.Pack(
				"rotateHybridBundle",
				keySpec{AlgID: algMLDSA87, PubKey: ml87PK},
				keySpec{AlgID: badAnchor, PubKey: make([]byte, 64)},
				true, deadline,
				ml65PK, slh1PK, s1, s2, s1, s2,
			)
			r.NoError(cerr)
			ret, _, err = machine.Call(sponsor, acct, cdRotBadAnchor, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
			r.ErrorIs(err, vm.ErrExecutionReverted)
			r.Equal(customErrorSelector(accountABI, "AnchorRequired"), ret[:4])
		}

		// 2. 0x64000c oracle reverting or returning short data (0B, 1B, 31B) MUST fail closed
		//    (NOT enabling recoverDisabledLattice or locked-hybrid downgradeToSingleKey)!
		newHybBHash := pqBundleHash(algMLDSA87, ml87PK, pqcrypto.AlgSLHDSASHA2192s, slh2PK)
		dRecOk := pqRecoverDigest(chainID, acct, curBHash, newHybBHash, true, 1, deadline)
		curAnchSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dRecOk.Bytes(), []byte("IoTeX-PQ-Recover-v1"))
		r.NoError(err)
		newPrimPop := signML87(dRecOk.Bytes(), []byte("IoTeX-PQ-Recover-v1"))
		newSecPop, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh2SK, dRecOk.Bytes(), []byte("IoTeX-PQ-Recover-v1"))
		r.NoError(err)
		cdRecValid, err := accountABI.Pack(
			"recoverDisabledLattice",
			keySpec{AlgID: algMLDSA87, PubKey: ml87PK},
			keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
			true, deadline,
			slh1PK, curAnchSig, newPrimPop, newSecPop,
		)
		r.NoError(err)

		ml87SingleBHash := pqBundleHash(algMLDSA87, ml87PK, 0, nil)
		dDown := pqRotateDigest(chainID, acct, curBHash, ml87SingleBHash, false, 1, deadline)
		sDown1, err := pqcrypto.Sign(pqcrypto.AlgMLDSA65, ml65SK, dDown.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sDown2, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dDown.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		r.NoError(err)
		sDown3 := signML87(dDown.Bytes(), []byte("IoTeX-PQ-Rotate-v1"))
		cdDownValid, err := accountABI.Pack("downgradeToSingleKey", algMLDSA87, ml87PK, deadline, ml65PK, slh1PK, sDown1, sDown2, sDown3)
		r.NoError(err)

		for _, badOracleCode := range [][]byte{
			// Reverts with non-zero word in memory
			{byte(vm.PUSH1), 1, byte(vm.PUSH0), byte(vm.MSTORE), byte(vm.PUSH1), 32, byte(vm.PUSH0), byte(vm.REVERT)},
			// Returns 0 bytes (STOP)
			{byte(vm.STOP)},
			// Returns 1 byte = 0x01
			{byte(vm.PUSH1), 1, byte(vm.PUSH0), byte(vm.MSTORE8), byte(vm.PUSH1), 1, byte(vm.PUSH0), byte(vm.RETURN)},
			// Returns 31 bytes (non-zero)
			{byte(vm.PUSH1), 1, byte(vm.PUSH0), byte(vm.MSTORE), byte(vm.PUSH1), 31, byte(vm.PUSH0), byte(vm.RETURN)},
		} {
			db.SetCode(oracleAddr, badOracleCode, tracing.CodeChangeUnspecified)
			ret, _, err = machine.Call(sponsor, acct, cdRecValid, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
			r.ErrorIs(err, vm.ErrExecutionReverted)
			r.Equal(customErrorSelector(accountABI, "AlgorithmNotDisabled"), ret[:4])

			ret, _, err = machine.Call(sponsor, acct, cdDownValid, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
			r.ErrorIs(err, vm.ErrExecutionReverted)
			r.Equal(customErrorSelector(accountABI, "HybridPolicyLocked"), ret[:4])
		}

		// 3. Now deploy valid oracle disabling ONLY ML-DSA-65 (0x0002):
		disableOnly02 := []byte{
			byte(vm.PUSH1), 4, byte(vm.CALLDATALOAD),
			byte(vm.PUSH1), 0x02, byte(vm.EQ),
			byte(vm.PUSH0), byte(vm.MSTORE),
			byte(vm.PUSH1), 32, byte(vm.PUSH0), byte(vm.RETURN),
		}
		db.SetCode(oracleAddr, disableOnly02, tracing.CodeChangeUnspecified)

		// (a) Expired deadline -> ExpiredDeadline
		dRecExp := pqRecoverDigest(chainID, acct, curBHash, newHybBHash, true, 1, blockNum-1)
		expAnchSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh1SK, dRecExp.Bytes(), []byte("IoTeX-PQ-Recover-v1"))
		r.NoError(err)
		expPrimPop := signML87(dRecExp.Bytes(), []byte("IoTeX-PQ-Recover-v1"))
		expSecPop, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slh2SK, dRecExp.Bytes(), []byte("IoTeX-PQ-Recover-v1"))
		r.NoError(err)
		cdRecExp, err := accountABI.Pack(
			"recoverDisabledLattice",
			keySpec{AlgID: algMLDSA87, PubKey: ml87PK},
			keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
			true, blockNum-1,
			slh1PK, expAnchSig, expPrimPop, expSecPop,
		)
		r.NoError(err)
		ret, _, err = machine.Call(sponsor, acct, cdRecExp, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "ExpiredDeadline"), ret[:4])

		// (b) Allowlist 1: hybrid recovery with ML-DSA-44 primary -> InvalidAlgorithm
		cdRec44, err := accountABI.Pack(
			"recoverDisabledLattice",
			keySpec{AlgID: algMLDSA44, PubKey: make([]byte, 1312)},
			keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
			true, deadline,
			slh1PK, curAnchSig, newPrimPop, newSecPop,
		)
		r.NoError(err)
		ret, _, err = machine.Call(sponsor, acct, cdRec44, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "InvalidAlgorithm"), ret[:4])

		// (c) Allowlist 2: hybrid recovery with SLH-DSA-128s secondary -> AnchorRequired
		cdRecBadSec, err := accountABI.Pack(
			"recoverDisabledLattice",
			keySpec{AlgID: algMLDSA87, PubKey: ml87PK},
			keySpec{AlgID: algSLH128s, PubKey: make([]byte, 32)},
			true, deadline,
			slh1PK, curAnchSig, newPrimPop, newSecPop,
		)
		r.NoError(err)
		ret, _, err = machine.Call(sponsor, acct, cdRecBadSec, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "AnchorRequired"), ret[:4])

		// (d) 2 new-key PoP checks: corrupted newPrimaryPopSig and corrupted newSecondaryPopSig -> InvalidSignature
		for _, tc := range []struct {
			p, s []byte
		}{
			{flipped(newPrimPop, 0), newSecPop},
			{newPrimPop, flipped(newSecPop, 0)},
		} {
			cdBadPop, cerr := accountABI.Pack(
				"recoverDisabledLattice",
				keySpec{AlgID: algMLDSA87, PubKey: ml87PK},
				keySpec{AlgID: pqcrypto.AlgSLHDSASHA2192s, PubKey: slh2PK},
				true, deadline,
				slh1PK, curAnchSig, tc.p, tc.s,
			)
			r.NoError(cerr)
			ret, _, err = machine.Call(sponsor, acct, cdBadPop, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
			r.ErrorIs(err, vm.ErrExecutionReverted)
			r.Equal(customErrorSelector(accountABI, "InvalidSignature"), ret[:4])
		}

		// (e) Allowlist 3: anchor-only fallback (newSecondary.algID == 0, both ML-DSA-65 and ML-DSA-87 disabled)
		//     rejects non-anchor newPrimary.algID (e.g. SLH-DSA-128s) -> AnchorRequired!
		disableBoth65And87 := []byte{
			byte(vm.PUSH1), 4, byte(vm.CALLDATALOAD),
			byte(vm.DUP1), byte(vm.PUSH1), 0x02, byte(vm.EQ),
			byte(vm.SWAP1), byte(vm.PUSH1), 0x03, byte(vm.EQ),
			byte(vm.OR),
			byte(vm.PUSH0), byte(vm.MSTORE),
			byte(vm.PUSH1), 32, byte(vm.PUSH0), byte(vm.RETURN),
		}
		db.SetCode(oracleAddr, disableBoth65And87, tracing.CodeChangeUnspecified)

		cdFallbackBadAnchor, err := accountABI.Pack(
			"recoverDisabledLattice",
			keySpec{AlgID: algSLH128s, PubKey: make([]byte, 32)},
			keySpec{},
			false, deadline,
			slh1PK, curAnchSig, curAnchSig, []byte{},
		)
		r.NoError(err)
		ret, _, err = machine.Call(sponsor, acct, cdFallbackBadAnchor, vm.GasBudget{ExecutionGas: 5_000_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Equal(customErrorSelector(accountABI, "AnchorRequired"), ret[:4])

		// Restore oracle disabling only ML-DSA-65 (0x02) and confirm valid recoverDisabledLattice succeeds!
		db.SetCode(oracleAddr, disableOnly02, tracing.CodeChangeUnspecified)
		_, _, err = machine.Call(sponsor, acct, cdRecValid, vm.GasBudget{ExecutionGas: 10_000_000}, new(uint256.Int))
		r.NoError(err)
	})
}

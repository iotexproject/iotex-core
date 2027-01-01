// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"encoding/binary"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	"github.com/iotexproject/iotex-core/v2/action"
)

// TestRound6_ItemA_BanBlockEnvOpcodesAndAllowExpiryVerifier verifies ERC-7562
// OP-011 enforcement in PROOF/VERIFY admission:
//   - TIMESTAMP (including envestcc's TIMESTAMP >= tip+5s attack), NUMBER,
//     COINBASE, DIFFICULTY/PREVRANDAO, GASLIMIT, BASEFEE, BLOBBASEFEE, BLOBHASH,
//     BLOCKHASH, GASPRICE, ORIGIN, BALANCE, and SELFBALANCE are all REJECTED.
//   - Canonical FrameTxExpiryVerifier (direct VERIFY target) is ACCEPTED.
//   - DELEGATECALL into FrameTxExpiryVerifier from another contract is REJECTED
//     because scope.Address() != params.FrameTxExpiryVerifier.
func TestRound6_ItemA_BanBlockEnvOpcodesAndAllowExpiryVerifier(t *testing.T) {
	r, _, _, _, _, admitCtx, deployAt, val := setupRound5AdmissionEnv(t)
	const evmChainID = uint32(4689)
	rich := new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))
	maxFee := uint256.MustFromBig(new(big.Int).Mul(big.NewInt(1), big.NewInt(1e18)))

	approveBoth := []byte{
		byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment),
		byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE),
	}

	// 1. Every ERC-7562 OP-011 block-environment opcode must be rejected.
	cases := []struct {
		name   string
		prefix []byte
	}{
		{"TIMESTAMP", []byte{byte(vm.TIMESTAMP), byte(vm.POP)}},
		{"NUMBER", []byte{byte(vm.NUMBER), byte(vm.POP)}},
		{"COINBASE", []byte{byte(vm.COINBASE), byte(vm.POP)}},
		{"DIFFICULTY", []byte{byte(vm.DIFFICULTY), byte(vm.POP)}},
		{"GASLIMIT", []byte{byte(vm.GASLIMIT), byte(vm.POP)}},
		{"BASEFEE", []byte{byte(vm.BASEFEE), byte(vm.POP)}},
		{"BLOBBASEFEE", []byte{byte(vm.BLOBBASEFEE), byte(vm.POP)}},
		{"BLOBHASH", []byte{byte(vm.PUSH0), byte(vm.BLOBHASH), byte(vm.POP)}},
		{"BLOCKHASH", []byte{byte(vm.PUSH0), byte(vm.BLOCKHASH), byte(vm.POP)}},
		{"GASPRICE", []byte{byte(vm.GASPRICE), byte(vm.POP)}},
		{"ORIGIN", []byte{byte(vm.ORIGIN), byte(vm.POP)}},
		{"BALANCE", []byte{byte(vm.ADDRESS), byte(vm.BALANCE), byte(vm.POP)}},
		{"SELFBALANCE", []byte{byte(vm.SELFBALANCE), byte(vm.POP)}},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sender := common.BigToAddress(big.NewInt(int64(0xf600 + idx)))
			code := append(append([]byte(nil), tc.prefix...), approveBoth...)
			deployAt(sender, code, rich)
			selp, err := action.NewFrameTxSealedEnvelope(1, evmChainID, types.NewTx(&types.FrameTx{
				ChainID: uint256.NewInt(4689),
				Nonce:   1,
				Sender:  sender,
				Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
				Frames: []types.Frame{
					{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int)},
				},
			}))
			r.NoError(err)
			err = val.Validate(admitCtx, selp)
			r.ErrorIs(err, action.ErrInvalidAct)
			r.ErrorContains(err, "forbidden opcode")
		})
	}

	// 2. Canonical FrameTxExpiryVerifier IS allowed when targeted directly.
	deployAt(params.FrameTxExpiryVerifier, params.FrameTxExpiryVerifierCode, big.NewInt(0))
	cleanSender := common.HexToAddress("0x000000000000000000000000000000000000f650")
	deployAt(cleanSender, approveBoth, rich)
	expAddr := params.FrameTxExpiryVerifier
	var expData [8]byte
	binary.BigEndian.PutUint64(expData[:], 0xffffffff)
	okExpirySelp, err := action.NewFrameTxSealedEnvelope(1, evmChainID, types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   1,
		Sender:  cleanSender,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
			{Mode: types.ModeVerify, Target: &expAddr, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: expData[:]},
		},
	}))
	r.NoError(err)
	r.NoError(val.Validate(admitCtx, okExpirySelp), "canonical FrameTxExpiryVerifier must pass admission")

	// 3. DELEGATECALL into FrameTxExpiryVerifier from another contract MUST be rejected!
	var delegateCode []byte
	delegateCode = append(delegateCode,
		byte(vm.PUSH8), 0x00, 0x00, 0x00, 0x00, 0xff, 0xff, 0xff, 0xff,
		byte(vm.PUSH0), byte(vm.MSTORE),
		byte(vm.PUSH0), byte(vm.PUSH0),
		byte(vm.PUSH1), 0x08, byte(vm.PUSH1), 0x18,
		byte(vm.PUSH20),
	)
	delegateCode = append(delegateCode, params.FrameTxExpiryVerifier.Bytes()...)
	delegateCode = append(delegateCode,
		byte(vm.GAS), byte(vm.DELEGATECALL), byte(vm.POP),
	)
	delegateCode = append(delegateCode, approveBoth...)
	delegateSender := common.HexToAddress("0x000000000000000000000000000000000000f651")
	deployAt(delegateSender, delegateCode, rich)
	delegateSelp, err := action.NewFrameTxSealedEnvelope(1, evmChainID, types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   1,
		Sender:  delegateSender,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int)},
		},
	}))
	r.NoError(err)
	err = val.Validate(admitCtx, delegateSelp)
	r.ErrorIs(err, action.ErrInvalidAct)
	r.ErrorContains(err, "forbidden opcode TIMESTAMP")

	// 4. Item G1: Prefix gas cap lowered to 1,500,000.
	r.Equal(uint64(1_500_000), _maxFrameTxAdmissionVerifyGas)
	overCapSelp, err := action.NewFrameTxSealedEnvelope(1, evmChainID, types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   1,
		Sender:  cleanSender,
		Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 1_500_001}, Value: new(uint256.Int)},
		},
	}))
	r.NoError(err)
	r.ErrorIs(val.Validate(admitCtx, overCapSelp), action.ErrInvalidAct)
}

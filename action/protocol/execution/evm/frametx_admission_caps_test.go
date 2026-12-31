// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"math"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
)

func capsTestFrames(modes []uint64, gas []uint64) []types.Frame {
	frames := make([]types.Frame, len(modes))
	for i := range modes {
		frames[i] = types.Frame{Mode: modes[i], GasLimits: types.Limits{Execution: gas[i]}, Value: new(uint256.Int)}
	}
	return frames
}

func TestFrameTxPrefixDeclaredGasCaps(t *testing.T) {
	r := require.New(t)
	V, P, S := types.ModeVerify, types.ModeProof, types.ModeSender
	for _, tc := range []struct {
		name          string
		modes         []uint64
		gas           []uint64
		verify, proof uint64
		ok            bool
	}{
		{"hybrid sender and payer", []uint64{P, P, P, P, V, V, V, S}, []uint64{262_061, 9_479, 262_061, 9_479, 3_000, 20_000, 40_000, 50_000}, 63_000, 543_080, true},
		{"VERIFY at cap", []uint64{V, V, V}, []uint64{5_000, 45_000, 50_000}, 100_000, 0, true},
		{"VERIFY one above cap", []uint64{V, V, V}, []uint64{5_000, 45_000, 50_001}, 100_001, 0, false},
		{"PROOF at cap", []uint64{P, P, V}, []uint64{300_000, 300_000, 20_000}, 20_000, 600_000, true},
		{"PROOF one above cap", []uint64{P, P, V}, []uint64{300_000, 300_001, 20_000}, 20_000, 600_001, false},
		{"frames after the prefix do not count", []uint64{V, S, V}, []uint64{50_000, 50_000, 5_000_000}, 50_000, 0, true},
		{"sum saturates", []uint64{V, V}, []uint64{math.MaxUint64, 1}, math.MaxUint64, 0, false},
	} {
		ftx := &types.FrameTx{Frames: capsTestFrames(tc.modes, tc.gas)}
		v, p := FrameTxPrefixDeclaredGas(ftx)
		r.Equal(tc.verify, v, tc.name)
		r.Equal(tc.proof, p, tc.name)
		err := CheckFrameTxPrefixGasCaps(ftx)
		if tc.ok {
			r.NoError(err, tc.name)
		} else {
			r.ErrorIs(err, action.ErrInvalidAct, tc.name)
			r.ErrorContains(err, "admission cap", tc.name)
		}
	}
}

// TestFrameTxAdmissionRejectsOverCapPrefixBeforeExecution: a prefix that
// declares more VERIFY gas than the cap is rejected before any EVM work, while first-time senders that each send one FrameTx within the caps
// keep passing admission, with or without the heavy transactions around.
func TestFrameTxAdmissionRejectsOverCapPrefixBeforeExecution(t *testing.T) {
	r, _, _, _, _, admitCtx, deployAt, val := setupRound5AdmissionEnv(t)
	const evmChainID = uint32(4689)
	rich := new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))
	maxFee := uint256.MustFromBig(new(big.Int).Mul(big.NewInt(1), big.NewInt(1e18)))
	approveBoth := []byte{
		byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment),
		byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE),
	}
	deployAt(params.FrameTxExpiryVerifier, params.FrameTxExpiryVerifierCode, big.NewInt(0))
	expiry := params.FrameTxExpiryVerifier

	honestTx := func(i int) *action.SealedEnvelope {
		sender := common.BigToAddress(big.NewInt(int64(0xca00 + i)))
		deployAt(sender, approveBoth, rich)
		selp, err := action.NewFrameTxSealedEnvelope(1, evmChainID, types.NewTx(&types.FrameTx{
			ChainID: uint256.NewInt(uint64(evmChainID)),
			Nonce:   1,
			Sender:  sender,
			Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
			Frames: []types.Frame{
				{Mode: types.ModeVerify, Target: &expiry, GasLimits: types.Limits{Execution: 5_000}, Value: new(uint256.Int), Data: []byte{0, 0, 0, 0, 0xff, 0xff, 0xff, 0xff}},
				{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int)},
			},
		}))
		r.NoError(err)
		return selp
	}
	for i := 0; i < 5; i++ {
		r.NoError(val.Validate(admitCtx, honestTx(i)), "first-time sender within the caps, no heavy txs around")
	}

	// the code does not matter: the declared gas alone decides
	heavy := common.HexToAddress("0x000000000000000000000000000000000000cb01")
	deployAt(heavy, approveBoth, rich)
	for _, declared := range []uint64{100_001, 1_400_000} {
		selp, err := action.NewFrameTxSealedEnvelope(1, evmChainID, types.NewTx(&types.FrameTx{
			ChainID: uint256.NewInt(uint64(evmChainID)),
			Nonce:   1,
			Sender:  heavy,
			Fees:    types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
			Frames: []types.Frame{
				{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: declared}, Value: new(uint256.Int)},
			},
		}))
		r.NoError(err)
		gasUsed, err := val.(*frameTxAdmissionValidator).ValidateWithGas(admitCtx, selp)
		r.ErrorIs(err, action.ErrInvalidAct)
		r.ErrorContains(err, "admission cap")
		r.Zero(gasUsed, "rejected before running the prefix")
	}
	for i := 5; i < 10; i++ {
		r.NoError(val.Validate(admitCtx, honestTx(i)), "first-time sender within the caps, heavy txs around")
	}
}

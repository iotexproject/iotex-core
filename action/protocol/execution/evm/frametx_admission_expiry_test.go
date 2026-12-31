// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"encoding/binary"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/runtime"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func expiryData(ts int64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, uint64(ts))
	return b
}

// TestFrameTxExpiryPrecheckMatchesVerifier: the admission pre-check agrees
// with FrameTxExpiryVerifier run in the EVM, second by second.
func TestFrameTxExpiryPrecheckMatchesVerifier(t *testing.T) {
	r := require.New(t)
	exp := params.FrameTxExpiryVerifier
	const expiry = int64(1_800_000_000)
	for _, ts := range []int64{expiry - 1, expiry, expiry + 1} {
		ftx := &types.FrameTx{Frames: []types.Frame{
			{Mode: types.ModeVerify, Target: &exp, GasLimits: types.Limits{Execution: 5_000}, Value: new(uint256.Int), Data: expiryData(expiry)},
		}}
		pre := checkFrameTxExpiry(ftx, time.Unix(ts, 500_000_000))
		_, _, evmErr := runtime.Execute(params.FrameTxExpiryVerifierCode, expiryData(expiry), &runtime.Config{Time: uint64(ts)})
		r.Equal(evmErr == nil, pre == nil, "block time %d", ts)
		if pre != nil {
			r.ErrorIs(pre, action.ErrFrameTxExpired)
		}
	}
	// an expiry frame after the prefix is not checked here
	bob := common.HexToAddress("0xb0b0")
	ftx := &types.FrameTx{Frames: []types.Frame{
		{Mode: types.ModeSender, Target: &bob, Value: new(uint256.Int)},
		{Mode: types.ModeVerify, Target: &exp, Value: new(uint256.Int), Data: expiryData(expiry)},
	}}
	r.NoError(checkFrameTxExpiry(ftx, time.Unix(expiry+10, 0)))
}

// TestFrameTxAdmissionProjectedTimeAndCache: without a block time, both the
// gossip and the local path check against tip + 2 intervals; an expired
// transaction is rejected before any working set is opened; a gossip result
// is reused only for the same projected time.
func TestFrameTxAdmissionProjectedTimeAndCache(t *testing.T) {
	_, _, _, sm, _, admitCtx, deployAt, _ := setupRound5AdmissionEnv(t)
	r := require.New(t)
	const evmChainID = uint32(4689)
	rich := new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))
	maxFee := uint256.MustFromBig(new(big.Int).Mul(big.NewInt(1), big.NewInt(1e18)))
	approveBoth := []byte{byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE)}
	revert := []byte{byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.REVERT)}
	deployAt(params.FrameTxExpiryVerifier, params.FrameTxExpiryVerifierCode, big.NewInt(0))
	exp := params.FrameTxExpiryVerifier

	tip := time.Unix(1_800_000_000, 0)
	prov := &countingWSProvider{sm: sm}
	val := NewFrameTxAdmissionValidator(prov, evmChainID,
		WithAdmissionBaseFee(func() *big.Int { return big.NewInt(1_000_000_000) }),
		WithAdmissionBlockInfo(func() time.Time { return tip }, nil),
		WithAdmissionBlockInterval(func(uint64) time.Duration { return 2500 * time.Millisecond }),
	).(*frameTxAdmissionValidator)
	txFor := func(sender common.Address, expiry time.Time) *action.SealedEnvelope {
		selp, err := action.NewFrameTxSealedEnvelope(1, evmChainID, types.NewTx(&types.FrameTx{
			ChainID: uint256.NewInt(uint64(evmChainID)), Nonce: 1, Sender: sender,
			Fees: types.Fees{MaxFee: maxFee, MaxPriorityFeePerGas: uint256.NewInt(1)},
			Frames: []types.Frame{
				{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int)},
				{Mode: types.ModeVerify, Target: &exp, GasLimits: types.Limits{Execution: 5_000}, Value: new(uint256.Int), Data: expiryData(expiry.Unix())},
			},
		}))
		r.NoError(err)
		return selp
	}
	honest := func(i int) {
		s := common.BigToAddress(big.NewInt(int64(0xe500 + i)))
		deployAt(s, approveBoth, rich)
		r.NoError(val.Validate(admitCtx, txFor(s, tip.Add(time.Hour))))
		_, _, err := val.EvaluateFrameTx(admitCtx, txFor(s, tip.Add(time.Hour)))
		r.NoError(err)
	}
	honest(0)

	s1 := common.HexToAddress("0x000000000000000000000000000000000000e601")
	deployAt(s1, approveBoth, rich)
	for _, tc := range []struct {
		expiry  time.Duration
		expired bool
	}{
		{3 * time.Second, true},
		{4 * time.Second, true},
		{5 * time.Second, false},
		{60 * time.Second, false},
	} {
		tx := txFor(s1, tip.Add(tc.expiry))
		opens := prov.opens.Load()
		gas, gErr := val.ValidateWithGas(admitCtx, tx)
		_, _, lErr := val.EvaluateFrameTx(admitCtx, tx)
		if tc.expired {
			r.ErrorIs(gErr, action.ErrFrameTxExpired)
			r.ErrorIs(lErr, action.ErrFrameTxExpired)
			r.Zero(gas)
			r.Equal(opens, prov.opens.Load(), "expired: no working set, no EVM run")
		} else {
			r.NoError(gErr)
			r.NoError(lErr)
		}
	}
	honest(1)

	// cache: a gossip result is reused at the same projected time ...
	s2 := common.HexToAddress("0x000000000000000000000000000000000000e602")
	deployAt(s2, approveBoth, rich)
	tx := txFor(s2, tip.Add(time.Hour))
	r.NoError(val.Validate(admitCtx, tx))
	deployAt(s2, revert, nil)
	_, _, err := val.EvaluateFrameTx(admitCtx, tx)
	r.NoError(err, "same projected time: the cached result is reused")
	// ... and not once the tip, hence the projected time, has moved
	s3 := common.HexToAddress("0x000000000000000000000000000000000000e603")
	deployAt(s3, approveBoth, rich)
	tx = txFor(s3, tip.Add(time.Hour))
	r.NoError(val.Validate(admitCtx, tx))
	deployAt(s3, revert, nil)
	tip = tip.Add(time.Second)
	_, _, err = val.EvaluateFrameTx(admitCtx, tx)
	r.Error(err, "different projected time: the prefix runs again")
	honest(2)
}

type frameReplayWorkspace func(context.Context) (protocol.StateManagerWithCloser, error)

func (ws frameReplayWorkspace) WorkingSet(ctx context.Context) (protocol.StateManagerWithCloser, error) {
	return ws(ctx)
}

type frameReplayReadFailure struct {
	protocol.StateManagerWithCloser
	reads int
}

func (*frameReplayReadFailure) Height() (uint64, error) { return 11, nil }
func (*frameReplayReadFailure) Close()                  {}
func (ws *frameReplayReadFailure) State(any, ...protocol.StateOption) (uint64, error) {
	ws.reads++
	return 11, errors.New("temporary account read error")
}

func TestFrameTxReplayWorkspaceFailuresAreRetryable(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	g.UpernavikBlockHeight, g.VanuatuBlockHeight, g.AtlanticBlockHeight = 1, 5, 5
	parent := protocol.TipInfo{Height: 10, Hash: hash.Hash256{10}, BaseFee: big.NewInt(1000), Timestamp: time.Unix(1_800_000_000, 0)}
	ctx := genesis.WithGenesisContext(context.Background(), g)
	ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: 11}))
	r.True(protocol.MustGetFeatureCtx(ctx).PanicUnrecoverableError)
	sender := common.BytesToAddress(identityset.Address(1).Bytes())
	tx, err := action.NewFrameTxSealedEnvelope(1, 4689, types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689), Nonce: 1, Sender: sender,
		Fees: types.Fees{MaxFee: uint256.NewInt(1_000_000_000), MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 40_000}, Value: new(uint256.Int)},
		},
	}))
	r.NoError(err)
	reader := &frameReplayReadFailure{}
	var opens int
	ws := frameReplayWorkspace(func(context.Context) (protocol.StateManagerWithCloser, error) {
		opens++
		if opens == 1 {
			return nil, errors.New("temporary workspace open error")
		}
		return reader, nil
	})
	validator := NewFrameTxAdmissionValidator(ws, 4689,
		WithAdmissionParent(func() (protocol.TipInfo, error) { return parent, nil }),
	).(*frameTxAdmissionValidator)
	gas, err := validator.VerifyFrameTxPrefixFreshWithGas(ctx, tx)
	r.ErrorIs(err, action.ErrFrameTxStateChanged)
	r.ErrorContains(err, "temporary workspace open error")
	r.Zero(gas)
	gas, err = validator.VerifyFrameTxPrefixFreshWithGas(ctx, tx)
	r.ErrorIs(err, action.ErrFrameTxStateChanged)
	r.ErrorContains(err, "temporary account read error")
	r.Zero(gas)
	r.Equal(1, reader.reads)
}

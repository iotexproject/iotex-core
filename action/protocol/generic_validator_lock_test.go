// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package protocol

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

type stubLockStateReader struct {
	height uint64
	code   []byte
}

func (s *stubLockStateReader) Height() (uint64, error) { return s.height, nil }

func (s *stubLockStateReader) State(v interface{}, opts ...StateOption) (uint64, error) {
	cfg := &StateConfig{}
	for _, opt := range opts {
		opt(cfg)
	}
	if cfg.Namespace == state.CodeKVNameSpace {
		if len(s.code) == 0 {
			return 0, state.ErrStateNotExist
		}
		*v.(*SerializableBytes) = s.code
		return s.height, nil
	}
	return 0, state.ErrStateNotExist
}

func (s *stubLockStateReader) States(...StateOption) (uint64, state.Iterator, error) {
	return s.height, nil, state.ErrStateNotExist
}

func (s *stubLockStateReader) ReadView(string) (View, error) {
	return nil, state.ErrStateNotExist
}

// TestGenericValidatorLockedPQAccountCheck independently exercises
// GenericValidator's own EIP-7851 non-7702 code lock check (P2-12 group 2)
// without WorkingSet, proving removing it alone fails this test.
func TestGenericValidatorLockedPQAccountCheck(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	fork := g.YapBlockHeight + 10
	g.AtlanticBlockHeight = fork

	lockedCode := append([]byte{0xef, 0x01, 0x01}, identityset.Address(5).Bytes()...)
	lockedHash := hash.Hash256b(lockedCode)
	eip7702Code := append([]byte{0xef, 0x01, 0x00}, identityset.Address(5).Bytes()...)
	eip7702Hash := hash.Hash256b(eip7702Code)

	makeValidator := func(code []byte, codeHash hash.Hash256) *GenericValidator {
		sr := &stubLockStateReader{height: fork, code: code}
		return NewGenericValidator(sr, func(_ context.Context, _ StateReader, _ address.Address) (*state.Account, error) {
			acc := &state.Account{Balance: new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))}
			if len(code) > 0 {
				acc.CodeHash = codeHash[:]
			}
			return acc, nil
		})
	}

	selp, err := action.SignedTransfer(
		identityset.Address(2).String(),
		identityset.PrivateKey(1),
		0,
		big.NewInt(1),
		nil,
		100_000,
		big.NewInt(action.InitialBaseFee),
	)
	r.NoError(err)

	ctxAt := func(h uint64) context.Context {
		ctx := genesis.WithGenesisContext(context.Background(), g)
		ctx = WithBlockCtx(ctx, BlockCtx{
			BlockHeight: h,
			GasLimit:    50_000_000,
			BaseFee:     big.NewInt(action.InitialBaseFee),
		})
		return WithFeatureCtx(ctx)
	}

	// Post-Atlantic: GenericValidator.ValidateWithState rejects ECDSA tx from 0xef0101 locked account.
	vLocked := makeValidator(lockedCode, lockedHash)
	err = vLocked.ValidateWithState(ctxAt(fork), selp)
	r.ErrorIs(err, action.ErrInvalidSender, "GenericValidator must independently reject ECDSA tx from 0xef0101 locked account")

	// Pre-Atlantic: same account is not rejected by the Atlantic lock check.
	r.NoError(vLocked.ValidateWithState(ctxAt(fork-1), selp))

	// Post-Atlantic: EIP-7702 revocable delegation (0xef0100) is NOT locked.
	v7702 := makeValidator(eip7702Code, eip7702Hash)
	r.NoError(v7702.ValidateWithState(ctxAt(fork), selp))

	// Post-Atlantic: GenericValidator.Validate rejects FrameTx with mismatched outer ChainID!
	ftx := types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   0,
		Sender:  common.BytesToAddress(identityset.Address(1).Bytes()),
		Fees: types.Fees{
			MaxFee:               uint256.NewInt(1_000_000_000_000_000),
			MaxPriorityFeePerGas: uint256.NewInt(1),
		},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, Value: new(uint256.Int), GasLimits: types.Limits{Execution: 50_000}},
		},
	})
	badOuterChainSelp, err := action.NewFrameTxSealedEnvelope(999, 4689, ftx)
	r.NoError(err)
	goodOuterChainSelp, err := action.NewFrameTxSealedEnvelope(1, 4689, ftx)
	r.NoError(err)
	chainCtx := WithBlockchainCtx(ctxAt(fork), BlockchainCtx{ChainID: 1, EvmNetworkID: 4689})
	vUnlocked := makeValidator(nil, hash.ZeroHash256)
	r.ErrorContains(vUnlocked.Validate(chainCtx, badOuterChainSelp), "outer chainID")
	r.NoError(vUnlocked.Validate(chainCtx, goodOuterChainSelp))
}

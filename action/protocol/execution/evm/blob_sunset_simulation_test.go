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

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

// blobSunsetGenesis has Vanuatu, which enables BLOBHASH, from height 1 and
// the blob sunset at height 6
func blobSunsetGenesis() genesis.Genesis {
	g := genesis.TestDefault()
	g.VanuatuBlockHeight = 1
	testutil.NormalizeGenesisHeights(&g.Blockchain)
	g.ToBeEnabledBlockHeight = 6
	return g
}

func ioAddress(t *testing.T, a common.Address) string {
	addr, err := address.FromBytes(a.Bytes())
	require.NoError(t, err)
	return addr.String()
}

// blobExecution is a blob tx carrying an execution of contract
func blobExecution(t *testing.T, contract common.Address, blobHash common.Hash) action.Envelope {
	return action.NewEnvelope(
		action.NewBlobTx(1, 1, testutil.TestGasLimit, big.NewInt(1), big.NewInt(10), nil,
			action.NewBlobTxData(uint256.NewInt(7), []common.Hash{blobHash}, nil)),
		action.NewExecution(ioAddress(t, contract), big.NewInt(0), nil))
}

// TestNewParamsBlobSunset checks that BLOBHASH reads zero once the blob
// sunset is active, even for a tx that carries blob hashes, while the block
// before the sunset still sees them.
func TestNewParamsBlobSunset(t *testing.T) {
	g := blobSunsetGenesis()
	var (
		blobHash = common.Hash{0x01, 0x02}
		origin   = common.BytesToAddress(identityset.Address(27).Bytes())
		contract = common.BytesToAddress([]byte{0x81})
		// PUSH0 BLOBHASH PUSH0 MSTORE PUSH1 0x20 PUSH0 RETURN: returns
		// BLOBHASH(0)
		code = common.FromHex("5f495f5260205ff3")
		elp  = blobExecution(t, contract, blobHash)
	)
	for _, height := range []uint64{g.ToBeEnabledBlockHeight - 1, g.ToBeEnabledBlockHeight} {
		ctx := protocol.WithActionCtx(context.Background(), protocol.ActionCtx{Caller: identityset.Address(27)})
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
			BlockHeight:    height,
			BlockTimeStamp: time.Unix(g.Timestamp, 0).Add(time.Duration(height) * time.Second),
			Producer:       identityset.Address(27),
			GasLimit:       testutil.TestGasLimit,
			BaseFee:        big.NewInt(1),
		})
		ctx = genesis.WithGenesisContext(ctx, g)
		ctx = protocol.WithBlockchainCtx(protocol.WithFeatureCtx(ctx), protocol.BlockchainCtx{ChainID: 1, EvmNetworkID: 100})
		ctx = WithHelperCtx(ctx, HelperContext{
			GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
			GetBlockTime: func(uint64) (time.Time, error) { return time.Time{}, nil },
		})
		sunset := protocol.MustGetFeatureCtx(ctx).DisableBlobAndKZG
		require.Equal(t, height == g.ToBeEnabledBlockHeight, sunset)

		ps, err := newParams(ctx, elp)
		require.NoError(t, err)
		if sunset {
			require.Empty(t, ps.txCtx.BlobHashes)
			require.Nil(t, ps.txCtx.BlobFeeCap)
		} else {
			require.Equal(t, []common.Hash{blobHash}, ps.txCtx.BlobHashes)
			require.Equal(t, big.NewInt(7), ps.txCtx.BlobFeeCap)
		}

		// run BLOBHASH under the tx context newParams built
		db := newAdapter(t, EnableCancunEVMOption())
		cfg := *params.AllDevChainProtocolChanges
		blockCtx := vm.BlockContext{BlockNumber: new(big.Int).SetUint64(height), Time: 1, Random: &common.Hash{}, BlobBaseFee: big.NewInt(1),
			CanTransfer: CanTransfer, Transfer: MakeTransfer}
		machine := vm.NewEVM(blockCtx, db, &cfg, vm.Config{})
		machine.SetTxContext(ps.txCtx)
		rules := cfg.Rules(blockCtx.BlockNumber, true, blockCtx.Time)
		db.Prepare(rules, origin, common.Address{}, &contract, vm.ActivePrecompiles(rules), nil)
		db.CreateAccount(contract)
		db.SetCode(contract, code)
		output, _, err := machine.Call(origin, contract, nil, 100000, new(uint256.Int))
		require.NoError(t, err)
		require.Len(t, output, 32)
		if sunset {
			require.Equal(t, common.Hash{}, common.BytesToHash(output))
		} else {
			require.Equal(t, blobHash, common.BytesToHash(output))
		}
	}
}

// TestSimulateExecutionBlobSunset checks that a simulation, which runs the tx
// as the block after the tip would, refuses a blob-carrying tx once that
// block is past the sunset, before it touches any state.
func TestSimulateExecutionBlobSunset(t *testing.T) {
	g := blobSunsetGenesis()
	errReached := errors.New("simulation got past the blob gate")
	reached := protocol.WithSimulatePreOpt(func(protocol.StateManager) error { return errReached })
	contract := common.BytesToAddress([]byte{0x81})
	plain := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasPrice(big.NewInt(10)).SetGasLimit(testutil.TestGasLimit).
		SetAction(action.NewExecution(ioAddress(t, contract), big.NewInt(0), nil)).Build()
	blob := blobExecution(t, contract, common.Hash{0x01})
	require.True(t, txDataHasBlob(blob))
	require.False(t, txDataHasBlob(plain))
	for _, tip := range []uint64{g.ToBeEnabledBlockHeight - 2, g.ToBeEnabledBlockHeight - 1} {
		postFork := tip+1 == g.ToBeEnabledBlockHeight
		ctx := genesis.WithGenesisContext(context.Background(), g)
		ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{ChainID: 1, EvmNetworkID: 100, Tip: protocol.TipInfo{
			Height:    tip,
			Timestamp: time.Unix(g.Timestamp, 0).Add(time.Duration(tip) * time.Second),
			BaseFee:   big.NewInt(action.InitialBaseFee),
		}})
		// a nil state manager: the gate must refuse before any state access
		_, _, err := SimulateExecution(ctx, nil, identityset.Address(27), blob, reached)
		if postFork {
			require.ErrorIs(t, err, action.ErrInvalidAct)
			require.ErrorContains(t, err, "blob transaction is disabled")
		} else {
			require.ErrorIs(t, err, errReached)
		}
		// a tx without blobs is not affected
		_, _, err = SimulateExecution(ctx, nil, identityset.Address(27), plain, reached)
		require.ErrorIs(t, err, errReached)
	}
}

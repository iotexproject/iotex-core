// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"crypto/ecdsa"
	"encoding/hex"
	"math"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_actpool"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

// makeSunsetBlobAction signs a native blob tx from identityset 28, the
// sender makeGasFieldTransferAction uses
func makeSunsetBlobAction(t *testing.T, nonce uint64) *action.SealedEnvelope {
	blob := action.NewBlobTx(1, nonce, testutil.TestGasLimit, big.NewInt(1), big.NewInt(action.InitialBaseFee), nil,
		action.NewBlobTxData(uint256.NewInt(1), []common.Hash{{1}}, nil))
	selp, err := action.Sign(action.NewEnvelope(blob, action.NewTransfer(big.NewInt(1), identityset.Address(29).String(), nil)), identityset.PrivateKey(28))
	require.NoError(t, err)
	require.True(t, selp.HasBlob())
	return selp
}

// makeHashlessSunsetBlobAction is a malformed blob tx without blob hashes,
// which is still a blob tx by its type
func makeHashlessSunsetBlobAction(t *testing.T, nonce uint64) *action.SealedEnvelope {
	blob := action.NewBlobTx(1, nonce, testutil.TestGasLimit, big.NewInt(1), big.NewInt(action.InitialBaseFee), nil,
		action.NewBlobTxData(uint256.NewInt(1), nil, nil))
	selp, err := action.Sign(action.NewEnvelope(blob, action.NewTransfer(big.NewInt(1), identityset.Address(29).String(), nil)), identityset.PrivateKey(28))
	require.NoError(t, err)
	require.Empty(t, selp.BlobHashes())
	require.True(t, selp.HasBlob())
	return selp
}

// makeFoldedSunsetBlobAction is makeSunsetBlobAction folded in a TX_CONTAINER
func makeFoldedSunsetBlobAction(t *testing.T, cfg Config, nonce uint64) *action.SealedEnvelope {
	evmID := cfg.Chain.EVMNetworkID
	tx := types.MustSignNewTx(identityset.PrivateKey(28).EcdsaPrivateKey().(*ecdsa.PrivateKey), types.NewCancunSigner(new(big.Int).SetUint64(uint64(evmID))), &types.BlobTx{
		ChainID: uint256.NewInt(uint64(evmID)), Nonce: nonce, Gas: testutil.TestGasLimit, GasTipCap: uint256.NewInt(1),
		GasFeeCap: uint256.NewInt(action.InitialBaseFee), Value: uint256.NewInt(1),
		To: common.BytesToAddress(identityset.Address(29).Bytes()), BlobFeeCap: uint256.NewInt(1), BlobHashes: []common.Hash{{1}},
	})
	_, sig, pub, err := action.ExtractTypeSigPubkey(tx)
	require.NoError(t, err)
	data, err := tx.MarshalBinary()
	require.NoError(t, err)
	core, err := action.EthRawToContainer(1, hex.EncodeToString(data))
	require.NoError(t, err)
	selp, err := (&action.Deserializer{}).SetEvmNetworkID(evmID).ActionToSealedEnvelope(&iotextypes.Action{
		Core: core, Signature: sig, SenderPubKey: pub.Bytes(), Encoding: iotextypes.Encoding_TX_CONTAINER,
	})
	require.NoError(t, err)
	_, folded := selp.Envelope.(action.TxContainer)
	require.True(t, folded)
	require.True(t, selp.HasBlob())
	return selp
}

func blockActionHashes(t *testing.T, blk *block.Block) []hash.Hash256 {
	hashes := make([]hash.Hash256, 0, len(blk.Actions))
	for _, selp := range blk.Actions {
		h, err := selp.Hash()
		require.NoError(t, err)
		hashes = append(hashes, h)
	}
	return hashes
}

// commitGasFieldBlock mints the block that follows tip with pending, commits
// it, and returns the new tip
func commitGasFieldBlock(t *testing.T, f Factory, cfg Config, tip protocol.TipInfo, pending map[string][]*action.SealedEnvelope) (*block.Block, protocol.TipInfo) {
	ctx := gasFieldCtx(cfg, tip)
	ap := mock_actpool.NewMockActPool(gomock.NewController(t))
	ap.EXPECT().BundlePool().Return(nil).Times(1)
	ap.EXPECT().PendingActionMap().Return(pending).Times(1)
	blk, err := f.Mint(ctx, ap, identityset.PrivateKey(27))
	require.NoError(t, err)
	require.NoError(t, f.PutBlock(ctx, blk))
	return blk, protocol.TipInfo{
		Height:        blk.Height(),
		Hash:          blk.HashBlock(),
		Timestamp:     blk.Timestamp(),
		GasUsed:       blk.GasUsed(),
		BaseFee:       blk.BaseFee(),
		BlobGasUsed:   blk.BlobGasUsed(),
		ExcessBlobGas: blk.ExcessBlobGas(),
	}
}

// TestWorkingSet_BlobSunsetMintConsumedBlob reproduces the fork-boundary
// trigger: H-1 consumed the sender's nonce 0, and H, the first height of the
// sunset, is minted before the pool is reset against H-1, so the pool still
// holds the blob at nonce 0 next to a plain transfer at nonce 1. The mint has
// to skip the stale blob on its own and include the transfer, and must not
// evict the sender's queue: the mock actpool fails the test on any
// DeleteAction call.
func TestWorkingSet_BlobSunsetMintConsumedBlob(t *testing.T) {
	r := require.New(t)
	const sunset = uint64(2)
	cfg := gasFieldTestConfig(math.MaxUint64)
	cfg.Genesis.ToBeEnabledBlockHeight = sunset
	f, _ := newGasFieldTestFactory(t, cfg)
	sender := identityset.Address(28).String()

	// H-1 consumes nonce 0. Which action consumed it does not matter to the
	// mint at H, only that the sender's nonce has moved past it.
	blk, tip := commitGasFieldBlock(t, f, cfg, protocol.TipInfo{}, map[string][]*action.SealedEnvelope{
		sender: {makeGasFieldTransferAction(t, 0)},
	})
	r.Equal(sunset-1, blk.Height())
	r.Len(blk.Actions, 1)

	stale, next := makeSunsetBlobAction(t, 0), makeGasFieldTransferAction(t, 1)
	nextHash, err := next.Hash()
	r.NoError(err)
	staleHash, err := stale.Hash()
	r.NoError(err)
	blk, _ = commitGasFieldBlock(t, f, cfg, tip, map[string][]*action.SealedEnvelope{
		sender: {stale, next},
	})
	r.Equal(sunset, blk.Height())
	hashes := blockActionHashes(t, blk)
	r.Contains(hashes, nextHash, "the sender's next nonce has to be minted at the fork height")
	r.NotContains(hashes, staleHash)
}

// TestWorkingSet_BlobSunsetMintUnconfirmedBlob covers a blob the chain has
// not consumed at the first height of the sunset: the mint leaves out the
// blob and the rest of its sender's actions, which cannot run before it, but
// leaves the queue in the pool for Reset to evict against committed state.
func TestWorkingSet_BlobSunsetMintUnconfirmedBlob(t *testing.T) {
	r := require.New(t)
	cfg := gasFieldTestConfig(math.MaxUint64)
	cfg.Genesis.ToBeEnabledBlockHeight = 1
	f, _ := newGasFieldTestFactory(t, cfg)
	sender := identityset.Address(28).String()

	for _, blob := range []*action.SealedEnvelope{makeSunsetBlobAction(t, 0), makeFoldedSunsetBlobAction(t, cfg, 0)} {
		// the mock actpool fails the test on any DeleteAction call
		ctx := gasFieldCtx(cfg, protocol.TipInfo{})
		ap := mock_actpool.NewMockActPool(gomock.NewController(t))
		ap.EXPECT().BundlePool().Return(nil).Times(1)
		ap.EXPECT().PendingActionMap().Return(map[string][]*action.SealedEnvelope{
			sender: {blob, makeGasFieldTransferAction(t, 1)},
		}).Times(1)
		blk, err := f.Mint(ctx, ap, identityset.PrivateKey(27))
		r.NoError(err)
		r.EqualValues(1, blk.Height())
		for _, selp := range blk.Actions {
			r.NotEqual(sender, selp.SenderAddress().String())
		}
	}
}

// TestWorkingSet_BlobSunsetValidateAndRun checks what validateAndRun tells
// the mint loop about a blob once the sunset is active: never to evict the
// sender, and to keep going with the sender only past a consumed nonce.
func TestWorkingSet_BlobSunsetValidateAndRun(t *testing.T) {
	r := require.New(t)
	const sunset = uint64(2)
	cfg := gasFieldTestConfig(math.MaxUint64)
	cfg.Genesis.ToBeEnabledBlockHeight = sunset
	f, _ := newGasFieldTestFactory(t, cfg)
	_, tip := commitGasFieldBlock(t, f, cfg, protocol.TipInfo{}, map[string][]*action.SealedEnvelope{
		identityset.Address(28).String(): {makeGasFieldTransferAction(t, 0)},
	})
	ctx := gasFieldCtx(cfg, tip)
	r.True(protocol.MustGetFeatureCtx(ctx).DisableBlobAndKZG)
	ws, err := f.(workingSetCreator).newWorkingSet(ctx, sunset)
	r.NoError(err)
	defer ws.Close()

	for _, tc := range []struct {
		name     string
		act      *action.SealedEnvelope
		popsAcct bool
	}{
		{"native consumed", makeSunsetBlobAction(t, 0), false},
		{"folded consumed", makeFoldedSunsetBlobAction(t, cfg, 0), false},
		{"hashless consumed", makeHashlessSunsetBlobAction(t, 0), false},
		{"native unconfirmed", makeSunsetBlobAction(t, 1), true},
		{"folded unconfirmed", makeFoldedSunsetBlobAction(t, cfg, 1), true},
		{"hashless unconfirmed", makeHashlessSunsetBlobAction(t, 1), true},
		{"native future", makeSunsetBlobAction(t, 5), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pop, remove, receipt, err := ws.validateAndRun(ctx, nil, tc.act, protocol.MustGetBlockCtx(ctx).GasLimit, 0, 6, true)
			require.NoError(t, err)
			require.Equal(t, tc.popsAcct, pop)
			require.False(t, remove, "the mint guard must not evict the sender's queue")
			require.Nil(t, receipt)
		})
	}
}

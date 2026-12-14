// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/mohae/deepcopy"
	"github.com/pkg/errors"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

func wrapEthTxAsSealedContainer(t *testing.T, tx *types.Transaction) *action.SealedEnvelope {
	t.Helper()
	r := require.New(t)
	raw, err := tx.MarshalBinary()
	r.NoError(err)
	_, sig, pubkey, err := action.ExtractTypeSigPubkey(tx)
	r.NoError(err)
	core, err := action.EthRawToContainer(1, hex.EncodeToString(raw))
	r.NoError(err)
	selp, err := (&action.Deserializer{}).SetEvmNetworkID(4689).ActionToSealedEnvelope(&iotextypes.Action{
		Core:         core,
		SenderPubKey: pubkey.Bytes(),
		Signature:    sig,
		Encoding:     iotextypes.Encoding_TX_CONTAINER,
	})
	r.NoError(err)
	return selp
}

func newTestBlobTxContainer(t *testing.T, keyIdx int, nonce uint64) *action.SealedEnvelope {
	t.Helper()
	r := require.New(t)
	blob := kzg4844.Blob{}
	commitment, err := kzg4844.BlobToCommitment(&blob)
	r.NoError(err)
	proof, err := kzg4844.ComputeBlobProof(&blob, commitment)
	r.NoError(err)
	sk := identityset.PrivateKey(keyIdx).EcdsaPrivateKey().(*ecdsa.PrivateKey)
	tx := types.MustSignNewTx(sk, types.NewCancunSigner(big.NewInt(4689)), &types.BlobTx{
		Nonce:      nonce,
		GasTipCap:  uint256.NewInt(10),
		GasFeeCap:  uint256.NewInt(2000000000000),
		Gas:        100000,
		To:         common.BytesToAddress(identityset.Address(2).Bytes()),
		Value:      uint256.NewInt(1),
		BlobFeeCap: uint256.NewInt(10),
		BlobHashes: []common.Hash{kzg4844.CalcBlobHashV1(sha256.New(), &commitment)},
		Sidecar: &types.BlobTxSidecar{
			Blobs:       []kzg4844.Blob{blob},
			Commitments: []kzg4844.Commitment{commitment},
			Proofs:      []kzg4844.Proof{proof},
		},
	})
	selp := wrapEthTxAsSealedContainer(t, tx)
	r.EqualValues(action.BlobTxType, selp.TxType())
	r.NotEmpty(selp.BlobHashes())
	r.NotNil(selp.BlobTxSidecar())
	return selp
}

func newTestDynamicFeeTxContainer(t *testing.T, keyIdx int, nonce uint64) *action.SealedEnvelope {
	t.Helper()
	r := require.New(t)
	sk := identityset.PrivateKey(keyIdx).EcdsaPrivateKey().(*ecdsa.PrivateKey)
	tx := types.MustSignNewTx(sk, types.NewLondonSigner(big.NewInt(4689)), &types.DynamicFeeTx{
		ChainID:   big.NewInt(4689),
		Nonce:     nonce,
		GasTipCap: big.NewInt(10),
		GasFeeCap: big.NewInt(2000000000000),
		Gas:       100000,
		To:        ptrAddress(common.BytesToAddress(identityset.Address(2).Bytes())),
		Value:     big.NewInt(1),
	})
	selp := wrapEthTxAsSealedContainer(t, tx)
	r.EqualValues(action.DynamicFeeTxType, selp.TxType())
	return selp
}

func ptrAddress(a common.Address) *common.Address {
	return &a
}

func newBlobPolicyMockStateReader(t *testing.T, ctrl *gomock.Controller) *mock_chainmanager.MockStateReader {
	t.Helper()
	r := require.New(t)
	sf := mock_chainmanager.NewMockStateReader(ctrl)
	sf.EXPECT().Height().Return(uint64(1), nil).AnyTimes()
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(acct interface{}, opts ...protocol.StateOption) (uint64, error) {
		a := acct.(*state.Account)
		r.NoError(a.AddBalance(big.NewInt(0).Mul(big.NewInt(1e18), big.NewInt(1000))))
		r.NoError(a.SetPendingNonce(1))
		return 0, nil
	}).AnyTimes()
	return sf
}

func readRejectionCounter(t *testing.T, label string) float64 {
	t.Helper()
	var m dto.Metric
	require.NoError(t, _actpoolMtc.WithLabelValues(label).Write(&m))
	return m.GetCounter().GetValue()
}

func TestActPool_RejectBlobTxPolicy(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	sf := newBlobPolicyMockStateReader(t, ctrl)

	g := deepcopy.Copy(genesis.TestDefault()).(genesis.Genesis)
	g.VanuatuBlockHeight = 0
	ctx := genesis.WithGenesisContext(context.Background(), g)

	t.Run("default allows blob tx", func(t *testing.T) {
		cfg := getActPoolCfg()
		r.False(cfg.RejectBlobTx)
		ap, err := NewActPool(g, sf, cfg)
		r.NoError(err)
		r.NoError(ap.Start(ctx))
		t.Cleanup(func() { r.NoError(ap.Stop(ctx)) })
		ap.AddActionEnvelopeValidators(protocol.NewGenericValidator(sf, accountutil.AccountState))

		blobTx := newTestBlobTxContainer(t, 1, 1)
		r.NoError(ap.Add(ctx, blobTx))
		r.EqualValues(1, ap.GetSize())
	})

	t.Run("rejectBlobTx rejects blob tx at admission without affecting normal txs or Validate", func(t *testing.T) {
		cfg := getActPoolCfg()
		cfg.RejectBlobTx = true
		ap, err := NewActPool(g, sf, cfg)
		r.NoError(err)
		r.NoError(ap.Start(ctx))
		t.Cleanup(func() { r.NoError(ap.Stop(ctx)) })
		ap.AddActionEnvelopeValidators(protocol.NewGenericValidator(sf, accountutil.AccountState))

		before := readRejectionCounter(t, "blobTxRejected")

		// EIP-4844 TX_CONTAINER blob tx is rejected at admission
		blobContainer := newTestBlobTxContainer(t, 1, 1)
		err = ap.Add(ctx, blobContainer)
		r.ErrorIs(err, action.ErrInvalidAct)
		r.ErrorContains(err, "blob transaction is rejected by actpool policy")
		r.Equal(before+1, readRejectionCounter(t, "blobTxRejected"))
		r.Zero(ap.GetSize())

		// Native protobuf BlobTxType envelope is also rejected at admission
		protoBlobElp := (&action.EnvelopeBuilder{}).
			SetTxType(action.BlobTxType).
			SetNonce(1).
			SetGasLimit(100000).
			SetDynamicGas(big.NewInt(10), big.NewInt(2000000000000)).
			SetBlobTxData(uint256.NewInt(10), []common.Hash{{1}}, nil).
			SetAction(action.NewTransfer(big.NewInt(1), identityset.Address(2).String(), nil)).
			Build()
		protoBlob, err := action.Sign(protoBlobElp, identityset.PrivateKey(1))
		r.NoError(err)
		err = ap.Add(ctx, protoBlob)
		r.ErrorIs(err, action.ErrInvalidAct)
		r.ErrorContains(err, "blob transaction is rejected by actpool policy")
		r.Equal(before+2, readRejectionCounter(t, "blobTxRejected"))
		r.Zero(ap.GetSize())

		// Block validation path (ap.Validate) must remain unaffected so peer blocks
		// and historical resync keep accepting valid blob transactions.
		valCtx := protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: 1}))
		r.NoError(ap.Validate(valCtx, blobContainer))

		// Legacy transfer from the same account is admitted normally.
		legacySame, err := action.SignedTransfer(
			identityset.Address(2).String(),
			identityset.PrivateKey(1),
			1,
			big.NewInt(1),
			nil,
			100000,
			big.NewInt(10),
		)
		r.NoError(err)
		r.NoError(ap.Add(ctx, legacySame))

		// EIP-1559 dynamic-fee tx from the same account is admitted normally.
		dynSame := newTestDynamicFeeTxContainer(t, 1, 2)
		r.NoError(ap.Add(ctx, dynSame))

		// EIP-1559 dynamic-fee tx and legacy transfer from another account are admitted normally.
		dynOther := newTestDynamicFeeTxContainer(t, 3, 1)
		r.NoError(ap.Add(ctx, dynOther))
		legacyOther, err := action.SignedTransfer(
			identityset.Address(2).String(),
			identityset.PrivateKey(4),
			1,
			big.NewInt(1),
			nil,
			100000,
			big.NewInt(10),
		)
		r.NoError(err)
		r.NoError(ap.Add(ctx, legacyOther))
		r.EqualValues(4, ap.GetSize())
	})
}

func TestActPool_RejectBlobTxStoreReloadPurgesBlobs(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	sf := newBlobPolicyMockStateReader(t, ctrl)

	g := deepcopy.Copy(genesis.TestDefault()).(genesis.Genesis)
	g.VanuatuBlockHeight = 0
	ctx := genesis.WithGenesisContext(context.Background(), g)

	storeCfg := StoreConfig{Datadir: t.TempDir()}
	encode := func(selp *action.SealedEnvelope) ([]byte, error) {
		return proto.Marshal(selp.Proto())
	}
	decode := func(blob []byte) (*action.SealedEnvelope, error) {
		a := &iotextypes.Action{}
		if err := proto.Unmarshal(blob, a); err != nil {
			return nil, err
		}
		return (&action.Deserializer{}).SetEvmNetworkID(4689).ActionToSealedEnvelope(a)
	}

	// Phase 1: run with RejectBlobTx=false and persist a blob tx (and a non-blob tx) in the store.
	cfg1 := getActPoolCfg()
	cfg1.RejectBlobTx = false
	ap1, err := NewActPool(g, sf, cfg1, WithStore(storeCfg, encode, decode))
	r.NoError(err)
	r.NoError(ap1.Start(ctx))
	ap1.AddActionEnvelopeValidators(protocol.NewGenericValidator(sf, accountutil.AccountState))

	blobTx := newTestBlobTxContainer(t, 1, 1)
	blobHash, err := blobTx.Hash()
	r.NoError(err)
	r.NoError(ap1.Add(ctx, blobTx))
	r.EqualValues(1, ap1.GetSize())
	_, err = ap1.(*actPool).store.Get(blobHash)
	r.NoError(err)

	// Also place a normal non-blob tx directly into the persistent store to confirm
	// non-blob entries are still reloaded normally when RejectBlobTx=true.
	normalTx, err := action.SignedTransfer(
		identityset.Address(2).String(),
		identityset.PrivateKey(3),
		1,
		big.NewInt(1),
		nil,
		100000,
		big.NewInt(10),
	)
	r.NoError(err)
	normalHash, err := normalTx.Hash()
	r.NoError(err)
	r.NoError(ap1.(*actPool).store.Put(normalTx))
	r.NoError(ap1.Stop(ctx))

	// Phase 2: restart with RejectBlobTx=true; cached blob tx must be skipped and
	// purged from the persistent store after Open returns without deadlocking.
	cfg2 := getActPoolCfg()
	cfg2.RejectBlobTx = true
	ap2, err := NewActPool(g, sf, cfg2, WithStore(storeCfg, encode, decode))
	r.NoError(err)
	ap2.AddActionEnvelopeValidators(protocol.NewGenericValidator(sf, accountutil.AccountState))
	r.NoError(ap2.Start(ctx))

	// Blob tx is not in the pool and has been purged from the store.
	r.EqualValues(1, ap2.GetSize())
	_, err = ap2.GetActionByHash(blobHash)
	r.ErrorIs(err, action.ErrNotFound)
	_, err = ap2.(*actPool).store.Get(blobHash)
	r.Equal(errBlobNotFound, errors.Cause(err))

	// Non-blob tx was reloaded cleanly.
	got, err := ap2.GetActionByHash(normalHash)
	r.NoError(err)
	gotHash, err := got.Hash()
	r.NoError(err)
	r.Equal(normalHash, gotHash)

	// Even if a residual blob tx remains in the store, GetActionByHash hides it when RejectBlobTx is true.
	r.NoError(ap2.(*actPool).store.Put(blobTx))
	_, err = ap2.GetActionByHash(blobHash)
	r.ErrorIs(err, action.ErrNotFound)
	r.NoError(ap2.(*actPool).store.Delete(blobHash))
	r.NoError(ap2.Stop(ctx))

	// Phase 3: verify the purged blob tx is permanently gone on disk.
	store, err := newActionStore(actionStoreConfig{Datadir: storeCfg.Datadir}, encode, decode)
	r.NoError(err)
	var reloaded []*action.SealedEnvelope
	r.NoError(store.Open(func(selp *action.SealedEnvelope) error {
		reloaded = append(reloaded, selp)
		return nil
	}))
	t.Cleanup(func() { r.NoError(store.Close()) })
	r.Len(reloaded, 1)
	reloadedHash, err := reloaded[0].Hash()
	r.NoError(err)
	r.Equal(normalHash, reloadedHash)
}

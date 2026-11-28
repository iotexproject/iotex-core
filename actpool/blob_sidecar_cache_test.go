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
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

func TestActPool_CacheHitValidatesBlobSidecar(t *testing.T) {
	r := require.New(t)
	blob := kzg4844.Blob{}
	commitment, err := kzg4844.BlobToCommitment(&blob)
	r.NoError(err)
	proof, err := kzg4844.ComputeBlobProof(&blob, commitment)
	r.NoError(err)
	const evmNetworkID = 4689
	tx, err := types.SignNewTx(identityset.PrivateKey(1).EcdsaPrivateKey().(*ecdsa.PrivateKey),
		types.NewCancunSigner(big.NewInt(evmNetworkID)), &types.BlobTx{
			ChainID:    uint256.NewInt(evmNetworkID),
			Nonce:      1,
			GasTipCap:  uint256.NewInt(1),
			GasFeeCap:  uint256.NewInt(1000),
			Gas:        100000,
			To:         common.BytesToAddress(identityset.Address(2).Bytes()),
			Value:      uint256.NewInt(1),
			BlobFeeCap: uint256.NewInt(1),
			BlobHashes: []common.Hash{kzg4844.CalcBlobHashV1(sha256.New(), &commitment)},
			Sidecar: &types.BlobTxSidecar{
				Blobs:       []kzg4844.Blob{blob},
				Commitments: []kzg4844.Commitment{commitment},
				Proofs:      []kzg4844.Proof{proof},
			},
		})
	r.NoError(err)
	toEnvelope := func(tx *types.Transaction) *action.SealedEnvelope {
		_, sig, pubkey, err := action.ExtractTypeSigPubkey(tx)
		r.NoError(err)
		raw, err := tx.MarshalBinary()
		r.NoError(err)
		core, err := action.EthRawToContainer(1, hex.EncodeToString(raw))
		r.NoError(err)
		selp, err := (&action.Deserializer{}).SetEvmNetworkID(evmNetworkID).ActionToSealedEnvelope(&iotextypes.Action{
			Core: core, SenderPubKey: pubkey.Bytes(), Signature: sig, Encoding: iotextypes.Encoding_TX_CONTAINER,
		})
		r.NoError(err)
		return selp
	}
	full := toEnvelope(tx)
	stripped := toEnvelope(tx.WithoutBlobTxSidecar())
	fullHash, err := full.Hash()
	r.NoError(err)
	strippedHash, err := stripped.Hash()
	r.NoError(err)
	r.Equal(fullHash, strippedHash)
	r.True(address.Equal(full.SenderAddress(), stripped.SenderAddress()))
	r.Equal(uint32(iotextypes.Encoding_TX_CONTAINER), full.Encoding())
	r.Equal(full.Encoding(), stripped.Encoding())
	r.NotEmpty(stripped.BlobHashes())
	r.Nil(stripped.BlobTxSidecar())

	g := genesis.TestDefault()
	g.VanuatuBlockHeight = 0
	ctx := protocol.WithFeatureCtx(protocol.WithBlockCtx(genesis.WithGenesisContext(context.Background(), g), protocol.BlockCtx{BlockHeight: 1}))
	sf := mock_chainmanager.NewMockStateReader(gomock.NewController(t))
	pool, err := NewActPool(g, sf, getActPoolCfg(), func(ap *actPool) error {
		ap.bundlePool = NewBundlePool(g)
		return nil
	})
	r.NoError(err)
	ap := pool.(*actPool)
	ap.AddActionEnvelopeValidators(protocol.NewGenericValidator(sf,
		func(context.Context, protocol.StateReader, address.Address) (*state.Account, error) {
			return state.NewAccount()
		}))
	// Validate the full envelope before placing it in the action cache.
	r.NoError(ap.Validate(ctx, full))
	ap.allActions.Set(fullHash, full)

	t.Run("Validate", func(t *testing.T) {
		require.ErrorContains(t, ap.Validate(ctx, stripped), "failed to validate blob sidecar: sidecar is missing")
		require.NoError(t, ap.Validate(ctx, full))
	})
	t.Run("AddBundle", func(t *testing.T) {
		bundle := func(selp *action.SealedEnvelope) *action.Bundle {
			b := action.NewBundle()
			require.NoError(t, b.Add(selp))
			b.SetTargetBlockHeight(1)
			return b
		}
		bp := ap.BundlePool()
		require.ErrorContains(t, bp.AddBundle(ctx, full.SenderAddress(), "blob", bundle(stripped)), "blob transactions are not allowed")
		require.Zero(t, bp.Size())
		require.ErrorContains(t, bp.AddBundle(ctx, full.SenderAddress(), "blob", bundle(full)), "blob transactions are not allowed")
		require.Zero(t, bp.Size())
	})
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"crypto/ecdsa"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func buildValidSignedProtoForEncoding(t *testing.T, enc iotextypes.Encoding, evmID uint32) *iotextypes.Action {
	t.Helper()
	r := require.New(t)
	pk := identityset.PrivateKey(1)
	sk := pk.EcdsaPrivateKey().(*ecdsa.PrivateKey)
	to := common.BytesToAddress(identityset.Address(2).Bytes())

	switch enc {
	case iotextypes.Encoding_IOTEX_PROTOBUF:
		tsf := NewTransfer(big.NewInt(1), identityset.Address(2).String(), nil)
		elp := (&EnvelopeBuilder{}).SetNonce(1).SetGasLimit(100000).SetGasPrice(big.NewInt(1)).SetAction(tsf).Build()
		signed, err := Sign(elp, pk)
		r.NoError(err)
		return signed.Proto()

	case iotextypes.Encoding_ETHEREUM_EIP155, iotextypes.Encoding_ETHEREUM_UNPROTECTED:
		tsf := NewTransfer(big.NewInt(1), identityset.Address(2).String(), nil)
		elp := (&EnvelopeBuilder{}).SetNonce(1).SetGasLimit(100000).SetGasPrice(big.NewInt(1)).SetAction(tsf).Build()
		tx, err := elp.ToEthTx()
		r.NoError(err)
		signer, err := NewEthSigner(enc, evmID)
		r.NoError(err)
		rawHash := signer.Hash(tx)
		sig, err := pk.Sign(rawHash[:])
		r.NoError(err)
		return &iotextypes.Action{
			Core:         elp.Proto(),
			SenderPubKey: pk.PublicKey().Bytes(),
			Signature:    sig,
			Encoding:     enc,
		}

	case iotextypes.Encoding_TX_CONTAINER:
		signer := types.LatestSignerForChainID(big.NewInt(int64(evmID)))
		tx := types.MustSignNewTx(sk, signer, &types.DynamicFeeTx{
			ChainID:   big.NewInt(int64(evmID)),
			Nonce:     1,
			GasTipCap: big.NewInt(1),
			GasFeeCap: big.NewInt(2),
			Gas:       100000,
			To:        &to,
			Value:     big.NewInt(1),
		})
		raw, err := tx.MarshalBinary()
		r.NoError(err)
		_, sig, pubkey, err := ExtractTypeSigPubkey(tx)
		r.NoError(err)
		return &iotextypes.Action{
			Core: &iotextypes.ActionCore{
				ChainID: 1,
				Action:  &iotextypes.ActionCore_TxContainer{TxContainer: &iotextypes.TxContainer{Raw: raw}},
			},
			SenderPubKey: pubkey.Bytes(),
			Signature:    sig,
			Encoding:     iotextypes.Encoding_TX_CONTAINER,
		}

	default:
		t.Fatalf("unsupported encoding: %v", enc)
		return nil
	}
}

func TestLoadProtoRejectsMalformedPubkeysAcrossEncodings(t *testing.T) {
	const evmID = 4689
	compressedKey := append([]byte{0x02}, make([]byte, 32)...)
	badKeys := []struct {
		name string
		key  []byte
	}{
		{name: "nil", key: nil},
		{name: "empty", key: []byte{}},
		{name: "1-byte", key: []byte{0x04}},
		{name: "20-byte", key: make([]byte, 20)},
		{name: "compressed-33-byte", key: compressedKey},
	}
	encodings := []iotextypes.Encoding{
		iotextypes.Encoding_IOTEX_PROTOBUF,
		iotextypes.Encoding_ETHEREUM_EIP155,
		iotextypes.Encoding_ETHEREUM_UNPROTECTED,
		iotextypes.Encoding_TX_CONTAINER,
	}

	d := (&Deserializer{}).SetEvmNetworkID(evmID)
	for _, enc := range encodings {
		validPB := buildValidSignedProtoForEncoding(t, enc, evmID)
		// First assert the unmodified valid action loads cleanly for this encoding.
		loaded, err := d.ActionToSealedEnvelope(proto.Clone(validPB).(*iotextypes.Action))
		require.NoError(t, err, "valid %s action must load cleanly", enc.String())
		require.NotNil(t, loaded.SenderAddress())

		// Now mutate only SenderPubKey and assert the public-key validation fails with crypto.ErrPublicKey.
		for _, tc := range badKeys {
			t.Run(enc.String()+"/"+tc.name, func(t *testing.T) {
				pb := proto.Clone(validPB).(*iotextypes.Action)
				pb.SenderPubKey = tc.key
				_, err := d.ActionToSealedEnvelope(pb)
				require.ErrorIs(t, err, crypto.ErrPublicKey)
			})
		}
	}
	// Ensure SetCodeTx inside TX_CONTAINER also loads cleanly and fails with crypto.ErrPublicKey when SenderPubKey is stripped.
	t.Run("TX_CONTAINER_SetCode/nil", func(t *testing.T) {
		pk := identityset.PrivateKey(1)
		sk := pk.EcdsaPrivateKey().(*ecdsa.PrivateKey)
		signer := types.LatestSignerForChainID(big.NewInt(evmID))
		auth, err := types.SignSetCode(sk, types.SetCodeAuthorization{
			ChainID: *uint256.NewInt(evmID),
			Address: common.BytesToAddress(identityset.Address(5).Bytes()),
			Nonce:   1,
		})
		require.NoError(t, err)
		tx := types.MustSignNewTx(sk, signer, &types.SetCodeTx{
			ChainID:   uint256.NewInt(evmID),
			Nonce:     1,
			GasTipCap: uint256.NewInt(1),
			GasFeeCap: uint256.NewInt(2),
			Gas:       100000,
			To:        common.BytesToAddress(identityset.Address(2).Bytes()),
			Value:     uint256.NewInt(0),
			AuthList:  []types.SetCodeAuthorization{auth},
		})
		raw, err := tx.MarshalBinary()
		require.NoError(t, err)
		_, sig, pubkey, err := ExtractTypeSigPubkey(tx)
		require.NoError(t, err)
		pb := &iotextypes.Action{
			Core: &iotextypes.ActionCore{
				ChainID: 1,
				Action:  &iotextypes.ActionCore_TxContainer{TxContainer: &iotextypes.TxContainer{Raw: raw}},
			},
			SenderPubKey: pubkey.Bytes(),
			Signature:    sig,
			Encoding:     iotextypes.Encoding_TX_CONTAINER,
		}
		_, err = d.ActionToSealedEnvelope(proto.Clone(pb).(*iotextypes.Action))
		require.NoError(t, err)
		pb.SenderPubKey = nil
		_, err = d.ActionToSealedEnvelope(pb)
		require.ErrorIs(t, err, crypto.ErrPublicKey)
	})
}

func TestSealedEnvelopeNilPubkeyHelpers(t *testing.T) {
	r := require.New(t)
	tsf := NewTransfer(big.NewInt(1), identityset.Address(1).String(), nil)
	elp := (&EnvelopeBuilder{}).SetNonce(1).SetGasLimit(100000).SetGasPrice(big.NewInt(1)).SetAction(tsf).Build()
	selp := &SealedEnvelope{
		Envelope: elp,
		encoding: iotextypes.Encoding_IOTEX_PROTOBUF,
	}

	r.Nil(selp.SrcPubkey())
	r.Nil(selp.SenderAddress())
	pb := selp.Proto()
	r.NotNil(pb)
	r.Nil(pb.SenderPubKey)
	h, err := selp.Hash()
	r.NoError(err)
	r.NotEmpty(h)
	// Confirm non-nil pubkey roundtrip remains unchanged.
	pk := identityset.PrivateKey(0).PublicKey()
	r.NotNil(pk)
	_, err = crypto.BytesToPublicKey(pk.Bytes())
	r.NoError(err)
}

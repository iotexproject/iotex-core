// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"math/big"
	"testing"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestLoadProtoRejectsMalformedPubkeysAcrossEncodings(t *testing.T) {
	r := require.New(t)
	tsf := NewTransfer(big.NewInt(1), identityset.Address(1).String(), nil)
	elp := (&EnvelopeBuilder{}).SetNonce(1).SetGasLimit(100000).SetGasPrice(big.NewInt(1)).SetAction(tsf).Build()
	signed, err := Sign(elp, identityset.PrivateKey(0))
	r.NoError(err)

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
		iotextypes.Encoding_TX_CONTAINER,
	}

	d := (&Deserializer{}).SetEvmNetworkID(4689)
	for _, enc := range encodings {
		for _, tc := range badKeys {
			t.Run(enc.String()+"/"+tc.name, func(t *testing.T) {
				pb := signed.Proto()
				pb.Encoding = enc
				pb.SenderPubKey = tc.key
				_, err := d.ActionToSealedEnvelope(pb)
				require.Error(t, err)
			})
		}
	}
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

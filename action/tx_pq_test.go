// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"crypto/rand"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

func TestPQTx_SLHDSA_EncodeDecodeVerifyAndProtoRoundTrip(t *testing.T) {
	r := require.New(t)
	const evmChainID = uint64(4689)

	slhPub, slhPriv, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, rand.Reader)
	r.NoError(err)
	to := common.HexToAddress("0x000000000000000000000000000000000000CAFE")

	tx := &PQTx{
		ChainID:       evmChainID,
		Nonce:         7,
		GasTipCap:     big.NewInt(1_000_000_000),
		GasFeeCap:     big.NewInt(2_000_000_000),
		GasLimit:      500_000,
		To:            &to,
		Value:         big.NewInt(12345),
		Data:          []byte{0xde, 0xad, 0xbe, 0xef},
		PQAlgorithmID: pqcrypto.AlgSLHDSASHA2192s,
		PQPublicKey:   slhPub,
	}
	r.NoError(tx.SignPQ(slhPriv, nil))

	raw, err := tx.Encode()
	r.NoError(err)
	r.Equal(byte(PQTxType), raw[0])
	r.LessOrEqual(len(raw), PQTxMaxEnvelopeBytes)

	decoded, err := DecodePQTx(raw)
	r.NoError(err)
	r.Equal(tx.ChainID, decoded.ChainID)
	r.Equal(tx.Nonce, decoded.Nonce)
	r.Equal(0, tx.Value.Cmp(decoded.Value))
	r.Equal(*tx.To, *decoded.To)
	r.Equal(tx.PQAlgorithmID, decoded.PQAlgorithmID)
	r.Equal(tx.PQPublicKey, decoded.PQPublicKey)
	r.Equal(tx.PQSignature, decoded.PQSignature)
	r.False(decoded.HasLegacySignature())
	r.NoError(decoded.VerifyStateless(evmChainID))

	// Wrong chainID must fail.
	r.ErrorIs(decoded.VerifyStateless(4690), ErrInvalidPQTx)

	// Tampered signature must fail.
	tampered := *decoded
	tampered.PQSignature = append([]byte(nil), decoded.PQSignature...)
	tampered.PQSignature[0] ^= 0xff
	r.ErrorIs(tampered.VerifyStateless(evmChainID), ErrInvalidPQSignature)

	// SealedEnvelope protobuf round-trip.
	selp, err := NewPQSealedEnvelope(1, uint32(evmChainID), tx)
	r.NoError(err)
	r.True(selp.Protected())
	r.EqualValues(PQTxType, selp.TxType())
	r.NoError(selp.VerifySignature())
	wantHash, err := selp.Hash()
	r.NoError(err)

	pbAct := selp.Proto()
	deser := (&Deserializer{}).SetEvmNetworkID(uint32(evmChainID))
	selp2, err := deser.ActionToSealedEnvelope(pbAct)
	r.NoError(err)
	r.NotNil(selp2.PQTx())
	r.NoError(selp2.VerifySignature())
	gotHash, err := selp2.Hash()
	r.NoError(err)
	r.Equal(wantHash, gotHash)
}

func TestPQTx_TransitionalHybridAndZeroV(t *testing.T) {
	r := require.New(t)
	const evmChainID = uint64(4689)

	slhPub, slhPriv, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, rand.Reader)
	r.NoError(err)
	ecdsaKey, err := ethcrypto.GenerateKey()
	r.NoError(err)
	wantECDSA := ethcrypto.PubkeyToAddress(ecdsaKey.PublicKey)

	tx := &PQTx{
		ChainID:       evmChainID,
		Nonce:         1,
		GasTipCap:     big.NewInt(1),
		GasFeeCap:     big.NewInt(10),
		GasLimit:      100_000,
		Value:         big.NewInt(0),
		PQAlgorithmID: pqcrypto.AlgSLHDSASHA2192s,
		PQPublicKey:   slhPub,
	}
	r.NoError(tx.SignPQ(slhPriv, nil))
	r.NoError(tx.SignLegacyECDSA(ecdsaKey))

	// Test both v in {27, 28} and y-parity v in {0, 1} (including canonical 0x80 for v=0).
	for _, normalizeYParity := range []bool{false, true} {
		txCopy := *tx
		if normalizeYParity {
			txCopy.LegacyV = big.NewInt(tx.LegacyV.Int64() - 27)
		}
		raw, err := txCopy.Encode()
		r.NoError(err)
		dec, err := DecodePQTx(raw)
		r.NoError(err)
		r.True(dec.HasLegacySignature())
		got, err := dec.RecoverLegacyECDSASender()
		r.NoError(err)
		r.Equal(wantECDSA, got)
	}
}

func TestPQTx_RejectMalformedAndDisallowed(t *testing.T) {
	r := require.New(t)
	r.ErrorIs(func() error { _, err := DecodePQTx([]byte{0x04, 0xc0}); return err }(), ErrInvalidPQTx)
	r.ErrorIs(func() error { _, err := DecodePQTx(make([]byte, PQTxMaxEnvelopeBytes+1)); return err }(), ErrInvalidPQTx)

	// Disallowed algorithm IDs (0x0000, 0x0022 SHAKE reserved, 0x0030 XMSS consensus-only, 0x8000 BunkerNet).
	for _, badAlg := range []uint16{0x0000, 0x0022, 0x0030, 0x8000} {
		tx := &PQTx{
			ChainID:       4689,
			GasTipCap:     big.NewInt(1),
			GasFeeCap:     big.NewInt(1),
			GasLimit:      21_000,
			PQAlgorithmID: badAlg,
			PQPublicKey:   make([]byte, 48),
			PQSignature:   make([]byte, 64),
		}
		r.ErrorIs(tx.VerifyStateless(4689), ErrInvalidPQTx)
	}
}

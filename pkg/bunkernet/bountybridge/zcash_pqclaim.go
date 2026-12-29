// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bountybridge

import (
	"crypto/mlkem"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/ethereum/go-ethereum/common"
	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/hkdf"
)

const (
	PQClaimEnvelopeVersion  byte = 0x01
	MLKEM768SeedBytes            = 64
	MLKEM768EncapKeyBytes        = 1184
	MLKEM768CiphertextBytes      = 1088
	ChaCha20NonceBytes           = 12
	ChaCha20TagBytes             = 16

	pqClaimHKDFInfo = "IoTeX-BunkerNet-Zcash-MLKEM768-Claim-v1"
	pqClaimAADTag   = "BNK-ZCASH-CLAIM-AAD-V1"
)

// DecryptedShieldedClaim holds the authenticated plaintext decrypted by the FROST committee.
type DecryptedShieldedClaim struct {
	UnifiedAddress string                `json:"ua"`
	ShieldedMemo   string                `json:"memo,omitempty"`
	ParsedUA       *ParsedUnifiedAddress `json:"-"`
}

type pqClaimPlaintext struct {
	UA   string `json:"ua"`
	Memo string `json:"memo,omitempty"`
}

// GenerateMLKEM768KeyPair generates a FIPS 203 ML-KEM-768 decapsulation/encapsulation
// keypair (deterministic from seed64 if len(seed64) == 64, else fresh crypto/rand).
func GenerateMLKEM768KeyPair(seed64 []byte) (*mlkem.DecapsulationKey768, []byte, error) {
	var (
		dk  *mlkem.DecapsulationKey768
		err error
	)
	if len(seed64) > 0 {
		if len(seed64) != MLKEM768SeedBytes {
			return nil, nil, fmt.Errorf("mlkem768: seed must be %d bytes, got %d", MLKEM768SeedBytes, len(seed64))
		}
		dk, err = mlkem.NewDecapsulationKey768(seed64)
	} else {
		dk, err = mlkem.GenerateKey768()
	}
	if err != nil {
		return nil, nil, err
	}
	return dk, dk.EncapsulationKey().Bytes(), nil
}

// BuildShieldedClaimAAD constructs the canonical Associated Data binding an encrypted
// Zcash claim strictly to (bunkerChainId, targetKind, targetId, pinnedVerifierCodeHash, winnerAddr).
func BuildShieldedClaimAAD(
	bunkerChainID uint64,
	targetKind uint8,
	targetID uint32,
	pinnedVerifierCodeHash common.Hash,
	winnerAddr common.Address,
) []byte {
	aad := make([]byte, len(pqClaimAADTag)+8+1+4+32+20)
	off := copy(aad, pqClaimAADTag)
	binary.BigEndian.PutUint64(aad[off:off+8], bunkerChainID)
	off += 8
	aad[off] = targetKind
	off++
	binary.BigEndian.PutUint32(aad[off:off+4], targetID)
	off += 4
	copy(aad[off:off+32], pinnedVerifierCodeHash[:])
	off += 32
	copy(aad[off:off+20], winnerAddr[:])
	return aad
}

func deriveClaimAEADKey(sharedSecret []byte, encapKeyBytes []byte) ([]byte, error) {
	salt := sha256.Sum256(encapKeyBytes)
	r := hkdf.New(sha256.New, sharedSecret, salt[:], []byte(pqClaimHKDFInfo))
	key := make([]byte, chacha20poly1305.KeySize)
	if _, err := io.ReadFull(r, key); err != nil {
		return nil, err
	}
	return key, nil
}

// EncryptShieldedPayoutClaim validates that unifiedAddress is a strictly shielded
// ZIP-316 Unified Address ("u1..." / "utest1...") and encrypts it to the FROST
// committee's FIPS 203 ML-KEM-768 encapsulation key using HKDF-SHA256 + ChaCha20-Poly1305.
//
// Wire layout:
//
//	[0]           version = 0x01 (1B)
//	[1..1089)     mlkem768Ciphertext (1088B)
//	[1089..1101)  chacha20Nonce (12B)
//	[1101..)      aeadCiphertextAndPoly1305Tag
func EncryptShieldedPayoutClaim(
	encapKeyBytes []byte,
	expectedNet ZcashNetwork,
	unifiedAddress string,
	shieldedMemo string,
	bunkerChainID uint64,
	targetKind uint8,
	targetID uint32,
	pinnedVerifierCodeHash common.Hash,
	winnerAddr common.Address,
) ([]byte, error) {
	if len(shieldedMemo) > 512 {
		return nil, errors.New("pqclaim: Orchard shielded memo cannot exceed 512 bytes")
	}
	parsedUA, err := DecodeShieldedUnifiedAddress(unifiedAddress, expectedNet)
	if err != nil {
		return nil, fmt.Errorf("pqclaim: invalid shielded Unified Address: %w", err)
	}
	if !parsedUA.HasOrchard() {
		return nil, errors.New("pqclaim: Unified Address must include a Typecode 0x03 Orchard shielded receiver")
	}

	ek, err := mlkem.NewEncapsulationKey768(encapKeyBytes)
	if err != nil {
		return nil, fmt.Errorf("pqclaim: invalid ML-KEM-768 encapsulation key: %w", err)
	}
	sharedKey, kemCT := ek.Encapsulate()
	defer clear(sharedKey)

	aeadKey, err := deriveClaimAEADKey(sharedKey, encapKeyBytes)
	if err != nil {
		return nil, err
	}
	defer clear(aeadKey)

	aead, err := chacha20poly1305.New(aeadKey)
	if err != nil {
		return nil, err
	}
	var nonce [ChaCha20NonceBytes]byte
	if _, err := io.ReadFull(rand.Reader, nonce[:]); err != nil {
		return nil, err
	}

	pt, err := json.Marshal(pqClaimPlaintext{UA: unifiedAddress, Memo: shieldedMemo})
	if err != nil {
		return nil, err
	}
	aad := BuildShieldedClaimAAD(bunkerChainID, targetKind, targetID, pinnedVerifierCodeHash, winnerAddr)
	sealed := aead.Seal(nil, nonce[:], pt, aad)

	envelope := make([]byte, 0, 1+len(kemCT)+ChaCha20NonceBytes+len(sealed))
	envelope = append(envelope, PQClaimEnvelopeVersion)
	envelope = append(envelope, kemCT...)
	envelope = append(envelope, nonce[:]...)
	envelope = append(envelope, sealed...)
	return envelope, nil
}

// DecryptShieldedPayoutClaim decapsulates the ML-KEM-768 ciphertext, authenticates
// the ChaCha20-Poly1305 AEAD tag against (bunkerChainId, targetKind, targetId,
// pinnedVerifierCodeHash, winnerAddr), and validates the ZIP-316 Orchard receiver.
func DecryptShieldedPayoutClaim(
	decapKey *mlkem.DecapsulationKey768,
	envelope []byte,
	expectedNet ZcashNetwork,
	bunkerChainID uint64,
	targetKind uint8,
	targetID uint32,
	pinnedVerifierCodeHash common.Hash,
	winnerAddr common.Address,
) (*DecryptedShieldedClaim, error) {
	if decapKey == nil {
		return nil, errors.New("pqclaim: nil ML-KEM-768 decapsulation key")
	}
	minBytes := 1 + MLKEM768CiphertextBytes + ChaCha20NonceBytes + ChaCha20TagBytes + 2
	if len(envelope) < minBytes || envelope[0] != PQClaimEnvelopeVersion {
		return nil, errors.New("pqclaim: malformed ML-KEM-768 claim envelope")
	}

	kemCT := envelope[1 : 1+MLKEM768CiphertextBytes]
	nonce := envelope[1+MLKEM768CiphertextBytes : 1+MLKEM768CiphertextBytes+ChaCha20NonceBytes]
	sealed := envelope[1+MLKEM768CiphertextBytes+ChaCha20NonceBytes:]

	sharedKey, err := decapKey.Decapsulate(kemCT)
	if err != nil {
		return nil, fmt.Errorf("pqclaim: ML-KEM-768 decapsulation failed: %w", err)
	}
	defer clear(sharedKey)

	aeadKey, err := deriveClaimAEADKey(sharedKey, decapKey.EncapsulationKey().Bytes())
	if err != nil {
		return nil, err
	}
	defer clear(aeadKey)

	aead, err := chacha20poly1305.New(aeadKey)
	if err != nil {
		return nil, err
	}
	aad := BuildShieldedClaimAAD(bunkerChainID, targetKind, targetID, pinnedVerifierCodeHash, winnerAddr)
	pt, err := aead.Open(nil, nonce, sealed, aad)
	if err != nil {
		return nil, fmt.Errorf("pqclaim: ChaCha20-Poly1305 authentication failed: %w", err)
	}

	var decoded pqClaimPlaintext
	if err := json.Unmarshal(pt, &decoded); err != nil {
		return nil, fmt.Errorf("pqclaim: invalid plaintext JSON: %w", err)
	}
	if len(decoded.Memo) > 512 {
		return nil, errors.New("pqclaim: decrypted memo exceeds 512 bytes")
	}
	parsedUA, err := DecodeShieldedUnifiedAddress(decoded.UA, expectedNet)
	if err != nil {
		return nil, fmt.Errorf("pqclaim: decrypted Unified Address invalid: %w", err)
	}
	if !parsedUA.HasOrchard() {
		return nil, errors.New("pqclaim: decrypted Unified Address missing Orchard receiver")
	}

	return &DecryptedShieldedClaim{
		UnifiedAddress: decoded.UA,
		ShieldedMemo:   decoded.Memo,
		ParsedUA:       parsedUA,
	}, nil
}

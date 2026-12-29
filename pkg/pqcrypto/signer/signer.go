// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// Package signer is the wallet side of pqcrypto: key construction, wallet-profile
// key derivation, and signing. Consensus code must not import it.
package signer

import (
	"bytes"
	"fmt"
	"math"
	"reflect"

	"github.com/cloudflare/circl/sign/slhdsa"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

// SeedSize returns the FIPS 205 keygen seed size, 3n bytes, for alg
// (SK.seed || SK.prf || PK.seed), or 0 if unsupported.
func SeedSize(alg uint16) int {
	info, err := pqcrypto.Lookup(alg)
	if err != nil || info.Family != pqcrypto.FamilyHash {
		return 0
	}
	// FIPS 205: the public key is PK.seed || PK.root, so n = pkSize/2.
	return 3 * info.PublicKeySize / 2
}

// PublicKey is an immutable, validated post-quantum public key.
type PublicKey struct {
	alg uint16
	raw []byte
}

// ParsePublicKey validates b as a public key for algorithm alg. Values above
// 0xFFFF are rejected rather than truncated.
func ParsePublicKey(alg uint32, b []byte) (*PublicKey, error) {
	if alg > math.MaxUint16 {
		return nil, fmt.Errorf("%w: 0x%x", pqcrypto.ErrUnsupportedAlg, alg)
	}
	info, err := pqcrypto.Lookup(uint16(alg))
	if err != nil {
		return nil, err
	}
	if len(b) != info.PublicKeySize {
		return nil, fmt.Errorf("%w: %s public key must be %d bytes, got %d",
			pqcrypto.ErrInvalidPublicKey, info.Name, info.PublicKeySize, len(b))
	}
	return &PublicKey{alg: uint16(alg), raw: bytes.Clone(b)}, nil
}

// Alg returns the canonical uint16 algorithm ID.
func (pk *PublicKey) Alg() uint16 { return pk.alg }

// AlgU32 returns the algorithm ID widened to uint32 for native messages.
func (pk *PublicKey) AlgU32() uint32 { return uint32(pk.alg) }

// Bytes returns a copy of the serialized public key.
func (pk *PublicKey) Bytes() []byte { return bytes.Clone(pk.raw) }

// Equal reports whether pk and other have the same algorithm and key bytes.
func (pk *PublicKey) Equal(other *PublicKey) bool {
	return pk != nil && other != nil && pk.alg == other.alg && bytes.Equal(pk.raw, other.raw)
}

// Verify reports whether sig is a valid pure-mode signature over msg under
// signing context ctx.
func (pk *PublicKey) Verify(ctx, msg, sig []byte) bool {
	return pk != nil && pqcrypto.Verify(pk.alg, pk.raw, msg, ctx, sig) == nil
}

// PrivateKey is a post-quantum signing key.
type PrivateKey struct {
	alg  uint16
	priv []byte
	pub  *PublicKey
}

// NewKeyFromSeeds runs FIPS 205 slh_keygen_internal (Algorithm 18) on
// seeds = SK.seed || SK.prf || PK.seed.
func NewKeyFromSeeds(alg uint16, seeds []byte) (*PrivateKey, error) {
	want := SeedSize(alg)
	if want == 0 {
		return nil, fmt.Errorf("%w: 0x%04x", pqcrypto.ErrUnsupportedAlg, alg)
	}
	if len(seeds) != want {
		return nil, fmt.Errorf("seeds must be %d bytes, got %d", want, len(seeds))
	}
	// pqcrypto.GenerateKey reads SK.seed, SK.prf and PK.seed from the reader
	// in that exact order (FIPS 205 Algorithm 21 -> Algorithm 18).
	pub, priv, err := pqcrypto.GenerateKey(alg, bytes.NewReader(seeds))
	if err != nil {
		return nil, err
	}
	pk, err := ParsePublicKey(uint32(alg), pub)
	if err != nil {
		clear(priv)
		return nil, err
	}
	return &PrivateKey{alg: alg, priv: priv, pub: pk}, nil
}

// Close performs a best-effort zeroization of the private key bytes.
func (k *PrivateKey) Close() {
	if k != nil {
		clear(k.priv)
	}
}

// PublicKey returns the matching public key.
func (k *PrivateKey) PublicKey() *PublicKey { return k.pub }

// Sign returns a hedged pure-mode signature over msg under context (IIP-65
// §12.3) and verifies the produced signature against the public key before
// returning it.
func (k *PrivateKey) Sign(context, msg []byte) ([]byte, error) {
	sig, err := pqcrypto.Sign(k.alg, k.priv, msg, context)
	if err != nil {
		return nil, err
	}
	if err := pqcrypto.Verify(k.alg, k.pub.raw, msg, context, sig); err != nil {
		clear(sig)
		return nil, fmt.Errorf("signer: verify-before-release failed: %w", err)
	}
	return sig, nil
}

// SignDeterministic returns the deterministic pure-mode signature over msg
// under context. It is for test vectors only (IIP-65 §12.3).
func (k *PrivateKey) SignDeterministic(context, msg []byte) ([]byte, error) {
	var id slhdsa.ID
	switch k.alg {
	case pqcrypto.AlgSLHDSASHA2192s:
		id = slhdsa.SHA2_192s
	case pqcrypto.AlgSLHDSASHAKE192s:
		id = slhdsa.SHAKE_192s
	default:
		return nil, fmt.Errorf("%w: 0x%04x", pqcrypto.ErrUnsupportedAlg, k.alg)
	}
	if len(context) > pqcrypto.MaxContextSize {
		return nil, pqcrypto.ErrContextTooLong
	}
	sk := slhdsa.PrivateKey{ID: id}
	defer wipeSLHPrivateKey(&sk)
	if err := sk.UnmarshalBinary(k.priv); err != nil {
		return nil, fmt.Errorf("%w: %v", pqcrypto.ErrInvalidPrivateKey, err)
	}
	sig, err := slhdsa.SignDeterministic(&sk, slhdsa.NewMessage(msg), context)
	if err != nil {
		clear(sig)
		return nil, err
	}
	if err := pqcrypto.Verify(k.alg, k.pub.raw, msg, context, sig); err != nil {
		clear(sig)
		return nil, fmt.Errorf("signer: deterministic verify-before-release failed: %w", err)
	}
	return sig, nil
}

func wipeSLHPrivateKey(sk *slhdsa.PrivateKey) {
	v := reflect.ValueOf(sk).Elem()
	for _, name := range [...]string{"seed", "prfKey"} {
		if f := v.FieldByName(name); f.IsValid() && f.Kind() == reflect.Slice &&
			f.Type().Elem().Kind() == reflect.Uint8 {
			clear(f.Bytes())
		}
	}
	*sk = slhdsa.PrivateKey{}
}

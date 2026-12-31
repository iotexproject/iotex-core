// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// Package pqcrypto verifies and produces NIST post-quantum signatures under
// IoTeX's canonical uint16 algorithm identifiers (IIP-64 §2.2).
//
// Supported schemes, all in the FIPS 204 / FIPS 205 pure (external) interface:
//
//	AlgID   Scheme               Family   NIST cat.  PubKey  Signature
//	0x0002  ML-DSA-65            lattice  3          1,952   3,309
//	0x0012  SLH-DSA-SHA2-192s    hash     3          48      16,224
//	0x0022  SLH-DSA-SHAKE-192s   hash     3          48      16,224
//
// The package is a domain-neutral primitive. Callers supply the FIPS context
// string (ctx, at most 255 bytes) and build their own message transcripts. It
// never inspects msg, and it does not decide which algorithms are active at a
// given block height: hard-fork gating and algorithm allowlists belong to the
// calling protocol.
//
// Verification is deterministic and pure: it depends only on its arguments,
// does not retain or modify them, and is safe for concurrent use. The
// parameter set is always taken from the algorithm ID, never inferred from
// key or signature bytes. Implementations are the CGO-free pure-Go ones in
// github.com/cloudflare/circl.
package pqcrypto

import (
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"io"
	"reflect"

	"golang.org/x/crypto/cryptobyte"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/cloudflare/circl/sign/slhdsa"
)

// Canonical algorithm identifiers (IIP-64 §2.2). Values are fixed forever;
// never renumber them.
const (
	// AlgMLDSA65 is ML-DSA-65 (NIST FIPS 204), NIST category 3.
	AlgMLDSA65 uint16 = 0x0002
	// AlgSLHDSASHA2192s is SLH-DSA-SHA2-192s (NIST FIPS 205), NIST category 3.
	AlgSLHDSASHA2192s uint16 = 0x0012
	// AlgSLHDSASHAKE192s is SLH-DSA-SHAKE-192s (NIST FIPS 205), NIST category 3.
	AlgSLHDSASHAKE192s uint16 = 0x0022
)

// Stateful XMSS identifiers (IIP-64 §2.2, IIP-66 §2). They are consensus-only:
// Lookup, Verify, GenerateKey and Sign in this package reject them with
// ErrUnsupportedAlg. The implementation lives in pkg/pqcrypto/xmss.
const (
	// AlgXMSSSHA2_16_192 is XMSS-SHA2_16_192 (NIST SP 800-208, OID 0x0000000E).
	AlgXMSSSHA2_16_192 uint16 = 0x0030
	// AlgXMSSSHAKE256_16_192 is XMSS-SHAKE256_16_192 (NIST SP 800-208, OID
	// 0x00000014). Reserved: not implemented.
	AlgXMSSSHAKE256_16_192 uint16 = 0x0032
)

// MaxContextSize is the maximum length in bytes of a FIPS 204 / FIPS 205
// context string.
const MaxContextSize = 255

// Errors returned by this package. They are stable sentinels: test with
// errors.Is, since returned errors may wrap them with detail.
var (
	// ErrUnsupportedAlg is returned for an algorithm ID this package does not implement.
	ErrUnsupportedAlg = errors.New("pqcrypto: unsupported algorithm")
	// ErrContextTooLong is returned when ctx exceeds MaxContextSize bytes.
	ErrContextTooLong = errors.New("pqcrypto: context longer than 255 bytes")
	// ErrInvalidPublicKey is returned for a public key of the wrong length.
	ErrInvalidPublicKey = errors.New("pqcrypto: invalid public key length")
	// ErrInvalidPrivateKey is returned for a private key of the wrong length.
	ErrInvalidPrivateKey = errors.New("pqcrypto: invalid private key length")
	// ErrInvalidSignature is returned for a signature of the wrong length.
	ErrInvalidSignature = errors.New("pqcrypto: invalid signature length")
	// ErrVerifyFailed is returned for a well-formed signature that does not verify.
	ErrVerifyFailed = errors.New("pqcrypto: signature verification failed")
)

// Family is the hardness-assumption family of a signature scheme.
type Family uint8

// Scheme families.
const (
	// FamilyLattice is a module-lattice based scheme (ML-DSA).
	FamilyLattice Family = iota + 1
	// FamilyHash is a stateless hash-based scheme (SLH-DSA).
	FamilyHash
)

// String returns the family name.
func (f Family) String() string {
	switch f {
	case FamilyLattice:
		return "Lattice"
	case FamilyHash:
		return "Hash"
	default:
		return fmt.Sprintf("Family(%d)", uint8(f))
	}
}

// SchemeInfo describes a supported signature scheme. Sizes are in bytes.
type SchemeInfo struct {
	AlgID          uint16
	Name           string
	Family         Family
	NISTCategory   uint8
	PublicKeySize  int
	PrivateKeySize int
	SignatureSize  int
}

// scheme binds a SchemeInfo to its implementation. The implementation
// functions are only called with inputs whose lengths match info.
type scheme struct {
	info   SchemeInfo
	keygen func(rand io.Reader) (pub, priv []byte, err error)
	sign   func(priv, msg, ctx []byte) ([]byte, error)
	verify func(pub, msg, ctx, sig []byte) bool
}

// The sizes below are the canonical IIP-64 §2.2 values; tests check them
// against the FIPS parameter sets implemented by circl.
var (
	mldsa65Scheme = &scheme{
		info: SchemeInfo{
			AlgID:          AlgMLDSA65,
			Name:           "ML-DSA-65",
			Family:         FamilyLattice,
			NISTCategory:   3,
			PublicKeySize:  1952,
			PrivateKeySize: 4032,
			SignatureSize:  3309,
		},
		keygen: mldsaGenerateKey,
		sign:   mldsaSign,
		verify: mldsaVerify,
	}
	slhdsaSHA2192sScheme  = newSLHDSA192sScheme(AlgSLHDSASHA2192s, "SLH-DSA-SHA2-192s", slhdsa.SHA2_192s)
	slhdsaSHAKE192sScheme = newSLHDSA192sScheme(AlgSLHDSASHAKE192s, "SLH-DSA-SHAKE-192s", slhdsa.SHAKE_192s)

	// allSchemes lists every supported scheme in ascending AlgID order.
	allSchemes = []*scheme{mldsa65Scheme, slhdsaSHA2192sScheme, slhdsaSHAKE192sScheme}
)

// lookup resolves algID with a switch rather than a map so that resolution
// is branch-for-branch identical on every node and trivially auditable.
func lookup(algID uint16) (*scheme, error) {
	switch algID {
	case AlgMLDSA65:
		return mldsa65Scheme, nil
	case AlgSLHDSASHA2192s:
		return slhdsaSHA2192sScheme, nil
	case AlgSLHDSASHAKE192s:
		return slhdsaSHAKE192sScheme, nil
	default:
		return nil, fmt.Errorf("%w: 0x%04x", ErrUnsupportedAlg, algID)
	}
}

// Lookup returns the parameters of the scheme identified by algID, or an
// error wrapping ErrUnsupportedAlg.
//
// Protocols that carry algorithm IDs in wider integers (for example uint32
// in IIP-65 native messages) must reject values above 0xFFFF before
// converting, rather than truncating them.
func Lookup(algID uint16) (SchemeInfo, error) {
	s, err := lookup(algID)
	if err != nil {
		return SchemeInfo{}, err
	}
	return s.info, nil
}

// Schemes returns every supported scheme in ascending AlgID order. The
// returned slice is a fresh copy.
func Schemes() []SchemeInfo {
	out := make([]SchemeInfo, len(allSchemes))
	for i, s := range allSchemes {
		out[i] = s.info
	}
	return out
}

// Verify checks that sig is a valid FIPS 204 / FIPS 205 pure-mode signature
// over msg with context string ctx, under pubKey of algorithm algID. It
// returns nil on success.
//
// Checks run in a fixed order, and the first failure is returned:
// ErrUnsupportedAlg, ErrContextTooLong, ErrInvalidPublicKey (length),
// ErrInvalidSignature (length), then ErrVerifyFailed. No cryptographic work
// is done unless every length check passes. A nil and an empty msg or ctx
// are equivalent. Verify never panics, whatever its inputs.
//
// Callers MUST bound len(msg), and charge for it, before calling Verify.
// The exact key and signature lengths enforced here only bound the fixed
// part of the cost: both schemes hash msg in time linear in its length,
// and SLH-DSA in circl also copies the whole FIPS 205 message M' (the
// domain-separation prefix and ctx followed by msg), so memory use grows
// linearly with len(msg) as well. Verify itself imposes no message limit.
func Verify(algID uint16, pubKey, msg, ctx, sig []byte) error {
	s, err := lookup(algID)
	if err != nil {
		return err
	}
	if len(ctx) > MaxContextSize {
		return fmt.Errorf("%w: got %d bytes", ErrContextTooLong, len(ctx))
	}
	if len(pubKey) != s.info.PublicKeySize {
		return fmt.Errorf("%w: %s public key must be %d bytes, got %d",
			ErrInvalidPublicKey, s.info.Name, s.info.PublicKeySize, len(pubKey))
	}
	if len(sig) != s.info.SignatureSize {
		return fmt.Errorf("%w: %s signature must be %d bytes, got %d",
			ErrInvalidSignature, s.info.Name, s.info.SignatureSize, len(sig))
	}
	if !s.verify(pubKey, msg, ctx, sig) {
		return ErrVerifyFailed
	}
	return nil
}

// GenerateKey returns a new encoded key pair for algID, reading key
// generation seed material from rand (crypto/rand.Reader if rand is nil).
//
// The seed is read exactly as the standards specify, so a fixed seed gives
// the NIST keyGen result: for ML-DSA, the 32-byte seed ξ (FIPS 204
// Algorithm 1); for SLH-DSA, SK.seed ‖ SK.prf ‖ PK.seed (FIPS 205
// Algorithm 21). Private keys use the FIPS encodings (ML-DSA-65: 4,032
// bytes; SLH-DSA-192s: 96 bytes) and must be kept secret.
func GenerateKey(algID uint16, rand io.Reader) (pubKey, privKey []byte, err error) {
	s, err := lookup(algID)
	if err != nil {
		return nil, nil, err
	}
	return s.keygen(rand)
}

// Sign returns a FIPS 204 / FIPS 205 pure-mode signature over msg with
// context string ctx, using the encoded private key privKey of algorithm
// algID.
//
// Signing is hedged: fresh randomness from crypto/rand is mixed in, as both
// standards recommend, so signing the same message twice gives different,
// equally valid signatures. Sign is not used by on-chain execution, which
// only verifies.
//
// Sign only checks input lengths: a wrong private key, or a private key
// passed with another algorithm ID of the same key length (for example
// SLH-DSA-SHA2-192s and SLH-DSA-SHAKE-192s), still succeeds and returns a
// signature that does not verify under the expected public key. Wallet,
// HSM and other signing callers should therefore check the produced
// signature with Verify against the expected public key and the rebuilt
// transcript before releasing it (verify-before-release, IIP-64 and
// IIP-65 §12.3).
func Sign(algID uint16, privKey, msg, ctx []byte) ([]byte, error) {
	s, err := lookup(algID)
	if err != nil {
		return nil, err
	}
	if len(ctx) > MaxContextSize {
		return nil, fmt.Errorf("%w: got %d bytes", ErrContextTooLong, len(ctx))
	}
	if len(privKey) != s.info.PrivateKeySize {
		return nil, fmt.Errorf("%w: %s private key must be %d bytes, got %d",
			ErrInvalidPrivateKey, s.info.Name, s.info.PrivateKeySize, len(privKey))
	}
	return s.sign(privKey, msg, ctx)
}

// ML-DSA-65 (FIPS 204).

func mldsaGenerateKey(rand io.Reader) (pub, priv []byte, err error) {
	var seed [mldsa65.SeedSize]byte
	defer clear(seed[:])
	if rand == nil {
		rand = cryptorand.Reader
	}
	if _, err := io.ReadFull(rand, seed[:]); err != nil {
		return nil, nil, fmt.Errorf("pqcrypto: ML-DSA-65 key generation: %w", err)
	}
	pk, sk := mldsa65.NewKeyFromSeed(&seed)
	defer func() {
		*sk = mldsa65.PrivateKey{}
	}()
	return pk.Bytes(), sk.Bytes(), nil
}

func mldsaSign(priv, msg, ctx []byte) ([]byte, error) {
	if len(priv) != mldsa65.PrivateKeySize {
		return nil, fmt.Errorf("%w: ML-DSA-65 private key must be %d bytes, got %d",
			ErrInvalidPrivateKey, mldsa65.PrivateKeySize, len(priv))
	}
	var sk mldsa65.PrivateKey
	defer func() {
		// Best-effort clear of the unpacked secret key struct; circl's
		// internal signing scratch buffers and Go stack copies are outside
		// user-code control.
		sk = mldsa65.PrivateKey{}
	}()
	// Unpack directly from priv to avoid UnmarshalBinary's 4,032-byte
	// intermediate stack copy.
	sk.Unpack((*[mldsa65.PrivateKeySize]byte)(priv))
	sig := make([]byte, mldsa65.SignatureSize)
	if err := mldsa65.SignTo(&sk, msg, ctx, true, sig); err != nil {
		clear(sig)
		return nil, fmt.Errorf("pqcrypto: ML-DSA-65 signing: %w", err)
	}
	return sig, nil
}

func mldsaVerify(pub, msg, ctx, sig []byte) bool {
	var pk mldsa65.PublicKey
	if err := pk.UnmarshalBinary(pub); err != nil {
		return false
	}
	return mldsa65.Verify(&pk, msg, ctx, sig)
}

// SLH-DSA (FIPS 205).

const slh192sPrivateKeySize = 96

func newSLHDSA192sScheme(algID uint16, name string, id slhdsa.ID) *scheme {
	return &scheme{
		info: SchemeInfo{
			AlgID:          algID,
			Name:           name,
			Family:         FamilyHash,
			NISTCategory:   3,
			PublicKeySize:  48,
			PrivateKeySize: slh192sPrivateKeySize,
			SignatureSize:  16224,
		},
		keygen: func(rand io.Reader) ([]byte, []byte, error) { return slhGenerateKey(id, name, rand) },
		sign:   func(priv, msg, ctx []byte) ([]byte, error) { return slhSign(id, name, priv, msg, ctx) },
		verify: func(pub, msg, ctx, sig []byte) bool { return slhVerify(id, pub, msg, ctx, sig) },
	}
}

// marshalSLHPrivateKey serializes sk into a pre-sized buffer of exactSize bytes,
// avoiding circl's slhdsa.PrivateKey.MarshalBinary (which starts from a 32-byte
// cryptobyte.Builder and leaves an unwiped 32-byte prefix of SK.seed || SK.prf
// on the heap when growing to 96 bytes).
func marshalSLHPrivateKey(sk *slhdsa.PrivateKey, exactSize int) ([]byte, error) {
	b := cryptobyte.NewBuilder(make([]byte, 0, exactSize))
	if err := sk.Marshal(b); err != nil {
		return nil, err
	}
	return b.Bytes()
}

// wipeSLHPrivateKey performs a best-effort wipe of the secret backing slices
// (seed and prfKey) inside a circl slhdsa.PrivateKey before clearing the
// struct header. Assigning slhdsa.PrivateKey{} alone only clears the slice
// headers and leaves SK.seed and SK.prf intact on the heap.
//
// Like other Go-level clearing, this is best-effort: circl's internal signing
// scratch state, UnmarshalBinary's cryptobyte cursor buffer outside seed/prfKey,
// and Go stack copies cannot be zeroed from caller code.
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

func slhGenerateKey(id slhdsa.ID, name string, rand io.Reader) (pub, priv []byte, err error) {
	pk, sk, err := slhdsa.GenerateKey(rand, id)
	defer wipeSLHPrivateKey(&sk)
	if err == nil {
		pub, err = pk.MarshalBinary()
	}
	if err == nil {
		priv, err = marshalSLHPrivateKey(&sk, slh192sPrivateKeySize)
	}
	if err != nil {
		clear(priv)
		return nil, nil, fmt.Errorf("pqcrypto: %s key generation: %w", name, err)
	}
	return pub, priv, nil
}

func slhSign(id slhdsa.ID, name string, priv, msg, ctx []byte) ([]byte, error) {
	sk := slhdsa.PrivateKey{ID: id}
	defer wipeSLHPrivateKey(&sk)
	if err := sk.UnmarshalBinary(priv); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidPrivateKey, err)
	}
	sig, err := slhdsa.SignRandomized(&sk, cryptorand.Reader, slhdsa.NewMessage(msg), ctx)
	if err != nil {
		clear(sig)
		return nil, fmt.Errorf("pqcrypto: %s signing: %w", name, err)
	}
	return sig, nil
}

func slhVerify(id slhdsa.ID, pub, msg, ctx, sig []byte) bool {
	pk := slhdsa.PublicKey{ID: id}
	if err := pk.UnmarshalBinary(pub); err != nil {
		return false
	}
	return slhdsa.Verify(&pk, slhdsa.NewMessage(msg), sig, ctx)
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqkey

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"

	"golang.org/x/crypto/cryptobyte"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/cloudflare/circl/sign/slhdsa"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

const (
	// DefaultSchemeName is the default scheme for new keyfiles (NIST FIPS 205
	// SLH-DSA-SHA2-192s, IIP-64 algorithm 0x0012).
	DefaultSchemeName = "SLH-DSA-SHA2-192s"

	// MaxContextLength is the maximum FIPS 204 / FIPS 205 context byte length.
	MaxContextLength = pqcrypto.MaxContextSize
)

// Scheme families.
const (
	FamilyMLDSA  = "ML-DSA"
	FamilySLHDSA = "SLH-DSA"
)

// SchemeSpec describes a supported post-quantum signature parameter set.
//
// Schemes with a non-zero AlgID are the IoTeX canonical IIP-64 algorithms;
// key generation, hedged signing and verification for them are delegated to
// pkg/pqcrypto. The remaining SLH-DSA parameter sets (128s and 256s) have no
// IIP-64 algorithm ID and are kept so that existing keyfiles stay usable.
type SchemeSpec struct {
	// AlgID is the IIP-64 algorithm identifier, or 0 if the scheme has none.
	AlgID uint16
	// Name is the canonical NIST parameter set name, as stored in keyfiles.
	Name string
	// Alias is an accepted short name.
	Alias string
	// Family is FamilyMLDSA or FamilySLHDSA.
	Family string
	// Standard is the defining NIST standard, "FIPS 204" or "FIPS 205".
	Standard string
	// HashFamily is the hash function family used by the scheme.
	HashFamily       string
	SecurityCategory int
	PublicKeySize    int
	PrivateKeySize   int
	SignatureSize    int

	slhID slhdsa.ID // SLH-DSA parameter set; unused for ML-DSA
}

var _supportedSchemes = []SchemeSpec{
	newMLDSA65Spec(),
	newSLHDSASpec(slhdsa.SHA2_128s, "sha2-128s", "SHA2", 1, 0),
	newSLHDSASpec(slhdsa.SHA2_192s, "sha2-192s", "SHA2", 3, pqcrypto.AlgSLHDSASHA2192s),
	newSLHDSASpec(slhdsa.SHA2_256s, "sha2-256s", "SHA2", 5, 0),
	newSLHDSASpec(slhdsa.SHAKE_128s, "shake-128s", "SHAKE", 1, 0),
	newSLHDSASpec(slhdsa.SHAKE_192s, "shake-192s", "SHAKE", 3, pqcrypto.AlgSLHDSASHAKE192s),
	newSLHDSASpec(slhdsa.SHAKE_256s, "shake-256s", "SHAKE", 5, 0),
}

func mustLookup(algID uint16) pqcrypto.SchemeInfo {
	info, err := pqcrypto.Lookup(algID)
	if err != nil {
		panic(err)
	}
	return info
}

func newMLDSA65Spec() SchemeSpec {
	info := mustLookup(pqcrypto.AlgMLDSA65)
	return SchemeSpec{
		AlgID:            info.AlgID,
		Name:             info.Name,
		Alias:            "mldsa65",
		Family:           FamilyMLDSA,
		Standard:         "FIPS 204",
		HashFamily:       "SHAKE",
		SecurityCategory: int(info.NISTCategory),
		PublicKeySize:    info.PublicKeySize,
		PrivateKeySize:   info.PrivateKeySize,
		SignatureSize:    info.SignatureSize,
	}
}

func newSLHDSASpec(id slhdsa.ID, alias, hashFamily string, category int, algID uint16) SchemeSpec {
	s := id.Scheme()
	spec := SchemeSpec{
		AlgID:            algID,
		Name:             s.Name(),
		Alias:            alias,
		Family:           FamilySLHDSA,
		Standard:         "FIPS 205",
		HashFamily:       hashFamily,
		SecurityCategory: category,
		PublicKeySize:    s.PublicKeySize(),
		PrivateKeySize:   s.PrivateKeySize(),
		SignatureSize:    s.SignatureSize(),
		slhID:            id,
	}
	if algID != 0 {
		// pkg/pqcrypto is the source of truth for IIP-64 parameters.
		info := mustLookup(algID)
		if info.Name != spec.Name || info.PublicKeySize != spec.PublicKeySize ||
			info.PrivateKeySize != spec.PrivateKeySize || info.SignatureSize != spec.SignatureSize ||
			int(info.NISTCategory) != spec.SecurityCategory {
			panic(fmt.Sprintf("pqkey: %s parameters disagree with pkg/pqcrypto", spec.Name))
		}
	}
	return spec
}

// ParseScheme resolves a canonical scheme name or short alias
// (case-insensitive), or an IIP-64 algorithm ID in hex (e.g. 0x0002), to its
// SchemeSpec.
func ParseScheme(name string) (SchemeSpec, error) {
	normalized := strings.ToLower(strings.TrimSpace(name))
	for _, spec := range _supportedSchemes {
		if normalized == strings.ToLower(spec.Name) || normalized == spec.Alias {
			return spec, nil
		}
	}
	if strings.HasPrefix(normalized, "0x") {
		if id, err := strconv.ParseUint(normalized[2:], 16, 16); err == nil && id != 0 {
			for _, spec := range _supportedSchemes {
				if spec.AlgID == uint16(id) {
					return spec, nil
				}
			}
		}
	}
	return SchemeSpec{}, fmt.Errorf(
		"unsupported signature scheme %q (supported: %s)",
		clip(name, 64),
		strings.Join(SupportedSchemeNames(), ", "),
	)
}

// SupportedSchemeNames returns the canonical names of all supported schemes.
func SupportedSchemeNames() []string {
	names := make([]string, len(_supportedSchemes))
	for i, spec := range _supportedSchemes {
		names[i] = spec.Name
	}
	return names
}

// Label returns the standard and family, e.g. "FIPS 204 ML-DSA".
func (s SchemeSpec) Label() string {
	return s.Standard + " " + s.Family
}

// AlgIDHex returns the IIP-64 algorithm ID as "0x%04x", or "" if none.
func (s SchemeSpec) AlgIDHex() string {
	if s.AlgID == 0 {
		return ""
	}
	return fmt.Sprintf("0x%04x", s.AlgID)
}

// description is the qualifier shown after the NIST category in text output.
func (s SchemeSpec) description() string {
	if s.Family == FamilyMLDSA {
		return "Module-Lattice"
	}
	return s.HashFamily
}

// marshalSLHPrivateKey serializes sk into a pre-sized buffer of exactSize bytes,
// avoiding circl's slhdsa.PrivateKey.MarshalBinary (which grows from a 32-byte
// cryptobyte.Builder and leaves an unwiped 32-byte secret prefix on the heap).
func marshalSLHPrivateKey(sk *slhdsa.PrivateKey, exactSize int) ([]byte, error) {
	b := cryptobyte.NewBuilder(make([]byte, 0, exactSize))
	if err := sk.Marshal(b); err != nil {
		return nil, err
	}
	return b.Bytes()
}

// wipeSLHPrivateKey performs a best-effort wipe of the secret backing slices
// (seed and prfKey) inside a circl slhdsa.PrivateKey before clearing the
// struct header. Like other Go-level clearing, circl's internal signing
// scratch state and Go stack copies cannot be zeroed from caller code.
func wipeSLHPrivateKey(sk *slhdsa.PrivateKey) {
	v := reflect.ValueOf(sk).Elem()
	clearReflectByteSlice(v.FieldByName("seed"))
	clearReflectByteSlice(v.FieldByName("prfKey"))
	*sk = slhdsa.PrivateKey{}
}

func clearReflectByteSlice(f reflect.Value) {
	if f.IsValid() && f.Kind() == reflect.Slice && f.Type().Elem().Kind() == reflect.Uint8 {
		clear(f.Bytes())
	}
}

// GenerateKeyPair returns a new encoded key pair read from crypto/rand. The
// private key must be kept secret and cleared after use.
func (s SchemeSpec) GenerateKeyPair() (pub, priv []byte, err error) {
	return s.generateKeyPair(rand.Reader)
}

func (s SchemeSpec) generateKeyPair(random io.Reader) (pub, priv []byte, err error) {
	if s.AlgID != 0 {
		return pqcrypto.GenerateKey(s.AlgID, random)
	}
	pk, sk, err := slhdsa.GenerateKey(random, s.slhID)
	defer wipeSLHPrivateKey(&sk)
	if err == nil {
		pub, err = pk.MarshalBinary()
	}
	if err == nil {
		priv, err = marshalSLHPrivateKey(&sk, s.PrivateKeySize)
	}
	if err != nil {
		clear(priv)
		return nil, nil, fmt.Errorf("%s key generation: %w", s.Name, err)
	}
	return pub, priv, nil
}

func withUnpackedMLDSA65PrivateKey(priv []byte, schemeName string, fn func(*mldsa65.PrivateKey) ([]byte, error)) ([]byte, error) {
	if len(priv) != mldsa65.PrivateKeySize {
		return nil, fmt.Errorf("%w: %s private key must be %d bytes, got %d",
			pqcrypto.ErrInvalidPrivateKey, schemeName, mldsa65.PrivateKeySize, len(priv))
	}
	var sk mldsa65.PrivateKey
	defer func() {
		sk = mldsa65.PrivateKey{}
	}()
	// Unpack directly from priv (length verified above) to avoid
	// UnmarshalBinary's 4,032-byte intermediate stack copy.
	sk.Unpack((*[mldsa65.PrivateKeySize]byte)(priv))
	return fn(&sk)
}

// Sign signs msg with context ctx using the encoded private key priv.
//
// Signing is hedged by default and delegated to pkg/pqcrypto for IIP-64
// schemes. deterministic selects the FIPS 204 / FIPS 205 deterministic
// variant, which pkg/pqcrypto deliberately does not expose.
//
// Like pqcrypto.Sign, Sign does not check that priv belongs to any expected
// public key; callers must verify the result before releasing it.
func (s SchemeSpec) Sign(priv, msg, ctx []byte, deterministic bool) ([]byte, error) {
	if s.AlgID != 0 && !deterministic {
		return pqcrypto.Sign(s.AlgID, priv, msg, ctx)
	}
	if len(ctx) > MaxContextLength {
		return nil, fmt.Errorf("%w: got %d bytes", pqcrypto.ErrContextTooLong, len(ctx))
	}
	if len(priv) != s.PrivateKeySize {
		return nil, fmt.Errorf("%w: %s private key must be %d bytes, got %d",
			pqcrypto.ErrInvalidPrivateKey, s.Name, s.PrivateKeySize, len(priv))
	}
	if s.Family == FamilyMLDSA {
		return withUnpackedMLDSA65PrivateKey(priv, s.Name, func(sk *mldsa65.PrivateKey) ([]byte, error) {
			sig := make([]byte, mldsa65.SignatureSize)
			if err := mldsa65.SignTo(sk, msg, ctx, !deterministic, sig); err != nil {
				clear(sig)
				return nil, fmt.Errorf("%s signing: %w", s.Name, err)
			}
			return sig, nil
		})
	}
	sk := slhdsa.PrivateKey{ID: s.slhID}
	defer wipeSLHPrivateKey(&sk)
	if err := sk.UnmarshalBinary(priv); err != nil {
		return nil, fmt.Errorf("%w: %v", pqcrypto.ErrInvalidPrivateKey, err)
	}
	var (
		sig []byte
		err error
	)
	if deterministic {
		sig, err = slhdsa.SignDeterministic(&sk, slhdsa.NewMessage(msg), ctx)
	} else {
		sig, err = slhdsa.SignRandomized(&sk, rand.Reader, slhdsa.NewMessage(msg), ctx)
	}
	if err != nil {
		clear(sig)
		return nil, fmt.Errorf("%s signing: %w", s.Name, err)
	}
	return sig, nil
}

// Verify checks sig over msg with context ctx under the encoded public key
// pub. IIP-64 schemes are verified by pqcrypto.Verify; every scheme returns
// the pkg/pqcrypto sentinel errors.
func (s SchemeSpec) Verify(pub, msg, ctx, sig []byte) error {
	if s.AlgID != 0 {
		return pqcrypto.Verify(s.AlgID, pub, msg, ctx, sig)
	}
	if len(ctx) > MaxContextLength {
		return fmt.Errorf("%w: got %d bytes", pqcrypto.ErrContextTooLong, len(ctx))
	}
	if len(pub) != s.PublicKeySize {
		return fmt.Errorf("%w: %s public key must be %d bytes, got %d",
			pqcrypto.ErrInvalidPublicKey, s.Name, s.PublicKeySize, len(pub))
	}
	if len(sig) != s.SignatureSize {
		return fmt.Errorf("%w: %s signature must be %d bytes, got %d",
			pqcrypto.ErrInvalidSignature, s.Name, s.SignatureSize, len(sig))
	}
	pk := slhdsa.PublicKey{ID: s.slhID}
	if err := pk.UnmarshalBinary(pub); err != nil {
		return fmt.Errorf("%w: %v", pqcrypto.ErrInvalidPublicKey, err)
	}
	if !slhdsa.Verify(&pk, slhdsa.NewMessage(msg), sig, ctx) {
		return pqcrypto.ErrVerifyFailed
	}
	return nil
}

// checkPublicKey checks that pub is a well-formed encoded public key.
func (s SchemeSpec) checkPublicKey(pub []byte) error {
	if len(pub) != s.PublicKeySize {
		return fmt.Errorf("invalid public key size %d for %s (expected %d)", len(pub), s.Name, s.PublicKeySize)
	}
	if s.Family == FamilyMLDSA {
		var pk mldsa65.PublicKey
		return pk.UnmarshalBinary(pub)
	}
	pk := slhdsa.PublicKey{ID: s.slhID}
	return pk.UnmarshalBinary(pub)
}

// PublicKeyFromPrivate derives the encoded public key from an encoded
// private key. For ML-DSA the public key is recomputed from the secret
// vectors; for SLH-DSA it is the PK.seed and PK.root embedded in the key.
func (s SchemeSpec) PublicKeyFromPrivate(priv []byte) ([]byte, error) {
	if len(priv) != s.PrivateKeySize {
		return nil, fmt.Errorf("%w: %s private key must be %d bytes, got %d",
			pqcrypto.ErrInvalidPrivateKey, s.Name, s.PrivateKeySize, len(priv))
	}
	if s.Family == FamilyMLDSA {
		return withUnpackedMLDSA65PrivateKey(priv, s.Name, func(sk *mldsa65.PrivateKey) ([]byte, error) {
			pk, ok := sk.Public().(*mldsa65.PublicKey)
			if !ok {
				return nil, errors.New("unexpected ML-DSA-65 public key type")
			}
			return pk.Bytes(), nil
		})
	}
	sk := slhdsa.PrivateKey{ID: s.slhID}
	defer wipeSLHPrivateKey(&sk)
	if err := sk.UnmarshalBinary(priv); err != nil {
		return nil, err
	}
	return sk.PublicKey().MarshalBinary()
}

// clip shortens s to at most n bytes so errors never echo large inputs.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

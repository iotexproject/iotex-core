// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqaccount

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
	"github.com/cloudflare/circl/sign/slhdsa"
	"github.com/ethereum/go-ethereum/accounts/keystore"
	"github.com/ethereum/go-ethereum/common"
	ecrypto "github.com/ethereum/go-ethereum/crypto"
	"golang.org/x/crypto/scrypt"

	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/pqkey"
	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

// Canonical IIP-64 §2.2 uint16 Mainnet algorithm identifiers.
const (
	AlgNone            uint16 = 0x0000
	AlgMLDSA44         uint16 = 0x0001
	AlgMLDSA65         uint16 = pqcrypto.AlgMLDSA65 // 0x0002
	AlgMLDSA87         uint16 = 0x0003
	AlgSLHDSASHA2128s  uint16 = 0x0010
	AlgSLHDSASHA2128f  uint16 = 0x0011
	AlgSLHDSASHA2192s  uint16 = pqcrypto.AlgSLHDSASHA2192s // 0x0012
	AlgSLHDSASHA2192f  uint16 = 0x0013
	AlgSLHDSASHA2256s  uint16 = 0x0014
	AlgSLHDSASHA2256f  uint16 = 0x0015
	AlgSLHDSASHAKE192s uint16 = pqcrypto.AlgSLHDSASHAKE192s // 0x0022 (reserved/inactive on Mainnet)
)

const (
	keyFileVersion  = 1
	kdfScrypt       = "scrypt"
	cipherAESGCM    = "aes-256-gcm"
	scryptSaltBytes = 32
	aesKeyBytes     = 32
	gcmNonceBytes   = 12
	gcmMinTagBytes  = 16
)

// AccountSchemeSpec describes an IIP-64 post-quantum account signature scheme
// rotatable within IoTeX's 48 KiB execution-data cap.
type AccountSchemeSpec struct {
	AlgID            uint16
	Name             string
	Aliases          []string
	Family           string
	SecurityCategory int
	PublicKeySize    int
	PrivateKeySize   int
	SignatureSize    int
	ProofFrameGas    uint64

	isSLH bool
	slhID slhdsa.ID
}

var _accountSchemes = []AccountSchemeSpec{
	{
		AlgID:            AlgMLDSA44,
		Name:             "ML-DSA-44",
		Aliases:          []string{"mldsa44", "ml-dsa-44"},
		Family:           pqkey.FamilyMLDSA,
		SecurityCategory: 2,
		PublicKeySize:    mldsa44.PublicKeySize,
		PrivateKeySize:   mldsa44.PrivateKeySize,
		SignatureSize:    mldsa44.SignatureSize,
		ProofFrameGas:    25_000,
	},
	{
		AlgID:            AlgMLDSA65,
		Name:             "ML-DSA-65",
		Aliases:          []string{"mldsa65", "ml-dsa-65"},
		Family:           pqkey.FamilyMLDSA,
		SecurityCategory: 3,
		PublicKeySize:    mldsa65.PublicKeySize,
		PrivateKeySize:   mldsa65.PrivateKeySize,
		SignatureSize:    mldsa65.SignatureSize,
		ProofFrameGas:    30_000,
	},
	{
		AlgID:            AlgMLDSA87,
		Name:             "ML-DSA-87",
		Aliases:          []string{"mldsa87", "ml-dsa-87"},
		Family:           pqkey.FamilyMLDSA,
		SecurityCategory: 5,
		PublicKeySize:    mldsa87.PublicKeySize,
		PrivateKeySize:   mldsa87.PrivateKeySize,
		SignatureSize:    mldsa87.SignatureSize,
		ProofFrameGas:    35_000,
	},
	newAccountSLHSpec(AlgSLHDSASHA2128s, "SLH-DSA-SHA2-128s", []string{"sha2-128s", "slh-dsa-128s"}, 1, slhdsa.SHA2_128s, 150_000),
	newAccountSLHSpec(AlgSLHDSASHA2128f, "SLH-DSA-SHA2-128f", []string{"sha2-128f", "slh-dsa-128f"}, 1, slhdsa.SHA2_128f, 240_000),
	newAccountSLHSpec(AlgSLHDSASHA2192s, "SLH-DSA-SHA2-192s", []string{"sha2-192s", "slh-dsa-192s"}, 3, slhdsa.SHA2_192s, 300_000),
}

func newAccountSLHSpec(algID uint16, name string, aliases []string, cat int, id slhdsa.ID, proofGas uint64) AccountSchemeSpec {
	s := id.Scheme()
	return AccountSchemeSpec{
		AlgID:            algID,
		Name:             name,
		Aliases:          aliases,
		Family:           pqkey.FamilySLHDSA,
		SecurityCategory: cat,
		PublicKeySize:    s.PublicKeySize(),
		PrivateKeySize:   s.PrivateKeySize(),
		SignatureSize:    s.SignatureSize(),
		ProofFrameGas:    proofGas,
		isSLH:            true,
		slhID:            id,
	}
}

// RotatableSchemeNames returns canonical names of all schemes accepted by IoTeXPQAccount.
func RotatableSchemeNames() []string {
	out := make([]string, len(_accountSchemes))
	for i, s := range _accountSchemes {
		out[i] = s.Name
	}
	return out
}

// ParseAccountScheme resolves a canonical scheme name, short alias, or IIP-64
// uint16 hex ID (e.g. "0x0002", "0x0012") to an AccountSchemeSpec accepted by
// IoTeXPQAccount.
func ParseAccountScheme(name string) (AccountSchemeSpec, error) {
	norm := strings.ToLower(strings.TrimSpace(name))
	if norm == "" {
		return AccountSchemeSpec{}, fmt.Errorf(
			"empty signature scheme (supported IoTeXPQAccount schemes: %s)",
			strings.Join(RotatableSchemeNames(), ", "),
		)
	}
	for _, spec := range _accountSchemes {
		if norm == strings.ToLower(spec.Name) {
			return spec, nil
		}
		for _, alias := range spec.Aliases {
			if norm == alias {
				return spec, nil
			}
		}
	}
	if strings.HasPrefix(norm, "0x") {
		if id, err := strconv.ParseUint(norm[2:], 16, 16); err == nil && id != 0 {
			for _, spec := range _accountSchemes {
				if spec.AlgID == uint16(id) {
					return spec, nil
				}
			}
		}
	}
	return AccountSchemeSpec{}, fmt.Errorf(
		"scheme %q is not a rotatable IIP-64 IoTeXPQAccount scheme (supported: %s)",
		name,
		strings.Join(RotatableSchemeNames(), ", "),
	)
}

// LookupAccountScheme resolves an IIP-64 uint16 algID to its rotatable AccountSchemeSpec.
func LookupAccountScheme(algID uint16) (AccountSchemeSpec, error) {
	for _, spec := range _accountSchemes {
		if spec.AlgID == algID {
			return spec, nil
		}
	}
	return AccountSchemeSpec{}, fmt.Errorf("unsupported rotatable account algID 0x%04x", algID)
}

// FormatAlgName returns the human-readable IIP-64 scheme name for any uint16 algID.
func FormatAlgName(algID uint16) string {
	switch algID {
	case AlgNone:
		return "NONE"
	case AlgMLDSA44:
		return "ML-DSA-44"
	case AlgMLDSA65:
		return "ML-DSA-65"
	case AlgMLDSA87:
		return "ML-DSA-87"
	case AlgSLHDSASHA2128s:
		return "SLH-DSA-SHA2-128s"
	case AlgSLHDSASHA2128f:
		return "SLH-DSA-SHA2-128f"
	case AlgSLHDSASHA2192s:
		return "SLH-DSA-SHA2-192s"
	case AlgSLHDSASHA2192f:
		return "SLH-DSA-SHA2-192f"
	case AlgSLHDSASHA2256s:
		return "SLH-DSA-SHA2-256s"
	case AlgSLHDSASHA2256f:
		return "SLH-DSA-SHA2-256f"
	case AlgSLHDSASHAKE192s:
		return "SLH-DSA-SHAKE-192s"
	default:
		return fmt.Sprintf("UNKNOWN(0x%04x)", algID)
	}
}

// IsRotatableAccountScheme mirrors PQVerifierLib.isRotatableAccountScheme(algID).
func IsRotatableAccountScheme(algID uint16) bool {
	_, err := LookupAccountScheme(algID)
	return err == nil
}

// IsHybridLatticeScheme mirrors PQVerifierLib.isHybridLatticeScheme(algID):
// strictly ML-DSA-65 (0x0002) or ML-DSA-87 (0x0003); ML-DSA-44 is prohibited.
func IsHybridLatticeScheme(algID uint16) bool {
	return algID == AlgMLDSA65 || algID == AlgMLDSA87
}

// IsRotatableHashAnchor mirrors PQVerifierLib.isRotatableHashAnchor(algID):
// strictly SLH-DSA-SHA2-192s (0x0012).
func IsRotatableHashAnchor(algID uint16) bool {
	return algID == AlgSLHDSASHA2192s
}

// AlgIDHex formats the scheme's uint16 AlgID as "0x%04x".
func (s AccountSchemeSpec) AlgIDHex() string {
	return fmt.Sprintf("0x%04x", s.AlgID)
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

// ValidatePublicKey verifies that pub is a well-formed encoded public key for s.
func (s AccountSchemeSpec) ValidatePublicKey(pub []byte) error {
	if len(pub) != s.PublicKeySize {
		return fmt.Errorf("invalid %s public key size %d (expected %d bytes)", s.Name, len(pub), s.PublicKeySize)
	}
	switch s.AlgID {
	case AlgMLDSA44:
		var pk mldsa44.PublicKey
		return pk.UnmarshalBinary(pub)
	case AlgMLDSA65:
		var pk mldsa65.PublicKey
		return pk.UnmarshalBinary(pub)
	case AlgMLDSA87:
		var pk mldsa87.PublicKey
		return pk.UnmarshalBinary(pub)
	default:
		pk := slhdsa.PublicKey{ID: s.slhID}
		return pk.UnmarshalBinary(pub)
	}
}

// GenerateKeyPair generates a new keypair for s from r (crypto/rand.Reader when nil).
// The caller MUST zeroize priv with clear(priv) when done.
func (s AccountSchemeSpec) GenerateKeyPair(r io.Reader) (pub, priv []byte, err error) {
	if r == nil {
		r = rand.Reader
	}
	if s.AlgID == AlgMLDSA65 || s.AlgID == AlgSLHDSASHA2192s {
		return pqcrypto.GenerateKey(s.AlgID, r)
	}
	switch s.AlgID {
	case AlgMLDSA44:
		pk, sk, genErr := mldsa44.GenerateKey(r)
		if genErr != nil {
			return nil, nil, genErr
		}
		defer func() { *sk = mldsa44.PrivateKey{} }()
		return pk.Bytes(), sk.Bytes(), nil
	case AlgMLDSA87:
		pk, sk, genErr := mldsa87.GenerateKey(r)
		if genErr != nil {
			return nil, nil, genErr
		}
		defer func() { *sk = mldsa87.PrivateKey{} }()
		return pk.Bytes(), sk.Bytes(), nil
	default:
		pk, sk, genErr := slhdsa.GenerateKey(r, s.slhID)
		defer wipeSLHPrivateKey(&sk)
		if genErr == nil {
			pub, genErr = pk.MarshalBinary()
		}
		if genErr == nil {
			priv, genErr = sk.MarshalBinary()
		}
		if genErr != nil {
			clear(priv)
			return nil, nil, genErr
		}
		return pub, priv, nil
	}
}

// PublicKeyFromPrivate derives the encoded public key from priv, wiping any
// unpacked intermediate secret key buffers before returning.
func (s AccountSchemeSpec) PublicKeyFromPrivate(priv []byte) ([]byte, error) {
	if len(priv) != s.PrivateKeySize {
		return nil, fmt.Errorf("%s private key must be %d bytes, got %d", s.Name, s.PrivateKeySize, len(priv))
	}
	switch s.AlgID {
	case AlgMLDSA44:
		var sk mldsa44.PrivateKey
		defer func() { sk = mldsa44.PrivateKey{} }()
		sk.Unpack((*[mldsa44.PrivateKeySize]byte)(priv))
		pk, ok := sk.Public().(*mldsa44.PublicKey)
		if !ok {
			return nil, errors.New("unexpected ML-DSA-44 public key type")
		}
		return pk.Bytes(), nil
	case AlgMLDSA65:
		var sk mldsa65.PrivateKey
		defer func() { sk = mldsa65.PrivateKey{} }()
		sk.Unpack((*[mldsa65.PrivateKeySize]byte)(priv))
		pk, ok := sk.Public().(*mldsa65.PublicKey)
		if !ok {
			return nil, errors.New("unexpected ML-DSA-65 public key type")
		}
		return pk.Bytes(), nil
	case AlgMLDSA87:
		var sk mldsa87.PrivateKey
		defer func() { sk = mldsa87.PrivateKey{} }()
		sk.Unpack((*[mldsa87.PrivateKeySize]byte)(priv))
		pk, ok := sk.Public().(*mldsa87.PublicKey)
		if !ok {
			return nil, errors.New("unexpected ML-DSA-87 public key type")
		}
		return pk.Bytes(), nil
	default:
		sk := slhdsa.PrivateKey{ID: s.slhID}
		defer wipeSLHPrivateKey(&sk)
		if err := sk.UnmarshalBinary(priv); err != nil {
			return nil, err
		}
		return sk.PublicKey().MarshalBinary()
	}
}

// Sign produces a hedged FIPS 204 / FIPS 205 pure-mode signature over msg with ctx.
func (s AccountSchemeSpec) Sign(priv, msg, ctx []byte) ([]byte, error) {
	if len(ctx) > pqcrypto.MaxContextSize {
		return nil, pqcrypto.ErrContextTooLong
	}
	if len(priv) != s.PrivateKeySize {
		return nil, fmt.Errorf("%w: %s private key must be %d bytes, got %d",
			pqcrypto.ErrInvalidPrivateKey, s.Name, s.PrivateKeySize, len(priv))
	}
	if s.AlgID == AlgMLDSA65 || s.AlgID == AlgSLHDSASHA2192s {
		return pqcrypto.Sign(s.AlgID, priv, msg, ctx)
	}
	switch s.AlgID {
	case AlgMLDSA44:
		var sk mldsa44.PrivateKey
		defer func() { sk = mldsa44.PrivateKey{} }()
		sk.Unpack((*[mldsa44.PrivateKeySize]byte)(priv))
		sig := make([]byte, mldsa44.SignatureSize)
		if err := mldsa44.SignTo(&sk, msg, ctx, true, sig); err != nil {
			clear(sig)
			return nil, err
		}
		return sig, nil
	case AlgMLDSA87:
		var sk mldsa87.PrivateKey
		defer func() { sk = mldsa87.PrivateKey{} }()
		sk.Unpack((*[mldsa87.PrivateKeySize]byte)(priv))
		sig := make([]byte, mldsa87.SignatureSize)
		if err := mldsa87.SignTo(&sk, msg, ctx, true, sig); err != nil {
			clear(sig)
			return nil, err
		}
		return sig, nil
	default:
		sk := slhdsa.PrivateKey{ID: s.slhID}
		defer wipeSLHPrivateKey(&sk)
		if err := sk.UnmarshalBinary(priv); err != nil {
			return nil, err
		}
		sig, err := slhdsa.SignRandomized(&sk, rand.Reader, slhdsa.NewMessage(msg), ctx)
		if err != nil {
			clear(sig)
			return nil, err
		}
		return sig, nil
	}
}

// Verify checks sig over msg with FIPS context ctx against pub.
func (s AccountSchemeSpec) Verify(pub, msg, ctx, sig []byte) error {
	if len(ctx) > pqcrypto.MaxContextSize {
		return pqcrypto.ErrContextTooLong
	}
	if len(pub) != s.PublicKeySize {
		return pqcrypto.ErrInvalidPublicKey
	}
	if len(sig) != s.SignatureSize {
		return pqcrypto.ErrInvalidSignature
	}
	if s.AlgID == AlgMLDSA65 || s.AlgID == AlgSLHDSASHA2192s {
		return pqcrypto.Verify(s.AlgID, pub, msg, ctx, sig)
	}
	switch s.AlgID {
	case AlgMLDSA44:
		var pk mldsa44.PublicKey
		if err := pk.UnmarshalBinary(pub); err != nil {
			return pqcrypto.ErrInvalidPublicKey
		}
		if !mldsa44.Verify(&pk, msg, ctx, sig) {
			return pqcrypto.ErrVerifyFailed
		}
		return nil
	case AlgMLDSA87:
		var pk mldsa87.PublicKey
		if err := pk.UnmarshalBinary(pub); err != nil {
			return pqcrypto.ErrInvalidPublicKey
		}
		if !mldsa87.Verify(&pk, msg, ctx, sig) {
			return pqcrypto.ErrVerifyFailed
		}
		return nil
	default:
		pk := slhdsa.PublicKey{ID: s.slhID}
		if err := pk.UnmarshalBinary(pub); err != nil {
			return pqcrypto.ErrInvalidPublicKey
		}
		if !slhdsa.Verify(&pk, slhdsa.NewMessage(msg), sig, ctx) {
			return pqcrypto.ErrVerifyFailed
		}
		return nil
	}
}

type pqSignFunc func(spec AccountSchemeSpec, priv, msg, ctx []byte) ([]byte, error)

var errSignatureWithheld = errors.New("signature withheld: verify-before-release failed")

// signAndVerify enforces IIP-64 §9 mandatory Verify-Before-Release, zeroizing
// and withholding the generated signature if in-memory verification fails.
func signAndVerify(signFn pqSignFunc, spec AccountSchemeSpec, priv, pub, msg, ctx []byte) ([]byte, error) {
	if signFn == nil {
		signFn = func(s AccountSchemeSpec, sk, m, c []byte) ([]byte, error) {
			return s.Sign(sk, m, c)
		}
	}
	sig, err := signFn(spec, priv, msg, ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to sign with %s: %w", spec.Name, err)
	}
	if verr := spec.Verify(pub, msg, ctx, sig); verr != nil {
		clear(sig)
		return nil, fmt.Errorf("%w for %s: %v", errSignatureWithheld, spec.Name, verr)
	}
	return sig, nil
}

// --- PQ Keyfile loading / encryption (100% compatible with ioctl pqkey KeyFile v1) ---

func keyFileAAD(schemeName, pubHex string) []byte {
	return []byte(fmt.Sprintf("iotex-pqkey-v%d:%s:%s", keyFileVersion, schemeName, pubHex))
}

func validateScryptParams(n, r, p int) error {
	if n < 2 || n > 1<<20 || n&(n-1) != 0 || r < 1 || r > 32 || p < 1 || p > 16 {
		return errors.New("invalid scrypt parameters")
	}
	if n*r > 1<<21 || n*r*p > 1<<23 {
		return errors.New("scrypt parameters exceed resource limits")
	}
	return nil
}

func deriveAESGCM(password string, salt []byte, n, r, p int) (cipher.AEAD, error) {
	pwBytes := []byte(password)
	defer clear(pwBytes)
	key, err := scrypt.Key(pwBytes, salt, n, r, p, aesKeyBytes)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// EncryptAccountKeyFile encrypts an AccountSchemeSpec keypair into a pqkey.KeyFile v1 envelope.
func EncryptAccountKeyFile(spec AccountSchemeSpec, pubBytes, privBytes []byte, password string, kdf pqkey.ScryptConfig) (*pqkey.KeyFile, error) {
	if password == "" {
		return nil, errors.New("password must not be empty")
	}
	if err := validateScryptParams(kdf.N, kdf.R, kdf.P); err != nil {
		return nil, err
	}
	salt := make([]byte, scryptSaltBytes)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, err
	}
	nonce := make([]byte, gcmNonceBytes)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	gcm, err := deriveAESGCM(password, salt, kdf.N, kdf.R, kdf.P)
	if err != nil {
		return nil, err
	}
	pubHex := hex.EncodeToString(pubBytes)
	fp256, fp512 := pqkey.Fingerprints(pubBytes)
	ciphertext := gcm.Seal(nil, nonce, privBytes, keyFileAAD(spec.Name, pubHex))
	return &pqkey.KeyFile{
		Version:           keyFileVersion,
		Scheme:            spec.Name,
		PublicKey:         pubHex,
		FingerprintSHA256: fp256,
		FingerprintSHA512: fp512,
		Crypto: pqkey.KeyFileCrypto{
			KDF: kdfScrypt,
			KDFParams: pqkey.ScryptParams{
				N:    kdf.N,
				R:    kdf.R,
				P:    kdf.P,
				Salt: hex.EncodeToString(salt),
			},
			Cipher:     cipherAESGCM,
			Nonce:      hex.EncodeToString(nonce),
			Ciphertext: hex.EncodeToString(ciphertext),
		},
	}, nil
}

// ReadAccountKeyFilePublic reads and validates the public portion of an ioctl pqkey
// JSON keyfile without decrypting the private key.
func ReadAccountKeyFilePublic(path string) (*pqkey.KeyFile, AccountSchemeSpec, []byte, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, AccountSchemeSpec{}, nil, fmt.Errorf("failed to read keyfile %q: %w", path, err)
	}
	var kf pqkey.KeyFile
	if err := json.Unmarshal(data, &kf); err != nil {
		return nil, AccountSchemeSpec{}, nil, fmt.Errorf("failed to parse keyfile JSON %q: %w", path, err)
	}
	spec, pubBytes, err := validateAccountKeyFilePublic(&kf)
	if err != nil {
		return nil, AccountSchemeSpec{}, nil, err
	}
	return &kf, spec, pubBytes, nil
}

func validateAccountKeyFilePublic(kf *pqkey.KeyFile) (AccountSchemeSpec, []byte, error) {
	if kf.Version != keyFileVersion {
		return AccountSchemeSpec{}, nil, fmt.Errorf("unsupported keyfile version %d", kf.Version)
	}
	spec, err := ParseAccountScheme(kf.Scheme)
	if err != nil {
		return AccountSchemeSpec{}, nil, err
	}
	if kf.Scheme != spec.Name {
		return AccountSchemeSpec{}, nil, fmt.Errorf("non-canonical scheme name %q (expected %q)", kf.Scheme, spec.Name)
	}
	pubBytes, err := decodeHexBytes(kf.PublicKey)
	if err != nil {
		return AccountSchemeSpec{}, nil, fmt.Errorf("invalid public key hex: %w", err)
	}
	if err := spec.ValidatePublicKey(pubBytes); err != nil {
		return AccountSchemeSpec{}, nil, err
	}
	fp256, fp512 := pqkey.Fingerprints(pubBytes)
	if kf.FingerprintSHA256 != "" && !strings.EqualFold(kf.FingerprintSHA256, fp256) {
		return AccountSchemeSpec{}, nil, errors.New("keyfile SHA-256 fingerprint does not match public key")
	}
	if kf.FingerprintSHA512 != "" && !strings.EqualFold(kf.FingerprintSHA512, fp512) {
		return AccountSchemeSpec{}, nil, errors.New("keyfile SHA-512 fingerprint does not match public key")
	}
	return spec, pubBytes, nil
}

// DecryptAccountKeyFile decrypts a pqkey.KeyFile and verifies the derived public key.
// The caller owns privBytes and MUST zeroize it via `defer clear(privBytes)`.
func DecryptAccountKeyFile(kf *pqkey.KeyFile, password string) (AccountSchemeSpec, []byte, []byte, error) {
	spec, pubBytes, err := validateAccountKeyFilePublic(kf)
	if err != nil {
		return AccountSchemeSpec{}, nil, nil, err
	}
	if kf.Crypto.KDF != kdfScrypt || kf.Crypto.Cipher != cipherAESGCM {
		return AccountSchemeSpec{}, nil, nil, fmt.Errorf(
			"unsupported keyfile crypto parameters (kdf=%q, cipher=%q)",
			kf.Crypto.KDF, kf.Crypto.Cipher,
		)
	}
	if err := validateScryptParams(kf.Crypto.KDFParams.N, kf.Crypto.KDFParams.R, kf.Crypto.KDFParams.P); err != nil {
		return AccountSchemeSpec{}, nil, nil, err
	}
	salt, err := hex.DecodeString(kf.Crypto.KDFParams.Salt)
	if err != nil || len(salt) != scryptSaltBytes {
		return AccountSchemeSpec{}, nil, nil, errors.New("invalid keyfile salt")
	}
	nonce, err := hex.DecodeString(kf.Crypto.Nonce)
	if err != nil || len(nonce) != gcmNonceBytes {
		return AccountSchemeSpec{}, nil, nil, errors.New("invalid keyfile nonce")
	}
	ciphertext, err := hex.DecodeString(kf.Crypto.Ciphertext)
	if err != nil || len(ciphertext) < gcmMinTagBytes {
		return AccountSchemeSpec{}, nil, nil, errors.New("invalid keyfile ciphertext")
	}
	gcm, err := deriveAESGCM(password, salt, kf.Crypto.KDFParams.N, kf.Crypto.KDFParams.R, kf.Crypto.KDFParams.P)
	if err != nil {
		return AccountSchemeSpec{}, nil, nil, fmt.Errorf("failed to derive decryption key: %w", err)
	}
	aad := keyFileAAD(spec.Name, strings.ToLower(strings.TrimPrefix(strings.TrimSpace(kf.PublicKey), "0x")))
	privBytes, err := gcm.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return AccountSchemeSpec{}, nil, nil, errors.New("failed to decrypt keyfile: wrong password or corrupted ciphertext")
	}
	released := false
	defer func() {
		if !released {
			clear(privBytes)
		}
	}()
	if len(privBytes) != spec.PrivateKeySize {
		return AccountSchemeSpec{}, nil, nil, fmt.Errorf(
			"decrypted private key size %d does not match %s (%d bytes)",
			len(privBytes), spec.Name, spec.PrivateKeySize,
		)
	}
	derivedPub, err := spec.PublicKeyFromPrivate(privBytes)
	if err != nil {
		return AccountSchemeSpec{}, nil, nil, fmt.Errorf("failed to unmarshal decrypted private key: %w", err)
	}
	if !bytes.Equal(derivedPub, pubBytes) {
		return AccountSchemeSpec{}, nil, nil, errors.New("decrypted private key does not match keyfile public key")
	}
	released = true
	return spec, privBytes, pubBytes, nil
}

// unlockedPQKey holds an unlocked PQ keypair in memory. Call Close() via defer
// immediately after unlocking to zeroize PrivBytes.
type unlockedPQKey struct {
	Spec      AccountSchemeSpec
	PubBytes  []byte
	PrivBytes []byte
}

func (k *unlockedPQKey) Close() {
	if k != nil && len(k.PrivBytes) > 0 {
		clear(k.PrivBytes)
	}
}

func unlockPQKeyFile(
	path string,
	passwordFile string,
	fallbackPasswordFile string,
	label string,
	errOut io.Writer,
	promptFn func() (string, error),
) (*unlockedPQKey, error) {
	kf, spec, _, err := ReadAccountKeyFilePublic(path)
	if err != nil {
		return nil, output.NewError(output.KeystoreError, err.Error(), nil)
	}
	pwFile := passwordFile
	if pwFile == "" {
		pwFile = fallbackPasswordFile
	}
	pw, err := readSecretPassword(pwFile, fmt.Sprintf("%s (%s)", label, spec.Name), errOut, promptFn)
	if err != nil {
		return nil, err
	}
	_, priv, pub, decErr := DecryptAccountKeyFile(kf, pw)
	if decErr != nil {
		return nil, output.NewError(output.CryptoError, decErr.Error(), nil)
	}
	return &unlockedPQKey{
		Spec:      spec,
		PubBytes:  pub,
		PrivBytes: priv,
	}, nil
}

// readPublicKeyFromFileOrFlag loads a public key and its AccountSchemeSpec from
// either an ioctl pqkey JSON keyfile (no password needed) or a raw/hex pubkey file + scheme.
func resolvePublicKeyInput(keyfilePath, pubkeyFilePath, pubkeyHex, schemeName string) (AccountSchemeSpec, []byte, error) {
	sources := 0
	if keyfilePath != "" {
		sources++
	}
	if pubkeyFilePath != "" {
		sources++
	}
	if pubkeyHex != "" {
		sources++
	}
	if sources == 0 {
		return AccountSchemeSpec{}, nil, output.NewError(output.FlagError, "specify --keyfile or --pubkey-file (with --scheme)", nil)
	}
	if sources > 1 {
		return AccountSchemeSpec{}, nil, output.NewError(output.FlagError, "specify only one of --keyfile, --pubkey-file, or --pubkey", nil)
	}

	if keyfilePath != "" {
		_, spec, pubBytes, err := ReadAccountKeyFilePublic(keyfilePath)
		if err != nil {
			return AccountSchemeSpec{}, nil, output.NewError(output.KeystoreError, err.Error(), nil)
		}
		if schemeName != "" {
			explicit, sErr := ParseAccountScheme(schemeName)
			if sErr != nil {
				return AccountSchemeSpec{}, nil, output.NewError(output.ValidationError, sErr.Error(), nil)
			}
			if explicit.AlgID != spec.AlgID {
				return AccountSchemeSpec{}, nil, output.NewError(
					output.ValidationError,
					fmt.Sprintf("--scheme %s does not match keyfile scheme %s", explicit.Name, spec.Name),
					nil,
				)
			}
		}
		return spec, pubBytes, nil
	}

	if schemeName == "" {
		return AccountSchemeSpec{}, nil, output.NewError(output.FlagError, "--scheme is required with --pubkey-file or --pubkey", nil)
	}
	spec, err := ParseAccountScheme(schemeName)
	if err != nil {
		return AccountSchemeSpec{}, nil, output.NewError(output.ValidationError, err.Error(), nil)
	}

	var pubBytes []byte
	if pubkeyFilePath != "" {
		raw, readErr := os.ReadFile(filepath.Clean(pubkeyFilePath))
		if readErr != nil {
			return AccountSchemeSpec{}, nil, output.NewError(output.ReadFileError, fmt.Sprintf("failed to read pubkey file %q", pubkeyFilePath), readErr)
		}
		if len(raw) == spec.PublicKeySize {
			pubBytes = raw
		} else {
			decoded, decErr := decodeHexBytes(string(raw))
			if decErr != nil {
				return AccountSchemeSpec{}, nil, output.NewError(
					output.InputError,
					fmt.Sprintf("pubkey file %q is neither %d raw bytes nor valid hex", pubkeyFilePath, spec.PublicKeySize),
					decErr,
				)
			}
			pubBytes = decoded
		}
	} else {
		decoded, decErr := decodeHexBytes(pubkeyHex)
		if decErr != nil {
			return AccountSchemeSpec{}, nil, output.NewError(output.InputError, "invalid --pubkey hex", decErr)
		}
		pubBytes = decoded
	}

	if err := spec.ValidatePublicKey(pubBytes); err != nil {
		return AccountSchemeSpec{}, nil, output.NewError(output.ValidationError, err.Error(), nil)
	}
	return spec, pubBytes, nil
}

// --- ECDSA Key Loading & Zeroization ---

func wipeECDSAPrivateKey(k *ecdsa.PrivateKey) {
	if k == nil {
		return
	}
	if k.D != nil {
		clear(k.D.Bits())
		k.D.SetInt64(0)
	}
	*k = ecdsa.PrivateKey{}
}

// loadECDSAPrivateKey loads a secp256k1 ECDSA private key from either:
//  1. keyPath pointing to an Ethereum / ioctl Web3 Keystore V3 JSON file (decrypted with passwordFile or prompt),
//  2. keyPath pointing to a 32-byte hex private key file, OR
//  3. walletAccount (an ioctl local keystore address or alias in config.ReadConfig.Wallet).
//
// The caller MUST `defer wipeECDSAPrivateKey(key)` on the returned key.
func loadECDSAPrivateKey(
	keyPath string,
	walletAccount string,
	passwordFile string,
	label string,
	errOut io.Writer,
	promptFn func() (string, error),
) (*ecdsa.PrivateKey, common.Address, error) {
	if keyPath != "" && walletAccount != "" {
		return nil, common.Address{}, output.NewError(output.FlagError, fmt.Sprintf("specify only one of %s keyfile or wallet account", label), nil)
	}
	if keyPath == "" && walletAccount == "" {
		return nil, common.Address{}, output.NewError(output.FlagError, fmt.Sprintf("missing %s ECDSA key", label), nil)
	}

	if keyPath != "" {
		raw, err := os.ReadFile(filepath.Clean(keyPath))
		if err != nil {
			return nil, common.Address{}, output.NewError(output.ReadFileError, fmt.Sprintf("failed to read %s file %q", label, keyPath), err)
		}
		defer clear(raw)

		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			pw, pwErr := readSecretPassword(passwordFile, label+" keystore", errOut, promptFn)
			if pwErr != nil {
				return nil, common.Address{}, pwErr
			}
			ksKey, decErr := keystore.DecryptKey(trimmed, pw)
			if decErr != nil {
				if ksKey != nil && ksKey.PrivateKey != nil {
					wipeECDSAPrivateKey(ksKey.PrivateKey)
				}
				return nil, common.Address{}, output.NewError(output.KeystoreError, fmt.Sprintf("failed to decrypt %s keystore", label), decErr)
			}
			return ksKey.PrivateKey, ksKey.Address, nil
		}

		if len(trimmed) == 32 {
			sk, convErr := ecrypto.ToECDSA(trimmed)
			if convErr != nil {
				return nil, common.Address{}, output.NewError(output.CryptoError, fmt.Sprintf("invalid 32-byte %s ECDSA private key", label), convErr)
			}
			return sk, ecrypto.PubkeyToAddress(sk.PublicKey), nil
		}

		privBytes, hexErr := decodeHexBytes(string(trimmed))
		if hexErr != nil {
			return nil, common.Address{}, output.NewError(output.InputError, fmt.Sprintf("invalid %s file: expected Web3 keystore JSON or 32-byte hex key", label), hexErr)
		}
		defer clear(privBytes)
		sk, convErr := ecrypto.ToECDSA(privBytes)
		if convErr != nil {
			return nil, common.Address{}, output.NewError(output.CryptoError, fmt.Sprintf("invalid %s ECDSA private key", label), convErr)
		}
		return sk, ecrypto.PubkeyToAddress(sk.PublicKey), nil
	}

	// Look up account in ioctl local wallet keystore directory.
	ethAddr, ioAddr, err := resolveIoOrEthAddress(walletAccount)
	if err != nil {
		return nil, common.Address{}, err
	}
	ks := keystore.NewKeyStore(config.ReadConfig.Wallet, keystore.StandardScryptN, keystore.StandardScryptP)
	for _, acct := range ks.Accounts() {
		if bytes.Equal(acct.Address.Bytes(), ioAddr.Bytes()) {
			pw, pwErr := readSecretPassword(passwordFile, fmt.Sprintf("%s (%s)", label, ethAddr.Hex()), errOut, promptFn)
			if pwErr != nil {
				return nil, common.Address{}, pwErr
			}
			keyJSON, exportErr := ks.Export(acct, pw, pw)
			if exportErr != nil {
				return nil, common.Address{}, output.NewError(output.KeystoreError, fmt.Sprintf("failed to unlock wallet account %s", ethAddr.Hex()), exportErr)
			}
			defer clear(keyJSON)
			ksKey, decErr := keystore.DecryptKey(keyJSON, pw)
			if decErr != nil {
				return nil, common.Address{}, output.NewError(output.KeystoreError, "failed to decrypt wallet keystore", decErr)
			}
			return ksKey.PrivateKey, ethAddr, nil
		}
	}
	return nil, common.Address{}, output.NewError(output.KeystoreError, fmt.Sprintf("account %s not found in local keystore %s", ethAddr.Hex(), config.ReadConfig.Wallet), nil)
}

func readSecretPassword(
	passwordFile string,
	label string,
	errOut io.Writer,
	promptFn func() (string, error),
) (string, error) {
	if passwordFile != "" {
		raw, err := os.ReadFile(filepath.Clean(passwordFile))
		if err != nil {
			return "", output.NewError(output.ReadFileError, "failed to read password file", err)
		}
		defer clear(raw)
		pw := trimSingleTrailingNewline(string(raw))
		if pw == "" {
			return "", output.NewError(output.ValidationError, "password file must not be empty", nil)
		}
		return pw, nil
	}
	if err := output.RequireInteractive("password"); err != nil {
		return "", output.NewError(
			output.InputError,
			"password required; provide a password file flag in non-interactive mode",
			err,
		)
	}
	if promptFn == nil {
		promptFn = util.ReadSecretFromStdin
	}
	_, _ = fmt.Fprintf(errOut, "Enter password for %s: ", label)
	pw, err := promptFn()
	_, _ = fmt.Fprintln(errOut)
	if err != nil {
		return "", output.NewError(output.InputError, "failed to read password", err)
	}
	if pw == "" {
		return "", output.NewError(output.ValidationError, "password must not be empty", nil)
	}
	return pw, nil
}

func trimSingleTrailingNewline(s string) string {
	if strings.HasSuffix(s, "\r\n") {
		return s[:len(s)-2]
	}
	if strings.HasSuffix(s, "\n") {
		return s[:len(s)-1]
	}
	return s
}

func decodeHexBytes(s string) ([]byte, error) {
	trimmed := strings.TrimSpace(s)
	trimmed = strings.TrimPrefix(trimmed, "0x")
	trimmed = strings.TrimPrefix(trimmed, "0X")
	if trimmed == "" {
		return nil, nil
	}
	return hex.DecodeString(trimmed)
}

func resolveIoOrEthAddress(raw string) (common.Address, address.Address, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return common.Address{}, nil, output.NewError(output.AddressError, "address must not be empty", nil)
	}
	if common.IsHexAddress(trimmed) {
		ethAddr := common.HexToAddress(trimmed)
		ioAddr, err := address.FromBytes(ethAddr.Bytes())
		if err != nil {
			return common.Address{}, nil, output.NewError(output.AddressError, "invalid hex address", err)
		}
		return ethAddr, ioAddr, nil
	}
	ioStr, err := util.Address(trimmed)
	if err != nil {
		return common.Address{}, nil, err
	}
	ioAddr, err := address.FromString(ioStr)
	if err != nil {
		return common.Address{}, nil, output.NewError(output.AddressError, "invalid IoTeX address", err)
	}
	return common.BytesToAddress(ioAddr.Bytes()), ioAddr, nil
}

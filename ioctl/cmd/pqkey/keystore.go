// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqkey

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	"github.com/cloudflare/circl/sign/slhdsa"
	"golang.org/x/crypto/scrypt"

	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
)

const (
	keyFileVersion       = 1
	signatureFileVersion = 1

	kdfScrypt    = "scrypt"
	cipherAESGCM = "aes-256-gcm"

	defaultScryptN = 32768
	defaultScryptR = 8
	defaultScryptP = 1

	scryptSaltBytes = 32
	aesKeyBytes     = 32
	gcmNonceBytes   = 12
	gcmMinTagBytes  = 16
)

// ScryptConfig configures the scrypt KDF work factor.
type ScryptConfig struct {
	N int
	R int
	P int
}

// DefaultScryptConfig returns the production scrypt parameters (N=32768, r=8, p=1).
func DefaultScryptConfig() ScryptConfig {
	return ScryptConfig{
		N: defaultScryptN,
		R: defaultScryptR,
		P: defaultScryptP,
	}
}

// KeyFile represents an encrypted offline FIPS 205 SLH-DSA keyfile JSON envelope.
type KeyFile struct {
	Version           int           `json:"version"`
	Scheme            string        `json:"scheme"`
	PublicKey         string        `json:"public_key"`
	FingerprintSHA256 string        `json:"fingerprint_sha256"`
	FingerprintSHA512 string        `json:"fingerprint_sha512"`
	Crypto            KeyFileCrypto `json:"crypto"`
}

// KeyFileCrypto stores authenticated encryption parameters and ciphertext for the private key.
type KeyFileCrypto struct {
	KDF        string       `json:"kdf"`
	KDFParams  ScryptParams `json:"kdfparams"`
	Cipher     string       `json:"cipher"`
	Nonce      string       `json:"nonce"`
	Ciphertext string       `json:"ciphertext"`
}

// ScryptParams stores serialized scrypt parameters in a keyfile.
type ScryptParams struct {
	N    int    `json:"n"`
	R    int    `json:"r"`
	P    int    `json:"p"`
	Salt string `json:"salt"`
}

// SignatureFile represents an offline detached FIPS 205 SLH-DSA signature JSON document.
type SignatureFile struct {
	Version           int    `json:"version"`
	Scheme            string `json:"scheme"`
	PublicKey         string `json:"public_key"`
	FingerprintSHA256 string `json:"fingerprint_sha256"`
	Context           string `json:"context,omitempty"`
	MessageSHA256     string `json:"message_sha256"`
	Signature         string `json:"signature"`
}

// Fingerprints computes hex-encoded SHA-256 and SHA-512 fingerprints of raw public key bytes.
func Fingerprints(pubBytes []byte) (sha256Hex, sha512Hex string) {
	sum256 := sha256.Sum256(pubBytes)
	sum512 := sha512.Sum512(pubBytes)
	return hex.EncodeToString(sum256[:]), hex.EncodeToString(sum512[:])
}

func keyFileAAD(schemeName, pubHex string) []byte {
	return []byte(fmt.Sprintf("iotex-pqkey-v%d:%s:%s", keyFileVersion, schemeName, pubHex))
}

func validateScryptParams(n, r, p int) error {
	// Bound memory to 256 MiB (128*N*r) and prevent integer overflows on 32-bit platforms.
	if n < 2 || n > 1<<20 || n&(n-1) != 0 || r < 1 || r > 32 || p < 1 || p > 16 {
		return errors.New("invalid scrypt parameters")
	}
	if n*r > 1<<21 || n*r*p > 1<<23 {
		return errors.New("scrypt parameters exceed resource limits")
	}
	return nil
}

func deriveAESGCM(password string, salt []byte, n, r, p int) (cipher.AEAD, error) {
	key, err := scrypt.Key([]byte(password), salt, n, r, p, aesKeyBytes)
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

// GenerateKeyFile generates a new SLH-DSA keypair from crypto/rand.Reader and encrypts
// the private key into a KeyFile envelope using scrypt + AES-256-GCM.
func GenerateKeyFile(spec SchemeSpec, password string, kdf ScryptConfig) (*KeyFile, error) {
	if password == "" {
		return nil, errors.New("password must not be empty")
	}
	if err := validateScryptParams(kdf.N, kdf.R, kdf.P); err != nil {
		return nil, err
	}

	pub, priv, err := slhdsa.GenerateKey(rand.Reader, spec.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to generate %s keypair: %w", spec.Name, err)
	}

	pubBytes, err := pub.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("failed to marshal public key: %w", err)
	}
	privBytes, err := priv.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("failed to marshal private key: %w", err)
	}
	defer clear(privBytes)

	return encryptKeyBytes(spec, pubBytes, privBytes, password, kdf)
}

func encryptKeyBytes(spec SchemeSpec, pubBytes, privBytes []byte, password string, kdf ScryptConfig) (*KeyFile, error) {
	salt := make([]byte, scryptSaltBytes)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, fmt.Errorf("failed to generate kdf salt: %w", err)
	}
	nonce := make([]byte, gcmNonceBytes)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("failed to generate cipher nonce: %w", err)
	}

	gcm, err := deriveAESGCM(password, salt, kdf.N, kdf.R, kdf.P)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize key encryption: %w", err)
	}

	pubHex := hex.EncodeToString(pubBytes)
	fp256, fp512 := Fingerprints(pubBytes)
	aad := keyFileAAD(spec.Name, pubHex)
	ciphertext := gcm.Seal(nil, nonce, privBytes, aad)

	return &KeyFile{
		Version:           keyFileVersion,
		Scheme:            spec.Name,
		PublicKey:         pubHex,
		FingerprintSHA256: fp256,
		FingerprintSHA512: fp512,
		Crypto: KeyFileCrypto{
			KDF: kdfScrypt,
			KDFParams: ScryptParams{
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

// ParseKeyFile parses and validates the public metadata of a serialized keyfile JSON payload.
func ParseKeyFile(data []byte) (*KeyFile, SchemeSpec, *slhdsa.PublicKey, []byte, error) {
	var kf KeyFile
	if err := json.Unmarshal(data, &kf); err != nil {
		return nil, SchemeSpec{}, nil, nil, fmt.Errorf("failed to parse keyfile JSON: %w", err)
	}

	spec, pub, pubBytes, err := ValidateKeyFilePublic(&kf)
	if err != nil {
		return nil, SchemeSpec{}, nil, nil, err
	}
	return &kf, spec, pub, pubBytes, nil
}

// ReadKeyFile loads and validates the public metadata of a keyfile without decrypting it.
func ReadKeyFile(path string) (*KeyFile, SchemeSpec, *slhdsa.PublicKey, []byte, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, SchemeSpec{}, nil, nil, fmt.Errorf("failed to read keyfile %q: %w", path, err)
	}
	return ParseKeyFile(data)
}

// ValidateKeyFilePublic validates keyfile version, scheme, public key encoding, and fingerprints.
func ValidateKeyFilePublic(kf *KeyFile) (SchemeSpec, *slhdsa.PublicKey, []byte, error) {
	if kf.Version != keyFileVersion {
		return SchemeSpec{}, nil, nil, fmt.Errorf("unsupported keyfile version %d", kf.Version)
	}
	spec, err := ParseScheme(kf.Scheme)
	if err != nil {
		return SchemeSpec{}, nil, nil, err
	}
	if kf.Scheme != spec.Name {
		return SchemeSpec{}, nil, nil, fmt.Errorf("non-canonical scheme name %q (expected %q)", kf.Scheme, spec.Name)
	}

	pubBytes, err := decodeHexString(kf.PublicKey)
	if err != nil {
		return SchemeSpec{}, nil, nil, fmt.Errorf("invalid public key hex: %w", err)
	}
	if len(pubBytes) != spec.PublicKeySize {
		return SchemeSpec{}, nil, nil, fmt.Errorf(
			"invalid public key size %d for %s (expected %d)",
			len(pubBytes), spec.Name, spec.PublicKeySize,
		)
	}

	pub := slhdsa.PublicKey{ID: spec.ID}
	if err := pub.UnmarshalBinary(pubBytes); err != nil {
		return SchemeSpec{}, nil, nil, fmt.Errorf("failed to unmarshal public key: %w", err)
	}

	fp256, fp512 := Fingerprints(pubBytes)
	if kf.FingerprintSHA256 != "" && !strings.EqualFold(kf.FingerprintSHA256, fp256) {
		return SchemeSpec{}, nil, nil, errors.New("keyfile SHA-256 fingerprint does not match public key")
	}
	if kf.FingerprintSHA512 != "" && !strings.EqualFold(kf.FingerprintSHA512, fp512) {
		return SchemeSpec{}, nil, nil, errors.New("keyfile SHA-512 fingerprint does not match public key")
	}

	return spec, &pub, pubBytes, nil
}

// DecryptPrivateKey decrypts and unmarshals the SLH-DSA private key from a validated KeyFile.
func DecryptPrivateKey(kf *KeyFile, password string) (SchemeSpec, *slhdsa.PrivateKey, *slhdsa.PublicKey, error) {
	spec, pub, pubBytes, err := ValidateKeyFilePublic(kf)
	if err != nil {
		return SchemeSpec{}, nil, nil, err
	}
	if kf.Crypto.KDF != kdfScrypt || kf.Crypto.Cipher != cipherAESGCM {
		return SchemeSpec{}, nil, nil, fmt.Errorf(
			"unsupported keyfile crypto parameters (kdf=%q, cipher=%q)",
			kf.Crypto.KDF, kf.Crypto.Cipher,
		)
	}
	if err := validateScryptParams(kf.Crypto.KDFParams.N, kf.Crypto.KDFParams.R, kf.Crypto.KDFParams.P); err != nil {
		return SchemeSpec{}, nil, nil, err
	}

	salt, err := hex.DecodeString(kf.Crypto.KDFParams.Salt)
	if err != nil || len(salt) != scryptSaltBytes {
		return SchemeSpec{}, nil, nil, errors.New("invalid keyfile salt")
	}
	nonce, err := hex.DecodeString(kf.Crypto.Nonce)
	if err != nil || len(nonce) != gcmNonceBytes {
		return SchemeSpec{}, nil, nil, errors.New("invalid keyfile nonce")
	}
	ciphertext, err := hex.DecodeString(kf.Crypto.Ciphertext)
	if err != nil || len(ciphertext) < gcmMinTagBytes {
		return SchemeSpec{}, nil, nil, errors.New("invalid keyfile ciphertext")
	}

	gcm, err := deriveAESGCM(password, salt, kf.Crypto.KDFParams.N, kf.Crypto.KDFParams.R, kf.Crypto.KDFParams.P)
	if err != nil {
		return SchemeSpec{}, nil, nil, fmt.Errorf("failed to derive decryption key: %w", err)
	}

	aad := keyFileAAD(spec.Name, strings.ToLower(util.TrimHexPrefix(strings.TrimSpace(kf.PublicKey))))
	privBytes, err := gcm.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return SchemeSpec{}, nil, nil, errors.New("failed to decrypt keyfile: wrong password or corrupted ciphertext")
	}
	defer clear(privBytes)

	if len(privBytes) != spec.PrivateKeySize {
		return SchemeSpec{}, nil, nil, fmt.Errorf(
			"decrypted private key size %d does not match %s (%d bytes)",
			len(privBytes), spec.Name, spec.PrivateKeySize,
		)
	}

	priv := slhdsa.PrivateKey{ID: spec.ID}
	if err := priv.UnmarshalBinary(privBytes); err != nil {
		return SchemeSpec{}, nil, nil, fmt.Errorf("failed to unmarshal decrypted private key: %w", err)
	}

	derivedPubBytes, err := priv.PublicKey().MarshalBinary()
	if err != nil {
		return SchemeSpec{}, nil, nil, fmt.Errorf("failed to marshal embedded public key: %w", err)
	}
	if !bytes.Equal(derivedPubBytes, pubBytes) {
		return SchemeSpec{}, nil, nil, errors.New("decrypted private key does not match keyfile public key")
	}

	return spec, &priv, pub, nil
}

// VerifyKeyPairConsistency proves cryptographic consistency between an SLH-DSA
// private key and public key by signing and verifying a fresh random challenge.
func VerifyKeyPairConsistency(priv *slhdsa.PrivateKey, pub *slhdsa.PublicKey) error {
	if !priv.PublicKey().Equal(*pub) {
		return errors.New("embedded public key does not match expected public key")
	}
	challenge := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, challenge); err != nil {
		return fmt.Errorf("failed to generate self-check challenge: %w", err)
	}
	const selfCheckCtx = "iotex-pqkey-self-check"
	sig, err := slhdsa.SignRandomized(priv, rand.Reader, slhdsa.NewMessage(challenge), []byte(selfCheckCtx))
	if err != nil {
		return fmt.Errorf("private key self-check signing failed: %w", err)
	}
	if !slhdsa.Verify(pub, slhdsa.NewMessage(challenge), sig, []byte(selfCheckCtx)) {
		return errors.New("private key failed cryptographic consistency verification against public key")
	}
	return nil
}

// WriteFileAtomic writes data to path via a temp file in the same directory,
// sets perm, fsyncs the file, atomically renames it into place, and syncs the parent directory.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	cleanPath := filepath.Clean(path)
	dir := filepath.Dir(cleanPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("failed to create parent directory %q: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".pqkey-*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temporary file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to set file permissions: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to write temporary file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to sync temporary file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to close temporary file: %w", err)
	}
	if err := os.Rename(tmpName, cleanPath); err != nil {
		return fmt.Errorf("failed to atomically rename keyfile into place: %w", err)
	}
	cleanup = false

	if err := syncDirectory(dir); err != nil {
		return fmt.Errorf("failed to sync parent directory %q: %w", dir, err)
	}
	return nil
}

func syncDirectory(dir string) error {
	if runtime.GOOS == "windows" {
		// Windows does not support fsync on directory handles.
		return nil
	}
	d, err := os.Open(filepath.Clean(dir))
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

func readPassword(passwordFile string, confirm bool, errOut io.Writer, promptFn func() (string, error)) (string, error) {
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
			"password required; provide --password-file in non-interactive mode",
			err,
		)
	}

	if promptFn == nil {
		promptFn = util.ReadSecretFromStdin
	}

	if confirm {
		_, _ = fmt.Fprint(errOut, "Enter password for new SLH-DSA keyfile: ")
	} else {
		_, _ = fmt.Fprint(errOut, "Enter password for SLH-DSA keyfile: ")
	}
	pw, err := promptFn()
	_, _ = fmt.Fprintln(errOut)
	if err != nil {
		return "", output.NewError(output.InputError, "failed to read password", err)
	}
	if pw == "" {
		return "", output.NewError(output.ValidationError, "password must not be empty", nil)
	}

	if confirm {
		_, _ = fmt.Fprint(errOut, "Confirm password: ")
		pwAgain, err := promptFn()
		_, _ = fmt.Fprintln(errOut)
		if err != nil {
			return "", output.NewError(output.InputError, "failed to read password confirmation", err)
		}
		if pw != pwAgain {
			return "", output.NewError(output.ValidationError, "passwords do not match", nil)
		}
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

func loadMessage(inFile, hexInput string) ([]byte, error) {
	if inFile != "" && hexInput != "" {
		return nil, output.NewError(output.FlagError, "specify only one of --in or --hex", nil)
	}
	if inFile == "" && hexInput == "" {
		return nil, output.NewError(output.FlagError, "either --in or --hex is required", nil)
	}
	if inFile != "" {
		data, err := os.ReadFile(filepath.Clean(inFile))
		if err != nil {
			return nil, output.NewError(output.ReadFileError, fmt.Sprintf("failed to read message file %q", inFile), err)
		}
		return data, nil
	}
	data, err := decodeHexString(hexInput)
	if err != nil {
		return nil, output.NewError(output.InputError, "invalid --hex message", err)
	}
	return data, nil
}

func decodeHexString(s string) ([]byte, error) {
	trimmed := strings.TrimSpace(s)
	trimmed = strings.TrimPrefix(trimmed, "0x")
	trimmed = strings.TrimPrefix(trimmed, "0X")
	return hex.DecodeString(trimmed)
}

func validateContext(ctx string) ([]byte, error) {
	if !utf8.ValidString(ctx) {
		return nil, output.NewError(
			output.ValidationError,
			"FIPS 205 context must be valid UTF-8",
			nil,
		)
	}
	ctxBytes := []byte(ctx)
	if len(ctxBytes) > MaxContextLength {
		return nil, output.NewError(
			output.ValidationError,
			fmt.Sprintf("FIPS 205 context length %d exceeds maximum %d bytes", len(ctxBytes), MaxContextLength),
			slhdsa.ErrContext,
		)
	}
	return ctxBytes, nil
}

type labeledPath struct {
	label string
	path  string
}

func ensureDistinctPaths(outLabel, outPath string, inputs []labeledPath) error {
	if outPath == "" {
		return nil
	}
	outResolved, outInfo, err := resolveCanonicalPath(outPath)
	if err != nil {
		return output.NewError(output.ValidationError, fmt.Sprintf("invalid %s path %q", outLabel, outPath), err)
	}
	for _, in := range inputs {
		if in.path == "" || in.path == "-" {
			continue
		}
		inResolved, inInfo, inErr := resolveCanonicalPath(in.path)
		if inErr != nil {
			return output.NewError(output.ValidationError, fmt.Sprintf("invalid %s path %q", in.label, in.path), inErr)
		}
		if sameResolvedFile(outResolved, outInfo, inResolved, inInfo) {
			return output.NewError(
				output.ValidationError,
				fmt.Sprintf("refusing to overwrite %s (%q) with %s", in.label, in.path, outLabel),
				nil,
			)
		}
	}
	return nil
}

func sameResolvedFile(outResolved string, outInfo os.FileInfo, inResolved string, inInfo os.FileInfo) bool {
	if outResolved == inResolved {
		return true
	}
	return outInfo != nil && inInfo != nil && os.SameFile(outInfo, inInfo)
}

func resolveCanonicalPath(p string) (string, os.FileInfo, error) {
	abs, err := filepath.Abs(filepath.Clean(p))
	if err != nil {
		return "", nil, err
	}
	info, statErr := os.Stat(abs)
	if statErr != nil {
		info = nil
	}
	return resolveExistingPrefix(abs), info, nil
}

func resolveExistingPrefix(absPath string) string {
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
		return resolved
	}
	var tail []string
	cur := absPath
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return absPath
		}
		tail = append(tail, filepath.Base(cur))
		if resolvedParent, err := filepath.EvalSymlinks(parent); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, resolvedParent)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...)
		}
		cur = parent
	}
}

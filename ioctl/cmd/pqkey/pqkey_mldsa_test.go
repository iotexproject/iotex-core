// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqkey

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/cloudflare/circl/sign/slhdsa"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

func readSignatureFile(t *testing.T, path string) (SignatureFile, []byte) {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var doc SignatureFile
	require.NoError(t, json.Unmarshal(raw, &doc))
	sig, err := hex.DecodeString(doc.Signature)
	require.NoError(t, err)
	return doc, sig
}

func TestSchemesDelegateToPQCrypto(t *testing.T) {
	t.Parallel()

	for _, info := range pqcrypto.Schemes() {
		spec, err := ParseScheme(info.Name)
		require.NoError(t, err, info.Name)
		require.Equal(t, info.AlgID, spec.AlgID)
		require.Equal(t, info.Name, spec.Name)
		require.Equal(t, int(info.NISTCategory), spec.SecurityCategory)
		require.Equal(t, info.PublicKeySize, spec.PublicKeySize)
		require.Equal(t, info.PrivateKeySize, spec.PrivateKeySize)
		require.Equal(t, info.SignatureSize, spec.SignatureSize)
		require.Equal(t, "0x"+hex.EncodeToString([]byte{byte(info.AlgID >> 8), byte(info.AlgID)}), spec.AlgIDHex())
	}

	// Legacy SLH-DSA parameter sets have no IIP-64 algorithm ID.
	for _, name := range []string{
		"SLH-DSA-SHA2-128s", "SLH-DSA-SHA2-256s", "SLH-DSA-SHAKE-128s", "SLH-DSA-SHAKE-256s",
	} {
		spec, err := ParseScheme(name)
		require.NoError(t, err)
		require.Zero(t, spec.AlgID, name)
		require.Empty(t, spec.AlgIDHex(), name)
	}

	// The default scheme is unchanged.
	def, err := ParseScheme(DefaultSchemeName)
	require.NoError(t, err)
	require.Equal(t, pqcrypto.AlgSLHDSASHA2192s, def.AlgID)

	ml, err := ParseScheme("ml-dsa-65")
	require.NoError(t, err)
	require.Equal(t, FamilyMLDSA, ml.Family)
	require.Equal(t, "FIPS 204 ML-DSA", ml.Label())

	// Keys generated here sign and verify through pkg/pqcrypto and back.
	pub, priv, err := ml.GenerateKeyPair()
	require.NoError(t, err)
	msg, ctx := []byte("interop"), []byte("iotex:test")
	sig, err := ml.Sign(priv, msg, ctx, false)
	require.NoError(t, err)
	require.NoError(t, pqcrypto.Verify(pqcrypto.AlgMLDSA65, pub, msg, ctx, sig))
	sig, err = pqcrypto.Sign(pqcrypto.AlgMLDSA65, priv, msg, ctx)
	require.NoError(t, err)
	require.NoError(t, ml.Verify(pub, msg, ctx, sig))
	derived, err := ml.PublicKeyFromPrivate(priv)
	require.NoError(t, err)
	require.Equal(t, pub, derived)
	require.ErrorIs(t, ml.Verify(pub, msg, nil, sig), pqcrypto.ErrVerifyFailed)
}

func TestMLDSA65NewInspectSignVerify(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	keyPath := filepath.Join(dir, "mldsa.pqkey.json")
	pwFile := writePasswordFile(t, dir, "ml-dsa-65-pass")
	opts := cmdOptions{scrypt: testScrypt}

	// `new --alg` is an alias of `generate --scheme`.
	out, _, err := runCLI(t, opts, "new", "--alg", "ml-dsa-65", "--out", keyPath, "--password-file", pwFile)
	require.NoError(t, err)
	require.Contains(t, out, "Generated FIPS 204 ML-DSA keyfile")
	require.Contains(t, out, "ML-DSA-65")
	require.Contains(t, out, "Public Key (1952 B)")
	require.Contains(t, out, "Private Key Size:   4032 bytes")
	require.Contains(t, out, "Signature Size:     3309 bytes")
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(keyPath)
		require.NoError(t, statErr)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	kf, spec, pub, err := ReadKeyFile(keyPath)
	require.NoError(t, err)
	require.Equal(t, "ML-DSA-65", kf.Scheme)
	require.Equal(t, pqcrypto.AlgMLDSA65, spec.AlgID)
	require.Len(t, pub, 1952)

	// Refuses to overwrite without --force, and --scheme / --alg must agree.
	_, _, err = runCLI(t, opts, "new", "--alg", "ml-dsa-65", "--out", keyPath, "--password-file", pwFile)
	require.ErrorContains(t, err, "already exists")
	_, _, err = runCLI(t, opts, "generate", "--scheme", "sha2-192s", "--alg", "ml-dsa-65",
		"--out", filepath.Join(dir, "conflict.json"), "--password-file", pwFile)
	require.ErrorContains(t, err, "do not name the same scheme")
	_, _, err = runCLI(t, opts, "generate", "--scheme", "ML-DSA-65", "--alg", "0x0002",
		"--out", filepath.Join(dir, "agree.json"), "--password-file", pwFile)
	require.NoError(t, err)

	out, _, err = runCLI(t, opts, "inspect", keyPath)
	require.NoError(t, err)
	require.Contains(t, out, "FIPS 204 ML-DSA Keyfile")
	require.Contains(t, out, "ML-DSA-65 (NIST Category 3, Module-Lattice)")
	require.Contains(t, out, "public=1952 B, private=4032 B, signature=3309 B")
	require.NotContains(t, out, "Private Key Check:")

	out, _, err = runCLI(t, opts, "inspect", keyPath, "--verify-private", "--password-file", pwFile)
	require.NoError(t, err)
	require.Contains(t, out, "verified=true")

	otherPub, _, err := pqcrypto.GenerateKey(pqcrypto.AlgMLDSA65, nil)
	require.NoError(t, err)

	for _, tc := range []struct {
		name          string
		ctx           string
		deterministic bool
	}{
		{name: "empty-ctx", ctx: ""},
		{name: "utf8-ctx", ctx: "iotex:治理:v1 ✓"},
		{name: "utf8-ctx-deterministic", ctx: "iotex:validator:v1", deterministic: true},
		{name: "max-ctx", ctx: strings.Repeat("é", 127) + "x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.LessOrEqual(t, len(tc.ctx), MaxContextLength)

			msg := []byte("ml-dsa-65 payload " + tc.name)
			msgFile := filepath.Join(dir, tc.name+".bin")
			require.NoError(t, os.WriteFile(msgFile, msg, 0o600))
			sigPath := filepath.Join(dir, tc.name+".sig.json")

			args := []string{"sign", "--key", keyPath, "--in", msgFile, "--out", sigPath, "--password-file", pwFile}
			if tc.ctx != "" {
				args = append(args, "--ctx", tc.ctx)
			}
			if tc.deterministic {
				args = append(args, "--deterministic")
			}
			signOut, _, signErr := runCLI(t, opts, args...)
			require.NoError(t, signErr)
			require.Contains(t, signOut, "FIPS 204 ML-DSA Signature")

			doc, sig := readSignatureFile(t, sigPath)
			require.Equal(t, "ML-DSA-65", doc.Scheme)
			require.Equal(t, kf.PublicKey, doc.PublicKey)
			require.Equal(t, tc.ctx, doc.Context)
			require.Len(t, sig, 3309)
			require.Contains(t, signOut, doc.Signature)

			// The CLI emits a valid IIP-64 ML-DSA-65 signature.
			require.NoError(t, pqcrypto.Verify(pqcrypto.AlgMLDSA65, pub, msg, []byte(tc.ctx), sig))

			verifyOK := func(args ...string) {
				t.Helper()
				out, _, err := runCLI(t, opts, append([]string{"verify"}, args...)...)
				require.NoError(t, err, args)
				require.Contains(t, out, "FIPS 204 ML-DSA Signature Valid")
				require.Contains(t, out, "ML-DSA-65")
			}
			verifyOK("--key", keyPath, "--sig-file", sigPath, "--in", msgFile, "--ctx", tc.ctx)
			verifyOK("--pubkey", kf.PublicKey, "--scheme", "ML-DSA-65", "--sig-file", sigPath, "--in", msgFile, "--ctx", tc.ctx)
			verifyOK("--pubkey", "0x"+kf.PublicKey, "--scheme", "ML-DSA-65", "--sig-file", sigPath, "--in", msgFile, "--ctx", tc.ctx)
			verifyOK("--key", keyPath, "--in", msgFile, "--sig", doc.Signature, "--ctx", tc.ctx)
			verifyOK("--pubkey", kf.PublicKey, "--alg", "ml-dsa-65", "--in", msgFile, "--sig", doc.Signature, "--ctx", tc.ctx)
			verifyOK("--pubkey", "0x"+kf.PublicKey, "--scheme", "0x0002",
				"--in", msgFile, "--sig", "0x"+doc.Signature, "--ctx", tc.ctx)

			verifyFails := func(want string, args ...string) {
				t.Helper()
				_, _, err := runCLI(t, opts, append([]string{"verify"}, args...)...)
				require.Error(t, err, args)
				require.Contains(t, err.Error(), want, args)
			}
			// Omitting --ctx must fail closed when the signature file carries a non-empty context.
			if tc.ctx != "" {
				verifyFails("context mismatch", "--key", keyPath, "--sig-file", sigPath, "--in", msgFile)
			} else {
				verifyOK("--key", keyPath, "--sig-file", sigPath, "--in", msgFile)
			}
			// --pubkey without --scheme must fail closed even with --sig-file.
			verifyFails("--scheme is required with --pubkey",
				"--pubkey", kf.PublicKey, "--sig-file", sigPath, "--in", msgFile, "--ctx", tc.ctx)
			// --sig-file without a pinned signer key must not trust the
			// embedded public_key.
			verifyFails("--key or --pubkey is required with --sig-file", "--sig-file", sigPath, "--in", msgFile)
			verifyFails("--key or --pubkey is required with --sig-file",
				"--sig-file", sigPath, "--in", msgFile, "--alg", "ml-dsa-65", "--ctx", tc.ctx)
			// Pinned key mismatching the embedded public_key.
			verifyFails("does not match",
				"--pubkey", hex.EncodeToString(otherPub), "--scheme", "ML-DSA-65", "--sig-file", sigPath, "--in", msgFile, "--ctx", tc.ctx)
			// Tampered message.
			tamperedFile := filepath.Join(dir, tc.name+".tampered.bin")
			require.NoError(t, os.WriteFile(tamperedFile, append(bytes.Clone(msg), '!'), 0o600))
			verifyFails("ML-DSA signature verification failed",
				"--key", keyPath, "--sig-file", sigPath, "--in", tamperedFile, "--ctx", tc.ctx)
			// Tampered context, including dropping it.
			tamperedCtx := tc.ctx + "x"
			if len(tc.ctx) == MaxContextLength {
				verifyFails("exceeds maximum 255 bytes",
					"--key", keyPath, "--in", msgFile, "--sig", doc.Signature, "--ctx", tamperedCtx)
				tamperedCtx = tc.ctx[:len(tc.ctx)-1] + "y"
			}
			verifyFails("verification failed", "--key", keyPath, "--in", msgFile, "--sig", doc.Signature, "--ctx", tamperedCtx)
			if tc.ctx != "" {
				verifyFails("verification failed", "--key", keyPath, "--in", msgFile, "--sig", doc.Signature)
			}
			// Tampered signature.
			for _, i := range []int{0, len(sig) / 2, len(sig) - 1} {
				bad := bytes.Clone(sig)
				bad[i] ^= 0x01
				verifyFails("verification failed",
					"--key", keyPath, "--in", msgFile, "--sig", hex.EncodeToString(bad), "--ctx", tc.ctx)
			}
			verifyFails("invalid signature length",
				"--key", keyPath, "--in", msgFile, "--sig", hex.EncodeToString(sig[:len(sig)-1]), "--ctx", tc.ctx)
			// Wrong public key.
			verifyFails("verification failed", "--pubkey", hex.EncodeToString(otherPub), "--alg", "ml-dsa-65",
				"--in", msgFile, "--sig", doc.Signature, "--ctx", tc.ctx)
			// Wrong algorithm.
			verifyFails("scheme mismatch",
				"--pubkey", kf.PublicKey, "--sig-file", sigPath, "--alg", "slh-dsa-sha2-192s", "--in", msgFile)
			verifyFails("scheme mismatch", "--key", keyPath, "--scheme", "SLH-DSA-SHAKE-192s",
				"--in", msgFile, "--sig", doc.Signature, "--ctx", tc.ctx)
			verifyFails("invalid public key length", "--pubkey", kf.PublicKey, "--alg", "slh-dsa-shake-192s",
				"--in", msgFile, "--sig", doc.Signature, "--ctx", tc.ctx)
			swapped := doc
			swapped.Scheme = "SLH-DSA-SHA2-192s"
			swappedRaw, err := json.Marshal(swapped)
			require.NoError(t, err)
			swappedPath := filepath.Join(dir, tc.name+".swapped.sig.json")
			require.NoError(t, os.WriteFile(swappedPath, swappedRaw, 0o600))
			verifyFails("--scheme is required with --pubkey", "--pubkey", kf.PublicKey, "--sig-file", swappedPath, "--in", msgFile)
			verifyFails("scheme mismatch", "--pubkey", kf.PublicKey, "--scheme", "ML-DSA-65", "--sig-file", swappedPath, "--in", msgFile)
			verifyFails("scheme mismatch", "--key", keyPath, "--sig-file", swappedPath, "--in", msgFile)
		})
	}

	t.Run("deterministic-vs-hedged", func(t *testing.T) {
		t.Parallel()
		sign := func(name string, extra ...string) []byte {
			sigPath := filepath.Join(dir, name+".sig.json")
			args := append([]string{"sign", "--key", keyPath, "--hex", "0xc0ffee", "--ctx", "iotex:det",
				"--out", sigPath, "--password-file", pwFile}, extra...)
			_, _, err := runCLI(t, opts, args...)
			require.NoError(t, err)
			_, sig := readSignatureFile(t, sigPath)
			require.NoError(t, pqcrypto.Verify(pqcrypto.AlgMLDSA65, pub, []byte{0xc0, 0xff, 0xee}, []byte("iotex:det"), sig))
			return sig
		}
		require.Equal(t, sign("det-1", "--deterministic"), sign("det-2", "--deterministic"))
		require.NotEqual(t, sign("hedged-1"), sign("hedged-2"))
	})
}

func TestMLDSA65KeyfileIntegrity(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	keyPath := filepath.Join(dir, "mldsa.pqkey.json")
	pwFile := writePasswordFile(t, dir, "integrity-pass")
	opts := cmdOptions{scrypt: testScrypt}

	_, _, err := runCLI(t, opts, "generate", "--scheme", "ML-DSA-65", "--out", keyPath, "--password-file", pwFile)
	require.NoError(t, err)
	kf, spec, pub, err := ReadKeyFile(keyPath)
	require.NoError(t, err)

	_, priv, decPub, err := DecryptPrivateKey(kf, "integrity-pass")
	require.NoError(t, err)
	require.Equal(t, pub, decPub)
	require.Len(t, priv, 4032)
	require.NoError(t, VerifyKeyPairConsistency(spec, priv, pub))

	_, _, _, err = DecryptPrivateKey(kf, "wrong-pass")
	require.ErrorContains(t, err, "wrong password or corrupted ciphertext")

	writeKF := func(name string, kf *KeyFile) string {
		raw, err := json.MarshalIndent(kf, "", "  ")
		require.NoError(t, err)
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, raw, 0o600))
		return p
	}

	// A private key whose public part (rho) is corrupted no longer derives
	// the keyfile public key.
	badRho := bytes.Clone(priv)
	badRho[0] ^= 0x01
	corrupt, err := encryptKeyBytes(spec, pub, badRho, "integrity-pass", testScrypt)
	require.NoError(t, err)
	_, _, _, err = DecryptPrivateKey(corrupt, "integrity-pass")
	require.ErrorContains(t, err, "does not match keyfile public key")

	// A corrupted tr still derives the same public key but signs for the
	// wrong one: the sign-and-verify self-check and verify-before-release
	// catch it.
	badTr := bytes.Clone(priv)
	badTr[64] ^= 0x01
	corrupt, err = encryptKeyBytes(spec, pub, badTr, "integrity-pass", testScrypt)
	require.NoError(t, err)
	corruptPath := writeKF("corrupt-tr.pqkey.json", corrupt)
	_, _, err = runCLI(t, opts, "inspect", corruptPath, "--verify-private", "--password-file", pwFile)
	require.ErrorContains(t, err, "consistency verification")
	sigPath := filepath.Join(dir, "corrupt-tr.sig.json")
	out, _, err := runCLI(t, opts,
		"sign", "--key", corruptPath, "--hex", "0x01", "--out", sigPath, "--password-file", pwFile)
	require.ErrorContains(t, err, "verify-before-release")
	require.NotContains(t, out, "Signature:")
	_, statErr := os.Stat(sigPath)
	require.ErrorIs(t, statErr, os.ErrNotExist)

	// Scheme substitution in the envelope is rejected.
	swapped := *kf
	swapped.Scheme = "SLH-DSA-SHA2-192s"
	_, _, _, err = DecryptPrivateKey(&swapped, "integrity-pass")
	require.ErrorContains(t, err, "invalid public key size")
	_, _, err = runCLI(t, opts, "inspect", writeKF("swapped.pqkey.json", &swapped))
	require.ErrorContains(t, err, "invalid public key size")
}

// TestSignVerifyBeforeRelease checks that `pqkey sign` never releases a
// signature that does not verify against the keyfile public key, message
// and context, whatever the signer produced.
func TestSignVerifyBeforeRelease(t *testing.T) {
	t.Parallel()

	slhSHAKE, err := ParseScheme("SLH-DSA-SHAKE-192s")
	require.NoError(t, err)

	otherKey := func(spec SchemeSpec, _, msg, ctx []byte, det bool) ([]byte, error) {
		_, priv, err := spec.GenerateKeyPair()
		if err != nil {
			return nil, err
		}
		return spec.Sign(priv, msg, ctx, det)
	}
	faults := []struct {
		name    string
		scheme  string
		signer  signFunc
		wantErr string
	}{
		{"bit-flip", "ML-DSA-65", func(spec SchemeSpec, priv, msg, ctx []byte, det bool) ([]byte, error) {
			sig, err := spec.Sign(priv, msg, ctx, det)
			if err == nil {
				sig[len(sig)/2] ^= 0x01
			}
			return sig, err
		}, "verify-before-release"},
		{"truncated", "ML-DSA-65", func(spec SchemeSpec, priv, msg, ctx []byte, det bool) ([]byte, error) {
			sig, err := spec.Sign(priv, msg, ctx, det)
			if err != nil {
				return nil, err
			}
			return sig[:len(sig)-1], nil
		}, "verify-before-release"},
		{"wrong-key", "ML-DSA-65", otherKey, "verify-before-release"},
		{"wrong-context", "ML-DSA-65", func(spec SchemeSpec, priv, msg, _ []byte, det bool) ([]byte, error) {
			return spec.Sign(priv, msg, []byte("other-ctx"), det)
		}, "verify-before-release"},
		{"wrong-message", "ML-DSA-65", func(spec SchemeSpec, priv, msg, ctx []byte, det bool) ([]byte, error) {
			return spec.Sign(priv, append(bytes.Clone(msg), 0), ctx, det)
		}, "verify-before-release"},
		// Same key length, different algorithm tag: signing succeeds, but the
		// signature must not be released.
		{"wrong-alg-same-length", "SLH-DSA-SHA2-192s", func(_ SchemeSpec, priv, msg, ctx []byte, det bool) ([]byte, error) {
			return slhSHAKE.Sign(priv, msg, ctx, det)
		}, "verify-before-release"},
		{"signer-error", "ML-DSA-65", func(SchemeSpec, []byte, []byte, []byte, bool) ([]byte, error) {
			return nil, errors.New("hsm unavailable")
		}, "hsm unavailable"},
	}

	keys := map[string]string{}
	dir := t.TempDir()
	pwFile := writePasswordFile(t, dir, "vbr-pass")
	for _, scheme := range []string{"ML-DSA-65", "SLH-DSA-SHA2-192s"} {
		keyPath := filepath.Join(dir, scheme+".pqkey.json")
		_, _, err := runCLI(t, cmdOptions{scrypt: testScrypt},
			"generate", "--scheme", scheme, "--out", keyPath, "--password-file", pwFile)
		require.NoError(t, err)
		keys[scheme] = keyPath
	}

	for _, tc := range faults {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := cmdOptions{scrypt: testScrypt, signFn: tc.signer}
			sigPath := filepath.Join(dir, tc.name+".sig.json")
			out, _, err := runCLI(t, opts, "sign", "--key", keys[tc.scheme], "--hex", "0xfeed",
				"--ctx", "iotex:vbr", "--out", sigPath, "--password-file", pwFile)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.wantErr)
			require.Empty(t, out, "nothing may be printed")
			_, statErr := os.Stat(sigPath)
			require.ErrorIs(t, statErr, os.ErrNotExist, "no signature file may be written")
		})
	}

	// Direct check of the helper: only verified signatures are returned.
	kf, spec, pub, err := ReadKeyFile(keys["ML-DSA-65"])
	require.NoError(t, err)
	_, priv, _, err := DecryptPrivateKey(kf, "vbr-pass")
	require.NoError(t, err)
	msg, ctx := []byte{0xfe, 0xed}, []byte("iotex:vbr")
	sig, err := signAndVerify(nil, spec, priv, pub, msg, ctx, false)
	require.NoError(t, err)
	require.NoError(t, pqcrypto.Verify(pqcrypto.AlgMLDSA65, pub, msg, ctx, sig))
	sig, err = signAndVerify(otherKey, spec, priv, pub, msg, ctx, false)
	require.ErrorIs(t, err, errSignatureWithheld)
	require.ErrorIs(t, err, pqcrypto.ErrVerifyFailed)
	require.Nil(t, sig)

	// A withheld signature's backing buffer must be zeroized before returning
	// (IIP-64 §9 / IIP-65 §12.3).
	var leaked []byte
	captureBad := func(spec SchemeSpec, priv, msg, ctx []byte, det bool) ([]byte, error) {
		s, err := otherKey(spec, priv, msg, ctx, det)
		leaked = s
		return s, err
	}
	sig, err = signAndVerify(captureBad, spec, priv, pub, msg, ctx, false)
	require.ErrorIs(t, err, errSignatureWithheld)
	require.Nil(t, sig)
	require.NotEmpty(t, leaked)
	require.Equal(t, make([]byte, len(leaked)), leaked, "withheld signature buffer must be zeroized")
}

// Fixtures in testdata/legacy-* were produced by the original `ioctl pqkey`
// (#5106) before it delegated to pkg/pqcrypto. Their password is public:
// they are test vectors only.
const (
	legacyPassword = "legacy-5106-pass"
	legacyMsgHex   = "0x696f7465782d6c65676163792d7061796c6f6164" // "iotex-legacy-payload"
	legacyCtx      = "iotex:legacy:v1"
)

func TestLegacySLHDSAKeyfileCompatibility(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		file   string
		scheme string
		alg    uint16
	}{
		{"legacy-slh-dsa-sha2-192s", "SLH-DSA-SHA2-192s", pqcrypto.AlgSLHDSASHA2192s},
		{"legacy-slh-dsa-shake-192s", "SLH-DSA-SHAKE-192s", pqcrypto.AlgSLHDSASHAKE192s},
	} {
		t.Run(tc.scheme, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			pwFile := writePasswordFile(t, dir, legacyPassword)
			opts := cmdOptions{scrypt: testScrypt}
			keyPath := filepath.Join("testdata", tc.file+".pqkey.json")
			legacySigPath := filepath.Join("testdata", tc.file+".sig.json")
			origKey, err := os.ReadFile(keyPath)
			require.NoError(t, err)

			kf, spec, pub, err := ReadKeyFile(keyPath)
			require.NoError(t, err)
			require.Equal(t, tc.scheme, kf.Scheme)
			require.Equal(t, tc.alg, spec.AlgID)

			out, _, err := runCLI(t, opts, "inspect", keyPath)
			require.NoError(t, err)
			require.Contains(t, out, "FIPS 205 SLH-DSA Keyfile")
			require.Contains(t, out, tc.scheme+" (NIST Category 3, ")
			require.Contains(t, out, "public=48 B, private=96 B, signature=16224 B")
			out, _, err = runCLI(t, opts, "inspect", keyPath, "--verify-private", "--password-file", pwFile)
			require.NoError(t, err)
			require.Contains(t, out, "verified=true")

			// The signature made by the original code still verifies, through
			// the CLI and directly with pkg/pqcrypto.
			legacyDoc, legacySig := readSignatureFile(t, legacySigPath)
			require.Equal(t, tc.scheme, legacyDoc.Scheme)
			require.Equal(t, legacyCtx, legacyDoc.Context)
			msg, err := hex.DecodeString(strings.TrimPrefix(legacyMsgHex, "0x"))
			require.NoError(t, err)
			require.NoError(t, pqcrypto.Verify(tc.alg, pub, msg, []byte(legacyCtx), legacySig))

			_, _, err = runCLI(t, opts, "verify", "--key", keyPath, "--sig-file", legacySigPath, "--hex", legacyMsgHex)
			require.ErrorContains(t, err, "context mismatch")
			out, _, err = runCLI(t, opts,
				"verify", "--key", keyPath, "--sig-file", legacySigPath, "--hex", legacyMsgHex, "--ctx", legacyCtx)
			require.NoError(t, err)
			require.Contains(t, out, "FIPS 205 SLH-DSA Signature Valid")
			_, _, err = runCLI(t, opts,
				"verify", "--pubkey", legacyDoc.PublicKey, "--scheme", tc.scheme, "--sig-file", legacySigPath, "--hex", legacyMsgHex, "--ctx", legacyCtx)
			require.NoError(t, err)
			_, _, err = runCLI(t, opts, "verify", "--sig-file", legacySigPath, "--hex", legacyMsgHex)
			require.ErrorContains(t, err, "--key or --pubkey is required with --sig-file")
			_, _, err = runCLI(t, opts, "verify", "--key", keyPath, "--hex", legacyMsgHex,
				"--sig", legacyDoc.Signature, "--ctx", legacyCtx)
			require.NoError(t, err)
			_, _, err = runCLI(t, opts,
				"verify", "--key", keyPath, "--sig-file", legacySigPath, "--hex", legacyMsgHex, "--ctx", "iotex:legacy:v2")
			require.ErrorContains(t, err, "context mismatch")
			_, _, err = runCLI(t, opts, "verify", "--key", keyPath, "--hex", legacyMsgHex,
				"--sig", legacyDoc.Signature, "--ctx", "iotex:legacy:v2")
			require.ErrorContains(t, err, "SLH-DSA signature verification failed")

			// The legacy keyfile signs with the refactored code, and the
			// result verifies under the legacy public key.
			newSigPath := filepath.Join(dir, "new.sig.json")
			out, _, err = runCLI(t, opts, "sign", "--key", keyPath, "--hex", legacyMsgHex, "--ctx", legacyCtx,
				"--out", newSigPath, "--password-file", pwFile)
			require.NoError(t, err)
			require.True(t, strings.HasPrefix(out, "FIPS 205 SLH-DSA Signature\n"))
			newDoc, newSig := readSignatureFile(t, newSigPath)
			require.Equal(t, legacyDoc.Scheme, newDoc.Scheme)
			require.Equal(t, legacyDoc.PublicKey, newDoc.PublicKey)
			require.Equal(t, legacyDoc.FingerprintSHA256, newDoc.FingerprintSHA256)
			require.Equal(t, legacyDoc.MessageSHA256, newDoc.MessageSHA256)
			require.NoError(t, pqcrypto.Verify(tc.alg, pub, msg, []byte(legacyCtx), newSig))
			_, _, err = runCLI(t, opts,
				"verify", "--key", keyPath, "--sig-file", newSigPath, "--hex", legacyMsgHex, "--ctx", legacyCtx)
			require.NoError(t, err)

			afterKey, err := os.ReadFile(keyPath)
			require.NoError(t, err)
			require.Equal(t, origKey, afterKey, "keyfile must not be modified")
		})
	}
}

func TestMLDSA65JSONOutputAndPrompt(t *testing.T) {
	// Not parallel because this test temporarily sets global output.Format and output.NonInteractive.
	origFormat := output.Format
	origNonInteractive := output.NonInteractive
	t.Cleanup(func() {
		output.Format = origFormat
		output.NonInteractive = origNonInteractive
	})
	output.NonInteractive = false
	output.Format = "json"

	dir := t.TempDir()
	keyPath := filepath.Join(dir, "json.pqkey.json")
	opts := cmdOptions{
		scrypt:   testScrypt,
		promptFn: func() (string, error) { return "json-pass", nil },
	}

	type envelope struct {
		MessageType string         `json:"messageType"`
		Message     map[string]any `json:"message"`
	}
	decode := func(s string) envelope {
		var e envelope
		require.NoError(t, json.Unmarshal([]byte(s), &e))
		require.Equal(t, "result", e.MessageType)
		return e
	}

	out, errOut, err := runCLI(t, opts, "new", "--alg", "ml-dsa-65", "--out", keyPath)
	require.NoError(t, err)
	require.Contains(t, errOut, "Enter password for new ML-DSA keyfile")
	gen := decode(out)
	require.Equal(t, "ML-DSA-65", gen.Message["scheme"])
	require.Equal(t, "0x0002", gen.Message["alg_id"])
	require.EqualValues(t, 1952, gen.Message["public_key_bytes"])
	require.EqualValues(t, 3309, gen.Message["signature_bytes"])

	out, _, err = runCLI(t, opts, "inspect", keyPath)
	require.NoError(t, err)
	insp := decode(out)
	require.Equal(t, "ML-DSA-65", insp.Message["scheme"])
	require.Equal(t, "0x0002", insp.Message["alg_id"])
	require.Equal(t, "ML-DSA", insp.Message["family"])
	require.EqualValues(t, 3, insp.Message["security_category"])

	out, errOut, err = runCLI(t, opts, "sign", "--key", keyPath, "--hex", "0xabcd", "--ctx", "iotex:json")
	require.NoError(t, err)
	require.Contains(t, errOut, "Enter password for ML-DSA keyfile")
	sig := decode(out)
	require.Equal(t, "ML-DSA-65", sig.Message["scheme"])
	require.Equal(t, "iotex:json", sig.Message["context"])

	out, _, err = runCLI(t, opts, "verify", "--key", keyPath, "--hex", "0xabcd", "--ctx", "iotex:json",
		"--sig", sig.Message["signature"].(string))
	require.NoError(t, err)
	ver := decode(out)
	require.Equal(t, true, ver.Message["valid"])

	// A legacy SLH-DSA keyfile reports its IIP-64 algorithm ID.
	out, _, err = runCLI(t, opts, "inspect", filepath.Join("testdata", "legacy-slh-dsa-sha2-192s.pqkey.json"))
	require.NoError(t, err)
	legacy := decode(out)
	require.Equal(t, "0x0012", legacy.Message["alg_id"])
	require.Equal(t, "SLH-DSA", legacy.Message["family"])
	require.Equal(t, "SHA2", legacy.Message["hash_family"])
}

// TestWipeSLHPrivateKey verifies that wipeSLHPrivateKey clears the SK.seed and
// SK.prf backing slices (first 2*n bytes of MarshalBinary) across every
// supported SLH-DSA parameter set (128s: 32 B, 192s: 48 B, 256s: 64 B).
func TestWipeSLHPrivateKey(t *testing.T) {
	t.Parallel()

	for _, spec := range _supportedSchemes {
		if spec.Family != FamilySLHDSA {
			continue
		}
		secretPrefixLen := spec.PublicKeySize // 2*n: SK.seed (n) || SK.prf (n)
		zeros := make([]byte, secretPrefixLen)

		t.Run(spec.Name+"/GenerateKey", func(t *testing.T) {
			t.Parallel()
			_, sk, err := slhdsa.GenerateKey(rand.Reader, spec.slhID)
			require.NoError(t, err)
			alias := sk
			before, err := alias.MarshalBinary()
			require.NoError(t, err)
			require.NotEqual(t, zeros, before[:secretPrefixLen])

			wipeSLHPrivateKey(&sk)

			after, err := alias.MarshalBinary()
			require.NoError(t, err)
			require.Equal(t, zeros, after[:secretPrefixLen], "SK.seed and SK.prf backing slices must be zeroed")
		})

		t.Run(spec.Name+"/UnmarshalBinary", func(t *testing.T) {
			t.Parallel()
			_, skGen, err := slhdsa.GenerateKey(rand.Reader, spec.slhID)
			require.NoError(t, err)
			raw, err := skGen.MarshalBinary()
			require.NoError(t, err)
			wipeSLHPrivateKey(&skGen)
			defer clear(raw)

			sk := slhdsa.PrivateKey{ID: spec.slhID}
			require.NoError(t, sk.UnmarshalBinary(raw))
			alias := sk
			before, err := alias.MarshalBinary()
			require.NoError(t, err)
			require.NotEqual(t, zeros, before[:secretPrefixLen])

			wipeSLHPrivateKey(&sk)

			after, err := alias.MarshalBinary()
			require.NoError(t, err)
			require.Equal(t, zeros, after[:secretPrefixLen], "SK.seed and SK.prf backing slices must be zeroed")
		})
	}
}

type recordingKeygenReader struct {
	src       io.Reader
	buffers   [][]byte
	snapshots [][]byte
}

func (r *recordingKeygenReader) Read(p []byte) (int, error) {
	n, err := r.src.Read(p)
	if n > 0 {
		r.buffers = append(r.buffers, p[:n])
		r.snapshots = append(r.snapshots, bytes.Clone(p[:n]))
	}
	return n, err
}

func TestGenerateKeyPairCallerWipesSeedsAndGuardsMutatedSpec(t *testing.T) {
	t.Parallel()

	for _, spec := range _supportedSchemes {
		spec := spec
		t.Run(spec.Name+"/CallerSeedWipe", func(t *testing.T) {
			t.Parallel()
			rec := &recordingKeygenReader{src: rand.Reader}
			pub, priv, err := spec.generateKeyPair(rec)
			require.NoError(t, err)
			defer clear(priv)
			require.Len(t, pub, spec.PublicKeySize)
			require.Len(t, priv, spec.PrivateKeySize)

			if spec.Family == FamilyMLDSA {
				require.Len(t, rec.buffers, 1)
				zeros := make([]byte, len(rec.buffers[0]))
				require.NotEqual(t, zeros, rec.snapshots[0])
				require.Equal(t, zeros, rec.buffers[0], "ML-DSA seed buffer must be zeroed before return")
			} else {
				// SLH-DSA reads SK.seed (n), SK.prf (n), PK.seed (n).
				require.Len(t, rec.buffers, 3)
				n := spec.PublicKeySize / 2
				zeros := make([]byte, n)
				require.Equal(t, rec.snapshots[0], priv[:n])
				require.Equal(t, rec.snapshots[1], priv[n:2*n])
				require.Equal(t, zeros, rec.buffers[0], "SK.seed backing slice must be zeroed before return")
				require.Equal(t, zeros, rec.buffers[1], "SK.prf backing slice must be zeroed before return")
			}
		})
	}

	t.Run("MutatedMLDSASchemeSpecNeverPanics", func(t *testing.T) {
		t.Parallel()
		mutated := SchemeSpec{
			Name:           "ML-DSA-65-mutated",
			Family:         FamilyMLDSA,
			PrivateKeySize: 16, // mismatched with mldsa65.PrivateKeySize (4032)
		}
		shortPriv := make([]byte, 16)
		require.NotPanics(t, func() {
			_, err := mutated.Sign(shortPriv, []byte("msg"), nil, true)
			require.ErrorIs(t, err, pqcrypto.ErrInvalidPrivateKey)
			_, err = mutated.PublicKeyFromPrivate(shortPriv)
			require.ErrorIs(t, err, pqcrypto.ErrInvalidPrivateKey)
		})
	})
}

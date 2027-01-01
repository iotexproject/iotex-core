// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqkey

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/ioctl/output"
)

var testScrypt = ScryptConfig{N: 16, R: 8, P: 1}

func writePasswordFile(t *testing.T, dir, pw string) string {
	t.Helper()
	p := filepath.Join(dir, "pass.txt")
	require.NoError(t, os.WriteFile(p, []byte(pw+"\n"), 0o600))
	return p
}

func runCLI(t *testing.T, opts cmdOptions, args ...string) (string, string, error) {
	t.Helper()
	cmd := newPQKeyCmdWithOptions(opts)
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

func TestParseScheme(t *testing.T) {
	t.Parallel()

	cases := []struct {
		input string
		want  string
	}{
		{"SLH-DSA-SHA2-128s", "SLH-DSA-SHA2-128s"},
		{"sha2-128s", "SLH-DSA-SHA2-128s"},
		{"SLH-DSA-SHA2-192s", "SLH-DSA-SHA2-192s"},
		{"sha2-192s", "SLH-DSA-SHA2-192s"},
		{"SLH-DSA-SHA2-256s", "SLH-DSA-SHA2-256s"},
		{"sha2-256s", "SLH-DSA-SHA2-256s"},
		{"SLH-DSA-SHAKE-128s", "SLH-DSA-SHAKE-128s"},
		{"shake-128s", "SLH-DSA-SHAKE-128s"},
		{"SLH-DSA-SHAKE-192s", "SLH-DSA-SHAKE-192s"},
		{"shake-192s", "SLH-DSA-SHAKE-192s"},
		{"SLH-DSA-SHAKE-256s", "SLH-DSA-SHAKE-256s"},
		{"shake-256s", "SLH-DSA-SHAKE-256s"},
		{"  SHA2-192S  ", "SLH-DSA-SHA2-192s"},
		{"ML-DSA-65", "ML-DSA-65"},
		{"ml-dsa-65", "ML-DSA-65"},
		{"mldsa65", "ML-DSA-65"},
		{"slh-dsa-sha2-192s", "SLH-DSA-SHA2-192s"},
		{"slh-dsa-shake-192s", "SLH-DSA-SHAKE-192s"},
		// IIP-64 algorithm identifiers.
		{"0x0002", "ML-DSA-65"},
		{"0x2", "ML-DSA-65"},
		{"0x0012", "SLH-DSA-SHA2-192s"},
		{"0X0022", "SLH-DSA-SHAKE-192s"},
	}

	for _, tc := range cases {
		spec, err := ParseScheme(tc.input)
		require.NoError(t, err, tc.input)
		require.Equal(t, tc.want, spec.Name)
		require.Greater(t, spec.PublicKeySize, 0)
		require.Greater(t, spec.PrivateKeySize, spec.PublicKeySize)
		require.Greater(t, spec.SignatureSize, 0)
	}

	for _, bad := range []string{
		"", "ed25519", "SLH-DSA-SHA2-128f", "sha2-192f", "ml-dsa-44", "ml-dsa-87",
		"0x0000", "0x0001", "0x0013", "0x10002", "0x", "0xzz",
	} {
		_, err := ParseScheme(bad)
		require.Error(t, err, "expected error for unsupported scheme %q", bad)
	}
}

func TestNoSecretFlagsExposed(t *testing.T) {
	t.Parallel()

	root := NewPQKeyCmd()
	for _, sub := range root.Commands() {
		require.Nil(t, sub.Flags().Lookup("password"), "subcommand %q must not expose --password", sub.Name())
		require.Nil(t, sub.Flags().Lookup("seed"), "subcommand %q must not expose --seed", sub.Name())
	}
}

func TestGenerateKeyFilePermissionsAtomicAndAuthFailures(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	keyPath := filepath.Join(dir, "validator.pqkey.json")
	pwFile := writePasswordFile(t, dir, "super-secret-passphrase")
	opts := cmdOptions{scrypt: testScrypt}

	// Default scheme should be SLH-DSA-SHA2-192s.
	out, _, err := runCLI(t, opts, "generate", "--out", keyPath, "--password-file", pwFile)
	require.NoError(t, err)
	require.Contains(t, out, DefaultSchemeName)

	// Verify 0600 permissions on Unix systems.
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(keyPath)
		require.NoError(t, statErr)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	// Verify no temporary files left behind in directory.
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, e := range entries {
		require.False(t, strings.HasPrefix(e.Name(), ".pqkey-"), "unexpected leftover temp file %q", e.Name())
	}

	// Refuses to overwrite existing keyfile without --force.
	_, _, err = runCLI(t, opts, "generate", "--out", keyPath, "--password-file", pwFile)
	require.Error(t, err)
	require.Contains(t, err.Error(), "already exists")

	// Overwrites cleanly with --force.
	_, _, err = runCLI(t, opts, "generate", "--out", keyPath, "--password-file", pwFile, "--force")
	require.NoError(t, err)

	// Load generated keyfile and test wrong password & GCM auth failures.
	kf, spec, _, err := ReadKeyFile(keyPath)
	require.NoError(t, err)
	require.Equal(t, DefaultSchemeName, spec.Name)

	// Wrong password rejected.
	_, _, _, err = DecryptPrivateKey(kf, "wrong-passphrase")
	require.Error(t, err)
	require.Contains(t, err.Error(), "wrong password or corrupted ciphertext")

	// Corrupted ciphertext triggers GCM authentication failure.
	ctBytes, err := hex.DecodeString(kf.Crypto.Ciphertext)
	require.NoError(t, err)
	ctBytes[0] ^= 0x01
	tamperedCT := *kf
	tamperedCT.Crypto.Ciphertext = hex.EncodeToString(ctBytes)
	_, _, _, err = DecryptPrivateKey(&tamperedCT, "super-secret-passphrase")
	require.Error(t, err)
	require.Contains(t, err.Error(), "wrong password or corrupted ciphertext")

	// Corrupted nonce triggers GCM authentication failure.
	nonceBytes, err := hex.DecodeString(kf.Crypto.Nonce)
	require.NoError(t, err)
	nonceBytes[0] ^= 0x80
	tamperedNonce := *kf
	tamperedNonce.Crypto.Nonce = hex.EncodeToString(nonceBytes)
	_, _, _, err = DecryptPrivateKey(&tamperedNonce, "super-secret-passphrase")
	require.Error(t, err)

	// Scheme substitution (same key sizes: SHA2-192s -> SHAKE-192s) caught by GCM AAD.
	swappedScheme := *kf
	swappedScheme.Scheme = "SLH-DSA-SHAKE-192s"
	_, _, _, err = DecryptPrivateKey(&swappedScheme, "super-secret-passphrase")
	require.Error(t, err)
}

func TestInspectOfflineAndVerifyPrivate(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	keyPath := filepath.Join(dir, "inspect.pqkey.json")
	pwFile := writePasswordFile(t, dir, "inspect-pass")
	wrongPwFile := writePasswordFile(t, t.TempDir(), "wrong-pass")
	opts := cmdOptions{scrypt: testScrypt}

	_, _, err := runCLI(t, opts, "generate", "--scheme", "sha2-128s", "--out", keyPath, "--password-file", pwFile)
	require.NoError(t, err)

	// Inspect offline without password.
	out, _, err := runCLI(t, opts, "inspect", keyPath)
	require.NoError(t, err)
	require.Contains(t, out, "SLH-DSA-SHA2-128s")
	require.Contains(t, out, "public=32 B, private=64 B, signature=7856 B")
	require.Contains(t, out, "SHA-256 Fingerprint:")
	require.Contains(t, out, "SHA-512 Fingerprint:")
	require.NotContains(t, out, "Private Key Check:")

	// Inspect with --verify-private and valid password succeeds.
	out, _, err = runCLI(t, opts, "inspect", keyPath, "--verify-private", "--password-file", pwFile)
	require.NoError(t, err)
	require.Contains(t, out, "verified=true")

	// Inspect with --verify-private and wrong password fails.
	_, _, err = runCLI(t, opts, "inspect", keyPath, "--verify-private", "--password-file", wrongPwFile)
	require.Error(t, err)

	// Re-encrypt a keyfile whose private seed is corrupted while keeping the public key tail intact;
	// VerifyKeyPairConsistency must detect the broken cryptographic relation.
	kf, spec, pubBytes, err := ReadKeyFile(keyPath)
	require.NoError(t, err)
	_, priv, _, err := DecryptPrivateKey(kf, "inspect-pass")
	require.NoError(t, err)
	privBytes := bytes.Clone(priv)
	privBytes[0] ^= 0xff // flip a bit in skSeed while leaving pkSeed/pkRoot untouched
	corruptKF, err := encryptKeyBytes(spec, pubBytes, privBytes, "inspect-pass", testScrypt)
	require.NoError(t, err)
	corruptRaw, err := json.MarshalIndent(corruptKF, "", "  ")
	require.NoError(t, err)
	corruptPath := filepath.Join(dir, "corrupt-seed.pqkey.json")
	require.NoError(t, os.WriteFile(corruptPath, corruptRaw, 0o600))

	_, _, err = runCLI(t, opts, "inspect", corruptPath, "--verify-private", "--password-file", pwFile)
	require.Error(t, err)
	require.Contains(t, err.Error(), "consistency verification")
}

func TestSignAndVerifySchemesAndContexts(t *testing.T) {
	t.Parallel()

	schemes := []struct {
		name        string
		wrongScheme string
	}{
		{name: "SLH-DSA-SHA2-128s", wrongScheme: "SLH-DSA-SHAKE-128s"},
		{name: "SLH-DSA-SHA2-192s", wrongScheme: "SLH-DSA-SHAKE-192s"},
		{name: "SLH-DSA-SHAKE-192s", wrongScheme: "SLH-DSA-SHA2-192s"},
		{name: "ML-DSA-65", wrongScheme: "SLH-DSA-SHA2-192s"},
	}

	for _, sc := range schemes {
		sc := sc
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			keyPath := filepath.Join(dir, "key.json")
			pwFile := writePasswordFile(t, dir, "signing-pass")
			opts := cmdOptions{scrypt: testScrypt}

			_, _, err := runCLI(t, opts, "generate", "--scheme", sc.name, "--out", keyPath, "--password-file", pwFile)
			require.NoError(t, err)

			kf, _, _, err := ReadKeyFile(keyPath)
			require.NoError(t, err)

			// 1) Sign and verify file payload WITHOUT context (default randomized signing).
			t.Run("no-context", func(t *testing.T) {
				t.Parallel()

				msgFile := filepath.Join(dir, "message.bin")
				require.NoError(t, os.WriteFile(msgFile, []byte("iotex-pq-treasury-payload-v1"), 0o600))
				sigNoCtxPath := filepath.Join(dir, "sig-no-ctx.json")

				_, _, signErr := runCLI(t, opts,
					"sign", "--key", keyPath, "--in", msgFile, "--out", sigNoCtxPath, "--password-file", pwFile,
				)
				require.NoError(t, signErr)

				// Verify via --sig-file pinned with --key or --pubkey + --scheme.
				verifyOut, _, verErr := runCLI(t, opts, "verify", "--key", keyPath, "--sig-file", sigNoCtxPath, "--in", msgFile)
				require.NoError(t, verErr)
				require.Contains(t, verifyOut, "Signature Valid")
				require.Contains(t, verifyOut, sc.name)
				verifyOut, _, verErr = runCLI(t, opts,
					"verify", "--pubkey", kf.PublicKey, "--scheme", sc.name, "--sig-file", sigNoCtxPath, "--in", msgFile,
				)
				require.NoError(t, verErr)
				require.Contains(t, verifyOut, "Signature Valid")

				// --pubkey with --sig-file without --scheme must fail closed.
				_, _, verErr = runCLI(t, opts,
					"verify", "--pubkey", kf.PublicKey, "--sig-file", sigNoCtxPath, "--in", msgFile,
				)
				require.Error(t, verErr)
				require.Contains(t, verErr.Error(), "--scheme is required with --pubkey")

				// --sig-file alone must not trust the embedded public_key.
				verifyOut, _, verErr = runCLI(t, opts, "verify", "--sig-file", sigNoCtxPath, "--in", msgFile)
				require.Error(t, verErr)
				require.Contains(t, verErr.Error(), "--key or --pubkey is required with --sig-file")
				require.NotContains(t, verifyOut, "Signature Valid")

				// Verify via raw --pubkey + --scheme + --sig (no keyfile or sig-file needed).
				sigRaw, readErr := os.ReadFile(sigNoCtxPath)
				require.NoError(t, readErr)
				var sigDoc SignatureFile
				require.NoError(t, json.Unmarshal(sigRaw, &sigDoc))

				_, _, verErr = runCLI(t, opts,
					"verify",
					"--pubkey", "0x"+kf.PublicKey,
					"--scheme", sc.name,
					"--in", msgFile,
					"--sig", sigDoc.Signature,
				)
				require.NoError(t, verErr)

				// Verify via --key (public key only, no password needed).
				_, _, verErr = runCLI(t, opts,
					"verify",
					"--key", keyPath,
					"--in", msgFile,
					"--sig", sigDoc.Signature,
				)
				require.NoError(t, verErr)

				// Tampered message must fail verification.
				tamperedFile := filepath.Join(dir, "tampered.bin")
				require.NoError(t, os.WriteFile(tamperedFile, []byte("iotex-pq-treasury-payload-v2"), 0o600))
				_, _, verErr = runCLI(t, opts, "verify", "--key", keyPath, "--sig-file", sigNoCtxPath, "--in", tamperedFile)
				require.Error(t, verErr)
				require.Contains(t, verErr.Error(), "verification failed")

				// Wrong scheme must be rejected (both against --sig-file and against raw --pubkey).
				_, _, verErr = runCLI(t, opts,
					"verify", "--pubkey", kf.PublicKey, "--sig-file", sigNoCtxPath, "--scheme", sc.wrongScheme, "--in", msgFile,
				)
				require.Error(t, verErr)
				require.Contains(t, verErr.Error(), "scheme mismatch")

				_, _, verErr = runCLI(t, opts,
					"verify", "--pubkey", kf.PublicKey, "--scheme", sc.wrongScheme, "--in", msgFile, "--sig", sigDoc.Signature,
				)
				require.Error(t, verErr)

				// Pinned --pubkey mismatching --sig-file public_key must be rejected.
				otherPub, decErr := hex.DecodeString(kf.PublicKey)
				require.NoError(t, decErr)
				otherPub[0] ^= 0x01
				_, _, verErr = runCLI(t, opts,
					"verify", "--sig-file", sigNoCtxPath, "--pubkey", hex.EncodeToString(otherPub), "--scheme", sc.name, "--in", msgFile,
				)
				require.Error(t, verErr)
				require.Contains(t, verErr.Error(), "does not match")
			})

			// 2) Sign and verify hex payload WITH FIPS 205 domain context (--deterministic).
			t.Run("with-context", func(t *testing.T) {
				t.Parallel()

				const domainCtx = "iotex:validator:v1"
				const hexPayload = "0xdeadbeef0102030405060708"
				sigCtxPath := filepath.Join(dir, "sig-ctx.json")

				_, _, signErr := runCLI(t, opts,
					"sign",
					"--key", keyPath,
					"--hex", hexPayload,
					"--ctx", domainCtx,
					"--deterministic",
					"--out", sigCtxPath,
					"--password-file", pwFile,
				)
				require.NoError(t, signErr)

				// Omitting --ctx must fail closed even when --sig-file embeds a context.
				_, _, verErr := runCLI(t, opts, "verify", "--key", keyPath, "--sig-file", sigCtxPath, "--hex", hexPayload)
				require.Error(t, verErr)
				require.Contains(t, verErr.Error(), "context mismatch")

				// Explicit matching --ctx verifies with --key or --pubkey + --scheme.
				_, _, verErr = runCLI(t, opts,
					"verify", "--key", keyPath, "--sig-file", sigCtxPath, "--hex", hexPayload, "--ctx", domainCtx,
				)
				require.NoError(t, verErr)

				_, _, verErr = runCLI(t, opts,
					"verify", "--pubkey", kf.PublicKey, "--scheme", sc.name, "--sig-file", sigCtxPath, "--hex", hexPayload, "--ctx", domainCtx,
				)
				require.NoError(t, verErr)

				// Tampered context must fail verification.
				_, _, verErr = runCLI(t, opts,
					"verify", "--key", keyPath, "--sig-file", sigCtxPath, "--hex", hexPayload, "--ctx", "iotex:validator:v2",
				)
				require.Error(t, verErr)
				require.Contains(t, verErr.Error(), "context mismatch")

				// --sig-file alone must not trust the embedded public_key.
				_, _, verErr = runCLI(t, opts, "verify", "--sig-file", sigCtxPath, "--hex", hexPayload)
				require.Error(t, verErr)
				require.Contains(t, verErr.Error(), "--key or --pubkey is required with --sig-file")

				// Raw verify with wrong context or empty context must fail verification.
				var sigCtxDoc SignatureFile
				sigCtxRaw, readErr := os.ReadFile(sigCtxPath)
				require.NoError(t, readErr)
				require.NoError(t, json.Unmarshal(sigCtxRaw, &sigCtxDoc))

				_, _, verErr = runCLI(t, opts,
					"verify", "--key", keyPath, "--hex", hexPayload, "--sig", sigCtxDoc.Signature, "--ctx", "wrong-ctx",
				)
				require.Error(t, verErr)

				_, _, verErr = runCLI(t, opts,
					"verify", "--key", keyPath, "--hex", hexPayload, "--sig", sigCtxDoc.Signature,
				)
				require.Error(t, verErr)
			})
		})
	}
}

// TestVerifySigFileRequiresPinnedKey is a regression test for verify
// trusting the public_key embedded in a signature file: anyone can sign a
// message with their own key and embed their own public key in sig.json, so
// the expected signer must always be pinned with --key or --pubkey.
func TestVerifySigFileRequiresPinnedKey(t *testing.T) {
	t.Parallel()

	for _, scheme := range []string{"SLH-DSA-SHA2-128s", "ML-DSA-65"} {
		scheme := scheme
		t.Run(scheme, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			pwFile := writePasswordFile(t, dir, "pinned-pass")
			opts := cmdOptions{scrypt: testScrypt}
			genKey := func(name string) (string, *KeyFile) {
				t.Helper()
				p := filepath.Join(dir, name+".pqkey.json")
				_, _, err := runCLI(t, opts, "generate", "--scheme", scheme, "--out", p, "--password-file", pwFile)
				require.NoError(t, err)
				kf, _, _, err := ReadKeyFile(p)
				require.NoError(t, err)
				return p, kf
			}
			signerKey, signerKF := genKey("signer")
			attackerKey, attackerKF := genKey("attacker")

			msgFile := filepath.Join(dir, "msg.bin")
			require.NoError(t, os.WriteFile(msgFile, []byte("iotex pinned-key regression"), 0o600))
			sign := func(keyPath, name string) (string, SignatureFile) {
				t.Helper()
				p := filepath.Join(dir, name+".sig.json")
				_, _, err := runCLI(t, opts,
					"sign", "--key", keyPath, "--in", msgFile, "--out", p, "--password-file", pwFile)
				require.NoError(t, err)
				doc, _ := readSignatureFile(t, p)
				return p, doc
			}
			signerSig, signerDoc := sign(signerKey, "signer")
			attackerSig, attackerDoc := sign(attackerKey, "attacker")
			require.Equal(t, attackerKF.PublicKey, attackerDoc.PublicKey)
			writeDoc := func(name string, doc SignatureFile) string {
				t.Helper()
				raw, err := json.Marshal(doc)
				require.NoError(t, err)
				p := filepath.Join(dir, name+".sig.json")
				require.NoError(t, os.WriteFile(p, raw, 0o600))
				return p
			}

			verifyArgs := func(pin []string, sigPath string) []string {
				args := append([]string{"verify"}, pin...)
				return append(args, "--sig-file", sigPath, "--in", msgFile)
			}
			requireValid := func(pin []string, sigPath string) {
				t.Helper()
				args := verifyArgs(pin, sigPath)
				out, _, err := runCLI(t, opts, args...)
				require.NoError(t, err, args)
				require.Contains(t, out, "Signature Valid", args)
				require.Contains(t, out, signerKF.PublicKey, args)
			}
			requireFails := func(want string, pin []string, sigPath string, extra ...string) {
				t.Helper()
				args := append(verifyArgs(pin, sigPath), extra...)
				out, _, err := runCLI(t, opts, args...)
				require.Error(t, err, args)
				require.Contains(t, err.Error(), want, args)
				require.NotContains(t, out, "Signature Valid", args)
			}
			pinSigner := [][]string{
				{"--key", signerKey},
				{"--pubkey", signerKF.PublicKey, "--scheme", scheme},
				{"--pubkey", "0x" + signerKF.PublicKey, "--scheme", scheme},
			}
			pinAttacker := [][]string{
				{"--key", attackerKey},
				{"--pubkey", attackerKF.PublicKey, "--scheme", scheme},
			}

			// --sig-file without a pinned key fails closed, even for a
			// self-consistent signature file and an explicit --scheme.
			const wantPinned = "--key or --pubkey is required with --sig-file"
			requireFails(wantPinned, nil, attackerSig)
			requireFails(wantPinned, nil, attackerSig, "--scheme", scheme)
			requireFails(wantPinned, nil, signerSig)
			requireFails(wantPinned, nil, signerSig, "--ctx", "")
			// The raw --sig path requires a pinned key too.
			_, _, err := runCLI(t, opts,
				"verify", "--scheme", scheme, "--sig", signerDoc.Signature, "--in", msgFile)
			require.ErrorContains(t, err, "one of --key or --pubkey is required")

			// Pinned to the genuine signer, the genuine signature verifies.
			for _, pin := range pinSigner {
				requireValid(pin, signerSig)
			}

			// The attacker's self-consistent signature file is rejected by the
			// embedded public_key cross-check when pinned to the signer, and the
			// genuine signature file is rejected when pinned to another key.
			const wantMismatch = "public key in --sig-file does not match provided --key/--pubkey"
			for _, pin := range pinSigner {
				requireFails(wantMismatch, pin, attackerSig)
			}
			for _, pin := range pinAttacker {
				requireFails(wantMismatch, pin, signerSig)
			}

			// A genuine signature file whose embedded public_key was tampered
			// with fails the cross-check.
			tamperedPub, err := hex.DecodeString(signerDoc.PublicKey)
			require.NoError(t, err)
			tamperedPub[len(tamperedPub)-1] ^= 0x01
			tampered := signerDoc
			tampered.PublicKey = hex.EncodeToString(tamperedPub)
			tamperedPath := writeDoc("tampered-pub", tampered)
			for _, pin := range pinSigner {
				requireFails(wantMismatch, pin, tamperedPath)
			}
			requireFails(wantPinned, nil, tamperedPath)

			// Relabeling or stripping the attacker's embedded public_key/fingerprint gets
			// past the metadata cross-checks, but the signature does not verify under
			// the pinned signer key.
			relabeled := attackerDoc
			relabeled.PublicKey = signerKF.PublicKey
			relabeled.FingerprintSHA256 = signerKF.FingerprintSHA256
			stripped := attackerDoc
			stripped.PublicKey = ""
			stripped.FingerprintSHA256 = ""
			for _, p := range []string{writeDoc("relabeled", relabeled), writeDoc("stripped", stripped)} {
				for _, pin := range pinSigner {
					requireFails("signature verification failed", pin, p)
				}
				requireFails(wantPinned, nil, p)
			}

			// A stripped genuine signature file still verifies against the pinned key.
			genuineStripped := signerDoc
			genuineStripped.PublicKey = ""
			genuineStrippedPath := writeDoc("genuine-stripped", genuineStripped)
			for _, pin := range pinSigner {
				requireValid(pin, genuineStrippedPath)
			}
			requireFails(wantPinned, nil, genuineStrippedPath)

			// Tampered fingerprint_sha256 or message_sha256 in --sig-file must fail closed.
			badFP := signerDoc
			badFP.FingerprintSHA256 = strings.Repeat("0", 64)
			requireFails("fingerprint_sha256", []string{"--key", signerKey}, writeDoc("bad-fp", badFP))

			badMsgHash := signerDoc
			badMsgHash.MessageSHA256 = strings.Repeat("0", 64)
			requireFails("message_sha256", []string{"--key", signerKey}, writeDoc("bad-msg-hash", badMsgHash))

			// Oversized --sig-file must be rejected by readBoundedFile.
			oversizedSig := filepath.Join(dir, "oversized.sig.json")
			require.NoError(t, os.WriteFile(oversizedSig, bytes.Repeat([]byte(" "), maxSigFileBytes+1), 0o600))
			requireFails("exceeds the", []string{"--key", signerKey}, oversizedSig)
		})
	}
}

func TestContextLengthLimitRejection(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	keyPath := filepath.Join(dir, "ctx.pqkey.json")
	pwFile := writePasswordFile(t, dir, "ctx-pass")
	opts := cmdOptions{scrypt: testScrypt}

	_, _, err := runCLI(t, opts, "generate", "--scheme", "sha2-128s", "--out", keyPath, "--password-file", pwFile)
	require.NoError(t, err)

	// 256-byte context must be rejected on sign.
	tooLongCtx := strings.Repeat("a", MaxContextLength+1)
	_, _, err = runCLI(t, opts,
		"sign", "--key", keyPath, "--hex", "0x0102", "--ctx", tooLongCtx, "--password-file", pwFile,
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds maximum 255 bytes")

	// 255-byte context must succeed on sign and verify.
	maxCtx := strings.Repeat("b", MaxContextLength)
	sigPath := filepath.Join(dir, "max-ctx.sig.json")
	_, _, err = runCLI(t, opts,
		"sign", "--key", keyPath, "--hex", "0x0102", "--ctx", maxCtx, "--out", sigPath, "--password-file", pwFile,
	)
	require.NoError(t, err)
	_, _, err = runCLI(t, opts, "verify", "--key", keyPath, "--sig-file", sigPath, "--hex", "0x0102", "--ctx", maxCtx)
	require.NoError(t, err)

	// 256-byte context must also be rejected on verify.
	var sigDoc SignatureFile
	raw, err := os.ReadFile(sigPath)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &sigDoc))
	_, _, err = runCLI(t, opts,
		"verify", "--key", keyPath, "--hex", "0x0102", "--sig", sigDoc.Signature, "--ctx", tooLongCtx,
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds maximum 255 bytes")
}

func TestInteractivePromptAndJSONFormatOutput(t *testing.T) {
	// Not parallel because this test temporarily sets global output.Format and output.NonInteractive.
	origFormat := output.Format
	origNonInteractive := output.NonInteractive
	t.Cleanup(func() {
		output.Format = origFormat
		output.NonInteractive = origNonInteractive
	})

	dir := t.TempDir()
	keyPath := filepath.Join(dir, "interactive.pqkey.json")

	// Non-interactive mode without --password-file must fail cleanly.
	output.NonInteractive = true
	_, _, err := runCLI(t, cmdOptions{scrypt: testScrypt}, "generate", "--scheme", "sha2-128s", "--out", keyPath)
	require.Error(t, err)
	require.Contains(t, err.Error(), "--password-file")

	// Interactive mode with mismatched confirmation must fail.
	output.NonInteractive = false
	mismatchCalls := 0
	mismatchOpts := cmdOptions{
		scrypt: testScrypt,
		promptFn: func() (string, error) {
			mismatchCalls++
			if mismatchCalls == 1 {
				return "pass-one", nil
			}
			return "pass-two", nil
		},
	}
	_, _, err = runCLI(t, mismatchOpts, "generate", "--scheme", "sha2-128s", "--out", keyPath)
	require.Error(t, err)
	require.Contains(t, err.Error(), "do not match")

	// Interactive mode with matching passwords + JSON output format succeeds.
	output.Format = "json"
	matchOpts := cmdOptions{
		scrypt: testScrypt,
		promptFn: func() (string, error) {
			return "interactive-pass", nil
		},
	}
	genOut, _, err := runCLI(t, matchOpts, "generate", "--scheme", "sha2-128s", "--out", keyPath)
	require.NoError(t, err)
	var genEnvelope map[string]any
	require.NoError(t, json.Unmarshal([]byte(genOut), &genEnvelope))
	require.Equal(t, "result", genEnvelope["messageType"])

	// Sign and verify failure in JSON output format must still return a non-nil error (non-zero exit).
	sigPath := filepath.Join(dir, "sig.json")
	_, _, err = runCLI(t, matchOpts, "sign", "--key", keyPath, "--hex", "0xabcd", "--out", sigPath)
	require.NoError(t, err)

	verifyFailOut, _, err := runCLI(t, matchOpts, "verify", "--key", keyPath, "--sig-file", sigPath, "--hex", "0xabce")
	require.Error(t, err)
	var errEnvelope map[string]any
	require.NoError(t, json.Unmarshal([]byte(verifyFailOut), &errEnvelope))
	require.Equal(t, "error", errEnvelope["messageType"])
}

type failingWriter struct {
	err error
}

func (w failingWriter) Write(_ []byte) (int, error) {
	return 0, w.err
}

func TestOutputPathCollisionRejection(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	keyPath := filepath.Join(dir, "key.pqkey.json")
	pwFile := writePasswordFile(t, dir, "collision-pass")
	msgFile := filepath.Join(dir, "msg.bin")
	require.NoError(t, os.WriteFile(msgFile, []byte("do-not-overwrite-me"), 0o600))
	opts := cmdOptions{scrypt: testScrypt}

	_, _, err := runCLI(t, opts, "generate", "--scheme", "sha2-128s", "--out", keyPath, "--password-file", pwFile)
	require.NoError(t, err)

	origKeyBytes, err := os.ReadFile(keyPath)
	require.NoError(t, err)
	origPwBytes, err := os.ReadFile(pwFile)
	require.NoError(t, err)
	origMsgBytes, err := os.ReadFile(msgFile)
	require.NoError(t, err)

	keyHardlink := filepath.Join(dir, "key-hardlink.json")
	require.NoError(t, os.Link(keyPath, keyHardlink))

	signCases := []struct {
		name      string
		outPath   string
		wantLabel string
	}{
		{name: "direct-key", outPath: keyPath, wantLabel: "--key"},
		{name: "hardlink-key", outPath: keyHardlink, wantLabel: "--key"},
		{name: "input-file", outPath: msgFile, wantLabel: "--in"},
		{name: "password-file", outPath: pwFile, wantLabel: "--password-file"},
	}

	if runtime.GOOS != "windows" {
		keySymlink := filepath.Join(dir, "key-symlink.json")
		require.NoError(t, os.Symlink(keyPath, keySymlink))
		signCases = append(signCases, struct {
			name      string
			outPath   string
			wantLabel string
		}{name: "symlink-key", outPath: keySymlink, wantLabel: "--key"})
	}

	for _, tc := range signCases {
		t.Run("sign/"+tc.name, func(t *testing.T) {
			_, _, signErr := runCLI(t, opts,
				"sign", "--key", keyPath, "--in", msgFile, "--out", tc.outPath, "--password-file", pwFile,
			)
			require.Error(t, signErr)
			require.Contains(t, signErr.Error(), "refusing to overwrite")
			require.Contains(t, signErr.Error(), tc.wantLabel)
		})
	}

	// Verify generate refuses to overwrite --password-file even with --force.
	for _, force := range []bool{false, true} {
		args := []string{"generate", "--scheme", "sha2-128s", "--out", pwFile, "--password-file", pwFile}
		if force {
			args = append(args, "--force")
		}
		_, _, genErr := runCLI(t, opts, args...)
		require.Error(t, genErr)
		require.Contains(t, genErr.Error(), "refusing to overwrite")
		require.Contains(t, genErr.Error(), "--password-file")
	}

	// Verify all original files remain byte-for-byte untouched.
	afterKeyBytes, err := os.ReadFile(keyPath)
	require.NoError(t, err)
	require.Equal(t, origKeyBytes, afterKeyBytes)

	afterPwBytes, err := os.ReadFile(pwFile)
	require.NoError(t, err)
	require.Equal(t, origPwBytes, afterPwBytes)

	afterMsgBytes, err := os.ReadFile(msgFile)
	require.NoError(t, err)
	require.Equal(t, origMsgBytes, afterMsgBytes)

	// Direct helper checks: stdout no-op, stdin sentinel skip, and non-existent target collision.
	require.NoError(t, ensureDistinctPaths("--out", "", []labeledPath{{label: "--key", path: keyPath}}))
	require.NoError(t, ensureDistinctPaths("--out", filepath.Join(dir, "new.json"), []labeledPath{{label: "--in", path: "-"}}))

	newTarget := filepath.Join(dir, "does-not-exist-yet.json")
	collErr := ensureDistinctPaths("--out", newTarget, []labeledPath{{label: "--pub-out", path: newTarget}})
	require.Error(t, collErr)
	require.Contains(t, collErr.Error(), "refusing to overwrite --pub-out")

	if runtime.GOOS != "windows" {
		dirLink := filepath.Join(t.TempDir(), "dir-link")
		require.NoError(t, os.Symlink(dir, dirLink))
		collErr = ensureDistinctPaths(
			"--out",
			filepath.Join(dirLink, "sub", "new.json"),
			[]labeledPath{{label: "--pub-out", path: filepath.Join(dir, "sub", "new.json")}},
		)
		require.Error(t, collErr)
		require.Contains(t, collErr.Error(), "refusing to overwrite --pub-out")
	}
}

func TestWriteFormattedOutputError(t *testing.T) {
	t.Parallel()

	writeErr := errors.New("broken pipe")
	err := writeFormattedOutput(failingWriter{err: writeErr}, output.StringMessage("payload"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "broken pipe")

	// Verify CLI command propagates stdout write errors.
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "out-err.pqkey.json")
	pwFile := writePasswordFile(t, dir, "out-err-pass")
	opts := cmdOptions{scrypt: testScrypt}

	_, _, err = runCLI(t, opts, "generate", "--scheme", "sha2-128s", "--out", keyPath, "--password-file", pwFile)
	require.NoError(t, err)

	cmd := newPQKeyCmdWithOptions(opts)
	cmd.SetOut(failingWriter{err: writeErr})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"inspect", keyPath})
	err = cmd.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "broken pipe")
}

func TestInvalidUTF8ContextRejection(t *testing.T) {
	t.Parallel()

	badCtx := string([]byte{0xff, 0xfe})
	_, err := validateContext(badCtx)
	require.Error(t, err)
	require.Contains(t, err.Error(), "valid UTF-8")

	dir := t.TempDir()
	keyPath := filepath.Join(dir, "utf8.pqkey.json")
	pwFile := writePasswordFile(t, dir, "utf8-pass")
	sigPath := filepath.Join(dir, "should-not-exist.sig.json")
	opts := cmdOptions{scrypt: testScrypt}

	_, _, err = runCLI(t, opts, "generate", "--scheme", "sha2-128s", "--out", keyPath, "--password-file", pwFile)
	require.NoError(t, err)

	_, _, err = runCLI(t, opts,
		"sign", "--key", keyPath, "--hex", "0x0102", "--ctx", badCtx, "--out", sigPath, "--password-file", pwFile,
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "valid UTF-8")
	_, statErr := os.Stat(sigPath)
	require.ErrorIs(t, statErr, os.ErrNotExist)
}

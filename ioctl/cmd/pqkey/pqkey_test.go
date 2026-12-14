// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqkey

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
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
	}

	for _, tc := range cases {
		spec, err := ParseScheme(tc.input)
		require.NoError(t, err, tc.input)
		require.Equal(t, tc.want, spec.Name)
		require.Greater(t, spec.PublicKeySize, 0)
		require.Greater(t, spec.PrivateKeySize, spec.PublicKeySize)
		require.Greater(t, spec.SignatureSize, 0)
	}

	for _, bad := range []string{"", "ed25519", "SLH-DSA-SHA2-128f", "sha2-192f", "ml-dsa-65"} {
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
	kf, spec, _, _, err := ReadKeyFile(keyPath)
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
	kf, spec, _, pubBytes, err := ReadKeyFile(keyPath)
	require.NoError(t, err)
	_, priv, _, err := DecryptPrivateKey(kf, "inspect-pass")
	require.NoError(t, err)
	privBytes, err := priv.MarshalBinary()
	require.NoError(t, err)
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

			kf, _, _, _, err := ReadKeyFile(keyPath)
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

				// Verify via --sig-file.
				verifyOut, _, verErr := runCLI(t, opts, "verify", "--sig-file", sigNoCtxPath, "--in", msgFile)
				require.NoError(t, verErr)
				require.Contains(t, verifyOut, "Signature Valid")
				require.Contains(t, verifyOut, sc.name)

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
				_, _, verErr = runCLI(t, opts, "verify", "--sig-file", sigNoCtxPath, "--in", tamperedFile)
				require.Error(t, verErr)
				require.Contains(t, verErr.Error(), "verification failed")

				// Wrong scheme must be rejected (both against --sig-file and against raw --pubkey).
				_, _, verErr = runCLI(t, opts,
					"verify", "--sig-file", sigNoCtxPath, "--scheme", sc.wrongScheme, "--in", msgFile,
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
					"verify", "--sig-file", sigNoCtxPath, "--pubkey", hex.EncodeToString(otherPub), "--in", msgFile,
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

				// Valid verification with matching context (implicit from sig-file and explicit via --ctx).
				_, _, verErr := runCLI(t, opts, "verify", "--sig-file", sigCtxPath, "--hex", hexPayload)
				require.NoError(t, verErr)

				_, _, verErr = runCLI(t, opts, "verify", "--sig-file", sigCtxPath, "--hex", hexPayload, "--ctx", domainCtx)
				require.NoError(t, verErr)

				// Tampered context must fail verification.
				_, _, verErr = runCLI(t, opts, "verify", "--sig-file", sigCtxPath, "--hex", hexPayload, "--ctx", "iotex:validator:v2")
				require.Error(t, verErr)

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
	_, _, err = runCLI(t, opts, "verify", "--sig-file", sigPath, "--hex", "0x0102", "--ctx", maxCtx)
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

	verifyFailOut, _, err := runCLI(t, matchOpts, "verify", "--sig-file", sigPath, "--hex", "0xabce")
	require.Error(t, err)
	var errEnvelope map[string]any
	require.NoError(t, json.Unmarshal([]byte(verifyFailOut), &errEnvelope))
	require.Equal(t, "error", errEnvelope["messageType"])
}

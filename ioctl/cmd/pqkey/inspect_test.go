// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqkey

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

// inspectVector is a known-answer vector. Keys are generated from the fixed
// seed bytes 0x01..0x60, so the public key is reproducible. The hashes were
// computed independently with golang.org/x/crypto/sha3 (legacy Keccak-256).
type inspectVector struct {
	scheme       string
	algID        uint16
	algIDHex     string
	pubPrefixHex string
	keccakPub    string
	keyHash      string
}

var inspectVectors = []inspectVector{
	{
		scheme: "ML-DSA-65", algID: pqcrypto.AlgMLDSA65, algIDHex: "0x0002",
		pubPrefixHex: "b0ead780af27b7f974532cd85bf3f86010b571826c9faba88183ae27b9746309",
		keccakPub:    "8c0f7ebe11409c42ffd5190e81ac9b0d1f684f6ce233bceeef8bdbccff0c5f59",
		keyHash:      "3334c82642a148d0d2cfba6cd99722a42286807e0884e748cd59b2d413dbfb69",
	},
	{
		scheme: "SLH-DSA-SHA2-192s", algID: pqcrypto.AlgSLHDSASHA2192s, algIDHex: "0x0012",
		pubPrefixHex: "3132333435363738393a3b3c3d3e3f404142434445464748c5cdbd21903e890787ce5698f66de9f2ca2d771e6106e99a",
		keccakPub:    "65fa2151ec0941c4f5f371c7396f193dc870fe79c4aa6450d2234c6bd682fd66",
		keyHash:      "f2b2e47fed9b16a127c824d51d1e4d27b36b811ebd4b6fd5aa0543d51c3e983f",
	},
	{
		scheme: "SLH-DSA-SHAKE-192s", algID: pqcrypto.AlgSLHDSASHAKE192s, algIDHex: "0x0022",
		pubPrefixHex: "3132333435363738393a3b3c3d3e3f40414243444546474808ed879a70142f8d377cd4e8008f50b75efecc7fa14b42d0",
		keccakPub:    "7f894df0743632277064b9e906a70796745cf9335c097cbec242b5d6a64e1fcf",
		keyHash:      "2522c986992341abde6a370008b1407a288d1ddae15b09b124352f260fc3c8e7",
	},
}

func (v inspectVector) pub(t *testing.T) []byte {
	t.Helper()
	seed := make([]byte, 96)
	for i := range seed {
		seed[i] = byte(i + 1)
	}
	pk, _, err := pqcrypto.GenerateKey(v.algID, bytes.NewReader(seed))
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(hex.EncodeToString(pk), v.pubPrefixHex))
	return pk
}

// prHelperKeyHash is the pqKeyHash test helper from iotex-core PRs #5129 and
// #5131 (IIP-64 keyHash), reproduced verbatim for cross-checking.
func prHelperKeyHash(algID uint16, pk []byte) string {
	pkHash := crypto.Keccak256Hash(pk)
	buf := make([]byte, 34)
	binary.BigEndian.PutUint16(buf[0:2], algID)
	copy(buf[2:34], pkHash.Bytes())
	return hex.EncodeToString(crypto.Keccak256Hash(buf).Bytes())
}

func writeTemp(t *testing.T, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(p, data, 0o600))
	return p
}

func TestInspectKnownVectors(t *testing.T) {
	t.Parallel()
	for _, v := range inspectVectors {
		t.Run(v.scheme, func(t *testing.T) {
			t.Parallel()
			pk := v.pub(t)
			require.Equal(t, v.keccakPub, PubKeyKeccak(pk))
			require.Equal(t, v.keyHash, KeyHash(v.algID, pk))
			require.Equal(t, prHelperKeyHash(v.algID, pk), KeyHash(v.algID, pk))

			path := writeTemp(t, "pub.hex", []byte("0x"+hex.EncodeToString(pk)+"\n"))
			out, _, err := runCLI(t, cmdOptions{scrypt: testScrypt},
				"inspect", "--pubkey-file", path, "--scheme", v.scheme)
			require.NoError(t, err)
			require.Contains(t, out, hex.EncodeToString(pk))
			require.Contains(t, out, v.keccakPub)
			require.Contains(t, out, v.keyHash)
			require.Contains(t, out, v.algIDHex)
			require.Contains(t, out, "IIP-66")
			require.Contains(t, out, "IIP-64")
			require.NotContains(t, out, "Encryption:")
		})
	}
}

// setJSONFormat switches the global output format for one test. Callers must
// not be parallel.
func setJSONFormat(t *testing.T) {
	t.Helper()
	orig := output.Format
	output.Format = "json"
	t.Cleanup(func() { output.Format = orig })
}

// inspectJSON runs inspect and returns the "info" object of the JSON result envelope.
func inspectJSON(t *testing.T, args ...string) map[string]any {
	t.Helper()
	out, _, err := runCLI(t, cmdOptions{scrypt: testScrypt}, append([]string{"inspect"}, args...)...)
	require.NoError(t, err)
	var env struct {
		MessageType string         `json:"messageType"`
		Message     map[string]any `json:"message"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &env))
	require.Equal(t, "result", env.MessageType)
	return env.Message
}

func TestInspectJSONStableFields(t *testing.T) {
	// Not parallel: sets the global output.Format.
	dir := t.TempDir()
	opts := cmdOptions{scrypt: testScrypt}
	keyPath := filepath.Join(dir, "k.json")
	pw := writePasswordFile(t, dir, "pw")
	_, _, err := runCLI(t, opts, "generate", "--out", keyPath, "--password-file", pw)
	require.NoError(t, err)

	setJSONFormat(t)
	res := inspectJSON(t, keyPath)
	var keys []string
	for k := range res {
		keys = append(keys, k)
	}
	require.ElementsMatch(t, []string{
		"path", "scheme", "alg_id", "family", "hash_family", "security_category",
		"public_key_bytes", "private_key_bytes", "signature_bytes", "public_key",
		"fingerprint_sha256", "fingerprint_sha512", "keccak256_pubkey", "key_hash", "kdf", "cipher",
	}, keys)
	pub, err := hex.DecodeString(res["public_key"].(string))
	require.NoError(t, err)
	require.Equal(t, PubKeyKeccak(pub), res["keccak256_pubkey"])
	require.Equal(t, KeyHash(pqcrypto.AlgSLHDSASHA2192s, pub), res["key_hash"])
	require.Equal(t, "0x0012", res["alg_id"])

	// A raw public key has no keystore fields.
	pubPath := writeTemp(t, "pub.hex", []byte(hex.EncodeToString(pub)))
	raw := inspectJSON(t, "--pubkey-file", pubPath, "--scheme", "0x0012")
	require.NotContains(t, raw, "kdf")
	require.NotContains(t, raw, "cipher")
	require.Equal(t, res["keccak256_pubkey"], raw["keccak256_pubkey"])
	require.Equal(t, res["key_hash"], raw["key_hash"])

	// Legacy parameter sets have no IIP-64 algorithm ID, hence no key_hash.
	legacy := filepath.Join(dir, "legacy.json")
	_, _, err = runCLI(t, opts, "generate", "--scheme", "sha2-128s", "--out", legacy, "--password-file", pw)
	require.NoError(t, err)
	res = inspectJSON(t, legacy)
	require.NotContains(t, res, "key_hash")
	require.Contains(t, res, "keccak256_pubkey")
}

func TestInspectKeyfileNeedsNoPassword(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	opts := cmdOptions{scrypt: testScrypt}
	keyPath := filepath.Join(dir, "k.json")
	pw := writePasswordFile(t, dir, "pw")
	_, _, err := runCLI(t, opts, "generate", "--out", keyPath, "--password-file", pw)
	require.NoError(t, err)

	opts.promptFn = func() (string, error) {
		t.Error("inspect must not prompt for a password")
		return "", nil
	}
	out, _, err := runCLI(t, opts, "inspect", keyPath)
	require.NoError(t, err)
	require.Contains(t, out, "keccak256(pubkey):")
	require.Contains(t, out, "IIP-64 keyHash:")
}

func TestInspectRejectsBadInputs(t *testing.T) {
	t.Parallel()
	opts := cmdOptions{scrypt: testScrypt}
	v := inspectVectors[1]
	pk := v.pub(t)
	goodHex := hex.EncodeToString(pk)

	dir := t.TempDir()
	keyPath := filepath.Join(dir, "k.json")
	pw := writePasswordFile(t, dir, "pw")
	_, _, err := runCLI(t, opts, "generate", "--out", keyPath, "--password-file", pw)
	require.NoError(t, err)
	goodKey, err := os.ReadFile(keyPath)
	require.NoError(t, err)

	secret := strings.Repeat("SECRETMARKER", 40)
	withScheme := func(name string) []byte {
		var m map[string]any
		require.NoError(t, json.Unmarshal(goodKey, &m))
		m["scheme"] = name
		b, mErr := json.Marshal(m)
		require.NoError(t, mErr)
		return b
	}

	cases := []struct {
		name    string
		args    []string
		content []byte // written to a temp file and appended as the path argument; nil means none
		want    string
	}{
		{"pubkey truncated", []string{"--pubkey-file", "@", "--scheme", v.scheme}, []byte(goodHex[:len(goodHex)-2]), "invalid public key length 47"},
		{"pubkey too long", []string{"--pubkey-file", "@", "--scheme", v.scheme}, []byte(goodHex + "00"), "invalid public key length 49"},
		{"pubkey oversize file", []string{"--pubkey-file", "@", "--scheme", v.scheme}, bytes.Repeat([]byte("ab"), maxPubKeyFileBytes), "exceeds the"},
		{"pubkey not hex", []string{"--pubkey-file", "@", "--scheme", v.scheme}, []byte(secret), "not valid hex"},
		{"pubkey empty", []string{"--pubkey-file", "@", "--scheme", v.scheme}, nil, "invalid public key length 0"},
		{"pubkey wrong scheme length", []string{"--pubkey-file", "@", "--scheme", "ML-DSA-65"}, []byte(goodHex), "invalid public key length 48 for ML-DSA-65"},
		{"unknown algID", []string{"--pubkey-file", "@", "--scheme", "0x0099"}, []byte(goodHex), "unsupported signature scheme"},
		{"algID 0", []string{"--pubkey-file", "@", "--scheme", "0x0000"}, []byte(goodHex), "unsupported signature scheme"},
		{"missing scheme", []string{"--pubkey-file", "@"}, []byte(goodHex), "requires --scheme"},
		{"verify-private with pubkey", []string{"--pubkey-file", "@", "--scheme", v.scheme, "--verify-private"}, []byte(goodHex), "requires a keyfile"},
		{"keyfile malformed json", []string{"@"}, []byte(`{"version":1,"scheme":` + secret), "failed to parse keyfile JSON"},
		{"keyfile json wrong types", []string{"@"}, []byte(`{"version":"x"}`), "failed to parse keyfile JSON"},
		{"keyfile empty", []string{"@"}, nil, "failed to parse keyfile JSON"},
		{"keyfile unknown scheme", []string{"@"}, withScheme(secret), "unsupported signature scheme"},
		{"keyfile oversize", []string{"@"}, bytes.Repeat([]byte(" "), maxKeyFileBytes+1), "exceeds the"},
		{"keyfile with --scheme", []string{"@", "--scheme", v.scheme}, goodKey, "apply only to --pubkey-file"},
		{"no input", nil, nil, "provide a keyfile argument"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args := append([]string{"inspect"}, tc.args...)
			for i, a := range args {
				if a == "@" {
					args[i] = writeTemp(t, "in", tc.content)
				}
			}
			out, _, err := runCLI(t, opts, args...)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.want)
			require.Less(t, len(err.Error()), 400, "error must not echo large input")
			require.NotContains(t, err.Error(), strings.Repeat("SECRETMARKER", 8))
			require.NotContains(t, out, "keccak256(pubkey):")
		})
	}

	t.Run("directory", func(t *testing.T) {
		t.Parallel()
		_, _, err := runCLI(t, opts, "inspect", t.TempDir())
		require.ErrorContains(t, err, "directory")
		_, _, err = runCLI(t, opts, "inspect", "--pubkey-file", t.TempDir(), "--scheme", v.scheme)
		require.ErrorContains(t, err, "directory")
	})
	t.Run("both inputs", func(t *testing.T) {
		t.Parallel()
		_, _, err := runCLI(t, opts, "inspect", keyPath, "--pubkey-file", keyPath, "--scheme", v.scheme)
		require.ErrorContains(t, err, "not both")
	})
}

func TestReadBoundedFileLimit(t *testing.T) {
	t.Parallel()
	p := writeTemp(t, "f", bytes.Repeat([]byte("a"), 10))
	data, err := readBoundedFile(p, 10)
	require.NoError(t, err)
	require.Len(t, data, 10)
	_, err = readBoundedFile(p, 9)
	require.ErrorContains(t, err, "exceeds the 9 byte limit")
}

func TestPubKeyHashHelpersAgreeWithManualEncoding(t *testing.T) {
	t.Parallel()
	pk := bytes.Repeat([]byte{0x5a}, 48)
	inner := crypto.Keccak256(pk)
	require.Equal(t, hex.EncodeToString(inner), PubKeyKeccak(pk))
	want := crypto.Keccak256(append([]byte{0x00, 0x12}, inner...))
	require.Equal(t, hex.EncodeToString(want), KeyHash(0x0012, pk))
}

func TestInspectDoesNotEchoKeystoreMetadata(t *testing.T) {
	// Not parallel: toggles the global output.Format.
	dir := t.TempDir()
	opts := cmdOptions{scrypt: testScrypt}
	keyPath := filepath.Join(dir, "k.json")
	pw := writePasswordFile(t, dir, "pw")
	_, _, err := runCLI(t, opts, "generate", "--out", keyPath, "--password-file", pw)
	require.NoError(t, err)
	raw, err := os.ReadFile(keyPath)
	require.NoError(t, err)

	const marker = "EVIL\nforged line"
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	crypto := m["crypto"].(map[string]any)
	crypto["kdf"] = marker
	crypto["cipher"] = marker
	crypto["extra"] = marker
	crypto["kdfparams"].(map[string]any)["salt"] = marker
	m["extra"] = marker
	mutated, err := json.Marshal(m)
	require.NoError(t, err)
	badPath := writeTemp(t, "evil.json", mutated)

	check := func(out string) {
		require.NotContains(t, out, "EVIL")
		require.NotContains(t, out, "forged line")
		require.Contains(t, out, "unrecognized")
	}
	text, _, err := runCLI(t, opts, "inspect", badPath)
	require.NoError(t, err)
	check(text)

	setJSONFormat(t)
	js, _, err := runCLI(t, opts, "inspect", badPath)
	require.NoError(t, err)
	check(js)

	// A well-formed keyfile still reports the unchanged values.
	res := inspectJSON(t, keyPath)
	require.Equal(t, "scrypt (N=16, r=8, p=1)", res["kdf"])
	require.Equal(t, "aes-256-gcm", res["cipher"])
}

func TestInspectErrorsDoNotEchoInput(t *testing.T) {
	t.Parallel()
	opts := cmdOptions{scrypt: testScrypt}
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "k.json")
	pw := writePasswordFile(t, dir, "pw")
	_, _, err := runCLI(t, opts, "generate", "--out", keyPath, "--password-file", pw)
	require.NoError(t, err)
	good, err := os.ReadFile(keyPath)
	require.NoError(t, err)

	long := strings.Repeat("9", 300)
	var m map[string]any
	require.NoError(t, json.Unmarshal(good, &m))
	m["scheme"] = "  sha2-192s  " // recognised after trimming, but not canonical
	nonCanon, err := json.Marshal(m)
	require.NoError(t, err)

	cases := map[string][]byte{
		"long number":   []byte(`{"version":` + long + `.5e` + long + `}`),
		"string as int": []byte(`{"version":"` + strings.Repeat("Z", 300) + `"}`),
		"non-canonical": nonCanon,
	}
	for name, content := range cases {
		_, _, err := runCLI(t, opts, "inspect", writeTemp(t, "in.json", content))
		require.Error(t, err, name)
		require.Less(t, len(err.Error()), 200, name)
		require.NotContains(t, err.Error(), "99999", name)
		require.NotContains(t, err.Error(), "ZZZZ", name)
	}

	_, _, err = runCLI(t, opts, "inspect", "--pubkey-file", "x", "--scheme", strings.Repeat("A", 300), "--alg", "0x0012")
	require.Error(t, err)
	require.Less(t, len(err.Error()), 300)
}

func TestInspectPathControlCharsEscaped(t *testing.T) {
	t.Parallel()
	require.Equal(t, "/tmp/ok.json", printablePath("/tmp/ok.json"))
	got := printablePath("a\n  Public Key: forged\x1b[2J")
	require.NotContains(t, got, "\n")
	require.NotContains(t, got, "\x1b")
}

func TestPasswordFileLimits(t *testing.T) {
	t.Parallel()
	opts := cmdOptions{scrypt: testScrypt}
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "k.json")
	pw := writePasswordFile(t, dir, "pw")
	_, _, err := runCLI(t, opts, "generate", "--out", keyPath, "--password-file", pw)
	require.NoError(t, err)

	big := writeTemp(t, "big.txt", bytes.Repeat([]byte("a"), maxPasswordFileBytes+1))
	_, _, err = runCLI(t, opts, "inspect", keyPath, "--verify-private", "--password-file", big)
	require.ErrorContains(t, err, "exceeds the")

	_, _, err = runCLI(t, opts, "inspect", keyPath, "--verify-private", "--password-file", t.TempDir())
	require.ErrorContains(t, err, "directory")

	ok, _, err := runCLI(t, opts, "inspect", keyPath, "--verify-private", "--password-file", pw)
	require.NoError(t, err)
	require.Contains(t, ok, "verified=true")
}

func TestInspectPubKeyTitle(t *testing.T) {
	t.Parallel()
	v := inspectVectors[1]
	path := writeTemp(t, "pub.hex", []byte(hex.EncodeToString(v.pub(t))))
	out, _, err := runCLI(t, cmdOptions{scrypt: testScrypt}, "inspect", "--pubkey-file", path, "--scheme", v.scheme)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(out, "FIPS 205 SLH-DSA Public Key\n"), out)
}

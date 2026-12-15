// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package util

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gofrs/flock"

	"github.com/stretchr/testify/require"
)

const testMnemonic = "lake stove quarter shove dry matrix hire split wide attract argue core"

func TestMnemonicV2(t *testing.T) {
	r := require.New(t)
	// Exercise the production entry point and verify its persisted KDF defaults.
	data, err := EncryptMnemonic(testMnemonic, "password")
	r.NoError(err)
	var envelope mnemonicEnvelope
	r.NoError(json.Unmarshal(data, &envelope))
	r.Equal(2, envelope.Version)
	r.Equal("scrypt", envelope.KDF)
	r.Equal(262144, envelope.N)
	r.Equal(8, envelope.R)
	r.Equal(1, envelope.P)
	r.Equal("aes-256-gcm", envelope.Cipher)
	r.Len(envelope.Salt, 64)
	r.Len(envelope.Nonce, 24)
	mnemonic, legacy, err := DecryptMnemonic(data, "password")
	r.NoError(err)
	r.False(legacy)
	r.Equal(testMnemonic, mnemonic)
}

func TestMnemonicV2Authentication(t *testing.T) {
	r := require.New(t)
	data, err := encryptMnemonic(testMnemonic, "password", 16, 8, 1)
	r.NoError(err)
	other, err := encryptMnemonic(testMnemonic, "password", 16, 8, 1)
	r.NoError(err)
	var envelope, second mnemonicEnvelope
	r.NoError(json.Unmarshal(data, &envelope))
	r.NoError(json.Unmarshal(other, &second))
	r.NotEqual(envelope.Salt, second.Salt)
	r.NotEqual(envelope.Nonce, second.Nonce)
	r.NotEqual(envelope.Ciphertext, second.Ciphertext)

	mnemonic, legacy, err := DecryptMnemonic(data, "password")
	r.NoError(err)
	r.Equal(testMnemonic, mnemonic)
	r.False(legacy)
	mnemonic, legacy, err = DecryptMnemonic(data, "wrong password")
	r.ErrorContains(err, "authentication failed")
	r.Empty(mnemonic)
	r.False(legacy)

	ciphertext, err := hex.DecodeString(envelope.Ciphertext)
	r.NoError(err)
	ciphertext[0] ^= 1
	envelope.Ciphertext = hex.EncodeToString(ciphertext)
	tampered, err := json.Marshal(envelope)
	r.NoError(err)
	mnemonic, legacy, err = DecryptMnemonic(tampered, "password")
	r.ErrorContains(err, "authentication failed")
	r.Empty(mnemonic)
	r.False(legacy)
}

func TestMnemonicV2InvalidEnvelope(t *testing.T) {
	data, err := encryptMnemonic(testMnemonic, "password", 16, 8, 1)
	require.NoError(t, err)
	for name, change := range map[string]func(*mnemonicEnvelope){
		"version":            func(e *mnemonicEnvelope) { e.Version = 3 },
		"kdf":                func(e *mnemonicEnvelope) { e.KDF = "sha256" },
		"cipher":             func(e *mnemonicEnvelope) { e.Cipher = "aes-256-cfb" },
		"negative N":         func(e *mnemonicEnvelope) { e.N = -1 },
		"zero N":             func(e *mnemonicEnvelope) { e.N = 0 },
		"N not power of two": func(e *mnemonicEnvelope) { e.N = 17 },
		"large N":            func(e *mnemonicEnvelope) { e.N = 1 << 30 },
		"zero r":             func(e *mnemonicEnvelope) { e.R = 0 },
		"negative r":         func(e *mnemonicEnvelope) { e.R = -1 },
		"large r":            func(e *mnemonicEnvelope) { e.R = 1 << 30 },
		"zero p":             func(e *mnemonicEnvelope) { e.P = 0 },
		"negative p":         func(e *mnemonicEnvelope) { e.P = -1 },
		"large p":            func(e *mnemonicEnvelope) { e.P = 1 << 30 },
		"memory limit":       func(e *mnemonicEnvelope) { e.N, e.R = 1<<20, 32 },
		"work limit":         func(e *mnemonicEnvelope) { e.N, e.R, e.P = 1<<18, 8, 16 },
		"salt hex":           func(e *mnemonicEnvelope) { e.Salt = "zz" },
		"salt size":          func(e *mnemonicEnvelope) { e.Salt = "00" },
		"nonce hex":          func(e *mnemonicEnvelope) { e.Nonce = "zz" },
		"nonce size":         func(e *mnemonicEnvelope) { e.Nonce = "00" },
		"ciphertext hex":     func(e *mnemonicEnvelope) { e.Ciphertext = "zz" },
		"ciphertext size":    func(e *mnemonicEnvelope) { e.Ciphertext = "00" },
	} {
		t.Run(name, func(t *testing.T) {
			var envelope mnemonicEnvelope
			require.NoError(t, json.Unmarshal(data, &envelope))
			change(&envelope)
			invalid, err := json.Marshal(envelope)
			require.NoError(t, err)
			mnemonic, legacy, err := DecryptMnemonic(invalid, "password")
			require.Error(t, err)
			require.Empty(t, mnemonic)
			require.False(t, legacy)
		})
	}
}

func TestMnemonicLegacy(t *testing.T) {
	r := require.New(t)
	// A wallet produced by the original v1 implementation, independent of the new writer.
	data, err := hex.DecodeString("4da6571c2897e88568cbcce59dcf9574355d718da25f2ea6f2e6847b9254fc18eacd852d282f1be7b51024fb05e70ee41bc08c0a8a07c549b0c29f185de0fb35462f98b429ebc4b79bfbcab41b795fe1e59262ae0695a4107dcc57a8bad24eb2323b2c976a9fb3dafc8788a9fccbf5b8c36e3388e458")
	r.NoError(err)
	original := append([]byte(nil), data...)
	mnemonic, legacy, err := DecryptMnemonic(data, "123")
	r.NoError(err)
	r.Equal(testMnemonic, mnemonic)
	r.True(legacy)
	r.Equal(original, data)
	mnemonic, legacy, err = DecryptMnemonic(data, "wrong password")
	r.Error(err)
	r.Empty(mnemonic)
	r.False(legacy)
	r.Equal(original, data)
	data[len(data)-1] ^= 1
	_, _, err = DecryptMnemonic(data, "123")
	r.Error(err)
	for _, invalid := range [][]byte{nil, {1, 2}, make([]byte, 16), make([]byte, 48)} {
		_, _, err := DecryptMnemonic(invalid, "123")
		r.Error(err)
	}
}

func TestMnemonicMigrationReadOnlyDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hdwallet")
	plaintext := append([]byte(testMnemonic), HashSHA256([]byte(testMnemonic))...)
	original, err := Encrypt(plaintext, HashSHA256([]byte("password")))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, original, 0600))
	require.NoError(t, os.Chmod(dir, 0500))
	t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0700)) })
	// Root and some filesystems ignore permission bits; do not report a false pass.
	probe, err := os.CreateTemp(dir, "probe-*")
	if err == nil {
		require.NoError(t, probe.Close())
		require.NoError(t, os.Remove(probe.Name()))
		t.Skip("filesystem permits writes to a read-only directory")
	}
	warning, err := os.CreateTemp(t.TempDir(), "stderr")
	require.NoError(t, err)
	defer warning.Close()
	previous := os.Stderr
	os.Stderr = warning
	defer func() { os.Stderr = previous }()
	mnemonic, err := DecryptMnemonicAndMigrate(original, "password", path)
	require.NoError(t, err)
	require.Equal(t, testMnemonic, mnemonic)
	persisted, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, persisted)
	mnemonic, legacy, err := DecryptMnemonic(persisted, "password")
	require.NoError(t, err)
	require.True(t, legacy)
	require.Equal(t, testMnemonic, mnemonic)
	message, err := os.ReadFile(warning.Name())
	require.NoError(t, err)
	require.Contains(t, string(message), "Warning: failed to migrate HDWallet")
	require.Contains(t, string(message), "original legacy wallet is unchanged")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

func TestMnemonicAtomicWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hdwallet")
	require.NoError(t, writeMnemonicAtomic(path, []byte("wallet")))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	// A directory at the destination forces failure after the temp file is written.
	target := filepath.Join(dir, "directory")
	require.NoError(t, os.Mkdir(target, 0700))
	require.Error(t, writeMnemonicAtomic(target, []byte("replacement")))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 2, "failed rename must clean up the temporary file")
	persisted, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "wallet", string(persisted))
}

func TestMnemonicMigrationWrongPassword(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hdwallet")
	plaintext := append([]byte(testMnemonic), HashSHA256([]byte(testMnemonic))...)
	original, err := Encrypt(plaintext, HashSHA256([]byte("password")))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, original, 0600))
	_, err = DecryptMnemonicAndMigrate(original, "wrong password", path)
	require.Error(t, err)
	persisted, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, persisted)
}

func TestMnemonicMigrationDestinationChanged(t *testing.T) {
	for _, deleted := range []bool{true, false} {
		name := "replaced"
		if deleted {
			name = "deleted"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "hdwallet")
			plaintext := append([]byte(testMnemonic), HashSHA256([]byte(testMnemonic))...)
			original, err := Encrypt(plaintext, HashSHA256([]byte("password")))
			require.NoError(t, err)
			require.NoError(t, WriteHdwallet(path, original))
			// Retain the bytes read by the caller before another process mutates
			// the destination. Migration must authenticate these stale bytes but
			// must not restore them over the new on-disk state.
			read, err := os.ReadFile(path)
			require.NoError(t, err)
			replacement := []byte("replacement wallet")
			if deleted {
				require.NoError(t, RemoveHdwallet(path))
			} else {
				require.NoError(t, WriteHdwallet(path, replacement))
			}
			mnemonic, err := DecryptMnemonicAndMigrate(read, "password", path)
			require.NoError(t, err)
			require.Equal(t, testMnemonic, mnemonic)
			current, err := os.ReadFile(path)
			if deleted {
				require.ErrorIs(t, err, os.ErrNotExist)
			} else {
				require.NoError(t, err)
				require.Equal(t, replacement, current)
			}
			temps, err := filepath.Glob(filepath.Join(dir, ".hdwallet-*"))
			require.NoError(t, err)
			require.Empty(t, temps, "aborted migration must leave no temporary files")
		})
	}
}

func TestMnemonicMutationsWaitForLock(t *testing.T) {
	for _, operation := range []string{"migrate", "write", "delete"} {
		t.Run(operation, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hdwallet")
			original := []byte("legacy wallet")
			require.NoError(t, os.WriteFile(path, original, 0600))
			lock := flock.New(path + ".lock")
			require.NoError(t, lock.Lock())
			t.Cleanup(func() { require.NoError(t, lock.Close()) })
			started, done := make(chan struct{}), make(chan error, 1)
			go func() {
				close(started)
				switch operation {
				case "migrate":
					done <- migrateMnemonic(path, original, []byte("v2 wallet"))
				case "write":
					done <- WriteHdwallet(path, []byte("new wallet"))
				case "delete":
					done <- RemoveHdwallet(path)
				}
			}()
			<-started
			select {
			case err := <-done:
				t.Fatalf("%s completed while another caller held the lock: %v", operation, err)
			case <-time.After(100 * time.Millisecond):
			}
			// Change the destination while holding the lock. Migration must read
			// this replacement after acquiring the lock, not before it.
			require.NoError(t, os.WriteFile(path, []byte("replacement"), 0600))
			require.NoError(t, lock.Close())
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("wallet mutation did not finish after unlocking")
			}
			current, err := os.ReadFile(path)
			switch operation {
			case "migrate":
				require.NoError(t, err)
				require.Equal(t, "replacement", string(current))
			case "write":
				require.NoError(t, err)
				require.Equal(t, "new wallet", string(current))
			case "delete":
				require.ErrorIs(t, err, os.ErrNotExist)
			}
		})
	}
}

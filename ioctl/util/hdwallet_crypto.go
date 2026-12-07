// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package util

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/gofrs/flock"
	"golang.org/x/crypto/scrypt"
)

const (
	scryptN = 262144
	scryptR = 8
	scryptP = 1
)

type mnemonicEnvelope struct {
	Version    int    `json:"version"`
	KDF        string `json:"kdf"`
	N          int    `json:"n"`
	R          int    `json:"r"`
	P          int    `json:"p"`
	Salt       string `json:"salt"`
	Cipher     string `json:"cipher"`
	Nonce      string `json:"nonce"`
	Ciphertext string `json:"ciphertext"`
}

// EncryptMnemonic encrypts a mnemonic with scrypt and AES-256-GCM in a v2 JSON envelope.
func EncryptMnemonic(mnemonic, password string) ([]byte, error) {
	return encryptMnemonic(mnemonic, password, scryptN, scryptR, scryptP)
}

// DecryptMnemonicAndMigrate unlocks a wallet and upgrades authenticated legacy data
// on disk. Migration is best effort: a write failure must not prevent wallet use.
func DecryptMnemonicAndMigrate(data []byte, password, path string) (string, error) {
	mnemonic, isLegacy, err := DecryptMnemonic(data, password)
	if err != nil {
		return "", err
	}
	if isLegacy {
		out, err := EncryptMnemonic(mnemonic, password)
		if err == nil {
			err = migrateMnemonic(path, data, out)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to migrate HDWallet %q to v2; the original legacy wallet is unchanged: %v\n", path, err)
		}
	}
	return mnemonic, nil
}

// withHdwalletLock serializes wallet mutations across processes. Keep the sibling
// lock file after unlocking: unlinking it could let callers lock different inodes.
func withHdwalletLock(path string, mutate func() error) error {
	lock := flock.New(path + ".lock")
	if err := lock.Lock(); err != nil {
		return err
	}
	defer lock.Close()
	return mutate()
}

// WriteHdwallet writes encrypted wallet data while excluding migration and deletion.
func WriteHdwallet(path string, data []byte) error {
	return withHdwalletLock(path, func() error {
		return writeMnemonicAtomic(path, data)
	})
}

// RemoveHdwallet deletes a wallet while excluding migration and writes.
func RemoveHdwallet(path string) error {
	return withHdwalletLock(path, func() error {
		return os.Remove(path)
	})
}

// migrateMnemonic replaces only the exact legacy bytes that were authenticated.
// A deleted or replaced wallet is a clean no-op, with no temporary file created.
func migrateMnemonic(path string, original, data []byte) error {
	return withHdwalletLock(path, func() error {
		current, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !bytes.Equal(current, original) {
			return nil
		}
		return writeMnemonicAtomic(path, data)
	})
}

// syncDir flushes directory entry changes, such as a rename, to disk.
var syncDir = func(dir string) error {
	if runtime.GOOS == "windows" {
		// Windows cannot open a directory for Sync; NTFS journals the rename.
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// writeMnemonicAtomic never opens the original wallet for writing. A temporary
// file in the same directory ensures rename is atomic and stays on one filesystem.
// The file is synced before the rename and the directory after it, so a crash
// leaves either the old wallet or the complete new one.
func writeMnemonicAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".hdwallet-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	if err := syncDir(filepath.Dir(path)); err != nil {
		// The wallet is in place; only whether the rename survives a crash is
		// in doubt. Failing here would make callers report a saved wallet as
		// unsaved (hdwallet create would withhold the new mnemonic), so warn.
		fmt.Fprintf(os.Stderr, "Warning: HDWallet %q was saved, but its directory could not be flushed to disk: %v\n", path, err)
	}
	return nil
}

// encryptMnemonic accepts explicit KDF parameters so tests can use a smaller work factor.
func encryptMnemonic(mnemonic, password string, n, r, p int) ([]byte, error) {
	if err := validateMnemonicScrypt(n, r, p); err != nil {
		return nil, err
	}
	salt, nonce := make([]byte, 32), make([]byte, 12)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	gcm, err := mnemonicGCM(password, salt, n, r, p)
	if err != nil {
		return nil, err
	}
	return json.Marshal(mnemonicEnvelope{
		Version: 2, KDF: "scrypt", N: n, R: r, P: p,
		Salt: hex.EncodeToString(salt), Cipher: "aes-256-gcm", Nonce: hex.EncodeToString(nonce),
		Ciphertext: hex.EncodeToString(gcm.Seal(nil, nonce, []byte(mnemonic), nil)),
	})
}

// DecryptMnemonic reads v2 JSON envelopes and legacy v1 binary wallet files.
// isLegacy is true only after successfully verifying a v1 wallet's checksum.
func DecryptMnemonic(data []byte, password string) (mnemonic string, isLegacy bool, err error) {
	var envelope mnemonicEnvelope
	if err := json.Unmarshal(data, &envelope); err == nil {
		if envelope.Version != 2 || envelope.KDF != "scrypt" || envelope.Cipher != "aes-256-gcm" {
			return "", false, fmt.Errorf("unsupported mnemonic encryption format")
		}
		if err := validateMnemonicScrypt(envelope.N, envelope.R, envelope.P); err != nil {
			return "", false, err
		}
		salt, err := hex.DecodeString(envelope.Salt)
		if err != nil || len(salt) != 32 {
			return "", false, fmt.Errorf("invalid mnemonic salt")
		}
		nonce, err := hex.DecodeString(envelope.Nonce)
		if err != nil || len(nonce) != 12 {
			return "", false, fmt.Errorf("invalid mnemonic nonce")
		}
		ciphertext, err := hex.DecodeString(envelope.Ciphertext)
		if err != nil || len(ciphertext) < 16 {
			return "", false, fmt.Errorf("invalid mnemonic ciphertext")
		}
		gcm, err := mnemonicGCM(password, salt, envelope.N, envelope.R, envelope.P)
		if err != nil {
			return "", false, err
		}
		plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
		if err != nil {
			return "", false, err
		}
		return string(plaintext), false, nil
	}

	// Decrypt modifies its input; copy so reading a wallet never alters the caller's data.
	plaintext, err := Decrypt(append([]byte(nil), data...), HashSHA256([]byte(password)))
	if err != nil {
		return "", false, err
	}
	if len(plaintext) <= sha256.Size {
		return "", false, fmt.Errorf("incorrect mnemonic data")
	}
	message, checksum := plaintext[:len(plaintext)-sha256.Size], plaintext[len(plaintext)-sha256.Size:]
	if subtle.ConstantTimeCompare(checksum, HashSHA256(message)) != 1 {
		return "", false, fmt.Errorf("password error")
	}
	return string(message), true, nil
}

func validateMnemonicScrypt(n, r, p int) error {
	// Bound memory to 256 MiB (128*N*r) and work to four times the default.
	// Check individual bounds first so the products cannot overflow, even on 32-bit hosts.
	if n < 2 || n > 1<<20 || n&(n-1) != 0 || r < 1 || r > 32 || p < 1 || p > 16 {
		return fmt.Errorf("invalid mnemonic scrypt parameters")
	}
	if n*r > 1<<21 || n*r*p > 1<<23 {
		return fmt.Errorf("mnemonic scrypt parameters exceed resource limits")
	}
	return nil
}

func mnemonicGCM(password string, salt []byte, n, r, p int) (cipher.AEAD, error) {
	key, err := scrypt.Key([]byte(password), salt, n, r, p, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

const maxOTSRecordBytes = 1024

var (
	otsDirMu       sync.RWMutex
	otsDirOverride string
)

// SetOTSStateDir overrides the directory used to persist durable one-time signature
// burn records (primarily for tests or custom wallet layouts).
func SetOTSStateDir(dir string) {
	otsDirMu.Lock()
	otsDirOverride = strings.TrimSpace(dir)
	otsDirMu.Unlock()
}

// GetOTSStateDir returns the active directory used to store durable one-time signature
// burn records.
func GetOTSStateDir() string {
	otsDirMu.RLock()
	override := otsDirOverride
	otsDirMu.RUnlock()
	if override != "" {
		return override
	}
	if env := strings.TrimSpace(os.Getenv("IOTEX_BUNKERNET_OTS_DIR")); env != "" {
		return env
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config", "ioctl", "default", "bunkernet-ots")
	}
	if cfg, err := os.UserConfigDir(); err == nil && cfg != "" {
		return filepath.Join(cfg, "ioctl", "bunkernet-ots")
	}
	return ""
}

func isOneTimeCipher(normCipher string) bool {
	return normCipher == CipherABC || normCipher == CipherLamportOTS256
}

// reserveOTSUse atomically records single-use signing of digest by pubKey under a
// one-time cipher, failing closed if the key has already signed a different digest
// while allowing idempotent retries of the exact same digest.
func reserveOTSUse(stateDir, normCipher string, pubKey []byte, digest [32]byte) error {
	if !isOneTimeCipher(normCipher) {
		return nil
	}
	if len(pubKey) == 0 {
		return fmt.Errorf("%s requires a non-empty public key for OTS use tracking", normCipher)
	}
	if strings.TrimSpace(stateDir) == "" {
		stateDir = GetOTSStateDir()
	}
	if strings.TrimSpace(stateDir) == "" {
		return fmt.Errorf("refusing %s signing: no OTS state directory available", normCipher)
	}

	cleanDir := filepath.Clean(stateDir)
	if err := ensureSecureStateDir(cleanDir); err != nil {
		return err
	}

	pkHash := sha256.Sum256(pubKey)
	pkHashHex := hex.EncodeToString(pkHash[:])
	digestHex := "0x" + hex.EncodeToString(digest[:])
	recPath := filepath.Join(cleanDir, fmt.Sprintf("ots-%s-%s.burned", normCipher, pkHashHex))

	payload := fmt.Sprintf("v1\ncipher=%s\npubkey_sha256=%s\ndigest=%s\n", normCipher, pkHashHex, digestHex)
	tmpFile, err := os.CreateTemp(cleanDir, ".tmp-ots-*")
	if err != nil {
		return fmt.Errorf("create OTS burn staging file in %s: %w", cleanDir, err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := func() {
		_ = os.Remove(tmpPath)
	}
	if _, err := tmpFile.WriteString(payload); err != nil {
		_ = tmpFile.Close()
		cleanupTmp()
		return fmt.Errorf("write OTS burn staging file: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		cleanupTmp()
		return fmt.Errorf("sync OTS burn staging file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		cleanupTmp()
		return fmt.Errorf("close OTS burn staging file: %w", err)
	}

	linkErr := os.Link(tmpPath, recPath)
	cleanupTmp()
	if linkErr == nil {
		if err := syncDirDurable(cleanDir); err != nil {
			return fmt.Errorf("persist OTS burn record %s: %w", recPath, err)
		}
		return nil
	}
	if !errors.Is(linkErr, os.ErrExist) {
		return fmt.Errorf("commit OTS burn record %s: %w", recPath, linkErr)
	}

	storedCipher, storedDigest, err := readOTSRecordNoFollow(recPath)
	if err != nil {
		return fmt.Errorf("refusing %s signing: %w", normCipher, err)
	}
	if storedCipher != normCipher {
		return fmt.Errorf("OTS burn record %s cipher mismatch: got %q, want %q", recPath, storedCipher, normCipher)
	}
	if strings.EqualFold(storedDigest, digestHex) {
		// Ensure the existing directory link is synced to stable storage even if a
		// concurrent first signer has not yet finished its final directory fsync.
		if err := syncDirDurable(cleanDir); err != nil {
			return fmt.Errorf("persist OTS burn record %s: %w", recPath, err)
		}
		return nil
	}
	return fmt.Errorf(
		"%s is a one-time signature scheme and key %s has already signed digest %s; "+
			"refusing to sign distinct digest %s — rotate to a fresh OTS key or use a many-time scheme such as ml_dsa_44 or slh_dsa_192s",
		normCipher, pkHashHex[:16], storedDigest, digestHex,
	)
}

func ensureSecureStateDir(cleanDir string) error {
	if err := mkdirAllDurable(cleanDir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(cleanDir)
	if err != nil {
		return fmt.Errorf("stat OTS state directory %s: %w", cleanDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing symlink OTS state directory %s", cleanDir)
	}
	if !info.IsDir() {
		return fmt.Errorf("OTS state path %s is not a directory", cleanDir)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("insecure permissions %04o on OTS state directory %s (require 0700)", info.Mode().Perm(), cleanDir)
	}
	return syncDirAncestryDurable(cleanDir)
}

func mkdirAllDurable(cleanDir string, perm os.FileMode) error {
	if info, err := os.Lstat(cleanDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink OTS state directory %s", cleanDir)
		}
		if !info.IsDir() {
			return fmt.Errorf("OTS state path %s is not a directory", cleanDir)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat OTS state directory %s: %w", cleanDir, err)
	}

	parent := filepath.Dir(cleanDir)
	if parent != cleanDir {
		if err := mkdirAllDurable(parent, perm); err != nil {
			return err
		}
	}
	err := os.Mkdir(cleanDir, perm)
	if err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create OTS state directory %s: %w", cleanDir, err)
	}
	if parent != cleanDir {
		if syncErr := syncDirDurable(parent); syncErr != nil {
			return syncErr
		}
	}
	return syncDirDurable(cleanDir)
}

func readOTSRecordNoFollow(recPath string) (cipherName, digestHex string, err error) {
	f, err := openRegularFileNoFollow(recPath)
	if err != nil {
		return "", "", err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return "", "", fmt.Errorf("fstat OTS burn record %s: %w", recPath, err)
	}
	if !info.Mode().IsRegular() {
		return "", "", fmt.Errorf("OTS burn record %s must be a regular file", recPath)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return "", "", fmt.Errorf("insecure permissions %04o on OTS burn record %s (require 0600)", info.Mode().Perm(), recPath)
	}
	if info.Size() > maxOTSRecordBytes {
		return "", "", fmt.Errorf("OTS burn record %s exceeds %d bytes", recPath, maxOTSRecordBytes)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxOTSRecordBytes+1))
	if err != nil {
		return "", "", fmt.Errorf("read OTS burn record %s: %w", recPath, err)
	}
	if len(raw) > maxOTSRecordBytes {
		return "", "", fmt.Errorf("OTS burn record %s exceeds %d bytes", recPath, maxOTSRecordBytes)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "cipher="); ok {
			cipherName = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "digest="); ok {
			digestHex = strings.TrimSpace(v)
		}
	}
	if cipherName == "" || len(digestHex) != 66 || !strings.HasPrefix(digestHex, "0x") {
		return "", "", fmt.Errorf("corrupted OTS burn record %s", recPath)
	}
	if _, err := hex.DecodeString(digestHex[2:]); err != nil {
		return "", "", fmt.Errorf("corrupted OTS burn digest in %s: %w", recPath, err)
	}
	return cipherName, digestHex, nil
}

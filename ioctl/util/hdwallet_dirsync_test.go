// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package util

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// stubSyncDir replaces the directory flush for one test and records the
// directories it was asked to flush, with the wallet contents at that time.
func stubSyncDir(t *testing.T, path string, err error) *[]string {
	calls := []string{}
	previous := syncDir
	syncDir = func(dir string) error {
		data, _ := os.ReadFile(path)
		calls = append(calls, dir+"="+string(data))
		return err
	}
	t.Cleanup(func() { syncDir = previous })
	return &calls
}

// captureStderr redirects os.Stderr for one test and returns what was written.
func captureStderr(t *testing.T) func() string {
	f, err := os.CreateTemp(t.TempDir(), "stderr")
	require.NoError(t, err)
	previous := os.Stderr
	os.Stderr = f
	t.Cleanup(func() { os.Stderr = previous; _ = f.Close() })
	return func() string {
		data, err := os.ReadFile(f.Name())
		require.NoError(t, err)
		return string(data)
	}
}

// The rename is flushed: the directory is synced once the new file is in place.
func TestWriteHdwalletSyncsDirectoryAfterRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hdwallet")
	require.NoError(t, os.WriteFile(path, []byte("old"), 0600))
	calls := stubSyncDir(t, path, nil)
	require.NoError(t, WriteHdwallet(path, []byte("new")))
	require.Equal(t, []string{dir + "=new"}, *calls)
}

// A failed flush after the rename leaves a saved wallet: the write succeeds
// with a warning, so callers such as hdwallet create still go on.
func TestWriteHdwalletUnflushedDirectoryWarns(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hdwallet")
	stubSyncDir(t, path, errors.New("I/O error"))
	stderr := captureStderr(t)
	require.NoError(t, WriteHdwallet(path, []byte("new")))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "new", string(data))
	require.Contains(t, stderr(), "was saved, but its directory could not be flushed")
}

// A directory the user may write but not list: the flush cannot open it.
func TestWriteHdwalletWriteOnlyDirectory(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permission checks")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "hdwallet")
	require.NoError(t, os.Chmod(dir, 0300))
	t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0700)) })
	if d, err := os.Open(dir); err == nil {
		_ = d.Close()
		t.Skip("filesystem lets the directory be opened without read permission")
	}
	stderr := captureStderr(t)
	require.NoError(t, WriteHdwallet(path, []byte("new")))
	require.NoError(t, os.Chmod(dir, 0700))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "new", string(data))
	require.Contains(t, stderr(), "could not be flushed")
}

// A migration that is written but not flushed is still a migration.
func TestMnemonicMigrationUnflushedDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hdwallet")
	plaintext := append([]byte(testMnemonic), HashSHA256([]byte(testMnemonic))...)
	original, err := Encrypt(plaintext, HashSHA256([]byte("password")))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, original, 0600))
	stubSyncDir(t, path, errors.New("I/O error"))
	stderr := captureStderr(t)
	mnemonic, err := DecryptMnemonicAndMigrate(original, "password", path)
	require.NoError(t, err)
	require.Equal(t, testMnemonic, mnemonic)
	persisted, err := os.ReadFile(path)
	require.NoError(t, err)
	_, legacy, err := DecryptMnemonic(persisted, "password")
	require.NoError(t, err)
	require.False(t, legacy, "the wallet was migrated")
	require.Contains(t, stderr(), "was saved, but its directory could not be flushed")
	require.NotContains(t, stderr(), "unchanged")
}

// The real flush works on a directory.
func TestSyncDir(t *testing.T) {
	require.NoError(t, syncDir(t.TempDir()))
}

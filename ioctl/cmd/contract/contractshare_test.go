// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package contract

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckOriginNoPanicOnMissingHeader(t *testing.T) {
	r := require.New(t)
	origIDE := _iotexIDE
	_iotexIDE = "https://ide.iotex.io"
	t.Cleanup(func() { _iotexIDE = origIDE })

	// Missing Origin header must return false without panicking.
	reqNoOrigin := httptest.NewRequest(http.MethodGet, "/", nil)
	r.NotPanics(func() {
		r.False(_upgrade.CheckOrigin(reqNoOrigin))
	})

	reqWrongOrigin := httptest.NewRequest(http.MethodGet, "/", nil)
	reqWrongOrigin.Header.Set("Origin", "https://evil.example.com")
	r.False(_upgrade.CheckOrigin(reqWrongOrigin))

	reqValidOrigin := httptest.NewRequest(http.MethodGet, "/", nil)
	reqValidOrigin.Header.Set("Origin", "https://ide.iotex.io")
	r.True(_upgrade.CheckOrigin(reqValidOrigin))
}

func TestSafeJoinPathSymlinkEscape(t *testing.T) {
	r := require.New(t)

	root := t.TempDir()
	sharedDir := filepath.Join(root, "shared")
	outsideDir := filepath.Join(root, "outside")
	r.NoError(os.MkdirAll(sharedDir, 0750))
	r.NoError(os.MkdirAll(outsideDir, 0750))

	insideFile := filepath.Join(sharedDir, "ok.sol")
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	r.NoError(os.WriteFile(insideFile, []byte("pragma solidity ^0.8.0;"), 0600))
	r.NoError(os.WriteFile(outsideFile, []byte("secret"), 0600))

	// Create symlinks inside sharedDir pointing outside.
	fileLink := filepath.Join(sharedDir, "escape-file")
	dirLink := filepath.Join(sharedDir, "escape-dir")
	r.NoError(os.Symlink(outsideFile, fileLink))
	r.NoError(os.Symlink(outsideDir, dirLink))

	// Normal existing file and new nested file inside sharedDir succeed.
	got, err := safeJoinPath(sharedDir, "ok.sol")
	r.NoError(err)
	resolvedInside, err := filepath.EvalSymlinks(insideFile)
	r.NoError(err)
	r.Equal(resolvedInside, got)

	gotNew, err := safeJoinPath(sharedDir, "sub/new.sol")
	r.NoError(err)
	resolvedShared, err := filepath.EvalSymlinks(sharedDir)
	r.NoError(err)
	r.Equal(filepath.Join(resolvedShared, "sub", "new.sol"), gotNew)

	// Symlink to outside file must be rejected.
	_, err = safeJoinPath(sharedDir, "escape-file")
	r.Error(err)
	r.Contains(err.Error(), "escapes shared directory")

	// Symlink to outside directory (both existing file and new file creation) must be rejected.
	_, err = safeJoinPath(sharedDir, "escape-dir/secret.txt")
	r.Error(err)
	r.Contains(err.Error(), "escapes shared directory")

	_, err = safeJoinPath(sharedDir, "escape-dir/new-pwn.txt")
	r.Error(err)
	r.Contains(err.Error(), "escapes shared directory")

	// Dangling symlink pointing to a non-existent file outside sharedDir must be rejected.
	danglingOutsideFile := filepath.Join(outsideDir, "future-secret.txt")
	danglingFileLink := filepath.Join(sharedDir, "dangling-file")
	r.NoError(os.Symlink(danglingOutsideFile, danglingFileLink))
	_, err = safeJoinPath(sharedDir, "dangling-file")
	r.Error(err)
	r.Contains(err.Error(), "escapes shared directory")

	// Relative dangling symlink pointing to a non-existent directory outside sharedDir must be rejected.
	danglingDirLink := filepath.Join(sharedDir, "dangling-dir")
	r.NoError(os.Symlink(filepath.Join("..", "outside", "future-dir"), danglingDirLink))
	_, err = safeJoinPath(sharedDir, "dangling-dir/sub/pwn.txt")
	r.Error(err)
	r.Contains(err.Error(), "escapes shared directory")

	// Dangling symlink pointing inside sharedDir is allowed.
	danglingInsideLink := filepath.Join(sharedDir, "dangling-inside")
	r.NoError(os.Symlink("sub/allowed.sol", danglingInsideLink))
	gotDanglingInside, err := safeJoinPath(sharedDir, "dangling-inside")
	r.NoError(err)
	r.Equal(filepath.Join(resolvedShared, "sub", "allowed.sol"), gotDanglingInside)

	// Symlink loops (both direct and dangling) must fail cleanly without hanging.
	loopA := filepath.Join(sharedDir, "loop-a")
	loopB := filepath.Join(sharedDir, "loop-b")
	r.NoError(os.Symlink("loop-b", loopA))
	r.NoError(os.Symlink("loop-a", loopB))
	_, err = safeJoinPath(sharedDir, "loop-a")
	r.Error(err)

	danglingLoop := filepath.Join(sharedDir, "dangling-loop")
	r.NoError(os.Symlink(filepath.Join("missing", "..", "dangling-loop"), danglingLoop))
	_, err = safeJoinPath(sharedDir, "dangling-loop")
	r.Error(err)

	// Long chain of dangling symlinks exceeding _maxSymlinkHops must hit hop limit.
	for i := 0; i <= _maxSymlinkHops+1; i++ {
		linkName := filepath.Join(sharedDir, "hop-"+string(rune('a'+i/26))+string(rune('a'+i%26)))
		nextName := "hop-" + string(rune('a'+(i+1)/26)) + string(rune('a'+(i+1)%26))
		r.NoError(os.Symlink(nextName, linkName))
	}
	_, err = safeJoinPath(sharedDir, "hop-aa")
	r.Error(err)
	r.Contains(err.Error(), "too many levels of symbolic links")
}

func TestRename(t *testing.T) {
	r := require.New(t)
	dir := t.TempDir()

	// Existing file rename succeeds and sends true.
	src := filepath.Join(dir, "old.sol")
	dst := filepath.Join(dir, "new.sol")
	r.NoError(os.WriteFile(src, []byte("contract A {}"), 0600))
	c := make(chan bool, 1)
	rename(src, dst, c)
	r.True(<-c)
	r.False(isExist(src))
	r.True(isExist(dst))

	// Non-existent source sends false.
	c = make(chan bool, 1)
	rename(filepath.Join(dir, "does-not-exist.sol"), filepath.Join(dir, "target.sol"), c)
	r.False(<-c)

	// Rename failure (non-existent destination directory) sends false.
	c = make(chan bool, 1)
	rename(dst, filepath.Join(dir, "missing-dir", "moved.sol"), c)
	r.False(<-c)
	r.True(isExist(dst))
}

func TestRenameSymlinkMovesLinkNotTarget(t *testing.T) {
	r := require.New(t)
	root := t.TempDir()
	sharedDir := filepath.Join(root, "shared")
	outsideDir := filepath.Join(root, "outside")
	r.NoError(os.MkdirAll(sharedDir, 0750))
	r.NoError(os.MkdirAll(outsideDir, 0750))

	realFile := filepath.Join(sharedDir, "real.sol")
	r.NoError(os.WriteFile(realFile, []byte("contract Real {}"), 0600))
	aliasLink := filepath.Join(sharedDir, "alias.sol")
	r.NoError(os.Symlink("real.sol", aliasLink))

	oldPath, err := safeJoinParentPath(sharedDir, "alias.sol")
	r.NoError(err)
	newPath, err := safeJoinRenameDestPath(sharedDir, "alias2.sol")
	r.NoError(err)

	c := make(chan bool, 1)
	rename(oldPath, newPath, c)
	r.True(<-c)

	// real.sol must still exist at its original path.
	data, err := os.ReadFile(realFile)
	r.NoError(err)
	r.Equal("contract Real {}", string(data))

	// alias2.sol must be the symlink pointing to real.sol, and alias.sol is gone.
	_, err = os.Lstat(aliasLink)
	r.True(os.IsNotExist(err))
	fi, err := os.Lstat(filepath.Join(sharedDir, "alias2.sol"))
	r.NoError(err)
	r.NotZero(fi.Mode() & os.ModeSymlink)
	target, err := os.Readlink(filepath.Join(sharedDir, "alias2.sol"))
	r.NoError(err)
	r.Equal("real.sol", target)

	// Parent symlink escaping sharedDir must still be rejected.
	r.NoError(os.Symlink(outsideDir, filepath.Join(sharedDir, "escape-dir")))
	_, err = safeJoinParentPath(sharedDir, "escape-dir/a.sol")
	r.Error(err)
	r.Contains(err.Error(), "escapes shared directory")

	// Destination symlink pointing outside sharedDir must be rejected.
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	r.NoError(os.WriteFile(outsideFile, []byte("secret"), 0600))
	r.NoError(os.Symlink(outsideFile, filepath.Join(sharedDir, "escape-dest")))
	_, err = safeJoinRenameDestPath(sharedDir, "escape-dest")
	r.Error(err)
	r.Contains(err.Error(), "escapes shared directory")

	// Root itself (".") must be rejected for rename.
	_, err = safeJoinParentPath(sharedDir, ".")
	r.Error(err)
}

func TestExtractPayloadHelpers(t *testing.T) {
	r := require.New(t)

	_, ok := extractPayloadMap(nil)
	r.False(ok)
	_, ok = extractPayloadMap([]interface{}{})
	r.False(ok)
	_, ok = extractPayloadMap([]interface{}{"not-a-map"})
	r.False(ok)

	m, ok := extractPayloadMap([]interface{}{map[string]interface{}{"path": "a.sol", "num": 42}})
	r.True(ok)

	p, ok := extractStringField(m, "path")
	r.True(ok)
	r.Equal("a.sol", p)

	_, ok = extractStringField(m, "num")
	r.False(ok)

	_, ok = extractStringField(m, "missing")
	r.False(ok)
}

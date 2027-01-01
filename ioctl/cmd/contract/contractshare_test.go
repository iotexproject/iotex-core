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

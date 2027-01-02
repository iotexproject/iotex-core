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
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"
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

func TestRenameRejectsSymlinkSource(t *testing.T) {
	r := require.New(t)
	root := t.TempDir()
	sharedDir := filepath.Join(root, "shared")
	outsideDir := filepath.Join(root, "outside")
	r.NoError(os.MkdirAll(filepath.Join(sharedDir, "a", "b"), 0750))
	r.NoError(os.MkdirAll(outsideDir, 0750))

	realFile := filepath.Join(sharedDir, "real.sol")
	r.NoError(os.WriteFile(realFile, []byte("contract Real {}"), 0600))
	aliasLink := filepath.Join(sharedDir, "alias.sol")
	r.NoError(os.Symlink("real.sol", aliasLink))

	// Renaming any symlink source (including relocating a nested relative symlink) must fail.
	nestedLink := filepath.Join(sharedDir, "a", "b", "rel.sol")
	r.NoError(os.Symlink(filepath.Join("..", "..", "real.sol"), nestedLink))

	for _, tc := range []struct {
		src, dst string
	}{
		{"alias.sol", "alias2.sol"},
		{"a/b/rel.sol", "escaped.sol"},
	} {
		oldPath, err := safeJoinParentPath(sharedDir, tc.src)
		r.NoError(err)
		newPath, err := safeJoinRenameDestPath(sharedDir, tc.dst)
		r.NoError(err)

		c := make(chan bool, 1)
		rename(oldPath, newPath, c)
		r.False(<-c)
		_, err = os.Lstat(newPath)
		r.True(os.IsNotExist(err))
	}

	// Parent symlink escaping sharedDir must still be rejected.
	r.NoError(os.Symlink(outsideDir, filepath.Join(sharedDir, "escape-dir")))
	_, err := safeJoinParentPath(sharedDir, "escape-dir/a.sol")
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

func TestSafeJoinRejectsDotComponents(t *testing.T) {
	r := require.New(t)
	sharedDir := t.TempDir()
	r.NoError(os.MkdirAll(filepath.Join(sharedDir, ".git"), 0750))
	r.NoError(os.WriteFile(filepath.Join(sharedDir, ".git", "config"), []byte("[core]"), 0600))
	r.NoError(os.WriteFile(filepath.Join(sharedDir, ".env"), []byte("SECRET=1"), 0600))
	r.NoError(os.Symlink(".git/config", filepath.Join(sharedDir, "link-to-git")))

	for _, p := range []string{".git/config", ".env", "sub/.env", "sub/.ssh/id_rsa", ".hidden"} {
		_, err := safeJoinPath(sharedDir, p)
		r.Error(err, p)
		_, err = safeJoinParentPath(sharedDir, p)
		r.Error(err, p)
		_, err = safeJoinRenameDestPath(sharedDir, p)
		r.Error(err, p)
	}

	// Symlink resolving to a dot-prefixed path must also be rejected.
	_, err := safeJoinPath(sharedDir, "link-to-git")
	r.Error(err)
	_, err = safeJoinRenameDestPath(sharedDir, "link-to-git")
	r.Error(err)
}

func TestShareHandlerAuthAndSecurity(t *testing.T) {
	r := require.New(t)
	origIDE := _iotexIDE
	_iotexIDE = "https://ide.iotex.io"
	t.Cleanup(func() { _iotexIDE = origIDE })

	sharedDir := t.TempDir()
	r.NoError(os.WriteFile(filepath.Join(sharedDir, "ok.sol"), []byte("contract Ok {}"), 0600))
	r.NoError(os.WriteFile(filepath.Join(sharedDir, ".env"), []byte("SECRET=1"), 0600))
	r.NoError(os.Symlink("ok.sol", filepath.Join(sharedDir, "sym.sol")))

	token, err := generateSessionToken()
	r.NoError(err)
	r.Len(token, _sessionTokenBytes*2)

	srv := httptest.NewServer(newShareHandler(sharedDir, token, []string{"ok.sol"}, false))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	hdr := http.Header{"Origin": {"https://ide.iotex.io"}}

	// Missing and wrong tokens are rejected with 401 before WebSocket upgrade.
	for _, u := range []string{wsURL, wsURL + "?token=wrong"} {
		_, resp, err := websocket.DefaultDialer.Dial(u, hdr)
		r.Error(err)
		r.NotNil(resp)
		r.Equal(http.StatusUnauthorized, resp.StatusCode)
	}

	// Valid token via Authorization: Bearer header connects cleanly.
	bearerHdr := http.Header{
		"Origin":        {"https://ide.iotex.io"},
		"Authorization": {"Bearer " + token},
	}
	bearerConn, _, err := websocket.DefaultDialer.Dial(wsURL, bearerHdr)
	r.NoError(err)
	r.NoError(bearerConn.Close())

	// Valid token via header connects cleanly and enforces sandbox checks.
	authHdr := http.Header{
		"Origin":        {"https://ide.iotex.io"},
		"X-IoTeX-Token": {token},
	}
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, authHdr)
	r.NoError(err)
	defer conn.Close()

	sendReq := func(req requestMessage) responseMessage {
		r.NoError(conn.WriteJSON(req))
		var resp responseMessage
		r.NoError(conn.ReadJSON(&resp))
		return resp
	}

	resp := sendReq(requestMessage{ID: "1", Key: "get", Payload: []interface{}{map[string]interface{}{"path": ".env"}}})
	r.NotEmpty(resp.Error)

	resp = sendReq(requestMessage{ID: "2", Key: "rename", Payload: []interface{}{map[string]interface{}{"oldPath": "sym.sol", "newPath": "moved.sol"}}})
	r.NotEmpty(resp.Error)
	r.Equal(false, resp.Payload)

	resp = sendReq(requestMessage{ID: "3", Key: "get", Payload: []interface{}{map[string]interface{}{"path": "ok.sol"}}})
	r.Empty(resp.Error)

	// Concurrent connections operating on files stay race-free under -race.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c, _, err := websocket.DefaultDialer.Dial(wsURL+"?token="+token, hdr)
			if err != nil {
				return
			}
			defer c.Close()
			_ = c.WriteJSON(requestMessage{ID: "c", Key: "set", Payload: []interface{}{map[string]interface{}{
				"path":    "concurrent.sol",
				"content": "contract C {}",
			}}})
			var out responseMessage
			_ = c.ReadJSON(&out)
		}(i)
	}
	wg.Wait()
}

func TestShareHandlerAllowUnauthenticatedFlag(t *testing.T) {
	r := require.New(t)
	origIDE := _iotexIDE
	_iotexIDE = "https://ide.iotex.io"
	t.Cleanup(func() { _iotexIDE = origIDE })

	// Default flag value must require authentication.
	flagVal, err := _contractShareCmd.Flags().GetBool("allow-unauthenticated")
	r.NoError(err)
	r.False(flagVal)

	sharedDir := t.TempDir()
	r.NoError(os.WriteFile(filepath.Join(sharedDir, "ok.sol"), []byte("contract Ok {}"), 0600))
	r.NoError(os.WriteFile(filepath.Join(sharedDir, ".env"), []byte("SECRET=1"), 0600))

	// With allowUnauthenticated=false and empty token, connections are still rejected (fail-closed).
	closedSrv := httptest.NewServer(newShareHandler(sharedDir, "", []string{"ok.sol"}, false))
	defer closedSrv.Close()
	hdr := http.Header{"Origin": {"https://ide.iotex.io"}}
	_, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(closedSrv.URL, "http"), hdr)
	r.Error(err)
	r.NotNil(resp)
	r.Equal(http.StatusUnauthorized, resp.StatusCode)

	// With allowUnauthenticated=true, unauthenticated clients with matching Origin connect,
	// while Origin and sandbox restrictions remain enforced.
	openSrv := httptest.NewServer(newShareHandler(sharedDir, "", []string{"ok.sol"}, true))
	defer openSrv.Close()
	openWS := "ws" + strings.TrimPrefix(openSrv.URL, "http")

	_, badOriginResp, err := websocket.DefaultDialer.Dial(openWS, http.Header{"Origin": {"https://evil.example.com"}})
	r.Error(err)
	r.NotNil(badOriginResp)
	r.Equal(http.StatusForbidden, badOriginResp.StatusCode)

	conn, _, err := websocket.DefaultDialer.Dial(openWS, hdr)
	r.NoError(err)
	defer conn.Close()

	r.NoError(conn.WriteJSON(requestMessage{ID: "1", Key: "get", Payload: []interface{}{map[string]interface{}{"path": "ok.sol"}}}))
	var okResp responseMessage
	r.NoError(conn.ReadJSON(&okResp))
	r.Empty(okResp.Error)

	r.NoError(conn.WriteJSON(requestMessage{ID: "2", Key: "get", Payload: []interface{}{map[string]interface{}{"path": ".env"}}}))
	var deniedResp responseMessage
	r.NoError(conn.ReadJSON(&deniedResp))
	r.NotEmpty(deniedResp.Error)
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

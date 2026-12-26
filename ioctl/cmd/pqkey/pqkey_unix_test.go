// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

//go:build !windows

package pqkey

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func feedOnceFIFO(t *testing.T, fifoPath string, data []byte) <-chan error {
	t.Helper()
	require.NoError(t, syscall.Mkfifo(fifoPath, 0o600))
	errCh := make(chan error, 1)
	go func() {
		f, err := os.OpenFile(fifoPath, os.O_WRONLY, 0)
		if err != nil {
			errCh <- err
			return
		}
		_, writeErr := f.Write(data)
		closeErr := f.Close()
		if writeErr != nil {
			errCh <- writeErr
			return
		}
		errCh <- closeErr
	}()
	return errCh
}

func TestSinglePassKeyReadFromFIFO(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	keyPath := filepath.Join(dir, "fifo-src.pqkey.json")
	pwFile := writePasswordFile(t, dir, "fifo-pass")
	sigPath := filepath.Join(dir, "fifo.sig.json")
	opts := cmdOptions{scrypt: testScrypt}

	_, _, err := runCLI(t, opts, "generate", "--scheme", "sha2-128s", "--out", keyPath, "--password-file", pwFile)
	require.NoError(t, err)

	const hexPayload = "0x01020304"
	_, _, err = runCLI(t, opts,
		"sign", "--key", keyPath, "--hex", hexPayload, "--out", sigPath, "--password-file", pwFile,
	)
	require.NoError(t, err)

	keyRaw, err := os.ReadFile(keyPath)
	require.NoError(t, err)
	sigRaw, err := os.ReadFile(sigPath)
	require.NoError(t, err)
	var sigDoc SignatureFile
	require.NoError(t, json.Unmarshal(sigRaw, &sigDoc))

	verifyFIFO := filepath.Join(dir, "verify-key.fifo")
	verifyErrCh := feedOnceFIFO(t, verifyFIFO, keyRaw)
	verifyOut, _, err := runCLI(t, opts, "verify", "--key", verifyFIFO, "--hex", hexPayload, "--sig", sigDoc.Signature)
	require.NoError(t, err)
	require.NoError(t, <-verifyErrCh)
	require.Contains(t, verifyOut, "Signature Valid")

	inspectFIFO := filepath.Join(dir, "inspect-key.fifo")
	inspectErrCh := feedOnceFIFO(t, inspectFIFO, keyRaw)
	inspectOut, _, err := runCLI(t, opts, "inspect", inspectFIFO)
	require.NoError(t, err)
	require.NoError(t, <-inspectErrCh)
	require.Contains(t, inspectOut, "SLH-DSA-SHA2-128s")
}

func TestInspectFIFOAndDeviceInputs(t *testing.T) {
	t.Parallel()
	opts := cmdOptions{scrypt: testScrypt}

	// A named pipe is accepted (single-pass input), and a device is rejected
	// before any read, with a clear error.
	v := inspectVectors[1]
	pubHex := hex.EncodeToString(v.pub(t))
	fifo := filepath.Join(t.TempDir(), "pub.fifo")
	errCh := feedOnceFIFO(t, fifo, []byte(pubHex))
	out, _, err := runCLI(t, opts, "inspect", "--pubkey-file", fifo, "--scheme", v.scheme)
	require.NoError(t, err)
	require.NoError(t, <-errCh)
	require.Contains(t, out, v.keyHash)

	_, _, err = runCLI(t, opts, "inspect", "/dev/null")
	require.ErrorContains(t, err, "not a regular file")
	_, _, err = runCLI(t, opts, "inspect", "--pubkey-file", "/dev/zero", "--scheme", v.scheme)
	require.ErrorContains(t, err, "not a regular file")
}

func TestInspectOversizedFIFO(t *testing.T) {
	t.Parallel()
	opts := cmdOptions{scrypt: testScrypt}
	v := inspectVectors[1]
	fifo := filepath.Join(t.TempDir(), "big.fifo")
	// The writer may be cut off once the reader stops at the limit.
	_ = feedOnceFIFO(t, fifo, bytes.Repeat([]byte("ab"), maxPubKeyFileBytes))
	_, _, err := runCLI(t, opts, "inspect", "--pubkey-file", fifo, "--scheme", v.scheme)
	require.ErrorContains(t, err, "exceeds the")

	keyFIFO := filepath.Join(t.TempDir(), "bigkey.fifo")
	_ = feedOnceFIFO(t, keyFIFO, bytes.Repeat([]byte(" "), maxKeyFileBytes+1))
	_, _, err = runCLI(t, opts, "inspect", keyFIFO)
	require.ErrorContains(t, err, "exceeds the")
}

func TestPasswordFileDeviceRejected(t *testing.T) {
	t.Parallel()
	opts := cmdOptions{scrypt: testScrypt}
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "k.json")
	_, _, err := runCLI(t, opts, "generate", "--out", keyPath, "--password-file", writePasswordFile(t, dir, "pw"))
	require.NoError(t, err)
	_, _, err = runCLI(t, opts, "inspect", keyPath, "--verify-private", "--password-file", "/dev/zero")
	require.ErrorContains(t, err, "not a regular file")
}

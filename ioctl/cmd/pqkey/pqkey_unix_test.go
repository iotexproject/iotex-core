// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

//go:build !windows

package pqkey

import (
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

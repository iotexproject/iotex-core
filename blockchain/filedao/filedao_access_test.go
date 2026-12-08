// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package filedao

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFileExists(t *testing.T) {
	r := require.New(t)
	dir := t.TempDir()

	r.ErrorIs(fileExists(filepath.Join(dir, "missing")), ErrFileNotExist)
	r.ErrorIs(fileExists(dir), ErrFileNotExist)

	empty := filepath.Join(dir, "empty")
	r.NoError(os.WriteFile(empty, nil, 0o600))
	r.ErrorIs(fileExists(empty), ErrFileNotExist)

	rw := filepath.Join(dir, "rw")
	r.NoError(os.WriteFile(rw, []byte("x"), 0o600))
	r.NoError(fileExists(rw))

	ro := filepath.Join(dir, "ro")
	r.NoError(os.WriteFile(ro, []byte("x"), 0o600))
	r.NoError(os.Chmod(ro, 0o400))
	t.Cleanup(func() { _ = os.Chmod(ro, 0o600) })
	if os.Geteuid() == 0 {
		t.Skip("root can write a read-only file")
	}
	r.ErrorIs(fileExists(ro), ErrFileCantAccess)
}

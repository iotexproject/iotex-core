// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWriteConfigFilePermissions(t *testing.T) {
	r := require.New(t)
	dir := t.TempDir()

	t.Run("creates new file with 0600 permissions", func(t *testing.T) {
		out := filepath.Join(dir, "new-config.yaml")
		content := []byte("chain:\n  producerPrivKey: \"deadbeef\"\n")
		r.NoError(writeConfigFile(out, content))

		info, err := os.Stat(out)
		r.NoError(err)
		r.Equal(os.FileMode(0600), info.Mode().Perm())

		got, err := os.ReadFile(out)
		r.NoError(err)
		r.Equal(content, got)
	})

	t.Run("overwrites existing 0644 file with atomic 0600 replacement", func(t *testing.T) {
		out := filepath.Join(dir, "existing-config.yaml")
		r.NoError(os.WriteFile(out, []byte("old"), 0644))
		r.NoError(os.Chmod(out, 0644))

		info, err := os.Stat(out)
		r.NoError(err)
		r.Equal(os.FileMode(0644), info.Mode().Perm())

		content := []byte("chain:\n  producerPrivKey: \"cafebabe\"\n")
		r.NoError(writeConfigFile(out, content))

		info, err = os.Stat(out)
		r.NoError(err)
		r.Equal(os.FileMode(0600), info.Mode().Perm())

		got, err := os.ReadFile(out)
		r.NoError(err)
		r.Equal(content, got)

		entries, err := os.ReadDir(dir)
		r.NoError(err)
		for _, e := range entries {
			r.NotContains(e.Name(), ".tmp")
		}
	})
}

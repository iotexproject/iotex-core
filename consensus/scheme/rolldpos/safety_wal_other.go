// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package rolldpos

import "os"

func syncFile(f *os.File) error {
	return f.Sync()
}

func syncDir(_ string) error {
	return nil
}

func lockWALFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
}

func unlockWALFile(f *os.File) error {
	if f == nil {
		return nil
	}
	return f.Close()
}

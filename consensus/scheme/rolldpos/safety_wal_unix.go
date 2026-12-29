// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package rolldpos

import (
	"os"
	"syscall"
)

func syncFile(f *os.File) error {
	// Use POSIX fsync rather than macOS F_FULLFSYNC so local dev runs mirror
	// Linux fdatasync semantics closely.
	return syscall.Fsync(int(f.Fd()))
}

func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	return syscall.Fsync(int(d.Fd()))
}

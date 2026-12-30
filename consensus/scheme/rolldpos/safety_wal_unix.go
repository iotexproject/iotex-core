// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package rolldpos

import (
	"os"
	"syscall"

	"github.com/pkg/errors"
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

func lockWALFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, errors.Wrap(err, "failed to open consensus WAL lock file")
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, errors.Wrap(err, "consensus safety WAL is already locked by another process")
	}
	return f, nil
}

func unlockWALFile(f *os.File) error {
	if f == nil {
		return nil
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return f.Close()
}

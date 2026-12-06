// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

//go:build !windows

package bunkernet

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func openRegularFileNoFollow(cleanPath string) (*os.File, error) {
	fd, err := syscall.Open(cleanPath, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("refusing symlink OTS burn record %s", cleanPath)
		}
		return nil, fmt.Errorf("open OTS burn record %s: %w", cleanPath, err)
	}
	return os.NewFile(uintptr(fd), cleanPath), nil
}

func syncDirDurable(dirPath string) error {
	fd, err := syscall.Open(dirPath, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return fmt.Errorf("refusing symlink OTS directory %s", dirPath)
		}
		return fmt.Errorf("open OTS directory %s for sync: %w", dirPath, err)
	}
	d := os.NewFile(uintptr(fd), dirPath)
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return fmt.Errorf("sync OTS directory %s: %w", dirPath, syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close OTS directory %s: %w", dirPath, closeErr)
	}
	return nil
}

func syncDirAncestryDurable(cleanDir string) error {
	if err := syncDirDurable(cleanDir); err != nil {
		return err
	}
	parent := filepath.Dir(cleanDir)
	if parent == "" || parent == cleanDir {
		return nil
	}
	syncTarget := parent
	if pInfo, err := os.Lstat(parent); err == nil && pInfo.Mode()&os.ModeSymlink != 0 {
		if resolved, rErr := filepath.EvalSymlinks(parent); rErr == nil {
			syncTarget = resolved
		}
	}
	if err := syncDirDurable(syncTarget); err != nil {
		return err
	}

	euid := uint32(os.Geteuid())
	cur := filepath.Dir(syncTarget)
	for i := 0; cur != "" && i < 64; i++ {
		info, err := os.Lstat(cur)
		if err != nil {
			return fmt.Errorf("stat OTS ancestor directory %s: %w", cur, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			break
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != euid {
			break
		}
		if err := syncDirDurable(cur); err != nil {
			return err
		}
		next := filepath.Dir(cur)
		if next == cur {
			break
		}
		cur = next
	}
	return nil
}

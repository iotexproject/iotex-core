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
	"syscall"
)

func openSecretFileNoFollow(cleanPath string) (*os.File, error) {
	fd, err := syscall.Open(cleanPath, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("refusing symlink secret file %s", cleanPath)
		}
		return nil, fmt.Errorf("open secret file %s: %w", cleanPath, err)
	}
	return os.NewFile(uintptr(fd), cleanPath), nil
}

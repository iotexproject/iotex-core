// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

//go:build windows

package bunkernet

import (
	"fmt"
	"os"
)

func openSecretFileNoFollow(cleanPath string) (*os.File, error) {
	info, err := os.Lstat(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("stat secret file %s: %w", cleanPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing symlink secret file %s", cleanPath)
	}
	return os.Open(cleanPath)
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

//go:build linux

package xmss

import "golang.org/x/sys/unix"

// adviseNoDump excludes b from core dumps (MADV_DONTDUMP). Best effort.
func adviseNoDump(b []byte) { _ = unix.Madvise(b, unix.MADV_DONTDUMP) }

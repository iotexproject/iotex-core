// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package xmss

// adviseNoDump is a no-op outside Linux: these systems have no portable
// per-mapping core-dump exclusion in golang.org/x/sys/unix. Disable core
// dumps for the process instead (RLIMIT_CORE = 0).
func adviseNoDump([]byte) {}

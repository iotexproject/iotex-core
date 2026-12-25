// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package xmss

import "golang.org/x/sys/unix"

// allocSecret returns size zeroed bytes in an anonymous private mapping
// outside the Go heap, so the garbage collector never moves or copies them.
// It then tries mlock (keeps the pages out of swap) and, on Linux,
// MADV_DONTDUMP (keeps them out of core dumps). Either may fail, for
// example when RLIMIT_MEMLOCK is lower than the tree size; the memory is
// still returned, with locked reporting the outcome. If the mapping itself
// fails, it falls back to the Go heap, unlocked.
func allocSecret(size int) *secretMem {
	b, err := unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
	if err != nil {
		return &secretMem{b: make([]byte, size)}
	}
	m := &secretMem{b: b, mapped: true}
	m.locked = unix.Mlock(b) == nil
	adviseNoDump(b)
	return m
}

// free zeroes the memory, then unlocks and unmaps it. It is idempotent.
func (m *secretMem) free() {
	if m.b == nil {
		return
	}
	clear(m.b)
	if m.mapped {
		if m.locked {
			_ = unix.Munlock(m.b)
		}
		_ = unix.Munmap(m.b)
	}
	m.b = nil
	m.locked = false
}

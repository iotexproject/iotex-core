// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package xmss

// allocSecret on platforms without the Unix mmap/mlock path (Windows,
// wasm, Plan 9, ...) is a plain Go heap allocation: memory locking and
// core-dump exclusion are no-ops, and MemoryLocked reports false. Zeroize
// still clears the bytes.
func allocSecret(size int) *secretMem {
	return &secretMem{b: make([]byte, size)}
}

// free zeroes the memory. It is idempotent.
func (m *secretMem) free() {
	clear(m.b)
	m.b = nil
}

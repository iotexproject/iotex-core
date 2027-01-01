// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// Package xmss implements the stateful hash-based signature scheme XMSS
// (RFC 8391) with the NIST SP 800-208 parameter set XMSS-SHA2_16_192, the
// IIP-66 §2 consensus vote algorithm (algorithm ID 0x0030, OID 0x0000000E):
//
//	n = 24, w = 16, len = 51, h = 16 (65,536 one-time leaves)
//	public key  OID(4) || root(24) || SEED(24)                   52 bytes
//	signature   idx(4) || r(24) || WOTS+(1,224) || auth(384)  1,636 bytes
//
// Hashes are SHA-256 truncated to 24 bytes with SP 800-208's 4-byte
// domain-separation prefixes, and WOTS+ secret keys are derived with
// SP 800-208's PRF_keygen; the output matches the RFC 8391 authors'
// reference implementation byte for byte (see testdata/README.md).
// XMSS-SHAKE256_16_192 (0x0032) is reserved: its parameters are recorded
// but every function rejects it with pqcrypto.ErrUnsupportedAlg.
//
// The package is a standalone primitive and is not wired into consensus.
// pkg/pqcrypto's Verify, Sign and Lookup reject the XMSS algorithm IDs.
//
// # Statefulness
//
// Each leaf is a one-time key: signing two different messages with the
// same leaf lets anyone forge signatures. PrivateKey.Sign therefore
// reserves a leaf with an atomic counter before doing any work, never
// hands a reserved leaf out again (a failed signature burns its leaf), and
// fails closed once all 65,536 leaves are reserved. A PrivateKey is a
// handle: all copies of it share the one counter. Reserving leaf 60,000
// raises the IIP-66 §4.2 standby signal at once, before that signature is
// computed (Options.OnStandbyThreshold, PrivateKey.StandbyThresholdReached).
//
// # Volatile-only private state (IIP-66 §4.2)
//
// The leaf counter is only safe if it can never go backwards, so private
// keys exist only in memory: there is no API to serialize, export or
// import seeds, trees or leaf counters, and a restarted process must
// generate a new tree. Within that model this package does what a Go
// library can:
//
//   - SK_SEED || SK_PRF and the 3 MiB tree live in anonymous mmap'd memory
//     outside the Go heap (on Linux, macOS and the BSDs), so the garbage
//     collector never moves or copies them. That memory is mlock'ed to keep
//     it out of swap and, on Linux, marked MADV_DONTDUMP to keep it out of
//     core dumps. Both are best effort: mlock fails when RLIMIT_MEMLOCK is
//     below about 3 MiB, which PrivateKey.MemoryLocked reports. On other
//     platforms (Windows, wasm, ...) the memory is ordinary Go heap and
//     locking is a no-op.
//
//   - Zeroize and Close wipe and release that memory, waiting for in-flight
//     signatures; afterwards Sign returns ErrKeyDestroyed. A key dropped
//     without Close is wiped when the garbage collector reclaims it.
//
//   - fmt prints a PrivateKey only as a redacted description, encoding/json
//     and encoding/gob refuse it, and the handle keeps its state where
//     reflection cannot reach it.
//
//   - Key generation reads its 72 bytes of seed material with
//     crypto/rand.Read into a temporary buffer, copies them into the locked
//     memory and clears the temporary buffer, so the entropy source is
//     never handed the long-lived locked buffer.
//
// It cannot guarantee more, and callers must not assume more:
//
//   - Trust boundary: everything in the same process is trusted. If the
//     process replaces the global crypto/rand.Reader, Go 1.26's
//     crypto/rand.Read draws the seeds through that replacement (and keeps
//     a copy in an uncleared heap buffer); with the default Reader it uses
//     the system source directly. Such code, like any code in the process,
//     could read the key memory anyway. The measures above narrow
//     accidental exposure (copies, swap, dumps, logs); they do not isolate
//     the key from the rest of the process.
//
//   - The leaf counter, the retired flag, the public key and the handle's
//     bookkeeping are ordinary Go heap memory: not locked, and visible in
//     swap, core dumps and hibernation images. The counter is not secret
//     (every signature carries its leaf index), but IIP-66 §4.2 also bars
//     recoverable counters from such images; it is useless without the
//     seeds, which are what the locked memory protects.
//
//   - Hashing copies key material into short-lived buffers on goroutine
//     stacks and inside crypto/sha256 state. The package clears the
//     buffers it owns, but the compiler may keep copies in registers or
//     spill them, goroutine stacks are Go heap memory that the runtime may
//     move or free without clearing, and none of it is locked. Such copies
//     can reach swap, core dumps or hibernation images.
//
//   - mlock does not stop hibernation, VM snapshots or live migration, and
//     only Linux has a per-mapping core-dump opt-out here. Deployments
//     should disable swap or encrypt it, disable core dumps for the process
//     (RLIMIT_CORE = 0, PR_SET_DUMPABLE), and must never clone a running
//     signer (IIP-66 §4.2).
//
// # Verification
//
// Verify is stateless, deterministic, constant-memory and never panics; it
// treats every byte of the public key and signature as attacker-controlled
// and accepts exactly one encoding of each signature. See Verify for the
// order of checks and the work bound.
package xmss

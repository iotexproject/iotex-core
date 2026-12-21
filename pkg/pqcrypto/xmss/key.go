// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package xmss

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"sync/atomic"
)

// secretMem is a buffer for private key material; see allocSecret.
type secretMem struct {
	b      []byte
	mapped bool // b is an mmap'd region, not Go heap
	locked bool // mlock succeeded
}

// secret holds everything private about one tree. Both buffers come from
// allocSecret.
type secret struct {
	seed *secretMem // SK_SEED(24) || SK_PRF(24)
	tree *secretMem // the full Merkle tree, see tree.go
}

func (s *secret) skSeed() *[n]byte { return (*[n]byte)(s.seed.b[:n]) }
func (s *secret) skPRF() *[n]byte  { return (*[n]byte)(s.seed.b[n : 2*n]) }

func (s *secret) free() {
	s.seed.free()
	s.tree.free()
}

// Options configures GenerateTreeParallel. The zero value is valid.
type Options struct {
	// Parallelism is the number of goroutines that build the tree, in
	// [1, MaxParallelism]. Zero means min(runtime.GOMAXPROCS(0),
	// MaxParallelism).
	Parallelism int
	// OnStandbyThreshold, if set, is called once, by the Sign call that
	// reserves leaf StandbyThreshold (60,000), after that call has released
	// the key and whether or not its signature succeeds. It runs on the
	// signing goroutine, so it should return quickly (for example by
	// starting the standby tree generation in a new goroutine). It may call
	// any PrivateKey method.
	OnStandbyThreshold func()
}

// PrivateKey is one XMSS tree held in memory only. It is safe for
// concurrent use.
//
// There is deliberately no way to serialize, export or import it, its
// seeds, its tree or its leaf counter (IIP-66 §4.2): a key exists only in
// the process that generated it, and is lost on restart. See the package
// documentation for what the memory protection does and does not cover.
type PrivateKey struct {
	p   *params
	pub [PublicKeySize]byte // OID || root || PUB_SEED; public

	onStandby func()

	// next is the next unreserved leaf index. It only grows, and never
	// beyond p.leaves().
	next atomic.Uint64

	// retired is set, before the read lock is released, by a signature that
	// failed verify-before-release; no later Sign proceeds.
	retired atomic.Bool

	// mu guards sec. Sign holds it for reading for the whole signature, so
	// Zeroize, which takes it for writing, waits for in-flight signatures
	// and no signature is ever computed from wiped memory.
	mu      sync.RWMutex
	sec     *secret // nil once zeroized
	cleanup runtime.Cleanup
}

// GenerateTreeParallel creates a new XMSS key of algorithm algID (only
// pqcrypto.AlgXMSSSHA2_16_192 is implemented) from 72 bytes of fresh
// crypto/rand entropy: SK_SEED || SK_PRF || PUB_SEED. It builds the whole
// tree of NumLeaves leaves, using up to opts.Parallelism goroutines, and
// keeps it in memory so that each signature only computes one WOTS+
// signature. The private seeds and the tree (3 MiB for h = 16) live in
// memory obtained by allocSecret: outside the Go heap and locked where the
// platform allows (see MemoryLocked).
//
// Generation takes several CPU-seconds; cancelling ctx stops it and wipes
// the partial key. opts may be nil.
func GenerateTreeParallel(ctx context.Context, algID uint16, opts *Options) (*PrivateKey, error) {
	p, err := lookup(algID)
	if err != nil {
		return nil, err
	}
	return newKey(ctx, p, rand.Reader, opts)
}

// newKey generates a key from 3n bytes read from seed. Production code
// passes crypto/rand.Reader; tests pass fixed seeds to compare with the
// reference implementation.
func newKey(ctx context.Context, p *params, seed io.Reader, opts *Options) (*PrivateKey, error) {
	if opts == nil {
		opts = &Options{}
	}
	par := opts.Parallelism
	switch {
	case par == 0:
		par = min(runtime.GOMAXPROCS(0), MaxParallelism)
	case par < 0 || par > MaxParallelism:
		return nil, fmt.Errorf("%w: must be in [0, %d]", ErrInvalidParallelism, MaxParallelism)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	sec := &secret{seed: allocSecret(2 * n), tree: allocSecret(p.treeNodes() * n)}
	k := &PrivateKey{p: p, onStandby: opts.OnStandbyThreshold}
	pubSeed := (*[n]byte)(k.pub[4+n:])
	if _, err := io.ReadFull(seed, sec.seed.b); err != nil {
		sec.free()
		return nil, fmt.Errorf("xmss: reading key seed: %w", err)
	}
	if _, err := io.ReadFull(seed, pubSeed[:]); err != nil {
		sec.free()
		return nil, fmt.Errorf("xmss: reading key seed: %w", err)
	}
	if err := p.buildTree(ctx, sec.tree.b, sec.skSeed(), pubSeed, par); err != nil {
		sec.free()
		return nil, err
	}
	binary.BigEndian.PutUint32(k.pub[:4], p.oid)
	copy(k.pub[4:4+n], p.root(sec.tree.b)[:])
	k.sec = sec
	// If the key is dropped without Close, wipe and unmap its memory when
	// the garbage collector finds it unreachable.
	k.cleanup = runtime.AddCleanup(k, (*secret).free, sec)
	return k, nil
}

// AlgID returns the key's algorithm identifier.
func (k *PrivateKey) AlgID() uint16 { return k.p.algID }

// PublicKey returns a copy of the encoded public key (PublicKeySize bytes).
// It stays available after Zeroize.
func (k *PrivateKey) PublicKey() []byte {
	out := make([]byte, PublicKeySize)
	copy(out, k.pub[:])
	return out
}

// Sign reserves the next unused leaf, signs msg with it and returns the
// encoded signature (SignatureSize bytes). msg is signed as is: XMSS has no
// context string, so callers build domain-separated transcripts themselves
// (IIP-66 §7).
//
// The leaf is reserved atomically before any signing work, so concurrent
// calls always get distinct, increasing leaves and no leaf is ever used
// twice. A reserved leaf is never handed out again, whatever happens to
// that call: a failed or abandoned signature burns it. Signing is
// deterministic in (key, leaf, msg).
//
// Every signature is verified against the public key before it is returned
// (IIP-66 §2). If that check fails, the signature is wiped, Sign returns
// ErrSelfCheckFailed, and the key is retired and zeroized: later calls
// return ErrKeyRetired. Callers must still verify against the transcript
// they rebuild themselves before release.
//
// Sign fails closed with ErrLeavesExhausted once all NumLeaves leaves are
// reserved, and with ErrKeyDestroyed after Zeroize or Close. A Zeroize
// that races with Sign either waits for the signature to finish or makes
// Sign return ErrKeyDestroyed; it never lets Sign read wiped memory.
func (k *PrivateKey) Sign(msg []byte) ([]byte, error) {
	idx, sig, err := k.signLocked(msg)
	if errors.Is(err, ErrSelfCheckFailed) {
		k.mu.Lock()
		if k.sec != nil {
			k.cleanup.Stop()
			k.sec.free()
			k.sec = nil
		}
		k.mu.Unlock()
	}
	if idx == k.p.standby && k.onStandby != nil {
		k.onStandby()
	}
	return sig, err
}

// signLocked holds k.mu for reading while it reserves a leaf and signs. It
// returns the reserved leaf index, or k.p.leaves() if none was reserved.
func (k *PrivateKey) signLocked(msg []byte) (uint64, []byte, error) {
	k.mu.RLock()
	defer k.mu.RUnlock()
	none := k.p.leaves()
	switch {
	case k.retired.Load():
		return none, nil, ErrKeyRetired
	case k.sec == nil:
		return none, nil, ErrKeyDestroyed
	}
	idx, ok := k.reserve()
	if !ok {
		return none, nil, ErrLeavesExhausted
	}
	sig := k.p.sign(k.sec, &k.pub, uint32(idx), msg)
	if err := k.p.verify(k.pub[:], msg, sig); err != nil {
		clear(sig)
		k.retired.Store(true)
		return idx, nil, ErrSelfCheckFailed
	}
	return idx, sig, nil
}

// reserve atomically takes the next leaf. The counter stops at
// p.leaves(), so it cannot wrap however often Sign is called.
func (k *PrivateKey) reserve() (uint64, bool) {
	for {
		cur := k.next.Load()
		if cur >= k.p.leaves() {
			return 0, false
		}
		if k.next.CompareAndSwap(cur, cur+1) {
			return cur, true
		}
	}
}

// StandbyThresholdReached reports whether leaf StandbyThreshold has been
// reserved, at which point IIP-66 §4.2 requires the signer to start
// generating and certifying a standby tree.
func (k *PrivateKey) StandbyThresholdReached() bool {
	return k.next.Load() > k.p.standby
}

// Exhausted reports whether every leaf has been reserved, so that Sign can
// only fail.
func (k *PrivateKey) Exhausted() bool {
	return k.next.Load() >= k.p.leaves()
}

// MemoryLocked reports whether all of the key's private memory was locked
// against swapping (mlock). It is false on platforms without mlock support,
// when RLIMIT_MEMLOCK is too low for the tree, and after Zeroize.
func (k *PrivateKey) MemoryLocked() bool {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.sec != nil && k.sec.seed.locked && k.sec.tree.locked
}

// Zeroize wipes the private seeds and the tree, then unlocks and releases
// their memory. It waits for in-flight Sign calls to finish; every later
// Sign returns ErrKeyDestroyed. The public key stays available. Zeroize is
// idempotent and safe for concurrent use.
func (k *PrivateKey) Zeroize() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.sec == nil {
		return
	}
	k.cleanup.Stop()
	k.sec.free()
	k.sec = nil
}

// Close zeroizes the key (see Zeroize). It always returns nil, and
// implements io.Closer.
func (k *PrivateKey) Close() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.sec == nil {
		return nil
	}
	k.cleanup.Stop()
	k.sec.free()
	k.sec = nil
	return nil
}

// sign computes the signature of msg with leaf idx (RFC 8391 Algorithms 11
// and 12). The caller has reserved idx and holds the key's read lock.
func (p *params) sign(sec *secret, pub *[PublicKeySize]byte, idx uint32, msg []byte) []byte {
	root := (*[n]byte)(pub[4 : 4+n])
	pubSeed := (*[n]byte)(pub[4+n:])
	sig := make([]byte, p.sigSize())
	binary.BigEndian.PutUint32(sig, idx)

	var idx32 [32]byte
	binary.BigEndian.PutUint32(idx32[28:], idx)
	r := p.prf32(sec.skPRF(), &idx32)
	copy(sig[4:], r[:])

	digest := p.hashMessage(&r, root, idx, msg)
	p.wotsSign(sig[4+n:4+n+wotsLen*n], &digest, sec.skSeed(), pubSeed, idx)
	p.putAuthPath(sig[4+n+wotsLen*n:], sec.tree.b, uint64(idx))
	return sig
}

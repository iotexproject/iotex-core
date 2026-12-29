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
	// OnStandbyThreshold, if set, is called once, in a new goroutine, as
	// soon as a Sign call reserves leaf StandbyThreshold (60,000): before
	// that signature is computed and whether or not it succeeds. It runs
	// outside every key lock and may call any PrivateKey method.
	//
	// The library does not track that goroutine: Zeroize, Close and Sign do
	// not wait for it, and it is not covered by any recover around Sign. A
	// panic in the callback that the callback does not recover itself
	// terminates the process, and a callback that blocks keeps whatever it
	// captured alive. The callback must handle its own errors, panics and
	// cancellation, or just hand the event to a goroutine the caller
	// already manages (for example by a non-blocking channel send).
	OnStandbyThreshold func()
}

// The key state word packs the leaf counter and the retired flag, so that
// reserving a leaf, retiring the key and checking for retirement before
// release are each one atomic step on the same word.
const (
	stateRetired = uint64(1) << 63
	stateCounter = stateRetired - 1
)

// keyState is the single, shared state of one XMSS tree. Every copy of a
// PrivateKey refers to the same keyState, so there is exactly one leaf
// counter, one retired flag, one lock and one cleanup per tree.
type keyState struct {
	p   *params
	pub [PublicKeySize]byte // OID || root || PUB_SEED; public

	onStandby func()

	// state is the next unreserved leaf index (stateCounter bits; it only
	// grows, and never beyond p.leaves()) and the retired flag (set by a
	// signature that failed verify-before-release; no leaf is reserved and
	// no signature is released after it).
	state atomic.Uint64

	// mu guards sec. Sign holds it for reading for the whole signature, so
	// Zeroize, which takes it for writing, waits for in-flight signatures
	// and no signature is ever computed from wiped memory.
	mu      sync.RWMutex
	sec     *secret // nil once zeroized
	cleanup runtime.Cleanup

	// testHookBeforeRelease, if set by a test, runs after a signature is
	// computed and self-checked, while the read lock is still held, just
	// before the release check. Always nil outside tests.
	testHookBeforeRelease func(idx uint64)
}

// PrivateKey is a handle to one XMSS tree held in memory only. It is safe
// for concurrent use, and copies of it (by value or by pointer) all refer
// to the same tree: they share one leaf counter, and closing any copy
// destroys the key for all of them.
//
// There is deliberately no way to serialize, export or import a key, its
// seeds, its tree or its leaf counter (IIP-66 §4.2): a key exists only in
// the process that generated it, and is lost on restart. Formatting with
// the fmt package prints only a redacted description, and encoding/json
// and encoding/gob refuse it. The handle holds its state in a closure,
// which reflection cannot look into, so reflection-based printers and
// encoders stop at the handle. See the package documentation for what the
// memory protection does and does not cover.
//
// The zero PrivateKey and a nil *PrivateKey both behave as a destroyed
// key: Sign returns ErrKeyDestroyed, Zeroize and Close do nothing, and the
// queries return zero results. The operations have pointer receivers so
// that a nil handle reaches them; the formatting and encoding hooks have
// value receivers so that they also apply to PrivateKey values held in
// other structs. (encoding/gob itself panics on any nil top-level pointer,
// before calling any method; see the gob package documentation.)
type PrivateKey struct {
	state func() *keyState
}

// st returns the shared state, or nil for a nil or zero handle.
func (k *PrivateKey) st() *keyState {
	if k == nil || k.state == nil {
		return nil
	}
	return k.state()
}

// GenerateTreeParallel creates a new XMSS key of algorithm algID (only
// pqcrypto.AlgXMSSSHA2_16_192 is implemented) from 72 bytes of fresh
// system entropy, read with crypto/rand.Read (see the package
// documentation for the trust boundary): SK_SEED || SK_PRF || PUB_SEED.
// It builds the whole tree of NumLeaves leaves, using up to
// opts.Parallelism goroutines, and keeps it in memory so that each
// signature only computes one WOTS+ signature. The private seeds and the
// tree (3 MiB for h = 16) live in memory obtained by allocSecret: outside
// the Go heap and locked where the platform allows (see MemoryLocked).
//
// Generation takes several CPU-seconds; cancelling ctx stops it and wipes
// the partial key. opts may be nil.
func GenerateTreeParallel(ctx context.Context, algID uint16, opts *Options) (*PrivateKey, error) {
	p, err := lookup(algID)
	if err != nil {
		return nil, err
	}
	return newKey(ctx, p, nil, opts)
}

// newKey generates a key from 3n = 72 bytes of seed material: from the
// system entropy source (crypto/rand.Read) if seed is nil, as in
// production, or from seed, which tests use to reproduce the reference
// vectors.
//
// The seed material is read into a temporary buffer, copied into the
// locked memory and the public key, and the temporary buffer is cleared,
// so the entropy source is never handed the long-lived locked buffer. This
// narrows exposure only: with Go 1.26, crypto/rand.Read draws directly
// from the system source unless the process has replaced
// crypto/rand.Reader, in which case it reads through the replacement (and
// leaves a copy in an uncleared heap buffer). Code that can replace that
// global runs in the same process and could read the key memory anyway;
// it is inside the trust boundary.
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

	var tmp [3 * n]byte
	defer clear(tmp[:])
	if seed == nil {
		// Never fails: crypto/rand.Read crashes the program if the system
		// source does.
		_, _ = rand.Read(tmp[:])
	} else if _, err := io.ReadFull(seed, tmp[:]); err != nil {
		return nil, fmt.Errorf("xmss: reading key seed: %w", err)
	}

	sec := &secret{seed: allocSecret(2 * n), tree: allocSecret(p.treeNodes() * n)}
	s := &keyState{p: p, onStandby: opts.OnStandbyThreshold}
	pubSeed := (*[n]byte)(s.pub[4+n:])
	copy(sec.seed.b, tmp[:2*n])
	copy(pubSeed[:], tmp[2*n:])
	clear(tmp[:])
	if err := p.buildTree(ctx, sec.tree.b, sec.skSeed(), pubSeed, par); err != nil {
		sec.free()
		return nil, err
	}
	binary.BigEndian.PutUint32(s.pub[:4], p.oid)
	copy(s.pub[4:4+n], p.root(sec.tree.b)[:])
	s.sec = sec
	// If every handle is dropped without Close, wipe and unmap the memory
	// when the garbage collector finds the state unreachable.
	s.cleanup = runtime.AddCleanup(s, (*secret).free, sec)
	return &PrivateKey{state: func() *keyState { return s }}, nil
}

// AlgID returns the key's algorithm identifier, or 0 for a zero or nil
// PrivateKey.
func (k *PrivateKey) AlgID() uint16 {
	s := k.st()
	if s == nil {
		return 0
	}
	return s.p.algID
}

// PublicKey returns a copy of the encoded public key (PublicKeySize bytes),
// or nil for a zero or nil PrivateKey. It stays available after Zeroize.
func (k *PrivateKey) PublicKey() []byte {
	s := k.st()
	if s == nil {
		return nil
	}
	out := make([]byte, PublicKeySize)
	copy(out, s.pub[:])
	return out
}

// Sign reserves the next unused leaf, signs msg with it and returns the
// encoded signature (SignatureSize bytes). msg is signed as is: XMSS has no
// context string, so callers build domain-separated transcripts themselves
// (IIP-66 §7).
//
// The leaf is reserved atomically before any signing work, so concurrent
// calls, through any copy of the key, always get distinct, increasing
// leaves and no leaf is ever used twice. A reserved leaf is never handed
// out again, whatever happens to that call: a failed or abandoned
// signature burns it. Signing is deterministic in (key, leaf, msg).
// Reserving leaf StandbyThreshold starts Options.OnStandbyThreshold.
//
// Every signature is verified against the public key before it is returned
// (IIP-66 §2). If that check fails, the signature is wiped, Sign returns
// ErrSelfCheckFailed, and the key is retired and zeroized. Retirement and
// reservation are steps on one atomic state word, and every signature
// passes a final check of that word just before it is released. Once the
// key is retired, no Sign reserves a leaf, and no signature that has not
// yet passed its release check is released (those calls return
// ErrKeyRetired). A call that passed its release check before the
// retirement may still be returning its signature. Callers must still verify against the
// transcript they rebuild themselves before release.
//
// Sign fails closed with ErrLeavesExhausted once all NumLeaves leaves are
// reserved, and with ErrKeyDestroyed after Zeroize or Close. A Zeroize
// that races with Sign either waits for the signature to finish or makes
// Sign return ErrKeyDestroyed; it never lets Sign read wiped memory.
func (k *PrivateKey) Sign(msg []byte) ([]byte, error) {
	s := k.st()
	if s == nil {
		return nil, ErrKeyDestroyed
	}
	sig, err := s.signLocked(msg)
	if errors.Is(err, ErrSelfCheckFailed) {
		s.mu.Lock()
		if s.sec != nil {
			s.cleanup.Stop()
			s.sec.free()
			s.sec = nil
		}
		s.mu.Unlock()
	}
	return sig, err
}

// signLocked holds s.mu for reading while it reserves a leaf and signs.
func (s *keyState) signLocked(msg []byte) ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	switch {
	case s.state.Load()&stateRetired != 0:
		return nil, ErrKeyRetired // the retired key is also zeroized
	case s.sec == nil:
		return nil, ErrKeyDestroyed
	}
	idx, err := s.reserve()
	if err != nil {
		return nil, err
	}
	if idx == s.p.standby && s.onStandby != nil {
		go s.onStandby()
	}
	sig := s.p.sign(s.sec, &s.pub, uint32(idx), msg)
	if err := s.p.verify(s.pub[:], msg, sig); err != nil {
		clear(sig)
		s.state.Or(stateRetired)
		return nil, ErrSelfCheckFailed
	}
	if s.testHookBeforeRelease != nil {
		s.testHookBeforeRelease(idx)
	}
	if s.state.Load()&stateRetired != 0 {
		clear(sig)
		return nil, ErrKeyRetired
	}
	return sig, nil
}

// reserve atomically takes the next leaf, unless the key is retired. The
// counter stops at p.leaves(), so it cannot wrap however often Sign is
// called.
func (s *keyState) reserve() (uint64, error) {
	for {
		cur := s.state.Load()
		if cur&stateRetired != 0 {
			return 0, ErrKeyRetired
		}
		next := cur & stateCounter
		if next >= s.p.leaves() {
			return 0, ErrLeavesExhausted
		}
		if s.state.CompareAndSwap(cur, cur+1) {
			return next, nil
		}
	}
}

// StandbyThresholdReached reports whether leaf StandbyThreshold has been
// reserved, at which point IIP-66 §4.2 requires the signer to start
// generating and certifying a standby tree.
func (k *PrivateKey) StandbyThresholdReached() bool {
	s := k.st()
	return s != nil && s.state.Load()&stateCounter > s.p.standby
}

// Exhausted reports whether every leaf has been reserved, so that Sign can
// only fail.
func (k *PrivateKey) Exhausted() bool {
	s := k.st()
	return s != nil && s.state.Load()&stateCounter >= s.p.leaves()
}

// MemoryLocked reports whether the two private mappings, the seeds
// (SK_SEED || SK_PRF) and the tree, were both locked against swapping
// (mlock). It says nothing about the leaf counter, the retired flag, the
// public key or the handle, which are ordinary Go heap memory and never
// locked. It is false on platforms without mlock support, when
// RLIMIT_MEMLOCK is too low for the tree, after Zeroize, and for a zero or
// nil PrivateKey.
func (k *PrivateKey) MemoryLocked() bool {
	s := k.st()
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sec != nil && s.sec.seed.locked && s.sec.tree.locked
}

// Zeroize wipes the private seeds and the tree, then unlocks and releases
// their memory, for every copy of the key. It waits for in-flight Sign
// calls to finish; every later Sign returns ErrKeyDestroyed. The public key
// stays available. Zeroize is idempotent and safe for concurrent use.
func (k *PrivateKey) Zeroize() {
	s := k.st()
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sec == nil {
		return
	}
	s.cleanup.Stop()
	s.sec.free()
	s.sec = nil
}

// Close zeroizes the key (see Zeroize). It always returns nil, and
// implements io.Closer.
func (k *PrivateKey) Close() error {
	s := k.st()
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sec == nil {
		return nil
	}
	s.cleanup.Stop()
	s.sec.free()
	s.sec = nil
	return nil
}

// errNotExportable is returned by the encoding hooks: private keys are
// never serialized (IIP-66 §4.2).
var errNotExportable = errors.New("xmss: private keys cannot be serialized")

// String returns a redacted description naming only the algorithm.
func (k PrivateKey) String() string {
	name := "destroyed"
	if s := k.st(); s != nil {
		name = s.p.name
	}
	return "xmss.PrivateKey(" + name + ", redacted)"
}

// GoString returns the same redacted description as String, for %#v.
func (k PrivateKey) GoString() string { return k.String() }

// Format prints the redacted description for every verb and flag, so no
// fmt verb (%v, %+v, %#v, %x, %s, ...) can reach the key state.
func (k PrivateKey) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, k.String()) }

// MarshalJSON always fails: private keys are never serialized.
func (PrivateKey) MarshalJSON() ([]byte, error) { return nil, errNotExportable }

// GobEncode always fails: private keys are never serialized.
func (PrivateKey) GobEncode() ([]byte, error) { return nil, errNotExportable }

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

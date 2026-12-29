// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package xmss10

import (
	"encoding/binary"
	"sync"
)

// RAMTreeSigner serializes reservations and signing. It must not be copied.
// Skipped indices are permanently consumed. Close destroys its owned secret
// seeds and tree; callers remain responsible for any seed copies they hold.
// The zero value is unusable; construct with GenerateTreeParallel or
// GenerateRandomTreeParallel.
type RAMTreeSigner struct {
	mu            sync.Mutex
	skSeed        [N]byte
	skPRF         [N]byte
	pubSeed       [N]byte
	root          [N]byte
	oid           uint32
	height        uint32
	tree          []byte
	lastSignedIdx int64
	closed        bool
}

// SignAt reserves leafIdx before signing; failed self-verification retires the key.
func (s *RAMTreeSigner) SignAt(leafIdx uint32, msg []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.signAt(leafIdx, msg)
}

func (s *RAMTreeSigner) signAt(idx uint32, msg []byte) ([]byte, error) {
	if s.closed {
		return nil, ErrClosed
	}
	if oidForHeight(s.height) == 0 || s.oid != oidForHeight(s.height) || len(s.tree) != (2<<s.height)*N {
		return nil, ErrInvalidParameters
	}
	if idx >= 1<<s.height {
		return nil, ErrIndexOutOfRange
	}
	if int64(idx) <= s.lastSignedIdx {
		return nil, ErrIndexUsed
	}
	s.lastSignedIdx = int64(idx)
	sig := make([]byte, signatureSize(s.height))
	binary.BigEndian.PutUint32(sig, idx)
	var a address
	a.set(7, idx)
	r := prf(s.skPRF, a)
	copy(sig[4:], r[:])
	digest := hMsg(r, s.root, idx, msg)
	wotsSign(sig[4+N:4+N+Len*N], digest, s.skSeed, s.pubSeed, idx)
	pos := int(1<<s.height) + int(idx)
	for level := uint32(0); level < s.height; level++ {
		offset := 4 + N + Len*N + int(level)*N
		copy(sig[offset:offset+N], s.tree[(pos^1)*N:((pos^1)+1)*N])
		pos >>= 1
	}
	pk := PublicKey{oid: s.oid, root: s.root, pubSeed: s.pubSeed}
	if !Verify(&pk, msg, sig) {
		clear(sig)
		s.closeLocked()
		return nil, ErrSelfVerify
	}
	return sig, nil
}

// SignNext atomically selects and signs the next unused leaf. On error the
// returned index is the attempted index and no signature is returned.
func (s *RAMTreeSigner) SignNext(msg []byte) (uint32, []byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := uint32(s.lastSignedIdx + 1)
	sig, err := s.signAt(idx, msg)
	return idx, sig, err
}

// PublicKey returns an independent immutable public key, including after Close.
func (s *RAMTreeSigner) PublicKey() *PublicKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &PublicKey{oid: s.oid, root: s.root, pubSeed: s.pubSeed}
}

// PublicKeyBytes returns a copy of the public key wire encoding.
func (s *RAMTreeSigner) PublicKeyBytes() []byte { return s.PublicKey().Bytes() }

// Height returns the Merkle tree height.
func (s *RAMTreeSigner) Height() uint32 { return s.height }

// OID returns the XMSS parameter set identifier.
func (s *RAMTreeSigner) OID() uint32 { return s.oid }

// LastSignedIndex returns the last reserved index, or -1 before first use.
func (s *RAMTreeSigner) LastSignedIndex() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastSignedIdx
}

// Remaining returns the number of available indices, or zero for a closed key.
func (s *RAMTreeSigner) Remaining() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || oidForHeight(s.height) == 0 {
		return 0
	}
	return uint32((int64(1) << s.height) - 1 - s.lastSignedIdx)
}

func (s *RAMTreeSigner) closeLocked() {
	clear(s.skSeed[:])
	clear(s.skPRF[:])
	clear(s.tree)
	s.closed = true
}

// Close zeroizes the owned secret seeds and tree and permanently disables signing.
// It is idempotent and waits for any in-progress signing operation to finish.
func (s *RAMTreeSigner) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeLocked()
}

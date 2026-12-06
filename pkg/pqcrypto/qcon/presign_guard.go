// Copyright (c) 2026 IoTeX Foundation
// Licensed under the Apache License, Version 2.0.

package qcon

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"sync"

	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/xmss"
)

// PreSignKV must provide atomic, synchronous, durable Put and read-after-write
// consistency. Missing keys return nil, nil. One process owns a store exclusively;
// snapshots and concurrent independent guards for the same candidate are forbidden.
type PreSignKV interface {
	Get([]byte) ([]byte, error)
	Put([]byte, []byte) error
}
type kvPreSignStore struct {
	kv db.KVStore
	ns string
}

func NewKVStorePreSignStore(kv db.KVStore, ns string) PreSignKV { return &kvPreSignStore{kv, ns} }
func (s *kvPreSignStore) Get(k []byte) ([]byte, error) {
	b, e := s.kv.Get(s.ns, k)
	if errors.Is(e, db.ErrNotExist) || errors.Is(e, db.ErrBucketNotExist) {
		return nil, nil
	}
	return b, e
}
func (s *kvPreSignStore) Put(k, v []byte) error { return s.kv.Put(s.ns, k, v) }

// MemPreSignStore is for tests only; FailPut is called before changing data.
// Configure faults while no operations are running.
type MemPreSignStore struct {
	mu      sync.Mutex
	data    map[string][]byte
	FailPut func(key, value []byte) error
}

func NewMemPreSignStore() *MemPreSignStore { return &MemPreSignStore{data: make(map[string][]byte)} }
func (s *MemPreSignStore) Get(k []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return bytes.Clone(s.data[string(k)]), nil
}
func (s *MemPreSignStore) Put(k, v []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.FailPut != nil {
		if e := s.FailPut(k, v); e != nil {
			return e
		}
	}
	s.data[string(k)] = bytes.Clone(v)
	return nil
}

var (
	ErrWatermark   = errors.New("qcon: chain is below signing watermark")
	ErrReservation = errors.New("qcon: conflicting or incomplete signing reservation")
	ErrSequence    = errors.New("qcon: invalid subtree sequence")
)

type reservation struct {
	Height                          uint64
	Round                           uint32
	Kind                            MsgKind
	DocHash, CertID, Domain         [32]byte
	Generation, Sequence, Timestamp uint64
	Leaf                            uint32
	Signature                       []byte
}
type signingJournal struct {
	Version                         uint32
	MaxHeight, Sequence, Generation uint64
	CertID                          [32]byte
	PublicKey                       []byte
	NextLeaf                        uint32
	Reservations                    []reservation
}

// PreSignGuard atomically journals the cursor, watermark and reservation in one
// record. A failed completion write leaves a permanently burned reservation.
// Retention must outlive every possible rollback; this implementation never prunes.
type PreSignGuard struct {
	mu           sync.Mutex
	store        PreSignKV
	candidateID  [20]byte
	synchronized bool
	poisoned     bool
}

func NewPreSignGuard(store PreSignKV, candidateID [20]byte) *PreSignGuard {
	return &PreSignGuard{store: store, candidateID: candidateID}
}
func (g *PreSignGuard) read(id [20]byte) (signingJournal, error) {
	var j signingJournal
	if g.store == nil {
		return j, ErrInvalid
	}
	b, e := g.store.Get(id[:])
	if e != nil {
		return j, e
	}
	if len(b) == 0 {
		return signingJournal{Version: 1}, nil
	}
	if e = json.Unmarshal(b, &j); e != nil {
		return j, e
	}
	if j.Version != 1 || j.NextLeaf > 65536 {
		return j, ErrInvalid
	}
	return j, nil
}
func (g *PreSignGuard) write(j signingJournal) error {
	b, e := json.Marshal(j)
	if e != nil {
		return e
	}
	if e = g.store.Put(g.candidateID[:], b); e != nil {
		g.poisoned = true
	}
	return e
}

type JournalState struct {
	MaxHeight  uint64
	Sequence   uint64
	Generation uint64
	CertID     [32]byte
	NextLeaf   uint32
}

func (g *PreSignGuard) State(id [20]byte) (JournalState, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if id != g.candidateID {
		return JournalState{}, ErrInvalid
	}
	j, e := g.read(id)
	return JournalState{
		MaxHeight:  j.MaxHeight,
		Sequence:   j.Sequence,
		Generation: j.Generation,
		CertID:     j.CertID,
		NextLeaf:   j.NextLeaf,
	}, e
}

func (g *PreSignGuard) Watermark(id [20]byte) (uint64, uint64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	j, e := g.read(id)
	return j.MaxHeight, j.Sequence, e
}
func (g *PreSignGuard) Synchronized() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.synchronized
}

func (g *PreSignGuard) IsSynchronized(id [20]byte, tipHeight uint64) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if id != g.candidateID {
		return false, ErrInvalid
	}
	j, e := g.read(id)
	if e != nil {
		return false, e
	}
	g.synchronized = tipHeight >= j.MaxHeight
	return g.synchronized, nil
}
func (g *PreSignGuard) CheckWatermark(id [20]byte, height uint64) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	j, e := g.read(id)
	if e != nil {
		return e
	}
	if height < j.MaxHeight {
		return ErrWatermark
	}
	return nil
}
func (g *PreSignGuard) NextSafeSubtreeSeq(id [20]byte, onChainCursorSeq, registeredMaxSeq, minFloor uint64) (uint64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	j, e := g.read(id)
	if e != nil {
		return 0, e
	}
	v := max(j.Sequence, onChainCursorSeq, registeredMaxSeq)
	if minFloor > 0 {
		v = max(v, minFloor-1)
	}
	if v == math.MaxUint64 {
		return 0, ErrSequence
	}
	return v + 1, nil
}
func (g *PreSignGuard) PreSignReserveAndSign(signer *xmss.RAMTreeSigner, certID [32]byte, generation, subtreeSeq, height uint64, round uint32, kind MsgKind, timestampNano uint64, docHash [32]byte, domain [32]byte) (sig []byte, leafIdx uint32, retransmit bool, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	msg, e := VoteMsgTranscript(domain, certID, height, round, kind, timestampNano, docHash)
	if e != nil {
		return nil, 0, false, e
	}
	if g.poisoned || signer == nil || signer.OID() != xmss.OID_XMSS_SHA2_16_192 || generation == 0 || subtreeSeq == 0 || certID == [32]byte{} {
		return nil, 0, false, ErrInvalid
	}
	j, e := g.read(g.candidateID)
	if e != nil {
		return nil, 0, false, e
	}
	if !g.synchronized || height < j.MaxHeight {
		return nil, 0, false, ErrWatermark
	}
	for _, r := range j.Reservations {
		if r.Height == height && r.Round == round && r.Kind == kind {
			if r.DocHash != docHash || len(r.Signature) == 0 || r.Domain != domain || r.Timestamp != timestampNano || r.CertID != certID || r.Generation != generation || r.Sequence != subtreeSeq {
				return nil, 0, false, ErrReservation
			}
			return bytes.Clone(r.Signature), r.Leaf, true, nil
		}
	}
	if subtreeSeq < j.Sequence || generation < j.Generation {
		return nil, 0, false, ErrSequence
	}
	pk := signer.PublicKeyBytes()
	if subtreeSeq == j.Sequence {
		if certID != j.CertID || generation != j.Generation || !bytes.Equal(pk, j.PublicKey) {
			return nil, 0, false, ErrSequence
		}
	} else {
		j.Sequence = subtreeSeq
		j.Generation = generation
		j.CertID = certID
		j.PublicKey = pk
		j.NextLeaf = 0
	}
	idx := max(j.NextLeaf, uint32(signer.LastSignedIndex()+1))
	if idx > 65535 {
		return nil, 0, false, xmss.ErrIndexOutOfRange
	}
	j.NextLeaf = idx + 1
	j.MaxHeight = max(j.MaxHeight, height)
	j.Reservations = append(j.Reservations, reservation{Height: height, Round: round, Kind: kind, DocHash: docHash, CertID: certID, Domain: domain, Generation: generation, Sequence: subtreeSeq, Timestamp: timestampNano, Leaf: idx})
	if e = g.write(j); e != nil {
		return nil, idx, false, e
	}
	sig, e = signer.SignAt(idx, msg)
	if e != nil {
		return nil, idx, false, e
	}
	j.Reservations[len(j.Reservations)-1].Signature = bytes.Clone(sig)
	if e = g.write(j); e != nil {
		return nil, idx, false, e
	}
	return sig, idx, false, nil
}

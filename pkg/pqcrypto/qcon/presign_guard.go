// Copyright (c) 2026 IoTeX Foundation
// Licensed under the Apache License, Version 2.0.

package qcon

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"sync"

	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/db/batch"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/xmss"
)

const (
	// PreSignReservationRetention keeps exact reservation records for at least
	// this many heights below MaxHeight before O(1) background pruning.
	PreSignReservationRetention uint64 = 256

	v2MaxPrunePerOp = 16
	v2MetaMagic     = "QPG2"
	v2MetaSize      = 4 + 8 + 4 + 8 + 8 + 32 + 52 + 4 + 8 + 8 // 136 bytes
	v2LeafMagic     = "QPL2"
	v2LeafSize      = 4 + 4 + 32 + 8 // 48 bytes
	v2ResMagic      = "QPR2"
	v2ResHdrSize    = 4 + 8 + 4 + 1 + 32 + 32 + 32 + 8 + 8 + 8 + 4 + 2 // 143 bytes
	v2QueueSize     = 8 + 4 + 1                                        // 13 bytes
)

// PreSignKV must provide atomic, synchronous, durable Put and read-after-write
// consistency. Missing keys return nil, nil. One process owns a store exclusively;
// snapshots and concurrent independent guards for the same candidate are forbidden.
type PreSignKV interface {
	Get([]byte) ([]byte, error)
	Put([]byte, []byte) error
}

// PreSignKVOp represents a single put operation inside a PreSignBatchKV batch.
type PreSignKVOp struct {
	Key, Val []byte
}

// PreSignBatchKV is an optional atomic batch interface for PreSignKV stores.
type PreSignBatchKV interface {
	PreSignKV
	PutBatch(puts []PreSignKVOp, deletes [][]byte) error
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
func (s *kvPreSignStore) PutBatch(puts []PreSignKVOp, deletes [][]byte) error {
	b := batch.NewBatch()
	for _, op := range puts {
		b.Put(s.ns, op.Key, op.Val, "")
	}
	for _, k := range deletes {
		b.Delete(s.ns, k, "")
	}
	return s.kv.WriteBatch(b)
}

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
func (s *MemPreSignStore) PutBatch(puts []PreSignKVOp, deletes [][]byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.FailPut != nil {
		var fk, fv []byte
		if len(puts) > 0 {
			fk, fv = puts[0].Key, puts[0].Val
		}
		if e := s.FailPut(fk, fv); e != nil {
			return e
		}
	}
	for _, op := range puts {
		s.data[string(op.Key)] = bytes.Clone(op.Val)
	}
	for _, k := range deletes {
		delete(s.data, string(k))
	}
	return nil
}

// KeyCount returns the number of entries currently stored (for tests).
func (s *MemPreSignStore) KeyCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.data)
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

type v2Meta struct {
	MaxHeight      uint64
	MaxRound       uint32
	Sequence       uint64
	Generation     uint64
	CertID         [32]byte
	PublicKey      [52]byte
	ActiveNextLeaf uint32
	PruneHead      uint64
	PruneTail      uint64
}

type v2Leaf struct {
	NextLeaf     uint32
	CertID       [32]byte
	LastSequence uint64
}

func v2MetaKey(id [20]byte) []byte {
	k := make([]byte, 0, 3+20)
	k = append(k, 'v', '2', 'm')
	return append(k, id[:]...)
}

func v2LeafKey(id [20]byte, pkHash [32]byte) []byte {
	k := make([]byte, 0, 3+20+32)
	k = append(k, 'v', '2', 'l')
	k = append(k, id[:]...)
	return append(k, pkHash[:]...)
}

func v2ResKey(id [20]byte, height uint64, round uint32, kind MsgKind) []byte {
	k := make([]byte, 0, 3+20+v2QueueSize)
	k = append(k, 'v', '2', 'r')
	k = append(k, id[:]...)
	k = binary.BigEndian.AppendUint64(k, height)
	k = binary.BigEndian.AppendUint32(k, round)
	return append(k, byte(kind))
}

func v2QueueKey(id [20]byte, seq uint64) []byte {
	k := make([]byte, 0, 3+20+8)
	k = append(k, 'v', '2', 'q')
	k = append(k, id[:]...)
	return binary.BigEndian.AppendUint64(k, seq)
}

func encodeV2Meta(m v2Meta) []byte {
	b := make([]byte, v2MetaSize)
	copy(b[0:4], v2MetaMagic)
	binary.BigEndian.PutUint64(b[4:12], m.MaxHeight)
	binary.BigEndian.PutUint32(b[12:16], m.MaxRound)
	binary.BigEndian.PutUint64(b[16:24], m.Sequence)
	binary.BigEndian.PutUint64(b[24:32], m.Generation)
	copy(b[32:64], m.CertID[:])
	copy(b[64:116], m.PublicKey[:])
	binary.BigEndian.PutUint32(b[116:120], m.ActiveNextLeaf)
	binary.BigEndian.PutUint64(b[120:128], m.PruneHead)
	binary.BigEndian.PutUint64(b[128:136], m.PruneTail)
	return b
}

func decodeV2Meta(b []byte) (v2Meta, error) {
	var m v2Meta
	if len(b) != v2MetaSize || string(b[0:4]) != v2MetaMagic {
		return m, ErrInvalid
	}
	m.MaxHeight = binary.BigEndian.Uint64(b[4:12])
	m.MaxRound = binary.BigEndian.Uint32(b[12:16])
	m.Sequence = binary.BigEndian.Uint64(b[16:24])
	m.Generation = binary.BigEndian.Uint64(b[24:32])
	copy(m.CertID[:], b[32:64])
	copy(m.PublicKey[:], b[64:116])
	m.ActiveNextLeaf = binary.BigEndian.Uint32(b[116:120])
	m.PruneHead = binary.BigEndian.Uint64(b[120:128])
	m.PruneTail = binary.BigEndian.Uint64(b[128:136])
	if m.ActiveNextLeaf > 65536 || m.PruneHead > m.PruneTail {
		return m, ErrInvalid
	}
	return m, nil
}

func encodeV2Leaf(l v2Leaf) []byte {
	b := make([]byte, v2LeafSize)
	copy(b[0:4], v2LeafMagic)
	binary.BigEndian.PutUint32(b[4:8], l.NextLeaf)
	copy(b[8:40], l.CertID[:])
	binary.BigEndian.PutUint64(b[40:48], l.LastSequence)
	return b
}

func decodeV2Leaf(b []byte) (v2Leaf, error) {
	var l v2Leaf
	if len(b) != v2LeafSize || string(b[0:4]) != v2LeafMagic {
		return l, ErrInvalid
	}
	l.NextLeaf = binary.BigEndian.Uint32(b[4:8])
	copy(l.CertID[:], b[8:40])
	l.LastSequence = binary.BigEndian.Uint64(b[40:48])
	if l.NextLeaf > 65536 {
		return l, ErrInvalid
	}
	return l, nil
}

func encodeV2Res(r reservation) ([]byte, error) {
	if len(r.Signature) > math.MaxUint16 {
		return nil, ErrInvalid
	}
	b := make([]byte, v2ResHdrSize+len(r.Signature))
	copy(b[0:4], v2ResMagic)
	off := 4
	binary.BigEndian.PutUint64(b[off:off+8], r.Height)
	off += 8
	binary.BigEndian.PutUint32(b[off:off+4], r.Round)
	off += 4
	b[off] = byte(r.Kind)
	off++
	copy(b[off:off+32], r.DocHash[:])
	off += 32
	copy(b[off:off+32], r.CertID[:])
	off += 32
	copy(b[off:off+32], r.Domain[:])
	off += 32
	binary.BigEndian.PutUint64(b[off:off+8], r.Generation)
	off += 8
	binary.BigEndian.PutUint64(b[off:off+8], r.Sequence)
	off += 8
	binary.BigEndian.PutUint64(b[off:off+8], r.Timestamp)
	off += 8
	binary.BigEndian.PutUint32(b[off:off+4], r.Leaf)
	off += 4
	binary.BigEndian.PutUint16(b[off:off+2], uint16(len(r.Signature)))
	off += 2
	copy(b[off:], r.Signature)
	return b, nil
}

func decodeV2Res(b []byte) (reservation, error) {
	var r reservation
	if len(b) < v2ResHdrSize || string(b[0:4]) != v2ResMagic {
		return r, ErrInvalid
	}
	off := 4
	r.Height = binary.BigEndian.Uint64(b[off : off+8])
	off += 8
	r.Round = binary.BigEndian.Uint32(b[off : off+4])
	off += 4
	r.Kind = MsgKind(b[off])
	off++
	copy(r.DocHash[:], b[off:off+32])
	off += 32
	copy(r.CertID[:], b[off:off+32])
	off += 32
	copy(r.Domain[:], b[off:off+32])
	off += 32
	r.Generation = binary.BigEndian.Uint64(b[off : off+8])
	off += 8
	r.Sequence = binary.BigEndian.Uint64(b[off : off+8])
	off += 8
	r.Timestamp = binary.BigEndian.Uint64(b[off : off+8])
	off += 8
	r.Leaf = binary.BigEndian.Uint32(b[off : off+4])
	off += 4
	sigLen := int(binary.BigEndian.Uint16(b[off : off+2]))
	off += 2
	if len(b)-off != sigLen {
		return r, ErrInvalid
	}
	if sigLen > 0 {
		r.Signature = bytes.Clone(b[off:])
	}
	return r, nil
}

// PreSignGuard atomically journals O(1) signing metadata, per-XMSS-key leaf cursors,
// and bounded reservations in persistent storage. A failed completion write leaves
// a permanently burned reservation.
type PreSignGuard struct {
	mu              sync.Mutex
	store           PreSignKV
	candidateID     [20]byte
	synchronized    bool
	pendingHeight   uint64
	pendingMinRound uint32
	poisoned        bool
}

func NewPreSignGuard(store PreSignKV, candidateID [20]byte) *PreSignGuard {
	return &PreSignGuard{store: store, candidateID: candidateID}
}

func (g *PreSignGuard) readMeta(id [20]byte) (meta v2Meta, legacy *signingJournal, err error) {
	if g.store == nil {
		return meta, nil, ErrInvalid
	}
	b, e := g.store.Get(v2MetaKey(id))
	if e != nil {
		return meta, nil, e
	}
	if len(b) > 0 {
		meta, e = decodeV2Meta(b)
		return meta, nil, e
	}
	legacyBytes, e := g.store.Get(id[:])
	if e != nil {
		return meta, nil, e
	}
	if len(legacyBytes) == 0 {
		return meta, nil, nil
	}
	var j signingJournal
	if e = json.Unmarshal(legacyBytes, &j); e != nil {
		return meta, nil, e
	}
	if j.Version != 1 || j.NextLeaf > 65536 {
		return meta, nil, ErrInvalid
	}
	var maxRound uint32
	for _, r := range j.Reservations {
		if r.Height == j.MaxHeight && r.Round > maxRound {
			maxRound = r.Round
		}
	}
	meta = v2Meta{
		MaxHeight:      j.MaxHeight,
		MaxRound:       maxRound,
		Sequence:       j.Sequence,
		Generation:     j.Generation,
		CertID:         j.CertID,
		ActiveNextLeaf: j.NextLeaf,
	}
	if len(j.PublicKey) == 52 {
		copy(meta.PublicKey[:], j.PublicKey)
	}
	return meta, &j, nil
}

func (g *PreSignGuard) readReservation(id [20]byte, legacy *signingJournal, height uint64, round uint32, kind MsgKind) (reservation, bool, error) {
	b, e := g.store.Get(v2ResKey(id, height, round, kind))
	if e != nil {
		return reservation{}, false, e
	}
	if len(b) > 0 {
		res, err := decodeV2Res(b)
		if err != nil {
			return reservation{}, false, err
		}
		return res, true, nil
	}
	if legacy != nil {
		for _, r := range legacy.Reservations {
			if r.Height == height && r.Round == round && r.Kind == kind {
				return r, true, nil
			}
		}
	}
	return reservation{}, false, nil
}

func (g *PreSignGuard) readLeafCursor(id [20]byte, meta v2Meta, pk []byte, legacy *signingJournal) (uint32, bool, error) {
	pkHash := sha256.Sum256(pk)
	b, e := g.store.Get(v2LeafKey(id, pkHash))
	if e != nil {
		return 0, false, e
	}
	if len(b) > 0 {
		rec, err := decodeV2Leaf(b)
		if err != nil {
			return 0, false, err
		}
		return rec.NextLeaf, true, nil
	}
	if meta.Sequence > 0 && bytes.Equal(pk, meta.PublicKey[:]) {
		return meta.ActiveNextLeaf, true, nil
	}
	if legacy != nil && legacy.Sequence > 0 && bytes.Equal(pk, legacy.PublicKey) {
		return legacy.NextLeaf, true, nil
	}
	return 0, false, nil
}

func (g *PreSignGuard) writeOps(puts []PreSignKVOp, deletes [][]byte) error {
	if bs, ok := g.store.(PreSignBatchKV); ok {
		if e := bs.PutBatch(puts, deletes); e != nil {
			g.poisoned = true
			return e
		}
		return nil
	}
	// Non-batch fallback: persist reservations, leaf cursors, and migrated legacy
	// records (puts[1:]) before committing v2Meta (puts[0]) so an interrupted
	// write never hides legacy reservations or leaves an unburned height advance.
	if len(puts) > 1 {
		for _, op := range puts[1:] {
			if e := g.store.Put(op.Key, op.Val); e != nil {
				g.poisoned = true
				return e
			}
		}
	}
	if len(puts) > 0 {
		if e := g.store.Put(puts[0].Key, puts[0].Val); e != nil {
			g.poisoned = true
			return e
		}
	}
	for _, dk := range deletes {
		if e := g.store.Put(dk, nil); e != nil {
			g.poisoned = true
			return e
		}
	}
	return nil
}

type JournalState struct {
	MaxHeight  uint64
	MaxRound   uint32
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
	m, _, e := g.readMeta(id)
	return JournalState{
		MaxHeight:  m.MaxHeight,
		MaxRound:   m.MaxRound,
		Sequence:   m.Sequence,
		Generation: m.Generation,
		CertID:     m.CertID,
		NextLeaf:   m.ActiveNextLeaf,
	}, e
}

func (g *PreSignGuard) Watermark(id [20]byte) (uint64, uint64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	m, _, e := g.readMeta(id)
	return m.MaxHeight, m.Sequence, e
}
func (g *PreSignGuard) Synchronized() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.synchronized
}

// ReadyToSign reports whether the guard is either synchronized with the canonical
// chain tip or recovered cleanly for the single unfinished height H = tip + 1.
func (g *PreSignGuard) ReadyToSign() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.synchronized || g.pendingHeight != 0
}

func (g *PreSignGuard) IsSynchronized(id [20]byte, tipHeight uint64) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if id != g.candidateID {
		return false, ErrInvalid
	}
	m, _, e := g.readMeta(id)
	if e != nil {
		return false, e
	}
	if tipHeight >= m.MaxHeight {
		g.synchronized = true
		g.pendingHeight = 0
		g.pendingMinRound = 0
		return true, nil
	}
	g.synchronized = false
	return false, nil
}

// RecoverPendingHeight permits bounded restart recovery when the local chain
// stopped immediately below the durable signing watermark (tipHeight + 1 == MaxHeight).
// At recovered height H, only exact idempotent retransmissions for rounds <= MaxRound
// and fresh signatures at rounds > MaxRound are permitted until H finalizes.
func (g *PreSignGuard) RecoverPendingHeight(id [20]byte, tipHeight uint64) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if id != g.candidateID {
		return false, ErrInvalid
	}
	m, _, e := g.readMeta(id)
	if e != nil {
		return false, e
	}
	if tipHeight >= m.MaxHeight {
		g.synchronized = true
		g.pendingHeight = 0
		g.pendingMinRound = 0
		return true, nil
	}
	if m.Sequence == 0 || m.CertID == [32]byte{} || tipHeight+1 != m.MaxHeight {
		g.synchronized = false
		g.pendingHeight = 0
		g.pendingMinRound = 0
		return false, ErrWatermark
	}
	g.synchronized = false
	g.pendingHeight = m.MaxHeight
	g.pendingMinRound = m.MaxRound
	return true, nil
}

func (g *PreSignGuard) CheckWatermark(id [20]byte, height uint64) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	m, _, e := g.readMeta(id)
	if e != nil {
		return e
	}
	if height < m.MaxHeight {
		return ErrWatermark
	}
	return nil
}
func (g *PreSignGuard) NextSafeSubtreeSeq(id [20]byte, onChainCursorSeq, registeredMaxSeq, minFloor uint64) (uint64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	m, _, e := g.readMeta(id)
	if e != nil {
		return 0, e
	}
	v := max(m.Sequence, onChainCursorSeq, registeredMaxSeq)
	if minFloor > 0 {
		v = max(v, minFloor-1)
	}
	if v == math.MaxUint64 {
		return 0, ErrSequence
	}
	return v + 1, nil
}

// NextSafeSubtreeSeqForGeneration computes the next safe sequence within a specific generation,
// scoping local and on-chain baselines to that generation and capping sequence jumps to MaxSubtreeSeqJump.
func (g *PreSignGuard) NextSafeSubtreeSeqForGeneration(id [20]byte, generation, onChainCursorGen, onChainCursorSeq, registeredMaxSeq, minFloor uint64) (uint64, error) {
	if generation == 0 || minFloor > MaxSubtreeSeqJump {
		return 0, ErrSequence
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	m, _, e := g.readMeta(id)
	if e != nil {
		return 0, e
	}
	if m.Generation > generation {
		return 0, ErrSequence
	}
	var baseline uint64
	if m.Generation == generation || (m.Generation == 0 && generation == 1 && m.Sequence > 0) {
		baseline = max(baseline, m.Sequence)
	}
	if onChainCursorGen == generation || (onChainCursorGen == 0 && generation == 1 && onChainCursorSeq > 0) {
		baseline = max(baseline, onChainCursorSeq)
	}
	v := max(baseline, registeredMaxSeq)
	if minFloor > 0 {
		v = max(v, minFloor-1)
	}
	if v == math.MaxUint64 {
		return 0, ErrSequence
	}
	next := v + 1
	if next > baseline && next-baseline > MaxSubtreeSeqJump {
		return 0, ErrSequence
	}
	return next, nil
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
	meta, legacy, e := g.readMeta(g.candidateID)
	if e != nil {
		return nil, 0, false, e
	}
	inPendingMode := !g.synchronized && g.pendingHeight != 0 && meta.MaxHeight == g.pendingHeight
	if !g.synchronized && !inPendingMode {
		return nil, 0, false, ErrWatermark
	}
	if height < meta.MaxHeight {
		return nil, 0, false, ErrWatermark
	}
	if inPendingMode && height != g.pendingHeight {
		return nil, 0, false, ErrWatermark
	}

	if existing, found, err := g.readReservation(g.candidateID, legacy, height, round, kind); err != nil {
		return nil, 0, false, err
	} else if found {
		if existing.DocHash != docHash || len(existing.Signature) == 0 || existing.Domain != domain || existing.Timestamp != timestampNano || existing.CertID != certID || existing.Generation != generation || existing.Sequence != subtreeSeq {
			return nil, 0, false, ErrReservation
		}
		return bytes.Clone(existing.Signature), existing.Leaf, true, nil
	}

	if inPendingMode && round <= g.pendingMinRound {
		return nil, 0, false, ErrWatermark
	}

	if meta.Generation > 0 && generation < meta.Generation {
		return nil, 0, false, ErrSequence
	}
	pk := signer.PublicKeyBytes()
	if len(pk) != 52 {
		return nil, 0, false, ErrInvalid
	}
	if generation == meta.Generation || (meta.Generation == 0 && generation == 1 && meta.Sequence > 0) {
		if subtreeSeq < meta.Sequence {
			return nil, 0, false, ErrSequence
		}
		if subtreeSeq == meta.Sequence {
			if certID != meta.CertID || !bytes.Equal(pk, meta.PublicKey[:]) {
				return nil, 0, false, ErrSequence
			}
		} else if meta.Sequence > 0 && subtreeSeq-meta.Sequence > MaxSubtreeSeqJump {
			return nil, 0, false, ErrSequence
		}
	} else if subtreeSeq > MaxSubtreeSeqJump {
		return nil, 0, false, ErrSequence
	}

	leafCursor, _, err := g.readLeafCursor(g.candidateID, meta, pk, legacy)
	if err != nil {
		return nil, 0, false, err
	}
	idx := max(leafCursor, uint32(signer.LastSignedIndex()+1))
	if idx > 65535 {
		return nil, 0, false, xmss.ErrIndexOutOfRange
	}

	nextMeta := meta
	nextMeta.Sequence = subtreeSeq
	nextMeta.Generation = generation
	nextMeta.CertID = certID
	copy(nextMeta.PublicKey[:], pk)
	nextMeta.ActiveNextLeaf = idx + 1
	if height > nextMeta.MaxHeight {
		nextMeta.MaxHeight = height
		nextMeta.MaxRound = round
	} else if height == nextMeta.MaxHeight && round > nextMeta.MaxRound {
		nextMeta.MaxRound = round
	}

	res := reservation{
		Height:     height,
		Round:      round,
		Kind:       kind,
		DocHash:    docHash,
		CertID:     certID,
		Domain:     domain,
		Generation: generation,
		Sequence:   subtreeSeq,
		Timestamp:  timestampNano,
		Leaf:       idx,
	}
	pendingBytes, err := encodeV2Res(res)
	if err != nil {
		return nil, 0, false, err
	}

	var (
		puts          []PreSignKVOp
		deletes       [][]byte
		prevPruneTail = meta.PruneTail
	)
	pkHash := sha256.Sum256(pk)
	puts = append(puts,
		PreSignKVOp{Key: v2LeafKey(g.candidateID, pkHash), Val: encodeV2Leaf(v2Leaf{
			NextLeaf:     idx + 1,
			CertID:       certID,
			LastSequence: subtreeSeq,
		})},
		PreSignKVOp{Key: v2ResKey(g.candidateID, height, round, kind), Val: pendingBytes},
	)
	qVal := make([]byte, v2QueueSize)
	binary.BigEndian.PutUint64(qVal[0:8], height)
	binary.BigEndian.PutUint32(qVal[8:12], round)
	qVal[12] = byte(kind)
	puts = append(puts, PreSignKVOp{Key: v2QueueKey(g.candidateID, nextMeta.PruneTail), Val: qVal})
	nextMeta.PruneTail++

	if legacy != nil {
		var legacyMaxHeight uint64
		if nextMeta.MaxHeight > PreSignReservationRetention {
			legacyMaxHeight = nextMeta.MaxHeight - PreSignReservationRetention
		}
		if len(legacy.PublicKey) == 52 && !bytes.Equal(legacy.PublicKey, pk) {
			lpkHash := sha256.Sum256(legacy.PublicKey)
			puts = append(puts, PreSignKVOp{Key: v2LeafKey(g.candidateID, lpkHash), Val: encodeV2Leaf(v2Leaf{
				NextLeaf:     legacy.NextLeaf,
				CertID:       legacy.CertID,
				LastSequence: legacy.Sequence,
			})})
		}
		for _, lr := range legacy.Reservations {
			if lr.Height < legacyMaxHeight {
				continue
			}
			if lr.Height == height && lr.Round == round && lr.Kind == kind {
				continue
			}
			if encodedLR, merr := encodeV2Res(lr); merr == nil {
				puts = append(puts, PreSignKVOp{Key: v2ResKey(g.candidateID, lr.Height, lr.Round, lr.Kind), Val: encodedLR})
				lqVal := make([]byte, v2QueueSize)
				binary.BigEndian.PutUint64(lqVal[0:8], lr.Height)
				binary.BigEndian.PutUint32(lqVal[8:12], lr.Round)
				lqVal[12] = byte(lr.Kind)
				puts = append(puts, PreSignKVOp{Key: v2QueueKey(g.candidateID, nextMeta.PruneTail), Val: lqVal})
				nextMeta.PruneTail++
			}
		}
		deletes = append(deletes, bytes.Clone(g.candidateID[:]))
	}

	if nextMeta.MaxHeight > PreSignReservationRetention {
		pruneBefore := nextMeta.MaxHeight - PreSignReservationRetention
		for pruned := 0; pruned < v2MaxPrunePerOp && nextMeta.PruneHead < prevPruneTail; pruned++ {
			qk := v2QueueKey(g.candidateID, nextMeta.PruneHead)
			qEntry, qerr := g.store.Get(qk)
			if qerr != nil {
				return nil, 0, false, qerr
			}
			if len(qEntry) != v2QueueSize {
				deletes = append(deletes, qk)
				nextMeta.PruneHead++
				continue
			}
			eh := binary.BigEndian.Uint64(qEntry[0:8])
			if eh >= pruneBefore {
				break
			}
			er := binary.BigEndian.Uint32(qEntry[8:12])
			ek := MsgKind(qEntry[12])
			deletes = append(deletes, v2ResKey(g.candidateID, eh, er, ek), qk)
			nextMeta.PruneHead++
		}
	}

	// Put meta first in puts slice so atomic PutBatch fault injection sees the
	// primary state write and non-batch stores commit puts[1:] before puts[0].
	puts = append([]PreSignKVOp{{Key: v2MetaKey(g.candidateID), Val: encodeV2Meta(nextMeta)}}, puts...)
	if e = g.writeOps(puts, deletes); e != nil {
		return nil, idx, false, e
	}

	sig, e = signer.SignAt(idx, msg)
	if e != nil {
		return nil, idx, false, e
	}
	res.Signature = bytes.Clone(sig)
	completedBytes, err := encodeV2Res(res)
	if err != nil {
		g.poisoned = true
		return nil, idx, false, err
	}
	if e = g.store.Put(v2ResKey(g.candidateID, height, round, kind), completedBytes); e != nil {
		g.poisoned = true
		return nil, idx, false, e
	}
	return sig, idx, false, nil
}

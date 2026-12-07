// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// Package candguard implements IIP-66 candidate guard records and authorization.
package candguard

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"google.golang.org/protobuf/encoding/protowire"
)

var (
	ErrCandidateGuarded        = errors.New("candidate is guarded")
	ErrCandidateNotGuarded     = errors.New("candidate is not guarded")
	ErrDuplicateCandidatePQKey = errors.New("duplicate candidate PQ key")
	ErrGuardMismatch           = errors.New("candidate guard mismatch")
	ErrGuardSignature          = errors.New("invalid candidate guard signature")
	ErrGuardScope              = errors.New("invalid candidate guard scope")
)

// RewardRouting is the immutable reward configuration when routing is locked.
type RewardRouting struct {
	RewardAddress          []byte
	BlockCommissionBps     uint32
	AutoDeposit            bool
	AutoDepositBucketIndex uint64
	EpochCommissionBps     uint32
}

// Guard is the canonical CandidateGuardRecord of IIP-66.
type Guard struct {
	RootAlgID                 pqcrypto.AlgID
	RootPubKey                []byte
	SubRootAlgID              pqcrypto.AlgID
	ConsensusSubRootPK        []byte
	Generation                uint64
	Nonce                     uint64
	MinSubtreeSeqFloor        uint64
	RewardRoutingLocked       bool
	BoundHeight               uint64
	Routing                   *RewardRouting
	ProtectedSelfStakeBuckets []uint64
	HighestSubtreeSeq         uint64
}

func (g *Guard) IsGuarded() bool { return g != nil && len(g.RootPubKey) != 0 }

// StoredSubtreeCert wraps the fixed certificate bytes.
type StoredSubtreeCert struct{ Certificate []byte }

// StoredEpochCheckpoint wraps the fixed checkpoint bytes.
type StoredEpochCheckpoint struct{ Checkpoint []byte }

// ConsensusCursor tracks finalized commits, independently of certificate registration.
type ConsensusCursor struct {
	HighestSubtreeSeq      uint64
	CertID                 [32]byte
	LastFinalizedLeafIndex uint32
	HasFinalizedLeaf       bool
	Generation             uint64
}

// AdvanceCommitCursor accepts only a later tree or a later leaf of the same certificate.
func (c *ConsensusCursor) AdvanceCommitCursor(seq uint64, id [32]byte, leaf uint32) error {
	return c.AdvanceCommitCursorWithGeneration(c.Generation, seq, id, leaf)
}

// AdvanceCommitCursorWithGeneration accepts only a strictly monotonic (generation, seq, leaf)
// triple, resetting the subtree sequence space whenever generation increases.
func (c *ConsensusCursor) AdvanceCommitCursorWithGeneration(gen, seq uint64, id [32]byte, leaf uint32) error {
	if seq == 0 || id == ([32]byte{}) || leaf > 65535 {
		return ErrGuardMismatch
	}
	curGen := c.Generation
	if gen > 0 && curGen == 0 && c.HighestSubtreeSeq > 0 {
		// Treat legacy pre-generation cursor with non-zero seq as generation 1.
		curGen = 1
	}
	if curGen != 0 && gen < curGen {
		return ErrGuardMismatch
	}
	if gen == curGen {
		if seq < c.HighestSubtreeSeq ||
			(seq == c.HighestSubtreeSeq && (id != c.CertID || (c.HasFinalizedLeaf && leaf <= c.LastFinalizedLeafIndex))) {
			return ErrGuardMismatch
		}
	}
	c.Generation, c.HighestSubtreeSeq, c.CertID, c.LastFinalizedLeafIndex, c.HasFinalizedLeaf = gen, seq, id, leaf, true
	return nil
}

// wireField describes one canonical scalar field. Ordered slices avoid map iteration.
type wireField struct {
	n     protowire.Number
	v     uint64
	b     []byte
	bytes bool
}

func uintField(n protowire.Number, v uint64) wireField { return wireField{n: n, v: v} }
func blobField(n protowire.Number, b []byte) wireField { return wireField{n: n, b: b, bytes: true} }
func boolean(v bool) uint64 {
	if v {
		return 1
	}
	return 0
}
func encode(fs ...wireField) []byte {
	var out []byte
	for _, f := range fs {
		if f.bytes {
			if len(f.b) > 0 {
				out = protowire.AppendTag(out, f.n, protowire.BytesType)
				out = protowire.AppendBytes(out, f.b)
			}
		} else if f.v != 0 {
			out = protowire.AppendTag(out, f.n, protowire.VarintType)
			out = protowire.AppendVarint(out, f.v)
		}
	}
	return out
}
func decode(b []byte, types ...protowire.Type) ([]wireField, error) {
	orig := b
	fs := make([]wireField, len(types))
	last := protowire.Number(0)
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 || num <= last || int(num) > len(types) || typ != types[num-1] {
			return nil, fmt.Errorf("candidate guard: invalid field")
		}
		last = num
		b = b[n:]
		f := wireField{n: num, bytes: typ == protowire.BytesType}
		if f.bytes {
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return nil, protowire.ParseError(n)
			}
			f.b = bytes.Clone(v)
			b = b[n:]
		} else {
			v, n := protowire.ConsumeVarint(b)
			if n < 0 {
				return nil, protowire.ParseError(n)
			}
			f.v = v
			b = b[n:]
		}
		fs[num-1] = f
	}
	if !bytes.Equal(orig, encode(fs...)) {
		return nil, fmt.Errorf("candidate guard: non-canonical encoding")
	}
	return fs, nil
}
func validKey(alg pqcrypto.AlgID, pk []byte) bool {
	return alg == pqcrypto.AlgSLHDSA192s && len(pk) == 48 && !bytes.Equal(pk, make([]byte, 48))
}
func (r *RewardRouting) check() error {
	if len(r.RewardAddress) != 20 || bytes.Equal(r.RewardAddress, make([]byte, 20)) || r.BlockCommissionBps > 10000 || r.EpochCommissionBps > 10000 || r.AutoDeposit != (r.AutoDepositBucketIndex > 0) {
		return ErrGuardScope
	}
	return nil
}
func (r *RewardRouting) Serialize() ([]byte, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	return encode(blobField(1, r.RewardAddress), uintField(2, uint64(r.BlockCommissionBps)), uintField(3, boolean(r.AutoDeposit)), uintField(4, r.AutoDepositBucketIndex), uintField(5, uint64(r.EpochCommissionBps))), nil
}
func (r *RewardRouting) Deserialize(b []byte) error {
	f, e := decode(b, 2, 0, 0, 0, 0)
	if e != nil {
		return e
	}
	if f[1].v > 10000 || f[2].v > 1 || f[4].v > 10000 {
		return ErrGuardScope
	}
	out := RewardRouting{f[0].b, uint32(f[1].v), f[2].v == 1, f[3].v, uint32(f[4].v)}
	if e = out.check(); e != nil {
		return e
	}
	*r = out
	return nil
}
func (g *Guard) Serialize() ([]byte, error) {
	if !validKey(g.RootAlgID, g.RootPubKey) || g.Generation == 0 {
		return nil, ErrGuardScope
	}
	if len(g.ConsensusSubRootPK) == 0 {
		if g.SubRootAlgID != 0 {
			return nil, ErrGuardScope
		}
	} else if !validKey(g.SubRootAlgID, g.ConsensusSubRootPK) || bytes.Equal(g.RootPubKey, g.ConsensusSubRootPK) {
		return nil, ErrGuardScope
	}
	if g.RewardRoutingLocked != (g.Routing != nil) {
		return nil, ErrGuardScope
	}
	var routing, indices []byte
	if g.Routing != nil {
		var err error
		routing, err = g.Routing.Serialize()
		if err != nil {
			return nil, err
		}
	}
	for i, index := range g.ProtectedSelfStakeBuckets {
		if i > 0 && index <= g.ProtectedSelfStakeBuckets[i-1] {
			return nil, ErrGuardScope
		}
		indices = binary.BigEndian.AppendUint64(indices, index)
	}
	return encode(uintField(1, uint64(g.RootAlgID)), blobField(2, g.RootPubKey), uintField(3, uint64(g.SubRootAlgID)), blobField(4, g.ConsensusSubRootPK), uintField(5, g.Generation), uintField(6, g.Nonce), uintField(7, g.MinSubtreeSeqFloor), uintField(8, boolean(g.RewardRoutingLocked)), uintField(9, g.BoundHeight), blobField(10, routing), blobField(11, indices), uintField(12, g.HighestSubtreeSeq)), nil
}
func (g *Guard) Deserialize(b []byte) error {
	f, e := decode(b, 0, 2, 0, 2, 0, 0, 0, 0, 0, 2, 2, 0)
	if e != nil {
		return e
	}
	if f[0].v > 0xffffffff || f[2].v > 0xffffffff || f[7].v > 1 || len(f[10].b)%8 != 0 {
		return ErrGuardScope
	}
	out := Guard{RootAlgID: pqcrypto.AlgID(f[0].v), RootPubKey: f[1].b, SubRootAlgID: pqcrypto.AlgID(f[2].v), ConsensusSubRootPK: f[3].b, Generation: f[4].v, Nonce: f[5].v, MinSubtreeSeqFloor: f[6].v, RewardRoutingLocked: f[7].v == 1, BoundHeight: f[8].v, HighestSubtreeSeq: f[11].v}
	if len(f[9].b) > 0 {
		out.Routing = new(RewardRouting)
		if e = out.Routing.Deserialize(f[9].b); e != nil {
			return e
		}
	}
	for b := f[10].b; len(b) > 0; b = b[8:] {
		out.ProtectedSelfStakeBuckets = append(out.ProtectedSelfStakeBuckets, binary.BigEndian.Uint64(b))
	}
	if _, e = out.Serialize(); e != nil {
		return e
	}
	*g = out
	return nil
}
func (s *StoredSubtreeCert) Serialize() ([]byte, error) {
	return encode(blobField(1, s.Certificate)), nil
}
func (s *StoredSubtreeCert) Deserialize(b []byte) error {
	f, e := decode(b, 2)
	if e != nil {
		return e
	}
	s.Certificate = f[0].b
	return nil
}
func (s *StoredEpochCheckpoint) Serialize() ([]byte, error) {
	return encode(blobField(1, s.Checkpoint)), nil
}
func (s *StoredEpochCheckpoint) Deserialize(b []byte) error {
	f, e := decode(b, 2)
	if e != nil {
		return e
	}
	s.Checkpoint = f[0].b
	return nil
}
func (c *ConsensusCursor) Serialize() ([]byte, error) {
	if c.LastFinalizedLeafIndex > 65535 || (!c.HasFinalizedLeaf && c.LastFinalizedLeafIndex != 0) {
		return nil, ErrGuardScope
	}
	var id []byte
	if c.CertID != ([32]byte{}) {
		id = c.CertID[:]
	}
	return encode(uintField(1, c.HighestSubtreeSeq), blobField(2, id), uintField(3, uint64(c.LastFinalizedLeafIndex)), uintField(4, boolean(c.HasFinalizedLeaf)), uintField(5, c.Generation)), nil
}
func (c *ConsensusCursor) Deserialize(b []byte) error {
	f, e := decode(b, 0, 2, 0, 0, 0)
	if e != nil {
		return e
	}
	if (len(f[1].b) != 0 && len(f[1].b) != 32) || f[2].v > 65535 || f[3].v > 1 {
		return ErrGuardScope
	}
	out := ConsensusCursor{HighestSubtreeSeq: f[0].v, LastFinalizedLeafIndex: uint32(f[2].v), HasFinalizedLeaf: f[3].v == 1, Generation: f[4].v}
	copy(out.CertID[:], f[1].b)
	enc, e := out.Serialize()
	if e != nil {
		return e
	}
	if !bytes.Equal(enc, b) {
		return ErrGuardScope
	}
	*c = out
	return nil
}

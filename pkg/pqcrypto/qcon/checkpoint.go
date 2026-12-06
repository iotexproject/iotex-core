// Copyright (c) 2026 IoTeX Foundation
// Licensed under the Apache License, Version 2.0.

package qcon

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
)

// NextEpochCommitteeRoot preserves poll/proposer order; sorting here would change
// the scheduling commitment. Candidate identity must occur exactly once.
func NextEpochCommitteeRoot(members []CommitteeMember) ([32]byte, error) {
	if len(members) != 24 {
		return [32]byte{}, ErrInvalid
	}
	b := binary.BigEndian.AppendUint32(nil, uint32(len(members)))
	seen := make(map[[20]byte]bool, 24)
	ready := 0
	for _, m := range members {
		if seen[m.CandidateID] {
			return [32]byte{}, ErrInvalid
		}
		seen[m.CandidateID] = true
		var (
			gen        uint64
			subRootAlg uint32
			subRootPK  []byte
		)
		if m.HasValidConsensusKey() {
			gen = m.Guard.Generation
			subRootAlg = uint32(m.Guard.SubRootAlgID)
			subRootPK = m.Guard.ConsensusSubRootPK
			ready++
		} else if m.Guard != nil {
			if m.Guard.Generation == 0 || m.Guard.SubRootAlgID != 0 || len(m.Guard.ConsensusSubRootPK) != 0 {
				return [32]byte{}, ErrInvalid
			}
			gen = m.Guard.Generation
		}
		b = append(b, m.CandidateID[:]...)
		b = append(b, m.OperatorAddr[:]...)
		b = append(b, m.RewardAddr[:]...)
		flag := byte(0)
		if m.RewardAddressUpdated {
			flag = 1
		}
		b = append(b, flag)
		b = binary.BigEndian.AppendUint64(b, gen)
		b = binary.BigEndian.AppendUint32(b, subRootAlg)
		b = blob(b, subRootPK)
	}
	if ready < 17 {
		return [32]byte{}, ErrInvalid
	}
	return sha256.Sum256(b), nil
}

type EpochFinalSigner struct {
	CandidateID  [20]byte
	Generation   uint64
	SLHSignature [16224]byte
}
type EpochFinalityCheckpoint struct {
	EpochNum, TerminalHeight                                        uint64
	TerminalBlockHash, EpochStateCommitment, NextEpochCommitteeRoot [32]byte
	Signers                                                         []EpochFinalSigner
}

func (c *EpochFinalityCheckpoint) transcript(domain [32]byte) ([]byte, error) {
	if c == nil || c.TerminalBlockHash == [32]byte{} {
		return nil, ErrInvalid
	}
	b := append([]byte(nil), domain[:]...)
	b = binary.BigEndian.AppendUint64(b, c.EpochNum)
	b = binary.BigEndian.AppendUint64(b, c.TerminalHeight)
	b = append(b, c.TerminalBlockHash[:]...)
	b = append(b, c.EpochStateCommitment[:]...)
	return append(b, c.NextEpochCommitteeRoot[:]...), nil
}
func SignEpochFinal(domain [32]byte, c *EpochFinalityCheckpoint, id [20]byte, generation uint64, key *signer.PrivateKey) (EpochFinalSigner, error) {
	out := EpochFinalSigner{CandidateID: id, Generation: generation}
	if key == nil || generation == 0 || key.PublicKey().Alg() != pqcrypto.AlgSLHDSA192s {
		return out, ErrInvalid
	}
	b, e := c.transcript(domain)
	if e != nil {
		return out, e
	}
	sig, e := key.Sign([]byte(ContextEpochFinal), b)
	if e != nil {
		return out, e
	}
	if !key.PublicKey().Verify([]byte(ContextEpochFinal), b, sig) {
		return out, ErrInvalid
	}
	copy(out.SLHSignature[:], sig)
	return out, nil
}
func VerifyEpochFinalityCheckpoint(domain [32]byte, committee *CommitteeSnapshot, c *EpochFinalityCheckpoint) error {
	if e := committee.Validate(); e != nil {
		return e
	}
	if c == nil || c.EpochNum != committee.Epoch || c.TerminalHeight != committee.EndHeight || len(c.Signers) < 17 || len(c.Signers) > 24 {
		return ErrInvalid
	}
	b, e := c.transcript(domain)
	if e != nil {
		return e
	}
	for i, s := range c.Signers {
		if i > 0 && bytes.Compare(c.Signers[i-1].CandidateID[:], s.CandidateID[:]) >= 0 {
			return ErrInvalid
		}
		m := committee.Member(s.CandidateID)
		if !m.HasValidConsensusKey() || m.Guard.Generation != s.Generation {
			return ErrInvalid
		}
		pk, e := pqcrypto.ParsePublicKey(pqcrypto.AlgSLHDSA192s, m.Guard.ConsensusSubRootPK)
		if e != nil {
			return e
		}
		if !pk.Verify([]byte(ContextEpochFinal), b, s.SLHSignature[:]) {
			return ErrInvalid
		}
	}
	return nil
}
func (c *EpochFinalityCheckpoint) MarshalBinary() ([]byte, error) {
	b, e := c.transcript([32]byte{})
	if e != nil {
		return nil, e
	}
	if len(c.Signers) < 17 || len(c.Signers) > 24 {
		return nil, ErrInvalid
	}
	b = binary.BigEndian.AppendUint32(b[32:], uint32(len(c.Signers)))
	for i, s := range c.Signers {
		if s.Generation == 0 || (i > 0 && bytes.Compare(c.Signers[i-1].CandidateID[:], s.CandidateID[:]) >= 0) {
			return nil, ErrInvalid
		}
		b = append(b, s.CandidateID[:]...)
		b = binary.BigEndian.AppendUint64(b, s.Generation)
		b = append(b, s.SLHSignature[:]...)
	}
	return b, nil
}
func (c *EpochFinalityCheckpoint) UnmarshalBinary(b []byte) error {
	const base = 116
	const entry = 20 + 8 + 16224
	if len(b) < base {
		return ErrInvalid
	}
	n := binary.BigEndian.Uint32(b[112:116])
	if n < 17 || n > 24 || len(b) != base+int(n)*entry {
		return ErrInvalid
	}
	v := EpochFinalityCheckpoint{EpochNum: binary.BigEndian.Uint64(b[:8]), TerminalHeight: binary.BigEndian.Uint64(b[8:16]), TerminalBlockHash: [32]byte(b[16:48]), EpochStateCommitment: [32]byte(b[48:80]), NextEpochCommitteeRoot: [32]byte(b[80:112])}
	for b = b[116:]; len(b) > 0; b = b[entry:] {
		v.Signers = append(v.Signers, EpochFinalSigner{CandidateID: [20]byte(b[:20]), Generation: binary.BigEndian.Uint64(b[20:28]), SLHSignature: [16224]byte(b[28:entry])})
	}
	if _, e := v.MarshalBinary(); e != nil {
		return e
	}
	*c = v
	return nil
}

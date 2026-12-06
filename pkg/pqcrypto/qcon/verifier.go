// Copyright (c) 2026 IoTeX Foundation
// Licensed under the Apache License, Version 2.0.

package qcon

import (
	"bytes"
	"encoding/binary"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/xmss"
)

type CommitteeMember struct {
	CandidateID, OperatorAddr, RewardAddr [20]byte
	RewardAddressUpdated                  bool
	ECDSAPubKey                           crypto.PublicKey
	Guard                                 *candguard.Guard
	SubtreeCerts                          []*SubtreeCert
}

// CommitteeSnapshot is frozen for its epoch. The provider must supply the
// authenticated parent state and immutable keys, never mutable live state.
// RoundInfo resolves the deterministic round and designated proposer for a time.
type CommitteeSnapshot struct {
	Epoch, StartHeight, EndHeight uint64
	Members                       []CommitteeMember
	RoundInfo                     func(height, timestampNano uint64) (round uint32, proposer [20]byte, err error)
}

func (c *CommitteeSnapshot) Member(id [20]byte) *CommitteeMember {
	if c != nil {
		for i := range c.Members {
			if c.Members[i].CandidateID == id {
				return &c.Members[i]
			}
		}
	}
	return nil
}

// MemberByOperator returns the committee member with the matching operator address, or nil.
func (c *CommitteeSnapshot) MemberByOperator(op [20]byte) *CommitteeMember {
	if c != nil {
		for i := range c.Members {
			if c.Members[i].OperatorAddr == op {
				return &c.Members[i]
			}
		}
	}
	return nil
}
func (c *CommitteeSnapshot) Validate() error {
	if c == nil || len(c.Members) != 24 || c.StartHeight > c.EndHeight {
		return ErrInvalid
	}
	ids := make(map[[20]byte]bool)
	ops := make(map[[20]byte]bool)
	keys := make(map[string]bool)
	for _, m := range c.Members {
		if ids[m.CandidateID] || ops[m.OperatorAddr] || m.Guard == nil || m.Guard.Generation == 0 || m.Guard.SubRootAlgID != pqcrypto.AlgSLHDSA192s || len(m.Guard.ConsensusSubRootPK) != 48 || keys[string(m.Guard.ConsensusSubRootPK)] {
			return ErrInvalid
		}
		ids[m.CandidateID] = true
		ops[m.OperatorAddr] = true
		keys[string(m.Guard.ConsensusSubRootPK)] = true
	}
	return nil
}
func (c *CommitteeSnapshot) item(domain [32]byte, height uint64, round uint32, kind MsgKind, ts uint64, doc [32]byte, en EndorsementV2) (xmss.VerifyItem, error) {
	var item xmss.VerifyItem
	if e := VerifyHeightWindow(height, c.StartHeight, c.EndHeight); e != nil {
		return item, e
	}
	if c.RoundInfo == nil {
		return item, ErrInvalid
	}
	r, proposer, e := c.RoundInfo(height, ts)
	if e != nil || r != round || ((kind == MsgKindHeaderMint || kind == MsgKindRoundProposal) && proposer != en.CandidateID) {
		return item, ErrInvalid
	}
	if _, e := en.MarshalBinary(); e != nil {
		return item, e
	}
	if en.TimestampNano != ts {
		return item, ErrInvalid
	}
	m := c.Member(en.CandidateID)
	if m == nil {
		return item, ErrInvalid
	}
	var cert *SubtreeCert
	for _, v := range m.SubtreeCerts {
		if v != nil && v.CertID() == en.CertID {
			if cert != nil {
				return item, ErrInvalid
			}
			cert = v
		}
	}
	if cert == nil || cert.CandidateID != m.CandidateID || cert.SubtreeSeq != en.SubtreeSeq {
		return item, ErrInvalid
	}
	if (cert.SignerRole == SignerRoleRoot && m.Guard.RootAlgID != pqcrypto.AlgSLHDSA192s) || (cert.SignerRole == SignerRoleSubroot && m.Guard.SubRootAlgID != pqcrypto.AlgSLHDSA192s) {
		return item, ErrInvalid
	}
	if e := VerifySubtreeCert(domain, cert, m.Guard.RootPubKey, m.Guard.ConsensusSubRootPK, m.Guard.Generation, m.Guard.MinSubtreeSeqFloor, c.Epoch); e != nil {
		return item, e
	}
	msg, e := VoteMsgTranscript(domain, en.CertID, height, round, kind, ts, doc)
	if e != nil {
		return item, e
	}
	pk, e := xmss.ParsePublicKey(cert.XMSSPubKey[:])
	if e != nil {
		return item, e
	}
	return xmss.VerifyItem{PK: pk, Msg: msg, Sig: en.XMSSSignature[:]}, nil
}
func VerifyVoteStageC(domain [32]byte, c *CommitteeSnapshot, height uint64, round uint32, kind MsgKind, ts uint64, doc [32]byte, en EndorsementV2) error {
	if e := c.Validate(); e != nil {
		return e
	}
	v, e := c.item(domain, height, round, kind, ts, doc, en)
	if e != nil {
		return e
	}
	if !xmss.Verify(v.PK, v.Msg, v.Sig) {
		return ErrInvalid
	}
	return nil
}
func classicalMember(c *CommitteeSnapshot, id [20]byte, pk crypto.PublicKey, digest, sig []byte) bool {
	m := c.Member(id)
	if m == nil || pk == nil || len(pk.Bytes()) != 65 || pk.Address() == nil || !bytes.Equal(pk.Address().Bytes(), m.OperatorAddr[:]) || len(digest) != 32 || len(sig) != 65 {
		return false
	}
	if m.ECDSAPubKey != nil && !bytes.Equal(pk.Bytes(), m.ECDSAPubKey.Bytes()) {
		return false
	}
	return pk.Verify(digest, sig)
}
func VerifyVoteStageB(domain [32]byte, c *CommitteeSnapshot, height uint64, round uint32, kind MsgKind, ts uint64, doc [32]byte, pk crypto.PublicKey, ecdsaVoteDigest, ecdsaSig []byte, en EndorsementV2) error {
	if e := c.Validate(); e != nil {
		return e
	}
	if !classicalMember(c, en.CandidateID, pk, ecdsaVoteDigest, ecdsaSig) {
		return ErrInvalid
	}
	return VerifyVoteStageC(domain, c, height, round, kind, ts, doc, en)
}
func mintRound(c *CommitteeSnapshot, height, ts uint64, id [20]byte) (uint32, error) {
	if c == nil || c.RoundInfo == nil {
		return 0, ErrInvalid
	}
	r, p, e := c.RoundInfo(height, ts)
	if e != nil {
		return 0, e
	}
	if p != id {
		return 0, ErrInvalid
	}
	return r, nil
}
func VerifyHeaderMintStageB(domain [32]byte, c *CommitteeSnapshot, height, ts uint64, core [32]byte, ecdsaSig []byte, pk crypto.PublicKey, en EndorsementV2) error {
	r, e := mintRound(c, height, ts, en.CandidateID)
	if e != nil {
		return e
	}
	return VerifyVoteStageB(domain, c, height, r, MsgKindHeaderMint, ts, core, pk, core[:], ecdsaSig, en)
}
func VerifyHeaderSigV2StageC(domain [32]byte, c *CommitteeSnapshot, height, ts uint64, core [32]byte, id [20]byte, sig HeaderSigV2) error {
	r, e := mintRound(c, height, ts, id)
	if e != nil {
		return e
	}
	return VerifyVoteStageC(domain, c, height, r, MsgKindHeaderMint, ts, core, EndorsementV2{CandidateID: id, HeaderSigV2: sig})
}

// Vote carries all context required to verify a proof independently.
type Vote struct {
	Height       uint64
	Round        uint32
	Kind         MsgKind
	DocumentHash [32]byte
	Endorsement  EndorsementV2
}

func verifyVotes(domain [32]byte, c *CommitteeSnapshot, votes []Vote, workers int) error {
	if e := c.Validate(); e != nil {
		return e
	}
	if len(votes) < 17 || len(votes) > 24 {
		return ErrInvalid
	}
	seen := make(map[[20]byte]bool)
	items := make([]xmss.VerifyItem, len(votes))
	for i, v := range votes {
		if seen[v.Endorsement.CandidateID] {
			return ErrInvalid
		}
		seen[v.Endorsement.CandidateID] = true
		item, e := c.item(domain, v.Height, v.Round, v.Kind, v.Endorsement.TimestampNano, v.DocumentHash, v.Endorsement)
		if e != nil {
			return e
		}
		items[i] = item
	}
	if !xmss.VerifyBatchAll(items, workers) {
		return ErrInvalid
	}
	return nil
}
func VerifyQuorumStageC(domain [32]byte, c *CommitteeSnapshot, height uint64, round uint32, kind MsgKind, doc [32]byte, votes []Vote, workers int) error {
	if kind > MsgKindCommitVote || !validDocument(kind, doc) {
		return ErrInvalid
	}
	for _, v := range votes {
		if v.Height != height || v.Round != round || v.Kind != kind || v.DocumentHash != doc {
			return ErrInvalid
		}
	}
	return verifyVotes(domain, c, votes, workers)
}

// ClassicalVote carries the classical ECDSA endorsement leg for Stage B quorum verification.
type ClassicalVote struct {
	CandidateID   [20]byte
	PubKey        crypto.PublicKey
	Digest        []byte
	Signature     []byte
	TimestampNano uint64
}

// VerifyPrecommitQuorumStageC verifies a Stage C block footer commit quorum.
// All endorsements must resolve to the same round via CommitteeSnapshot.RoundInfo.
func VerifyPrecommitQuorumStageC(domain [32]byte, c *CommitteeSnapshot, height uint64, blkHash [32]byte, ens []EndorsementV2, workers int) error {
	if e := c.Validate(); e != nil {
		return e
	}
	if blkHash == [32]byte{} || len(ens) < 17 || len(ens) > 24 || c.RoundInfo == nil {
		return ErrInvalid
	}
	round, _, err := c.RoundInfo(height, ens[0].TimestampNano)
	if err != nil {
		return ErrInvalid
	}
	votes := make([]Vote, len(ens))
	for i, en := range ens {
		votes[i] = Vote{
			Height:       height,
			Round:        round,
			Kind:         MsgKindCommitVote,
			DocumentHash: blkHash,
			Endorsement:  en,
		}
	}
	return VerifyQuorumStageC(domain, c, height, round, MsgKindCommitVote, blkHash, votes, workers)
}

// VerifyPrecommitQuorumStageB verifies a Stage B dual-signed (ECDSA AND XMSS) block footer commit quorum.
func VerifyPrecommitQuorumStageB(domain [32]byte, c *CommitteeSnapshot, height uint64, blkHash [32]byte, classical []ClassicalVote, ens []EndorsementV2, workers int) error {
	if err := VerifyPrecommitQuorumStageC(domain, c, height, blkHash, ens, workers); err != nil {
		return err
	}
	if len(classical) < 17 || len(classical) > 24 {
		return ErrInvalid
	}
	round, _, err := c.RoundInfo(height, ens[0].TimestampNano)
	if err != nil {
		return ErrInvalid
	}
	pqByCand := make(map[[20]byte]EndorsementV2, len(ens))
	for _, en := range ens {
		pqByCand[en.CandidateID] = en
	}
	seen := make(map[[20]byte]bool, len(classical))
	matched := 0
	for _, cv := range classical {
		if seen[cv.CandidateID] {
			return ErrInvalid
		}
		seen[cv.CandidateID] = true
		if !classicalMember(c, cv.CandidateID, cv.PubKey, cv.Digest, cv.Signature) {
			return ErrInvalid
		}
		r, _, err := c.RoundInfo(height, cv.TimestampNano)
		if err != nil || r != round {
			return ErrInvalid
		}
		if pqEn, ok := pqByCand[cv.CandidateID]; ok && pqEn.TimestampNano == cv.TimestampNano {
			matched++
		}
	}
	if matched < 17 || matched != len(ens) {
		return ErrInvalid
	}
	return nil
}

type Proposal struct {
	Height                     uint64
	Round                      uint32
	BlockHash                  [32]byte
	PolMode                    PolMode
	PolDigest                  [32]byte
	ProofOfLock, ProofOfUnlock []Vote
	Endorsement                EndorsementV2
}

// VerifyProposalStageC verifies transferable evidence. The caller must enforce
// its local lock: a NONE proposal cannot release it, and an unlock proof must
// be strictly newer than that lock's round.
func VerifyProposalStageC(domain [32]byte, c *CommitteeSnapshot, p Proposal, workers int) error {
	var proof []Vote
	switch p.PolMode {
	case PolModeNone:
		if len(p.ProofOfLock)+len(p.ProofOfUnlock) != 0 {
			return ErrInvalid
		}
	case PolModeLockQuorum:
		if len(p.ProofOfUnlock) != 0 {
			return ErrInvalid
		}
		proof = p.ProofOfLock
	case PolModeUnlockQuorum:
		if len(p.ProofOfLock) != 0 {
			return ErrInvalid
		}
		proof = p.ProofOfUnlock
	default:
		return ErrInvalid
	}
	if p.PolMode != PolModeNone {
		if len(proof) == 0 {
			return ErrInvalid
		}
		r := proof[0].Round
		allCommit := true
		for _, v := range proof {
			if v.Height != p.Height || v.Round != r {
				return ErrInvalid
			}
			if p.PolMode == PolModeUnlockQuorum {
				if v.Kind != MsgKindProposalVote || v.DocumentHash != [32]byte{} || r >= p.Round {
					return ErrInvalid
				}
			} else {
				if (v.Kind != MsgKindProposalVote && v.Kind != MsgKindCommitVote) || v.DocumentHash != p.BlockHash {
					return ErrInvalid
				}
			}
			allCommit = allCommit && v.Kind == MsgKindCommitVote
		}
		if p.PolMode == PolModeLockQuorum && r >= p.Round && !allCommit {
			return ErrInvalid
		}
		if e := verifyVotes(domain, c, proof, workers); e != nil {
			return e
		}
	}
	tuples := make([]PolTuple, len(proof))
	for i, v := range proof {
		tuples[i] = PolTuple{v.Endorsement.CandidateID, v.Endorsement.CertID, v.Endorsement.LeafIndex}
	}
	digest, e := ComputePolDigest(p.PolMode, tuples)
	if e != nil {
		return e
	}
	if digest != p.PolDigest {
		return ErrInvalid
	}
	doc, e := RoundProposalDocHash(p.BlockHash, p.PolMode, p.PolDigest)
	if e != nil {
		return e
	}
	r, e := mintRound(c, p.Height, p.Endorsement.TimestampNano, p.Endorsement.CandidateID)
	if e != nil || r != p.Round {
		return ErrInvalid
	}
	return VerifyVoteStageC(domain, c, p.Height, p.Round, MsgKindRoundProposal, p.Endorsement.TimestampNano, doc, p.Endorsement)
}

// AdvanceCursorsFromCommits verifies the entire quorum and stages every update
// before mutating any cursor. The caller persists these with block finalization.
func AdvanceCursorsFromCommits(domain [32]byte, c *CommitteeSnapshot, height uint64, round uint32, doc [32]byte, votes []Vote, cursors map[[20]byte]candguard.ConsensusCursor, workers int) error {
	if cursors == nil {
		return ErrInvalid
	}
	if e := VerifyQuorumStageC(domain, c, height, round, MsgKindCommitVote, doc, votes, workers); e != nil {
		return e
	}
	next := make([]candguard.ConsensusCursor, len(votes))
	for i, v := range votes {
		en := v.Endorsement
		next[i] = cursors[en.CandidateID]
		if e := next[i].AdvanceCommitCursor(en.SubtreeSeq, en.CertID, en.LeafIndex); e != nil {
			return e
		}
	}
	for i, v := range votes {
		cursors[v.Endorsement.CandidateID] = next[i]
	}
	return nil
}

// SignatureLeafIndex reads the canonical XMSS leaf mirror without verification.
func SignatureLeafIndex(sig []byte) (uint32, error) {
	if len(sig) != xmss.SigSize {
		return 0, ErrInvalid
	}
	v := binary.BigEndian.Uint32(sig[:4])
	if v > 65535 {
		return 0, ErrInvalid
	}
	return v, nil
}

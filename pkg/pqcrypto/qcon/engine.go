// Copyright (c) 2026 IoTeX Foundation
// Licensed under the Apache License, Version 2.0.

package qcon

import (
	"bytes"
	"sort"
	"sync"
)

// ConsensusEngine tracks one height's pure-hash lock and quorum transitions.
// Block execution and HEADER_MINT verification must succeed before AcceptProposal.
// It does not sign: every outbound vote still needs the durable PreSignGuard.
type ConsensusEngine struct {
	mu        sync.Mutex
	domain    [32]byte
	committee *CommitteeSnapshot
	height    uint64
	round     uint32
	workers   int
	locked    bool
	lockHash  [32]byte
	lockRound uint32
	proposed  [32]byte
	finalized [32]byte
	votes     []Vote
}
type ConsensusDecision struct {
	Quorum       bool
	Kind         MsgKind
	DocumentHash [32]byte
	Locked       bool
	LockRound    uint32
	Finalized    bool
	Votes        []Vote
}

func NewConsensusEngine(domain [32]byte, c *CommitteeSnapshot, height uint64, workers int) (*ConsensusEngine, error) {
	if e := c.Validate(); e != nil {
		return nil, e
	}
	if e := VerifyHeightWindow(height, c.StartHeight, c.EndHeight); e != nil {
		return nil, e
	}
	return &ConsensusEngine{domain: domain, committee: c, height: height, workers: workers}, nil
}
func (e *ConsensusEngine) AdvanceRound(round uint32) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if round <= e.round || e.finalized != [32]byte{} {
		return ErrInvalid
	}
	e.round = round
	e.proposed = [32]byte{}
	e.votes = nil
	return nil
}
func (e *ConsensusEngine) AcceptProposal(p Proposal) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if p.Height != e.height || p.Round != e.round || e.finalized != [32]byte{} || (e.proposed != [32]byte{} && e.proposed != p.BlockHash) {
		return ErrInvalid
	}
	if err := VerifyProposalStageC(e.domain, e.committee, p, e.workers); err != nil {
		return err
	}
	if e.locked && e.lockHash != p.BlockHash {
		switch p.PolMode {
		case PolModeUnlockQuorum:
			if p.ProofOfUnlock[0].Round <= e.lockRound {
				return ErrInvalid
			}
			e.locked = false
			e.lockHash = [32]byte{}
		case PolModeLockQuorum:
			decided := true
			for _, v := range p.ProofOfLock {
				decided = decided && v.Kind == MsgKindCommitVote
			}
			if !decided && p.ProofOfLock[0].Round <= e.lockRound {
				return ErrInvalid
			}
			e.lockHash = p.BlockHash
			e.lockRound = p.ProofOfLock[0].Round
		default:
			return ErrInvalid
		}
	}
	e.proposed = p.BlockHash
	return nil
}

// AddVote rejects equivocation, counts each candidate once and never mixes rounds
// or topics. Returned quorums are ordered by candidate ID regardless of arrival.
func (e *ConsensusEngine) AddVote(v Vote) (ConsensusDecision, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out ConsensusDecision
	if v.Height != e.height || v.Round != e.round || v.Kind > MsgKindCommitVote || e.finalized != [32]byte{} {
		return out, ErrInvalid
	}
	if v.DocumentHash != [32]byte{} && v.DocumentHash != e.proposed {
		return out, ErrInvalid
	}
	if v.Kind == MsgKindLockVote && v.DocumentHash == [32]byte{} {
		return out, ErrInvalid
	}
	if err := VerifyVoteStageC(e.domain, e.committee, v.Height, v.Round, v.Kind, v.Endorsement.TimestampNano, v.DocumentHash, v.Endorsement); err != nil {
		return out, err
	}
	duplicate := false
	for _, old := range e.votes {
		if old.Kind == v.Kind && old.Endorsement.CandidateID == v.Endorsement.CandidateID {
			if old != v {
				return out, ErrReservation
			}
			duplicate = true
			break
		}
	}
	if !duplicate {
		e.votes = append(e.votes, v)
	}
	var quorum []Vote
	for _, old := range e.votes {
		if old.Kind == v.Kind && old.DocumentHash == v.DocumentHash {
			quorum = append(quorum, old)
		}
	}
	out = ConsensusDecision{Kind: v.Kind, DocumentHash: v.DocumentHash, Locked: e.locked, LockRound: e.lockRound}
	if len(quorum) < 17 {
		return out, nil
	}
	sort.Slice(quorum, func(i, j int) bool {
		return bytes.Compare(quorum[i].Endorsement.CandidateID[:], quorum[j].Endorsement.CandidateID[:]) < 0
	})
	out.Quorum = true
	out.Votes = quorum
	switch v.Kind {
	case MsgKindProposalVote, MsgKindLockVote:
		if v.DocumentHash == [32]byte{} {
			if v.Kind == MsgKindProposalVote && (!e.locked || v.Round > e.lockRound) {
				e.locked = false
				e.lockHash = [32]byte{}
			}
		} else {
			if e.locked && e.lockHash != v.DocumentHash && v.Round <= e.lockRound {
				return ConsensusDecision{}, ErrReservation
			}
			e.locked = true
			e.lockHash = v.DocumentHash
			e.lockRound = v.Round
		}
	case MsgKindCommitVote:
		e.finalized = v.DocumentHash
		out.Finalized = true
	}
	out.Locked = e.locked
	out.LockRound = e.lockRound
	return out, nil
}

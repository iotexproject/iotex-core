// Copyright (c) 2026 IoTeX Foundation
// Licensed under the Apache License, Version 2.0.

package qcon

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"math"
	"sort"
)

type MsgKind uint8

const (
	MsgKindProposalVote  MsgKind = 0x00
	MsgKindLockVote      MsgKind = 0x01
	MsgKindCommitVote    MsgKind = 0x02
	MsgKindHeaderMint    MsgKind = 0x10
	MsgKindRoundProposal MsgKind = 0x11
)

var NilDocumentHash [32]byte

func validDocument(kind MsgKind, h [32]byte) bool {
	switch kind {
	case MsgKindProposalVote, MsgKindLockVote:
		return true
	case MsgKindCommitVote, MsgKindHeaderMint, MsgKindRoundProposal:
		return h != [32]byte{}
	default:
		return false
	}
}
func NormalizeVoteDocumentHash(kind MsgKind, raw []byte) ([32]byte, error) {
	var h [32]byte
	if len(raw) != 32 && !(len(raw) == 0 && (kind == MsgKindProposalVote || kind == MsgKindLockVote)) {
		return h, ErrInvalid
	}
	copy(h[:], raw)
	if !validDocument(kind, h) {
		return [32]byte{}, ErrInvalid
	}
	return h, nil
}

type PolMode uint8

const (
	PolModeNone PolMode = iota
	PolModeLockQuorum
	PolModeUnlockQuorum
)

type PolTuple struct {
	CandidateID [20]byte
	CertID      [32]byte
	LeafIndex   uint32
}

func ComputePolDigest(mode PolMode, tuples []PolTuple) ([32]byte, error) {
	if mode == PolModeNone {
		if len(tuples) != 0 {
			return [32]byte{}, ErrInvalid
		}
		return [32]byte{}, nil
	}
	if (mode != PolModeLockQuorum && mode != PolModeUnlockQuorum) || uint64(len(tuples)) > math.MaxUint32 {
		return [32]byte{}, ErrInvalid
	}
	ts := append([]PolTuple(nil), tuples...)
	sort.Slice(ts, func(i, j int) bool {
		if c := bytes.Compare(ts[i].CandidateID[:], ts[j].CandidateID[:]); c != 0 {
			return c < 0
		}
		if c := bytes.Compare(ts[i].CertID[:], ts[j].CertID[:]); c != 0 {
			return c < 0
		}
		return ts[i].LeafIndex < ts[j].LeafIndex
	})
	b := binary.BigEndian.AppendUint32([]byte{byte(mode)}, uint32(len(ts)))
	for i, t := range ts {
		if t.LeafIndex > 65535 || (i > 0 && ts[i-1].CandidateID == t.CandidateID) {
			return [32]byte{}, ErrInvalid
		}
		b = append(b, t.CandidateID[:]...)
		b = append(b, t.CertID[:]...)
		b = binary.BigEndian.AppendUint32(b, t.LeafIndex)
	}
	return sha256.Sum256(b), nil
}
func RoundProposalDocHash(blockHash [32]byte, mode PolMode, polDigest [32]byte) ([32]byte, error) {
	if blockHash == [32]byte{} || mode > PolModeUnlockQuorum || (mode == PolModeNone && polDigest != [32]byte{}) {
		return [32]byte{}, ErrInvalid
	}
	b := append([]byte(nil), blockHash[:]...)
	b = append(b, byte(mode))
	b = append(b, polDigest[:]...)
	return sha256.Sum256(b), nil
}
func VoteMsgTranscript(domain, certID [32]byte, height uint64, round uint32, kind MsgKind, timestampNano uint64, docHash [32]byte) ([]byte, error) {
	if !validDocument(kind, docHash) || timestampNano > math.MaxInt64 {
		return nil, ErrInvalid
	}
	b := make([]byte, 0, 117)
	b = append(b, domain[:]...)
	b = append(b, certID[:]...)
	b = binary.BigEndian.AppendUint64(b, height)
	b = binary.BigEndian.AppendUint32(b, round)
	b = append(b, byte(kind))
	b = binary.BigEndian.AppendUint64(b, timestampNano)
	return append(b, docHash[:]...), nil
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package candguard

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
)

const (
	SubtreeCertSize          = 16334
	MaxSubtreeSeqJump uint64 = 65536
)

// Certificate is the fixed IIP-66 certificate, independent of protobuf storage.
type Certificate struct {
	Role                                       byte
	CandidateID                                [20]byte
	Generation, Sequence, StartEpoch, EndEpoch uint64
	PublicKey, Signature                       []byte
	ID                                         [32]byte
}

func ParseCertificate(raw []byte) (*Certificate, error) {
	if len(raw) != SubtreeCertSize || raw[0] != 1 || (raw[1] != 1 && raw[1] != 2) || binary.BigEndian.Uint32(raw[2:6]) != 0x30 {
		return nil, ErrGuardScope
	}
	c := &Certificate{Role: raw[1], Generation: binary.BigEndian.Uint64(raw[26:34]), Sequence: binary.BigEndian.Uint64(raw[34:42]), StartEpoch: binary.BigEndian.Uint64(raw[42:50]), EndEpoch: binary.BigEndian.Uint64(raw[50:58]), PublicKey: bytes.Clone(raw[58:110]), Signature: bytes.Clone(raw[110:]), ID: sha256.Sum256(raw)}
	copy(c.CandidateID[:], raw[6:26])
	if c.Sequence == 0 || c.StartEpoch > c.EndEpoch || c.EndEpoch-c.StartEpoch >= 8 || binary.BigEndian.Uint32(c.PublicKey[:4]) != 14 {
		return nil, ErrGuardScope
	}
	return c, nil
}
func VerifyCertificate(domain [32]byte, cur *Guard, id [20]byte, epoch uint64, raw []byte) (*Certificate, error) {
	c, err := ParseCertificate(raw)
	if err != nil {
		return nil, err
	}
	if c.CandidateID != id || c.Generation != cur.Generation || c.Sequence < cur.MinSubtreeSeqFloor || (c.StartEpoch != epoch && (epoch == ^uint64(0) || c.StartEpoch != epoch+1)) {
		return nil, ErrGuardMismatch
	}
	alg, pk := cur.RootAlgID, cur.RootPubKey
	if c.Role == 2 {
		alg, pk = cur.SubRootAlgID, cur.ConsensusSubRootPK
	}
	msg := append(append([]byte(nil), domain[:]...), raw[:110]...)
	if err = verify(alg, pk, "IoTeX-PQ-Subtree-Cert-v1", msg, c.Signature); err != nil {
		return nil, err
	}
	return c, nil
}

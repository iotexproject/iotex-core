// Copyright (c) 2026 IoTeX Foundation
// Licensed under the Apache License, Version 2.0.

package qcon

import (
	"encoding/binary"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/xmss"
	"math"
)

const (
	EndorsementV2Size = 1708
	HeaderSigV2Size   = 1688
)

type HeaderSigV2 struct {
	CertID        [32]byte
	SubtreeSeq    uint64
	LeafIndex     uint32
	TimestampNano uint64
	XMSSSignature [xmss.SigSize]byte
}
type EndorsementV2 struct {
	CandidateID [20]byte
	HeaderSigV2
}

func (h HeaderSigV2) MarshalBinary() ([]byte, error) {
	if h.SubtreeSeq == 0 || h.LeafIndex > 65535 || h.TimestampNano > math.MaxInt64 || binary.BigEndian.Uint32(h.XMSSSignature[:4]) != h.LeafIndex {
		return nil, ErrInvalid
	}
	b := make([]byte, 0, HeaderSigV2Size)
	b = append(b, h.CertID[:]...)
	b = binary.BigEndian.AppendUint64(b, h.SubtreeSeq)
	b = binary.BigEndian.AppendUint32(b, h.LeafIndex)
	b = binary.BigEndian.AppendUint64(b, h.TimestampNano)
	return append(b, h.XMSSSignature[:]...), nil
}
func (h *HeaderSigV2) UnmarshalBinary(b []byte) error {
	if len(b) != HeaderSigV2Size {
		return ErrInvalid
	}
	v := HeaderSigV2{CertID: [32]byte(b[:32]), SubtreeSeq: binary.BigEndian.Uint64(b[32:40]), LeafIndex: binary.BigEndian.Uint32(b[40:44]), TimestampNano: binary.BigEndian.Uint64(b[44:52]), XMSSSignature: [xmss.SigSize]byte(b[52:])}
	if _, e := v.MarshalBinary(); e != nil {
		return e
	}
	*h = v
	return nil
}
func (e EndorsementV2) MarshalBinary() ([]byte, error) {
	b, err := e.HeaderSigV2.MarshalBinary()
	if err != nil {
		return nil, err
	}
	return append(append([]byte(nil), e.CandidateID[:]...), b...), nil
}
func (e *EndorsementV2) UnmarshalBinary(b []byte) error {
	if len(b) != EndorsementV2Size {
		return ErrInvalid
	}
	v := EndorsementV2{CandidateID: [20]byte(b[:20])}
	if err := v.HeaderSigV2.UnmarshalBinary(b[20:]); err != nil {
		return err
	}
	*e = v
	return nil
}

// Copyright (c) 2026 IoTeX Foundation
// Licensed under the Apache License, Version 2.0.

package qcon

import (
	"crypto/sha256"
	"encoding/binary"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/xmss"
)

const (
	SubtreeCertSize         = 16334
	MaxSubtreeEpochs        = 8
	SignerRoleRoot    uint8 = 1
	SignerRoleSubroot uint8 = 2
)

type SubtreeCert struct {
	Version, SignerRole                          uint8
	SubtreeAlgID                                 uint32
	CandidateID                                  [20]byte
	Generation, SubtreeSeq, StartEpoch, EndEpoch uint64
	XMSSPubKey                                   [52]byte
	SLHSignature                                 [16224]byte
}

func (c SubtreeCert) MarshalBinary() ([]byte, error) {
	if c.Version != 1 || (c.SignerRole != 1 && c.SignerRole != 2) || c.SubtreeAlgID != 0x30 || c.SubtreeSeq == 0 || c.Generation == 0 || c.StartEpoch > c.EndEpoch || c.EndEpoch-c.StartEpoch >= MaxSubtreeEpochs || binary.BigEndian.Uint32(c.XMSSPubKey[:4]) != xmss.OID_XMSS_SHA2_16_192 {
		return nil, ErrInvalid
	}
	b := binary.BigEndian.AppendUint32([]byte{c.Version, c.SignerRole}, c.SubtreeAlgID)
	b = append(b, c.CandidateID[:]...)
	for _, v := range []uint64{c.Generation, c.SubtreeSeq, c.StartEpoch, c.EndEpoch} {
		b = binary.BigEndian.AppendUint64(b, v)
	}
	b = append(b, c.XMSSPubKey[:]...)
	return append(b, c.SLHSignature[:]...), nil
}
func ParseSubtreeCert(b []byte) (*SubtreeCert, error) {
	if len(b) != SubtreeCertSize {
		return nil, ErrInvalid
	}
	c := &SubtreeCert{Version: b[0], SignerRole: b[1], SubtreeAlgID: binary.BigEndian.Uint32(b[2:6]), CandidateID: [20]byte(b[6:26]), Generation: binary.BigEndian.Uint64(b[26:34]), SubtreeSeq: binary.BigEndian.Uint64(b[34:42]), StartEpoch: binary.BigEndian.Uint64(b[42:50]), EndEpoch: binary.BigEndian.Uint64(b[50:58]), XMSSPubKey: [52]byte(b[58:110]), SLHSignature: [16224]byte(b[110:])}
	if _, err := c.MarshalBinary(); err != nil {
		return nil, err
	}
	return c, nil
}
func (c SubtreeCert) CertID() [32]byte {
	b, err := c.MarshalBinary()
	if err != nil {
		return [32]byte{}
	}
	return sha256.Sum256(b)
}
func IssueSubtreeCert(domain [32]byte, c SubtreeCert, key *signer.PrivateKey) (*SubtreeCert, error) {
	if key == nil || key.PublicKey().Alg() != pqcrypto.AlgSLHDSA192s {
		return nil, ErrInvalid
	}
	b, err := c.MarshalBinary()
	if err != nil {
		return nil, err
	}
	msg := append(append([]byte(nil), domain[:]...), b[:110]...)
	sig, err := key.Sign([]byte(ContextSubtreeCert), msg)
	if err != nil {
		return nil, err
	}
	if !key.PublicKey().Verify([]byte(ContextSubtreeCert), msg, sig) {
		return nil, ErrInvalid
	}
	copy(c.SLHSignature[:], sig)
	return &c, nil
}
func VerifySubtreeCert(domain [32]byte, c *SubtreeCert, rootPubKey, consensusSubRootPK []byte, generation, minSubtreeSeqFloor, epoch uint64) error {
	if c == nil {
		return ErrInvalid
	}
	b, err := c.MarshalBinary()
	if err != nil {
		return err
	}
	if c.Generation != generation || c.SubtreeSeq < minSubtreeSeqFloor || epoch < c.StartEpoch || epoch > c.EndEpoch {
		return ErrInvalid
	}
	raw := rootPubKey
	if c.SignerRole == SignerRoleSubroot {
		raw = consensusSubRootPK
	}
	pk, err := pqcrypto.ParsePublicKey(pqcrypto.AlgSLHDSA192s, raw)
	if err != nil {
		return err
	}
	if !pk.Verify([]byte(ContextSubtreeCert), append(append([]byte(nil), domain[:]...), b[:110]...), c.SLHSignature[:]) {
		return ErrInvalid
	}
	return nil
}
func VerifyHeightWindow(height, startHeight, endHeight uint64) error {
	if startHeight > endHeight || height < startHeight || height > endHeight {
		return ErrInvalid
	}
	return nil
}

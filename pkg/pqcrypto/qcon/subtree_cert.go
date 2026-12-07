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
	SubtreeCertSize          = 16334
	MaxSubtreeEpochs         = 8
	MaxSubtreeSeqJump uint64 = 65536
	SignerRoleRoot    uint8  = 1
	SignerRoleSubroot uint8  = 2
	subtreeCertHdrLen        = 110
)

type SubtreeCert struct {
	Version, SignerRole                          uint8
	SubtreeAlgID                                 uint32
	CandidateID                                  [20]byte
	Generation, SubtreeSeq, StartEpoch, EndEpoch uint64
	XMSSPubKey                                   [52]byte
	SLHSignature                                 [16224]byte
}

func (c SubtreeCert) validFields() bool {
	return c.Version == 1 &&
		(c.SignerRole == SignerRoleRoot || c.SignerRole == SignerRoleSubroot) &&
		c.SubtreeAlgID == 0x30 &&
		c.SubtreeSeq != 0 &&
		c.Generation != 0 &&
		c.StartEpoch <= c.EndEpoch &&
		c.EndEpoch-c.StartEpoch < MaxSubtreeEpochs &&
		binary.BigEndian.Uint32(c.XMSSPubKey[:4]) == xmss.OID_XMSS_SHA2_16_192
}

func (c SubtreeCert) appendHeader(dst []byte) []byte {
	dst = append(dst, c.Version, c.SignerRole)
	dst = binary.BigEndian.AppendUint32(dst, c.SubtreeAlgID)
	dst = append(dst, c.CandidateID[:]...)
	dst = binary.BigEndian.AppendUint64(dst, c.Generation)
	dst = binary.BigEndian.AppendUint64(dst, c.SubtreeSeq)
	dst = binary.BigEndian.AppendUint64(dst, c.StartEpoch)
	dst = binary.BigEndian.AppendUint64(dst, c.EndEpoch)
	return append(dst, c.XMSSPubKey[:]...)
}

func (c SubtreeCert) MarshalBinary() ([]byte, error) {
	if !c.validFields() {
		return nil, ErrInvalid
	}
	b := make([]byte, 0, SubtreeCertSize)
	b = c.appendHeader(b)
	return append(b, c.SLHSignature[:]...), nil
}
func ParseSubtreeCert(b []byte) (*SubtreeCert, error) {
	if len(b) != SubtreeCertSize {
		return nil, ErrInvalid
	}
	c := &SubtreeCert{Version: b[0], SignerRole: b[1], SubtreeAlgID: binary.BigEndian.Uint32(b[2:6]), CandidateID: [20]byte(b[6:26]), Generation: binary.BigEndian.Uint64(b[26:34]), SubtreeSeq: binary.BigEndian.Uint64(b[34:42]), StartEpoch: binary.BigEndian.Uint64(b[42:50]), EndEpoch: binary.BigEndian.Uint64(b[50:58]), XMSSPubKey: [52]byte(b[58:110]), SLHSignature: [16224]byte(b[110:])}
	if !c.validFields() {
		return nil, ErrInvalid
	}
	return c, nil
}
func (c SubtreeCert) CertID() [32]byte {
	if !c.validFields() {
		return [32]byte{}
	}
	var hdrBuf [subtreeCertHdrLen]byte
	hdr := c.appendHeader(hdrBuf[:0])
	h := sha256.New()
	_, _ = h.Write(hdr)
	_, _ = h.Write(c.SLHSignature[:])
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}
func IssueSubtreeCert(domain [32]byte, c SubtreeCert, key *signer.PrivateKey) (*SubtreeCert, error) {
	if key == nil || key.PublicKey().Alg() != pqcrypto.AlgSLHDSA192s || !c.validFields() {
		return nil, ErrInvalid
	}
	var msgBuf [32 + subtreeCertHdrLen]byte
	msg := append(msgBuf[:0], domain[:]...)
	msg = c.appendHeader(msg)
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
	_, err := verifyAndParseSubtreeCert(domain, c, rootPubKey, consensusSubRootPK, generation, minSubtreeSeqFloor, epoch)
	return err
}

func verifyAndParseSubtreeCert(domain [32]byte, c *SubtreeCert, rootPubKey, consensusSubRootPK []byte, generation, minSubtreeSeqFloor, epoch uint64) (*xmss.PublicKey, error) {
	if c == nil || !c.validFields() {
		return nil, ErrInvalid
	}
	if c.Generation != generation || c.SubtreeSeq < minSubtreeSeqFloor || epoch < c.StartEpoch || epoch > c.EndEpoch {
		return nil, ErrInvalid
	}
	raw := rootPubKey
	if c.SignerRole == SignerRoleSubroot {
		raw = consensusSubRootPK
	}
	if len(raw) != 48 {
		if _, err := pqcrypto.ParsePublicKey(pqcrypto.AlgSLHDSA192s, raw); err != nil {
			return nil, err
		}
		return nil, ErrInvalid
	}
	var rawPK [48]byte
	copy(rawPK[:], raw)
	certID := c.CertID()
	if cachedPK, ok := lookupVerifiedSubtreeCert(domain, rawPK, certID); ok {
		return cachedPK, nil
	}
	pk, err := pqcrypto.ParsePublicKey(pqcrypto.AlgSLHDSA192s, raw)
	if err != nil {
		return nil, err
	}
	var msgBuf [32 + subtreeCertHdrLen]byte
	msg := append(msgBuf[:0], domain[:]...)
	msg = c.appendHeader(msg)
	certSLHVerifyCount.Add(1)
	if !pk.Verify([]byte(ContextSubtreeCert), msg, c.SLHSignature[:]) {
		return nil, ErrInvalid
	}
	xmssPK, err := xmss.ParsePublicKey(c.XMSSPubKey[:])
	if err != nil {
		return nil, err
	}
	storeVerifiedSubtreeCert(domain, rawPK, certID, xmssPK)
	return xmssPK, nil
}
func VerifyHeightWindow(height, startHeight, endHeight uint64) error {
	if startHeight > endHeight || height < startHeight || height > endHeight {
		return ErrInvalid
	}
	return nil
}

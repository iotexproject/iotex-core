// Copyright (c) 2026 IoTeX Foundation
// Licensed under the Apache License, Version 2.0.

package rolldpos

import (
	"errors"
	"math"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/xmss"
)

var ErrQConWireUnavailable = errors.New("IIP-66 requires canonical proposal and footer transport")

// QConLocalSigner is exclusive to one local candidate. ResumeHeight is the first
// height permitted by the authenticated startup recovery horizon. Zero means
// recovery has not established a safe horizon and signing remains disabled.
type QConLocalSigner struct {
	CandidateID  [20]byte
	Certificate  *qcon.SubtreeCert
	Signer       *xmss.RAMTreeSigner
	PreSignGuard *qcon.PreSignGuard
	ResumeHeight uint64
}

// QConConfig supplies fork heights and authenticated epoch snapshots without
// extending ChainManager. Heights are explicit; this option chooses no fork.
// The wire activation gate remains closed until proposal/footer protobuf fields
// and context-aware block header decoding are available.
type QConConfig struct {
	QConStageAHeight, QConDualHeight, QConPureHeight uint64
	QConDomain                                       [32]byte
	CommitteeProvider                                func(height uint64) (*qcon.CommitteeSnapshot, error)
	LocalSigners                                     []*QConLocalSigner
}

func WithQConConfig(cfg QConConfig) Option {
	return func(ctx *rollDPoSCtx) {
		copy := cfg
		copy.LocalSigners = append([]*QConLocalSigner(nil), cfg.LocalSigners...)
		ctx.qconConfig = &copy
	}
}
func (c *QConConfig) validate() error {
	if c == nil {
		return nil
	}
	if c.QConStageAHeight > c.QConDualHeight || c.QConDualHeight > c.QConPureHeight || c.CommitteeProvider == nil {
		return qcon.ErrInvalid
	}
	seen := make(map[[20]byte]bool)
	for _, s := range c.LocalSigners {
		if s == nil || seen[s.CandidateID] || s.Certificate == nil || s.Signer == nil || s.Certificate.CandidateID != s.CandidateID || s.Signer.OID() != xmss.OID_XMSS_SHA2_16_192 || s.Certificate.XMSSPubKey != [52]byte(s.Signer.PublicKeyBytes()) {
			return qcon.ErrInvalid
		}
		seen[s.CandidateID] = true
	}
	return nil
}
func (ctx *rollDPoSCtx) qconActive(height uint64) bool {
	return ctx.qconConfig != nil && ctx.qconConfig.QConDualHeight != math.MaxUint64 && height >= ctx.qconConfig.QConDualHeight
}
func (ctx *rollDPoSCtx) qconPure(height uint64) bool {
	return ctx.qconActive(height) && ctx.qconConfig.QConPureHeight != math.MaxUint64 && height >= ctx.qconConfig.QConPureHeight
}
func (ctx *rollDPoSCtx) startQCon() error {
	if ctx.qconConfig == nil {
		return nil
	}
	if e := ctx.qconConfig.validate(); e != nil {
		return e
	}
	for _, s := range ctx.qconConfig.LocalSigners {
		// The consensus DB has already been opened by Start. Never silently replace
		// missing durable signing state with a memory store on a validator.
		if ctx.eManagerDB == nil {
			return errors.New("IIP-66 signing requires consensus DB")
		}
		s.PreSignGuard = qcon.NewPreSignGuard(qcon.NewKVStorePreSignStore(ctx.eManagerDB, "qcon-presign-v1"), s.CandidateID)
		if _, e := s.PreSignGuard.IsSynchronized(s.CandidateID, ctx.chain.TipHeight()); e != nil {
			return e
		}
	}
	return nil
}

// SignQCon reserves the leaf synchronously for any of the five message kinds.
// This is a signing primitive, not a replacement for local round-lock checks.
func (ctx *rollDPoSCtx) SignQCon(id [20]byte, height uint64, round uint32, kind qcon.MsgKind, ts uint64, doc [32]byte) (qcon.EndorsementV2, bool, error) {
	ctx.mutex.Lock()
	defer ctx.mutex.Unlock()
	var out qcon.EndorsementV2
	if !ctx.qconActive(height) {
		return out, false, qcon.ErrInvalid
	}
	for _, s := range ctx.qconConfig.LocalSigners {
		if s.CandidateID != id {
			continue
		}
		if s.ResumeHeight == 0 || height < s.ResumeHeight || s.PreSignGuard == nil {
			return out, false, qcon.ErrWatermark
		}
		committee, e := ctx.qconConfig.CommitteeProvider(height)
		if e != nil {
			return out, false, e
		}
		if e = committee.Validate(); e != nil {
			return out, false, e
		}
		m := committee.Member(id)
		if m == nil {
			return out, false, qcon.ErrInvalid
		}
		cert := s.Certificate
		if e = qcon.VerifyHeightWindow(height, committee.StartHeight, committee.EndHeight); e != nil {
			return out, false, e
		}
		if e = qcon.VerifySubtreeCert(ctx.qconConfig.QConDomain, cert, m.Guard.RootPubKey, m.Guard.ConsensusSubRootPK, m.Guard.Generation, m.Guard.MinSubtreeSeqFloor, committee.Epoch); e != nil {
			return out, false, e
		}
		registered := false
		for _, c := range m.SubtreeCerts {
			if c != nil && c.CertID() == cert.CertID() {
				registered = true
				break
			}
		}
		if !registered {
			return out, false, qcon.ErrInvalid
		}
		sig, idx, re, e := s.PreSignGuard.PreSignReserveAndSign(s.Signer, cert.CertID(), cert.Generation, cert.SubtreeSeq, height, round, kind, ts, doc, ctx.qconConfig.QConDomain)
		if e != nil {
			return out, false, e
		}
		out = qcon.EndorsementV2{CandidateID: id, HeaderSigV2: qcon.HeaderSigV2{CertID: cert.CertID(), SubtreeSeq: cert.SubtreeSeq, LeafIndex: idx, TimestampNano: ts}}
		copy(out.XMSSSignature[:], sig)
		return out, re, nil
	}
	return out, false, qcon.ErrInvalid
}

// VerifyQConVote dispatches strictly by height. Stage C rejects classical data;
// Stage B requires both signatures. Callers derive the classical digest from the
// actual vote document and timestamp before calling this primitive.
func (ctx *rollDPoSCtx) VerifyQConVote(v qcon.Vote, pk crypto.PublicKey, digest, sig []byte) error {
	if !ctx.qconActive(v.Height) {
		return qcon.ErrInvalid
	}
	c, e := ctx.qconConfig.CommitteeProvider(v.Height)
	if e != nil {
		return e
	}
	if ctx.qconPure(v.Height) {
		if pk != nil || len(digest) != 0 || len(sig) != 0 {
			return qcon.ErrInvalid
		}
		return qcon.VerifyVoteStageC(ctx.qconConfig.QConDomain, c, v.Height, v.Round, v.Kind, v.Endorsement.TimestampNano, v.DocumentHash, v.Endorsement)
	}
	return qcon.VerifyVoteStageB(ctx.qconConfig.QConDomain, c, v.Height, v.Round, v.Kind, v.Endorsement.TimestampNano, v.DocumentHash, pk, digest, sig, v.Endorsement)
}

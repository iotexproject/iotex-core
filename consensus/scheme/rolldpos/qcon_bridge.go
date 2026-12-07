// Copyright (c) 2026 IoTeX Foundation
// Licensed under the Apache License, Version 2.0.

package rolldpos

import (
	"bytes"
	"encoding/binary"
	"math"
	"sort"
	"time"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/filedao"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/endorsement"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/xmss"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
	"github.com/iotexproject/iotex-core/v2/state"
)

// ConsensusCursorStore persists and loads finalized IIP-66 consensus cursors across restarts.
type ConsensusCursorStore interface {
	PutQConConsensusCursor(candID [20]byte, data []byte) error
	QConConsensusCursor(candID [20]byte) ([]byte, error)
}

type qconCanonicalStateStore interface {
	PutQConCanonicalState(data []byte) error
	QConCanonicalState() ([]byte, error)
}

const _qconCanonicalStateMagic = "QCS1"

type qconCanonicalState struct {
	Height  uint64
	TipHash hash.Hash256
	Cursors map[[20]byte]candguard.ConsensusCursor
}

type qconCursorHeightStore interface {
	PutQConCursorHeight(canonical bool, height uint64) error
	QConCursorHeight(canonical bool) (uint64, error)
}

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
type QConConfig struct {
	QConStageAHeight, QConDualHeight, QConPureHeight uint64
	QConDomain                                       [32]byte
	QConAutoSynchronize                              bool
	CommitteeProvider                                func(height uint64) (*qcon.CommitteeSnapshot, error)
	EpochCheckpointProvider                          func(height uint64, blkHash [32]byte, committee *qcon.CommitteeSnapshot) (*qcon.EpochFinalityCheckpoint, error)
	CursorStore                                      ConsensusCursorStore
	LocalSigners                                     []*QConLocalSigner
}

func WithQConConfig(cfg QConConfig) Option {
	return func(ctx *rollDPoSCtx) {
		copy := cfg
		copy.LocalSigners = append([]*QConLocalSigner(nil), cfg.LocalSigners...)
		ctx.qconConfig = &copy
		if ctx.roundCalc != nil {
			ctx.roundCalc.qconEnabled = true
			ctx.roundCalc.qconDualHeight = cfg.QConDualHeight
			ctx.roundCalc.qconPureHeight = cfg.QConPureHeight
		}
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
	lockUnreadable := false
	if ctx.eManagerDB != nil {
		switch buf, err := ctx.eManagerDB.Get(_eManagerNS, _lockStateKey); errors.Cause(err) {
		case nil:
			if _, derr := deserializeLockState(buf); derr != nil {
				lockUnreadable = true
			}
		case db.ErrNotExist:
		default:
			lockUnreadable = true
		}
	}
	return ctx.startQConWithLockState(lockUnreadable)
}

func (ctx *rollDPoSCtx) startQConWithLockState(lockUnreadable bool) error {
	if ctx.qconConfig == nil {
		return nil
	}
	if e := ctx.qconConfig.validate(); e != nil {
		return e
	}
	if ctx.roundCalc != nil {
		ctx.roundCalc.qconEnabled = true
		ctx.roundCalc.qconDualHeight = ctx.qconConfig.QConDualHeight
		ctx.roundCalc.qconPureHeight = ctx.qconConfig.QConPureHeight
	}
	if ctx.qconCursors == nil {
		ctx.qconCursors = make(map[[20]byte]candguard.ConsensusCursor)
	}
	tip := ctx.chain.TipHeight()
	if err := ctx.recoverQConCursors(tip); err != nil {
		return err
	}
	for _, s := range ctx.qconConfig.LocalSigners {
		// The consensus DB has already been opened by Start. Never silently replace
		// missing durable signing state with a memory store on a validator.
		if ctx.eManagerDB == nil {
			return errors.New("IIP-66 signing requires consensus DB")
		}
		s.PreSignGuard = qcon.NewPreSignGuard(qcon.NewKVStorePreSignStore(ctx.eManagerDB, "qcon-presign-v1"), s.CandidateID)
		synced, e := s.PreSignGuard.IsSynchronized(s.CandidateID, tip)
		if e != nil {
			return e
		}
		if e := ctx.authenticateLocalSignerStartup(s, tip); e != nil {
			return e
		}
		if !synced {
			js, e := s.PreSignGuard.State(s.CandidateID)
			if e != nil {
				return e
			}
			if js.Sequence > 0 && tip+1 == js.MaxHeight {
				if lockUnreadable {
					return errors.New("unreadable consensus lock precludes pending-height recovery")
				}
				if _, e := s.PreSignGuard.RecoverPendingHeight(s.CandidateID, tip); e != nil {
					return e
				}
			}
		}
	}
	if ctx.qconConfig.CommitteeProvider != nil && ctx.qconActive(tip+1) {
		_, _ = ctx.qconConfig.CommitteeProvider(tip + 1)
	}
	return nil
}

func (ctx *rollDPoSCtx) authenticateLocalSignerStartup(s *QConLocalSigner, tip uint64) error {
	js, err := s.PreSignGuard.State(s.CandidateID)
	if err != nil {
		return err
	}
	if js.Sequence > 0 {
		if s.Certificate.Generation < js.Generation {
			return qcon.ErrSequence
		}
		if s.Certificate.Generation == js.Generation || (js.Generation == 0 && s.Certificate.Generation == 1) {
			if s.Certificate.SubtreeSeq < js.Sequence {
				return qcon.ErrSequence
			}
			if s.Certificate.SubtreeSeq == js.Sequence && js.CertID != s.Certificate.CertID() {
				return qcon.ErrSequence
			}
		}
	}
	checkCursor := func(cursor candguard.ConsensusCursor) error {
		if cursor.HighestSubtreeSeq == 0 {
			return nil
		}
		curGen := cursor.Generation
		if curGen == 0 {
			curGen = 1
		}
		if s.Certificate.Generation < curGen {
			return qcon.ErrSequence
		}
		if s.Certificate.Generation > curGen {
			return nil
		}
		if s.Certificate.SubtreeSeq < cursor.HighestSubtreeSeq {
			return qcon.ErrSequence
		}
		if s.Certificate.SubtreeSeq == cursor.HighestSubtreeSeq && cursor.HasFinalizedLeaf {
			jsSameGen := js.Generation == s.Certificate.Generation || (js.Generation == 0 && s.Certificate.Generation == 1)
			if !jsSameGen || js.Sequence < cursor.HighestSubtreeSeq ||
				(js.Sequence == cursor.HighestSubtreeSeq && (js.CertID != cursor.CertID || js.NextLeaf <= cursor.LastFinalizedLeafIndex)) {
				return qcon.ErrWatermark
			}
		}
		return nil
	}

	if sr, err := ctx.chain.StateReader(); err == nil && sr != nil {
		cursor, cerr := staking.ReadConsensusCursor(sr, s.CandidateID)
		if cerr != nil && errors.Cause(cerr) != state.ErrStateNotExist && !errors.Is(cerr, state.ErrStateNotExist) {
			return cerr
		}
		if cursor != nil {
			if err := checkCursor(cursor.ConsensusCursor); err != nil {
				return err
			}
		}
		if guardRec, gerr := staking.ReadCandidateGuard(sr, s.CandidateID); gerr == nil && guardRec != nil {
			if s.Certificate.SubtreeSeq < guardRec.Guard.MinSubtreeSeqFloor {
				return qcon.ErrSequence
			}
		} else if gerr != nil && errors.Cause(gerr) != state.ErrStateNotExist && !errors.Is(gerr, state.ErrStateNotExist) {
			return gerr
		}
	}
	if durableCursor, found, err := ctx.readDurableQConCursor(s.CandidateID); err != nil {
		return err
	} else if found {
		if err := checkCursor(durableCursor); err != nil {
			return err
		}
	}
	if canonState, found, err := ctx.readCanonicalQConState(); err != nil {
		return err
	} else if found {
		if err := checkCursor(canonState.Cursors[s.CandidateID]); err != nil {
			return err
		}
	}

	if tip > 0 && ctx.qconActive(tip) {
		if js.Sequence == 0 && s.ResumeHeight == 0 {
			return errors.New("cannot auto-synchronize IIP-66 signer on live QCon chain with empty signing journal: certify a fresh subtree and establish recovery horizon")
		}
		if js.Sequence == 0 && s.ResumeHeight <= tip {
			return qcon.ErrWatermark
		}
		if err := ctx.verifySignerAgainstChainHistory(s, js, tip); err != nil {
			return err
		}
	}

	if ctx.qconConfig.QConAutoSynchronize && s.ResumeHeight == 0 {
		s.ResumeHeight = max(1, js.MaxHeight, tip+1)
	}
	return nil
}

func (ctx *rollDPoSCtx) refreshQConSynchronizedLocked() {
	if ctx.qconConfig == nil || ctx.chain == nil {
		return
	}
	tipHeight := ctx.chain.TipHeight()
	for _, s := range ctx.qconConfig.LocalSigners {
		if s != nil && s.PreSignGuard != nil && !s.PreSignGuard.Synchronized() {
			_, _ = s.PreSignGuard.IsSynchronized(s.CandidateID, tipHeight)
		}
	}
}

func (ctx *rollDPoSCtx) verifySignerAgainstChainHistory(s *QConLocalSigner, js qcon.JournalState, tip uint64) error {
	blkReader, ok := ctx.chain.(interface {
		BlockHeaderByHeight(uint64) (*block.Header, error)
		BlockFooterByHeight(uint64) (*block.Footer, error)
	})
	if !ok {
		return errors.New("chain reader cannot inspect committed QCon block headers and footers")
	}
	startH := ctx.qconConfig.QConDualHeight
	if startH == 0 {
		startH = 1
	}
	if js.MaxHeight > startH {
		startH = js.MaxHeight
	}
	certSeq := s.Certificate.SubtreeSeq
	certGen := s.Certificate.Generation
	histGenCache := make(map[uint64]uint64)
	histMemberGen := func(h uint64) (uint64, bool) {
		if g, ok := histGenCache[h]; ok {
			return g, g > 0
		}
		if ctx.qconConfig == nil || ctx.qconConfig.CommitteeProvider == nil {
			return 0, false
		}
		c, cerr := ctx.qconConfig.CommitteeProvider(h)
		if cerr != nil || c == nil {
			return 0, false
		}
		m := c.Member(s.CandidateID)
		if m == nil || m.Guard == nil || m.Guard.Generation == 0 {
			return 0, false
		}
		histGenCache[h] = m.Guard.Generation
		return m.Guard.Generation, true
	}
	checkEndorsement := func(h uint64, seq uint64, leaf uint32) error {
		histGen, hasGen := histMemberGen(h)
		if hasGen {
			if histGen > certGen {
				return qcon.ErrSequence
			}
			if histGen < certGen {
				return nil
			}
		}
		if seq > certSeq {
			return qcon.ErrSequence
		}
		if seq == certSeq {
			jsSameGen := !hasGen || js.Generation == certGen || (js.Generation == 0 && certGen == 1)
			if !jsSameGen || js.Sequence < seq || (js.Sequence == seq && js.NextLeaf <= leaf) {
				return qcon.ErrWatermark
			}
		}
		return nil
	}
	for h := startH; h <= tip; h++ {
		hdr, err := blkReader.BlockHeaderByHeight(h)
		if err != nil {
			return errors.Wrapf(err, "failed to read committed block header at height %d during signer startup verification", h)
		}
		if hdr == nil {
			return errors.Errorf("missing block header at committed height %d during signer startup verification", h)
		}
		if cid, hasID := hdr.ProducerCandidateID(); hasID && cid == s.CandidateID {
			if sig := hdr.PQSignature(); sig != nil {
				if err := checkEndorsement(h, sig.SubtreeSeq, sig.LeafIndex); err != nil {
					return err
				}
			}
		}
		ftr, err := blkReader.BlockFooterByHeight(h)
		if err != nil {
			return errors.Wrapf(err, "failed to read committed block footer at height %d during signer startup verification", h)
		}
		if ftr == nil {
			return errors.Errorf("missing block footer at committed height %d during signer startup verification", h)
		}
		for _, en := range ftr.PQEndorsements() {
			if en.CandidateID == s.CandidateID {
				if err := checkEndorsement(h, en.SubtreeSeq, en.LeafIndex); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// SignQCon reserves the leaf synchronously for any of the five message kinds.
// This is a signing primitive, not a replacement for local round-lock checks.
func (ctx *rollDPoSCtx) SignQCon(id [20]byte, height uint64, round uint32, kind qcon.MsgKind, ts uint64, doc [32]byte) (qcon.EndorsementV2, bool, error) {
	ctx.mutex.Lock()
	defer ctx.mutex.Unlock()
	return ctx.signQConLocked(id, height, round, kind, ts, doc)
}

func (ctx *rollDPoSCtx) signQConLocked(id [20]byte, height uint64, round uint32, kind qcon.MsgKind, ts uint64, doc [32]byte) (qcon.EndorsementV2, bool, error) {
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
		if ctx.chain != nil {
			if !s.PreSignGuard.Synchronized() {
				if _, e := s.PreSignGuard.IsSynchronized(s.CandidateID, ctx.chain.TipHeight()); e != nil {
					return out, false, e
				}
			}
			if !s.PreSignGuard.ReadyToSign() {
				return out, false, qcon.ErrWatermark
			}
		}
		committee, e := ctx.qconConfig.CommitteeProvider(height)
		if e != nil {
			return out, false, e
		}
		if e = committee.Validate(); e != nil {
			return out, false, e
		}
		m := committee.Member(id)
		if m == nil || !m.HasValidConsensusKey() {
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

func (ctx *rollDPoSCtx) qconStageOffset(height uint64, kind qcon.MsgKind) (time.Duration, bool) {
	switch kind {
	case qcon.MsgKindHeaderMint, qcon.MsgKindRoundProposal:
		return 0, true
	case qcon.MsgKindProposalVote:
		return ctx.AcceptBlockTTL(height), true
	case qcon.MsgKindLockVote:
		return ctx.AcceptBlockTTL(height) + ctx.AcceptProposalEndorsementTTL(height), true
	case qcon.MsgKindCommitVote:
		return ctx.AcceptBlockTTL(height) + ctx.AcceptProposalEndorsementTTL(height) + ctx.AcceptLockEndorsementTTL(height), true
	default:
		return 0, false
	}
}

func (ctx *rollDPoSCtx) verifyQConStageTimestamp(height uint64, round uint32, kind qcon.MsgKind, tsNano uint64) error {
	if tsNano > math.MaxInt64 {
		return qcon.ErrInvalid
	}
	if ctx == nil || ctx.roundCalc == nil || ctx.roundCalc.chain == nil || ctx.ConsensusConfig == nil {
		return nil
	}
	offset, ok := ctx.qconStageOffset(height, kind)
	if !ok {
		return qcon.ErrInvalid
	}
	interval := ctx.BlockInterval(height)
	if interval <= 0 {
		return qcon.ErrInvalid
	}
	ts := time.Unix(0, int64(tsNano)).UTC()
	guess := ts.Add(-offset)
	r, roundStart, err := ctx.roundCalc.RoundInfo(height, interval, guess)
	if err != nil || r != round {
		return qcon.ErrInvalid
	}
	expected := roundStart.Add(offset).UnixNano()
	if expected < 0 || uint64(expected) != tsNano {
		return qcon.ErrInvalid
	}
	return nil
}

// VerifyQConVote dispatches strictly by height. Stage C rejects classical data;
// Stage B requires both signatures. Callers derive the classical digest from the
// actual vote document and timestamp before calling this primitive.
func (ctx *rollDPoSCtx) VerifyQConVote(v qcon.Vote, pk crypto.PublicKey, digest, sig []byte) error {
	if !ctx.qconActive(v.Height) {
		return qcon.ErrInvalid
	}
	if err := ctx.verifyQConStageTimestamp(v.Height, v.Round, v.Kind, v.Endorsement.TimestampNano); err != nil {
		return err
	}
	c, e := ctx.qconConfig.CommitteeProvider(v.Height)
	if e != nil {
		return e
	}
	if ctx.qconPure(v.Height) {
		if pk != nil || len(digest) != 0 || len(sig) != 0 {
			return qcon.ErrInvalid
		}
		if err := qcon.VerifyVoteStageC(ctx.qconConfig.QConDomain, c, v.Height, v.Round, v.Kind, v.Endorsement.TimestampNano, v.DocumentHash, v.Endorsement); err != nil {
			return err
		}
	} else {
		if err := qcon.VerifyVoteStageB(ctx.qconConfig.QConDomain, c, v.Height, v.Round, v.Kind, v.Endorsement.TimestampNano, v.DocumentHash, pk, digest, sig, v.Endorsement); err != nil {
			return err
		}
	}
	if ctx.chain == nil || v.Height > ctx.chain.TipHeight() {
		ctx.qconCursorMu.Lock()
		canonMap, cerr := ctx.seedCanonicalQConCursorsLocked(c)
		ctx.qconCursorMu.Unlock()
		if cerr != nil {
			return cerr
		}
		m := c.Member(v.Endorsement.CandidateID)
		if m == nil || m.Guard == nil {
			return qcon.ErrInvalid
		}
		cur := canonMap[v.Endorsement.CandidateID]
		if cerr := cur.AdvanceCommitCursorWithGeneration(m.Guard.Generation, v.Endorsement.SubtreeSeq, v.Endorsement.CertID, v.Endorsement.LeafIndex); cerr != nil {
			return cerr
		}
	}
	return nil
}

func (ctx *rollDPoSCtx) localQConSignerByCandidateID(id [20]byte) *QConLocalSigner {
	if ctx.qconConfig == nil {
		return nil
	}
	for _, s := range ctx.qconConfig.LocalSigners {
		if s != nil && s.CandidateID == id {
			return s
		}
	}
	return nil
}

func endorsementDigest(doc endorsement.Document, ts time.Time) ([]byte, error) {
	h, err := doc.Hash()
	if err != nil {
		return nil, err
	}
	h = append(h, byteutil.Uint64ToBytes(uint64(ts.Unix()))...)
	h256 := hash.Hash256b(append(h, byteutil.Uint32ToBytes(uint32(ts.Nanosecond()))...))
	return h256[:], nil
}

func qconTopicToMsgKind(topic ConsensusVoteTopic) (qcon.MsgKind, error) {
	switch topic {
	case PROPOSAL:
		return qcon.MsgKindProposalVote, nil
	case LOCK:
		return qcon.MsgKindLockVote, nil
	case COMMIT:
		return qcon.MsgKindCommitVote, nil
	default:
		return 0, qcon.ErrInvalid
	}
}

func (ctx *rollDPoSCtx) verifyQConProposalProof(committee *qcon.CommitteeSnapshot, bp *blockProposal, pqEn qcon.EndorsementV2) (qcon.PolMode, uint32, error) {
	height := bp.block.Height()
	blkHash := bp.block.HashBlock()
	if err := ctx.verifyQConStageTimestamp(height, bp.round, qcon.MsgKindRoundProposal, pqEn.TimestampNano); err != nil {
		return qcon.PolModeNone, 0, err
	}
	if !bp.hasPol {
		if len(bp.pqProofOfLock) != 0 || len(bp.proofOfLock) != 0 {
			return qcon.PolModeNone, 0, qcon.ErrInvalid
		}
		prop := qcon.Proposal{
			Height:      height,
			Round:       bp.round,
			BlockHash:   blkHash,
			PolMode:     qcon.PolModeNone,
			Endorsement: pqEn,
		}
		return qcon.PolModeNone, 0, qcon.VerifyProposalStageC(ctx.qconConfig.QConDomain, committee, prop, 0)
	}
	if len(bp.pqProofOfLock) < 17 {
		return qcon.PolModeNone, 0, qcon.ErrInvalid
	}
	tuples := make([]qcon.PolTuple, len(bp.pqProofOfLock))
	for i, en := range bp.pqProofOfLock {
		tuples[i] = qcon.PolTuple{
			CandidateID: en.CandidateID,
			CertID:      en.CertID,
			LeafIndex:   en.LeafIndex,
		}
	}
	// Check whether proposer's RoundProposal signature commits to LockQuorum or UnlockQuorum.
	lockDigest, err := qcon.ComputePolDigest(qcon.PolModeLockQuorum, tuples)
	if err == nil {
		doc, err := qcon.RoundProposalDocHash(blkHash, qcon.PolModeLockQuorum, lockDigest)
		if err == nil && qcon.VerifyVoteStageC(ctx.qconConfig.QConDomain, committee, height, bp.round, qcon.MsgKindRoundProposal, pqEn.TimestampNano, doc, pqEn) == nil {
			proof := make([]qcon.Vote, len(bp.pqProofOfLock))
			for i, en := range bp.pqProofOfLock {
				kind := qcon.MsgKindProposalVote
				if bp.polRound >= bp.round ||
					ctx.verifyQConStageTimestamp(height, bp.polRound, qcon.MsgKindProposalVote, en.TimestampNano) != nil ||
					qcon.VerifyVoteStageC(ctx.qconConfig.QConDomain, committee, height, bp.polRound, qcon.MsgKindProposalVote, en.TimestampNano, blkHash, en) != nil {
					kind = qcon.MsgKindCommitVote
				}
				if err := ctx.verifyQConStageTimestamp(height, bp.polRound, kind, en.TimestampNano); err != nil {
					return qcon.PolModeLockQuorum, bp.polRound, err
				}
				proof[i] = qcon.Vote{
					Height:       height,
					Round:        bp.polRound,
					Kind:         kind,
					DocumentHash: blkHash,
					Endorsement:  en,
				}
			}
			prop := qcon.Proposal{
				Height:      height,
				Round:       bp.round,
				BlockHash:   blkHash,
				PolMode:     qcon.PolModeLockQuorum,
				PolDigest:   lockDigest,
				ProofOfLock: proof,
				Endorsement: pqEn,
			}
			return qcon.PolModeLockQuorum, bp.polRound, qcon.VerifyProposalStageC(ctx.qconConfig.QConDomain, committee, prop, 0)
		}
	}
	unlockDigest, err := qcon.ComputePolDigest(qcon.PolModeUnlockQuorum, tuples)
	if err != nil {
		return qcon.PolModeNone, 0, err
	}
	proof := make([]qcon.Vote, len(bp.pqProofOfLock))
	for i, en := range bp.pqProofOfLock {
		if err := ctx.verifyQConStageTimestamp(height, bp.polRound, qcon.MsgKindProposalVote, en.TimestampNano); err != nil {
			return qcon.PolModeUnlockQuorum, bp.polRound, err
		}
		proof[i] = qcon.Vote{
			Height:       height,
			Round:        bp.polRound,
			Kind:         qcon.MsgKindProposalVote,
			DocumentHash: qcon.NilDocumentHash,
			Endorsement:  en,
		}
	}
	prop := qcon.Proposal{
		Height:        height,
		Round:         bp.round,
		BlockHash:     blkHash,
		PolMode:       qcon.PolModeUnlockQuorum,
		PolDigest:     unlockDigest,
		ProofOfUnlock: proof,
		Endorsement:   pqEn,
	}
	return qcon.PolModeUnlockQuorum, bp.polRound, qcon.VerifyProposalStageC(ctx.qconConfig.QConDomain, committee, prop, 0)
}

func (ctx *rollDPoSCtx) verifyQConBlockHeader(committee *qcon.CommitteeSnapshot, blk *block.Block) error {
	h := blk.Height()
	candID, hasID := blk.Header.ProducerCandidateID()
	hdrSig := blk.Header.PQSignature()
	if !hasID || hdrSig == nil {
		return qcon.ErrInvalid
	}
	m := committee.Member(candID)
	if m == nil {
		return qcon.ErrInvalid
	}
	opAddr, err := address.FromBytes(m.OperatorAddr[:])
	if err != nil {
		return err
	}
	if blk.Timestamp().UnixNano() < 0 {
		return qcon.ErrInvalid
	}
	tsNano := uint64(blk.Timestamp().UnixNano())
	round, _, err := committee.RoundInfo(h, tsNano)
	if err != nil {
		return err
	}
	if err := ctx.verifyQConStageTimestamp(h, round, qcon.MsgKindHeaderMint, tsNano); err != nil {
		return err
	}
	core := blk.Header.HashHeaderCore()
	if ctx.qconPure(h) {
		if blk.Header.HasClassicalSignature() || len(blk.Footer.Endorsements()) > 0 {
			return qcon.ErrInvalid
		}
		if err := qcon.VerifyHeaderSigV2StageC(ctx.qconConfig.QConDomain, committee, h, tsNano, core, candID, *hdrSig); err != nil {
			return err
		}
	} else {
		if !blk.Header.HasClassicalPubKey() || !blk.Header.VerifySignature() {
			return qcon.ErrInvalid
		}
		if err := qcon.VerifyHeaderMintStageB(
			ctx.qconConfig.QConDomain,
			committee,
			h,
			tsNano,
			core,
			blk.Header.BlockSignature(),
			blk.Header.ClassicalPublicKey(),
			qcon.EndorsementV2{CandidateID: candID, HeaderSigV2: *hdrSig},
		); err != nil {
			return err
		}
	}
	if ctx.chain == nil || h > ctx.chain.TipHeight() {
		ctx.qconCursorMu.Lock()
		canonMap, cerr := ctx.seedCanonicalQConCursorsLocked(committee)
		ctx.qconCursorMu.Unlock()
		if cerr != nil {
			return cerr
		}
		cur := canonMap[candID]
		if cerr := cur.AdvanceCommitCursorWithGeneration(m.Guard.Generation, hdrSig.SubtreeSeq, hdrSig.CertID, hdrSig.LeafIndex); cerr != nil {
			return cerr
		}
	}
	blk.Header.SetProducerAddress(opAddr)
	return nil
}

// VerifyQConBlock verifies a block's IIP-66 header (and footer when finalized).
func (ctx *rollDPoSCtx) VerifyQConBlock(blk *block.Block) error {
	if blk == nil || blk.Height() == 0 {
		return nil
	}
	h := blk.Height()
	if !ctx.qconActive(h) {
		if blk.Header.HasPQSignature() || blk.Header.HasProducerCandidateID() || blk.Footer.HasPQData() {
			return qcon.ErrInvalid
		}
		return nil
	}
	committee, err := ctx.qconConfig.CommitteeProvider(h)
	if err != nil {
		return err
	}
	if err := ctx.verifyQConBlockHeader(committee, blk); err != nil {
		return err
	}
	if len(blk.Footer.PQEndorsements()) > 0 || len(blk.Footer.Endorsements()) > 0 || blk.Footer.EpochCheckpoint() != nil {
		return ctx.verifyQConBlockFooter(committee, blk)
	}
	return nil
}

// OnQConBlockCommitted advances and persists agreed canonical header cursors
// and local finalized signer-audit cursors, then freezes the next boundary snapshot.
func (ctx *rollDPoSCtx) OnQConBlockCommitted(blk *block.Block) {
	if blk == nil || ctx.qconConfig == nil {
		return
	}
	if blk.Height() > 0 && ctx.qconActive(blk.Height()) {
		ctx.qconCursorMu.Lock()
		err := ctx.syncCanonicalCursorsLocked()
		if err != nil {
			err = ctx.syncCanonicalCursorsLocked()
		}
		ctx.qconCursorMu.Unlock()
		if err != nil {
			log.Logger("consensus").Error("failed to advance and persist canonical IIP-66 header cursor",
				zap.Uint64("height", blk.Height()),
				zap.Error(err))
		}
		if err := ctx.advanceQConCursors(blk, false); err != nil {
			if retryErr := ctx.advanceQConCursors(blk, true); retryErr != nil {
				log.Logger("consensus").Error("failed to advance and persist IIP-66 consensus cursors",
					zap.Uint64("height", blk.Height()),
					zap.Error(retryErr))
			}
		}
	}
	if ctx.qconConfig.CommitteeProvider == nil {
		return
	}
	nextH := blk.Height() + 1
	if !ctx.qconActive(nextH) {
		return
	}
	isBoundary := ctx.qconConfig.QConDualHeight != 0 && ctx.qconConfig.QConDualHeight != math.MaxUint64 && nextH == ctx.qconConfig.QConDualHeight
	if !isBoundary && ctx.roundCalc != nil && ctx.roundCalc.rp != nil {
		isBoundary = ctx.roundCalc.rp.GetEpochHeight(ctx.roundCalc.rp.GetEpochNum(nextH)) == nextH
	}
	if isBoundary {
		_, _ = ctx.qconConfig.CommitteeProvider(nextH)
	}
}

// ResolveQConProducer resolves an IIP-66 candidate identity to its operator address at height.
func (ctx *rollDPoSCtx) ResolveQConProducer(height uint64, candID [20]byte) (address.Address, error) {
	if ctx.qconConfig == nil || ctx.qconConfig.CommitteeProvider == nil || !ctx.qconActive(height) {
		return nil, qcon.ErrInvalid
	}
	committee, err := ctx.qconConfig.CommitteeProvider(height)
	if err != nil {
		return nil, err
	}
	m := committee.Member(candID)
	if m == nil {
		return nil, qcon.ErrInvalid
	}
	return address.FromBytes(m.OperatorAddr[:])
}

func (ctx *rollDPoSCtx) verifyQConBlockFooter(committee *qcon.CommitteeSnapshot, blk *block.Block) error {
	h := blk.Height()
	blkHash := blk.HashBlock()
	pqEns := blk.Footer.PQEndorsements()
	clEns := blk.Footer.Endorsements()
	if len(pqEns) == 0 {
		return qcon.ErrInvalid
	}
	footerRound, _, err := committee.RoundInfo(h, pqEns[0].TimestampNano)
	if err != nil {
		return err
	}
	for _, en := range pqEns {
		if err := ctx.verifyQConStageTimestamp(h, footerRound, qcon.MsgKindCommitVote, en.TimestampNano); err != nil {
			return err
		}
	}
	if ctx.qconPure(h) {
		if len(clEns) > 0 {
			return qcon.ErrInvalid
		}
		if err := qcon.VerifyPrecommitQuorumStageC(ctx.qconConfig.QConDomain, committee, h, blkHash, pqEns, 0); err != nil {
			return err
		}
	} else {
		if len(clEns) == 0 || len(pqEns) == 0 {
			return qcon.ErrInvalid
		}
		round, _, err := committee.RoundInfo(h, pqEns[0].TimestampNano)
		if err != nil {
			return err
		}
		cvs := make([]qcon.ClassicalVote, len(clEns))
		for i, en := range clEns {
			if en == nil || en.Endorser() == nil || en.Endorser().Address() == nil || en.Timestamp().UnixNano() < 0 {
				return qcon.ErrInvalid
			}
			var op [20]byte
			copy(op[:], en.Endorser().Address().Bytes())
			m := committee.MemberByOperator(op)
			if m == nil {
				return qcon.ErrInvalid
			}
			digest, err := endorsementDigest(NewConsensusVoteWithRound(blkHash[:], COMMIT, round), en.Timestamp())
			if err != nil {
				return err
			}
			cvs[i] = qcon.ClassicalVote{
				CandidateID:   m.CandidateID,
				PubKey:        en.Endorser(),
				Digest:        digest,
				Signature:     en.Signature(),
				TimestampNano: uint64(en.Timestamp().UnixNano()),
			}
		}
		if err := qcon.VerifyPrecommitQuorumStageB(ctx.qconConfig.QConDomain, committee, h, blkHash, cvs, pqEns, 0); err != nil {
			return err
		}
	}
	if cp := blk.Footer.EpochCheckpoint(); cp != nil {
		if cp.TerminalBlockHash != blkHash {
			return qcon.ErrInvalid
		}
		if err := qcon.VerifyEpochFinalityCheckpoint(ctx.qconConfig.QConDomain, committee, cp); err != nil {
			return err
		}
	}
	if ctx.chain == nil || h > ctx.chain.TipHeight() {
		ctx.qconCursorMu.Lock()
		canonMap, err := ctx.seedCanonicalQConCursorsLocked(committee)
		ctx.qconCursorMu.Unlock()
		if err != nil {
			return err
		}
		for _, en := range pqEns {
			m := committee.Member(en.CandidateID)
			if m == nil || m.Guard == nil {
				return qcon.ErrInvalid
			}
			cur := canonMap[en.CandidateID]
			if err := cur.AdvanceCommitCursorWithGeneration(m.Guard.Generation, en.SubtreeSeq, en.CertID, en.LeafIndex); err != nil {
				return err
			}
		}
	}
	return nil
}

func (ctx *rollDPoSCtx) cursorStore() ConsensusCursorStore {
	if ctx.qconConfig != nil && ctx.qconConfig.CursorStore != nil {
		return ctx.qconConfig.CursorStore
	}
	if store, ok := ctx.chain.(ConsensusCursorStore); ok {
		return store
	}
	return nil
}

func (ctx *rollDPoSCtx) canonicalStateStore() qconCanonicalStateStore {
	if store, ok := ctx.cursorStore().(qconCanonicalStateStore); ok {
		return store
	}
	return nil
}

func (ctx *rollDPoSCtx) cursorHeightStore() qconCursorHeightStore {
	if store, ok := ctx.cursorStore().(qconCursorHeightStore); ok {
		return store
	}
	return nil
}

func isCursorStoreNotExist(err error) bool {
	if err == nil {
		return false
	}
	cause := errors.Cause(err)
	return cause == db.ErrNotExist || cause == db.ErrBucketNotExist || cause == filedao.ErrNotSupported ||
		errors.Is(err, db.ErrNotExist) || errors.Is(err, db.ErrBucketNotExist) || errors.Is(err, filedao.ErrNotSupported)
}

func (ctx *rollDPoSCtx) readCursorBytes(getFn func([20]byte) ([]byte, error), candID [20]byte) (candguard.ConsensusCursor, bool, error) {
	raw, err := getFn(candID)
	if err != nil {
		if isCursorStoreNotExist(err) {
			return candguard.ConsensusCursor{}, false, nil
		}
		return candguard.ConsensusCursor{}, false, err
	}
	var cursor candguard.ConsensusCursor
	if err := cursor.Deserialize(raw); err != nil {
		return candguard.ConsensusCursor{}, false, err
	}
	return cursor, true, nil
}

func (ctx *rollDPoSCtx) readDurableQConCursor(candID [20]byte) (candguard.ConsensusCursor, bool, error) {
	store := ctx.cursorStore()
	if store == nil {
		return candguard.ConsensusCursor{}, false, nil
	}
	return ctx.readCursorBytes(store.QConConsensusCursor, candID)
}

func cloneCanonicalState(s *qconCanonicalState) *qconCanonicalState {
	if s == nil {
		return &qconCanonicalState{Cursors: make(map[[20]byte]candguard.ConsensusCursor)}
	}
	cloned := &qconCanonicalState{
		Height:  s.Height,
		TipHash: s.TipHash,
		Cursors: make(map[[20]byte]candguard.ConsensusCursor, len(s.Cursors)),
	}
	for k, v := range s.Cursors {
		cloned.Cursors[k] = v
	}
	return cloned
}

func marshalQConCanonicalState(s *qconCanonicalState) ([]byte, error) {
	if s == nil {
		s = &qconCanonicalState{}
	}
	keys := make([][20]byte, 0, len(s.Cursors))
	for k := range s.Cursors {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return bytes.Compare(keys[i][:], keys[j][:]) < 0
	})
	var buf bytes.Buffer
	buf.WriteString(_qconCanonicalStateMagic)
	var u64 [8]byte
	binary.BigEndian.PutUint64(u64[:], s.Height)
	buf.Write(u64[:])
	buf.Write(s.TipHash[:])
	var u32 [4]byte
	binary.BigEndian.PutUint32(u32[:], uint32(len(keys)))
	buf.Write(u32[:])
	for _, k := range keys {
		cur := s.Cursors[k]
		raw, err := cur.Serialize()
		if err != nil {
			return nil, err
		}
		buf.Write(k[:])
		binary.BigEndian.PutUint32(u32[:], uint32(len(raw)))
		buf.Write(u32[:])
		buf.Write(raw)
	}
	return buf.Bytes(), nil
}

func unmarshalQConCanonicalState(raw []byte) (*qconCanonicalState, error) {
	const headerLen = 4 + 8 + 32 + 4
	if len(raw) < headerLen || string(raw[:4]) != _qconCanonicalStateMagic {
		return nil, errors.New("invalid canonical QCon cursor state encoding")
	}
	s := &qconCanonicalState{
		Height: binary.BigEndian.Uint64(raw[4:12]),
	}
	copy(s.TipHash[:], raw[12:44])
	count := int(binary.BigEndian.Uint32(raw[44:48]))
	off := headerLen
	s.Cursors = make(map[[20]byte]candguard.ConsensusCursor, count)
	for i := 0; i < count; i++ {
		if off+24 > len(raw) {
			return nil, errors.New("truncated canonical QCon cursor entry")
		}
		var cid [20]byte
		copy(cid[:], raw[off:off+20])
		off += 20
		entryLen := int(binary.BigEndian.Uint32(raw[off : off+4]))
		off += 4
		if entryLen < 0 || off+entryLen > len(raw) {
			return nil, errors.New("truncated canonical QCon cursor payload")
		}
		var cur candguard.ConsensusCursor
		if err := cur.Deserialize(raw[off : off+entryLen]); err != nil {
			return nil, err
		}
		off += entryLen
		if _, dup := s.Cursors[cid]; dup {
			return nil, errors.New("duplicate candidate in canonical QCon cursor state")
		}
		s.Cursors[cid] = cur
	}
	if off != len(raw) {
		return nil, errors.New("trailing bytes in canonical QCon cursor state")
	}
	return s, nil
}

func (ctx *rollDPoSCtx) readCanonicalQConState() (*qconCanonicalState, bool, error) {
	store := ctx.canonicalStateStore()
	if store == nil {
		return nil, false, nil
	}
	raw, err := store.QConCanonicalState()
	if err != nil {
		if isCursorStoreNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	s, err := unmarshalQConCanonicalState(raw)
	if err != nil {
		return nil, false, err
	}
	return s, true, nil
}

func effectiveCursorGen(c candguard.ConsensusCursor) uint64 {
	if c.Generation > 0 {
		return c.Generation
	}
	if c.HighestSubtreeSeq > 0 {
		return 1
	}
	return 0
}

func maxConsensusCursor(a, b candguard.ConsensusCursor) candguard.ConsensusCursor {
	aGen, bGen := effectiveCursorGen(a), effectiveCursorGen(b)
	if bGen > aGen {
		return b
	}
	if bGen < aGen {
		return a
	}
	if b.HighestSubtreeSeq > a.HighestSubtreeSeq {
		return b
	}
	if b.HighestSubtreeSeq == a.HighestSubtreeSeq && b.HasFinalizedLeaf &&
		(!a.HasFinalizedLeaf || b.LastFinalizedLeafIndex > a.LastFinalizedLeafIndex) {
		return b
	}
	return a
}

func cursorEqual(a, b candguard.ConsensusCursor) bool {
	return a.Generation == b.Generation &&
		a.HighestSubtreeSeq == b.HighestSubtreeSeq &&
		a.CertID == b.CertID &&
		a.LastFinalizedLeafIndex == b.LastFinalizedLeafIndex &&
		a.HasFinalizedLeaf == b.HasFinalizedLeaf
}

func advanceCursorIdempotent(c candguard.ConsensusCursor, gen, seq uint64, certID [32]byte, leaf uint32, idempotent bool) (candguard.ConsensusCursor, error) {
	if idempotent && (c.HighestSubtreeSeq > 0 || c.Generation > 0) {
		cGen := effectiveCursorGen(c)
		effectiveGen := gen
		if effectiveGen == 0 {
			effectiveGen = cGen
		}
		if effectiveGen < cGen {
			return c, nil
		}
		if effectiveGen == cGen {
			if seq < c.HighestSubtreeSeq {
				return c, nil
			}
			if seq == c.HighestSubtreeSeq && c.CertID == certID && c.HasFinalizedLeaf && leaf <= c.LastFinalizedLeafIndex {
				return c, nil
			}
		}
	}
	if err := c.AdvanceCommitCursorWithGeneration(gen, seq, certID, leaf); err != nil {
		return c, err
	}
	return c, nil
}

func (ctx *rollDPoSCtx) qconCanonicalStartHeight() uint64 {
	if ctx.qconConfig == nil || ctx.qconConfig.QConDualHeight == 0 {
		return 1
	}
	return ctx.qconConfig.QConDualHeight
}

func (ctx *rollDPoSCtx) syncCanonicalCursorsLocked() error {
	if ctx.qconConfig == nil {
		return nil
	}
	var state *qconCanonicalState
	if ctx.canonicalQConState != nil {
		state = cloneCanonicalState(ctx.canonicalQConState)
	} else {
		stored, found, err := ctx.readCanonicalQConState()
		if err != nil {
			return err
		}
		if found {
			state = stored
		} else {
			state = &qconCanonicalState{Cursors: make(map[[20]byte]candguard.ConsensusCursor)}
		}
	}
	if ctx.chain == nil {
		ctx.canonicalQConState = state
		return nil
	}
	tip := ctx.chain.TipHeight()
	startH := ctx.qconCanonicalStartHeight()
	if ctx.qconConfig.QConDualHeight == math.MaxUint64 {
		ctx.canonicalQConState = state
		return nil
	}
	blkReader, hasBlkReader := ctx.chain.(interface {
		BlockHeaderByHeight(uint64) (*block.Header, error)
	})
	rolledBack := false
	if state.Height > 0 {
		if state.Height > tip {
			rolledBack = true
		} else if state.Height >= startH {
			if !hasBlkReader {
				return errors.New("chain reader cannot verify canonical QCon header history")
			}
			hdr, err := blkReader.BlockHeaderByHeight(state.Height)
			if err != nil {
				if isCursorStoreNotExist(err) {
					rolledBack = true
				} else {
					return errors.Wrapf(err, "failed to read committed block header at height %d during canonical cursor check", state.Height)
				}
			} else if hdr == nil || hdr.HashBlock() != state.TipHash {
				rolledBack = true
			}
		}
	}
	origHeight := state.Height
	if rolledBack {
		state = &qconCanonicalState{
			Height:  0,
			TipHash: hash.ZeroHash256,
			Cursors: make(map[[20]byte]candguard.ConsensusCursor),
		}
	}
	needPersist := rolledBack
	if tip >= startH && state.Height < tip {
		if !hasBlkReader {
			return errors.New("chain reader cannot inspect committed QCon block headers")
		}
		replayFrom := startH
		if state.Height >= startH {
			replayFrom = state.Height + 1
		}
		for h := replayFrom; h <= tip; h++ {
			hdr, err := blkReader.BlockHeaderByHeight(h)
			if err != nil {
				return errors.Wrapf(err, "failed to read committed block header at height %d during canonical cursor sync", h)
			}
			if hdr == nil {
				return errors.Errorf("missing block header at committed height %d during canonical cursor sync", h)
			}
			if ctx.qconActive(h) {
				if sig := hdr.PQSignature(); sig != nil {
					if cid, hasID := hdr.ProducerCandidateID(); hasID {
						var gen uint64
						if ctx.qconConfig.CommitteeProvider != nil {
							if c, cerr := ctx.qconConfig.CommitteeProvider(h); cerr == nil && c != nil {
								if m := c.Member(cid); m != nil && m.Guard != nil {
									gen = m.Guard.Generation
								}
							}
						}
						nextCur, err := advanceCursorIdempotent(state.Cursors[cid], gen, sig.SubtreeSeq, sig.CertID, sig.LeafIndex, true)
						if err != nil {
							return err
						}
						state.Cursors[cid] = nextCur
					}
				}
			}
			state.Height = h
			state.TipHash = hdr.HashBlock()
		}
		needPersist = true
	} else if rolledBack && tip < startH {
		needPersist = true
	}
	if needPersist {
		if store := ctx.canonicalStateStore(); store != nil {
			raw, err := marshalQConCanonicalState(state)
			if err != nil {
				return err
			}
			if err := store.PutQConCanonicalState(raw); err != nil && !isCursorStoreNotExist(err) {
				return err
			}
		}
	} else if !rolledBack && origHeight == state.Height {
		// Nothing changed on disk or in chain state.
	}
	ctx.canonicalQConState = state
	return nil
}

func (ctx *rollDPoSCtx) seedCanonicalQConCursorsLocked(committee *qcon.CommitteeSnapshot) (map[[20]byte]candguard.ConsensusCursor, error) {
	if err := ctx.syncCanonicalCursorsLocked(); err != nil {
		return nil, err
	}
	var stateReader protocol.StateReader
	if ctx.chain != nil {
		stateReader, _ = ctx.chain.StateReader()
	}
	out := make(map[[20]byte]candguard.ConsensusCursor, len(committee.Members))
	for _, m := range committee.Members {
		var cur candguard.ConsensusCursor
		if ctx.canonicalQConState != nil {
			cur = ctx.canonicalQConState.Cursors[m.CandidateID]
		}
		if stateReader != nil {
			onChain, cerr := staking.ReadConsensusCursor(stateReader, m.CandidateID)
			if cerr != nil && errors.Cause(cerr) != state.ErrStateNotExist && !errors.Is(cerr, state.ErrStateNotExist) {
				return nil, cerr
			}
			if onChain != nil {
				cur = maxConsensusCursor(cur, onChain.ConsensusCursor)
			}
		}
		out[m.CandidateID] = cur
	}
	return out, nil
}

func (ctx *rollDPoSCtx) seedQConCursorsLocked(committee *qcon.CommitteeSnapshot) (map[[20]byte]candguard.ConsensusCursor, map[[20]byte]candguard.ConsensusCursor, error) {
	if ctx.qconCursors == nil {
		ctx.qconCursors = make(map[[20]byte]candguard.ConsensusCursor)
	}
	var stateReader protocol.StateReader
	if ctx.chain != nil {
		stateReader, _ = ctx.chain.StateReader()
	}
	base := make(map[[20]byte]candguard.ConsensusCursor, len(committee.Members))
	tmp := make(map[[20]byte]candguard.ConsensusCursor, len(committee.Members))
	for _, m := range committee.Members {
		cur := ctx.qconCursors[m.CandidateID]
		if stored, found, err := ctx.readDurableQConCursor(m.CandidateID); err != nil {
			return nil, nil, err
		} else if found {
			cur = maxConsensusCursor(cur, stored)
		}
		if stateReader != nil {
			onChain, cerr := staking.ReadConsensusCursor(stateReader, m.CandidateID)
			if cerr != nil && errors.Cause(cerr) != state.ErrStateNotExist && !errors.Is(cerr, state.ErrStateNotExist) {
				return nil, nil, cerr
			}
			if onChain != nil {
				cur = maxConsensusCursor(cur, onChain.ConsensusCursor)
			}
		}
		base[m.CandidateID] = cur
		tmp[m.CandidateID] = cur
	}
	return base, tmp, nil
}

func (ctx *rollDPoSCtx) computeQConCursorTransitionsLocked(committee *qcon.CommitteeSnapshot, blk *block.Block, idempotent bool) (map[[20]byte]candguard.ConsensusCursor, map[[20]byte]candguard.ConsensusCursor, error) {
	h := blk.Height()
	pqEns := blk.Footer.PQEndorsements()
	if len(pqEns) == 0 {
		return nil, nil, nil
	}
	round, _, err := committee.RoundInfo(h, pqEns[0].TimestampNano)
	if err != nil {
		return nil, nil, err
	}
	blkHash := blk.HashBlock()
	votes := make([]qcon.Vote, len(pqEns))
	for i, en := range pqEns {
		votes[i] = qcon.Vote{
			Height:       h,
			Round:        round,
			Kind:         qcon.MsgKindCommitVote,
			DocumentHash: blkHash,
			Endorsement:  en,
		}
	}
	base, tmp, err := ctx.seedQConCursorsLocked(committee)
	if err != nil {
		return nil, nil, err
	}
	if err := qcon.VerifyQuorumStageC(ctx.qconConfig.QConDomain, committee, h, round, qcon.MsgKindCommitVote, blkHash, votes, 0); err != nil {
		return nil, nil, err
	}
	for _, en := range pqEns {
		m := committee.Member(en.CandidateID)
		if m == nil || m.Guard == nil {
			return nil, nil, qcon.ErrInvalid
		}
		nextCur, err := advanceCursorIdempotent(tmp[en.CandidateID], m.Guard.Generation, en.SubtreeSeq, en.CertID, en.LeafIndex, idempotent)
		if err != nil {
			return nil, nil, err
		}
		tmp[en.CandidateID] = nextCur
	}
	if sig := blk.Header.PQSignature(); sig != nil {
		if cid, hasID := blk.Header.ProducerCandidateID(); hasID {
			if cur, exists := tmp[cid]; exists {
				m := committee.Member(cid)
				if m == nil || m.Guard == nil {
					return nil, nil, qcon.ErrInvalid
				}
				nextCur, err := advanceCursorIdempotent(cur, m.Guard.Generation, sig.SubtreeSeq, sig.CertID, sig.LeafIndex, true)
				if err != nil {
					return nil, nil, err
				}
				tmp[cid] = nextCur
			}
		}
	}
	return base, tmp, nil
}

func (ctx *rollDPoSCtx) advanceQConCursorsLocked(blk *block.Block, idempotent bool) error {
	h := blk.Height()
	if !ctx.qconActive(h) || ctx.qconConfig == nil || ctx.qconConfig.CommitteeProvider == nil {
		return nil
	}
	pqEns := blk.Footer.PQEndorsements()
	if len(pqEns) == 0 {
		return nil
	}
	committee, err := ctx.qconConfig.CommitteeProvider(h)
	if err != nil {
		return err
	}
	base, tmp, err := ctx.computeQConCursorTransitionsLocked(committee, blk, idempotent)
	if err != nil {
		return err
	}

	changed := make([][20]byte, 0, len(tmp))
	for k, v := range tmp {
		if !cursorEqual(base[k], v) {
			changed = append(changed, k)
		}
	}
	sort.Slice(changed, func(i, j int) bool {
		return bytes.Compare(changed[i][:], changed[j][:]) < 0
	})

	store := ctx.cursorStore()
	for _, cid := range changed {
		v := tmp[cid]
		if store != nil {
			raw, err := v.Serialize()
			if err != nil {
				return err
			}
			if err := store.PutQConConsensusCursor(cid, raw); err != nil && !isCursorStoreNotExist(err) {
				return err
			}
		}
		ctx.qconCursors[cid] = v
	}
	if hStore := ctx.cursorHeightStore(); hStore != nil {
		if err := hStore.PutQConCursorHeight(false, h); err != nil && !isCursorStoreNotExist(err) {
			return err
		}
	}
	return nil
}

func (ctx *rollDPoSCtx) advanceQConCursors(blk *block.Block, idempotent bool) error {
	h := blk.Height()
	if !ctx.qconActive(h) || ctx.qconConfig == nil || ctx.qconConfig.CommitteeProvider == nil {
		return nil
	}
	ctx.qconCursorMu.Lock()
	defer ctx.qconCursorMu.Unlock()

	if !idempotent {
		startH := ctx.qconCanonicalStartHeight()
		if hStore := ctx.cursorHeightStore(); hStore != nil && ctx.chain != nil && h > startH {
			localH, err := hStore.QConCursorHeight(false)
			if err != nil && !isCursorStoreNotExist(err) {
				return err
			}
			if localH < h-1 {
				blkReader, ok := ctx.chain.(interface {
					BlockHeaderByHeight(uint64) (*block.Header, error)
					BlockFooterByHeight(uint64) (*block.Footer, error)
				})
				if !ok {
					return errors.New("chain reader cannot inspect committed QCon blocks during cursor catch-up")
				}
				replayFrom := startH
				if localH >= startH {
					replayFrom = localH + 1
				}
				for k := replayFrom; k < h; k++ {
					hdr, err := blkReader.BlockHeaderByHeight(k)
					if err != nil || hdr == nil {
						return errors.Wrapf(err, "failed to read committed block header at height %d during local cursor catch-up", k)
					}
					ftr, err := blkReader.BlockFooterByHeight(k)
					if err != nil || ftr == nil {
						return errors.Wrapf(err, "failed to read committed block footer at height %d during local cursor catch-up", k)
					}
					if err := ctx.advanceQConCursorsLocked(&block.Block{Header: *hdr, Footer: *ftr}, true); err != nil {
						return err
					}
				}
			}
		}
	}
	return ctx.advanceQConCursorsLocked(blk, idempotent)
}

func (ctx *rollDPoSCtx) recoverQConCursors(tip uint64) error {
	ctx.qconCursorMu.Lock()
	if err := ctx.syncCanonicalCursorsLocked(); err != nil {
		ctx.qconCursorMu.Unlock()
		return err
	}
	ctx.qconCursorMu.Unlock()

	if tip == 0 || !ctx.qconActive(tip) {
		return nil
	}
	hStore := ctx.cursorHeightStore()
	var (
		localH uint64
		err    error
	)
	if hStore != nil {
		localH, err = hStore.QConCursorHeight(false)
		if err != nil && !isCursorStoreNotExist(err) {
			return err
		}
	}
	startH := ctx.qconCanonicalStartHeight()
	if startH > tip || localH >= tip {
		return nil
	}
	blkReader, ok := ctx.chain.(interface {
		BlockHeaderByHeight(uint64) (*block.Header, error)
		BlockFooterByHeight(uint64) (*block.Footer, error)
	})
	if !ok {
		return errors.New("chain reader cannot inspect committed QCon blocks during cursor recovery")
	}
	replayFrom := startH
	if localH >= startH && localH+1 > replayFrom {
		replayFrom = localH + 1
	}
	for h := replayFrom; h <= tip; h++ {
		hdr, err := blkReader.BlockHeaderByHeight(h)
		if err != nil {
			return errors.Wrapf(err, "failed to read committed block header at height %d during cursor recovery", h)
		}
		if hdr == nil {
			return errors.Errorf("missing block header at committed height %d during cursor recovery", h)
		}
		ftr, err := blkReader.BlockFooterByHeight(h)
		if err != nil {
			return errors.Wrapf(err, "failed to read committed block footer at height %d during cursor recovery", h)
		}
		if ftr == nil {
			return errors.Errorf("missing block footer at committed height %d during cursor recovery", h)
		}
		if err := ctx.advanceQConCursors(&block.Block{Header: *hdr, Footer: *ftr}, true); err != nil {
			return err
		}
	}
	return nil
}

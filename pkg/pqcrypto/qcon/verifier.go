// Copyright (c) 2026 IoTeX Foundation
// Licensed under the Apache License, Version 2.0.

package qcon

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"sync"
	"sync/atomic"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/xmss"
)

const (
	verifiedCertCacheCap = 2048
	validVoteCacheCap    = 4096
)

type verifiedCertCacheKey struct {
	domain   [32]byte
	signerPK [48]byte
	certID   [32]byte
}

type boundedCache[K comparable, V any] struct {
	mu    sync.RWMutex
	items map[K]V
	ring  []K
	pos   int
	cap   int
}

func newBoundedCache[K comparable, V any](capacity int) *boundedCache[K, V] {
	return &boundedCache[K, V]{
		items: make(map[K]V, capacity),
		ring:  make([]K, capacity),
		cap:   capacity,
	}
}

func (bc *boundedCache[K, V]) get(k K) (V, bool) {
	bc.mu.RLock()
	v, ok := bc.items[k]
	bc.mu.RUnlock()
	return v, ok
}

func (bc *boundedCache[K, V]) put(k K, v V) {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	if _, exists := bc.items[k]; exists {
		bc.items[k] = v
		return
	}
	if len(bc.items) >= bc.cap {
		evict := bc.ring[bc.pos]
		delete(bc.items, evict)
	}
	bc.ring[bc.pos] = k
	bc.pos = (bc.pos + 1) % bc.cap
	bc.items[k] = v
}

var (
	globalVerifiedCertCache = newBoundedCache[verifiedCertCacheKey, *xmss.PublicKey](verifiedCertCacheCap)
	globalValidVoteCache    = newBoundedCache[[32]byte, struct{}](validVoteCacheCap)
	certSLHVerifyCount      atomic.Uint64
	voteXMSSVerifyCount     atomic.Uint64
)

func lookupVerifiedSubtreeCert(domain [32]byte, signerPK [48]byte, certID [32]byte) (*xmss.PublicKey, bool) {
	return globalVerifiedCertCache.get(verifiedCertCacheKey{
		domain:   domain,
		signerPK: signerPK,
		certID:   certID,
	})
}

func storeVerifiedSubtreeCert(domain [32]byte, signerPK [48]byte, certID [32]byte, pk *xmss.PublicKey) {
	globalVerifiedCertCache.put(verifiedCertCacheKey{
		domain:   domain,
		signerPK: signerPK,
		certID:   certID,
	}, pk)
}

type CommitteeMember struct {
	CandidateID, OperatorAddr, RewardAddr [20]byte
	RewardAddressUpdated                  bool
	ECDSAPubKey                           crypto.PublicKey
	Guard                                 *candguard.Guard
	SubtreeCerts                          []*SubtreeCert
}

// HasValidConsensusKey reports whether the member has an active SLH-DSA consensus subroot key.
func (m *CommitteeMember) HasValidConsensusKey() bool {
	return m != nil && m.Guard != nil && m.Guard.Generation > 0 &&
		m.Guard.SubRootAlgID == pqcrypto.AlgSLHDSA192s && len(m.Guard.ConsensusSubRootPK) == 48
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
	ids := make(map[[20]byte]bool, 24)
	ops := make(map[[20]byte]bool, 24)
	keys := make(map[string]bool, 24)
	ready := 0
	for _, m := range c.Members {
		if ids[m.CandidateID] || ops[m.OperatorAddr] {
			return ErrInvalid
		}
		ids[m.CandidateID] = true
		ops[m.OperatorAddr] = true
		if m.Guard == nil {
			continue
		}
		if m.Guard.Generation == 0 {
			return ErrInvalid
		}
		if len(m.Guard.ConsensusSubRootPK) == 0 {
			if m.Guard.SubRootAlgID != 0 {
				return ErrInvalid
			}
			continue
		}
		if m.Guard.SubRootAlgID != pqcrypto.AlgSLHDSA192s || len(m.Guard.ConsensusSubRootPK) != 48 || keys[string(m.Guard.ConsensusSubRootPK)] {
			return ErrInvalid
		}
		keys[string(m.Guard.ConsensusSubRootPK)] = true
		ready++
	}
	if ready < 17 {
		return ErrInvalid
	}
	return nil
}

// PreVerify pre-validates eligible SubtreeCerts across the snapshot so their
// SLH-DSA signatures are verified once and cached for subsequent votes.
func (c *CommitteeSnapshot) PreVerify(domain [32]byte) error {
	if err := c.Validate(); err != nil {
		return err
	}
	for i := range c.Members {
		m := &c.Members[i]
		if !m.HasValidConsensusKey() {
			continue
		}
		for _, cert := range m.SubtreeCerts {
			if cert == nil || cert.CandidateID != m.CandidateID ||
				cert.Generation != m.Guard.Generation ||
				cert.SubtreeSeq < m.Guard.MinSubtreeSeqFloor ||
				c.Epoch < cert.StartEpoch || c.Epoch > cert.EndEpoch {
				continue
			}
			if (cert.SignerRole == SignerRoleRoot && m.Guard.RootAlgID != pqcrypto.AlgSLHDSA192s) ||
				(cert.SignerRole == SignerRoleSubroot && m.Guard.SubRootAlgID != pqcrypto.AlgSLHDSA192s) {
				continue
			}
			_, _ = verifyAndParseSubtreeCert(domain, cert, m.Guard.RootPubKey, m.Guard.ConsensusSubRootPK, m.Guard.Generation, m.Guard.MinSubtreeSeqFloor, c.Epoch)
		}
	}
	return nil
}

func voteVerifyCacheKey(domain [32]byte, epoch uint64, m *CommitteeMember, height uint64, round uint32, kind MsgKind, ts uint64, doc [32]byte, enBytes []byte) [32]byte {
	h := sha256.New()
	_, _ = h.Write(domain[:])
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], epoch)
	_, _ = h.Write(buf[:])
	_, _ = h.Write(m.CandidateID[:])
	binary.BigEndian.PutUint64(buf[:], m.Guard.Generation)
	_, _ = h.Write(buf[:])
	binary.BigEndian.PutUint64(buf[:], m.Guard.MinSubtreeSeqFloor)
	_, _ = h.Write(buf[:])
	binary.BigEndian.PutUint32(buf[:4], uint32(m.Guard.RootAlgID))
	_, _ = h.Write(buf[:4])
	binary.BigEndian.PutUint32(buf[:4], uint32(len(m.Guard.RootPubKey)))
	_, _ = h.Write(buf[:4])
	_, _ = h.Write(m.Guard.RootPubKey)
	binary.BigEndian.PutUint32(buf[:4], uint32(m.Guard.SubRootAlgID))
	_, _ = h.Write(buf[:4])
	binary.BigEndian.PutUint32(buf[:4], uint32(len(m.Guard.ConsensusSubRootPK)))
	_, _ = h.Write(buf[:4])
	_, _ = h.Write(m.Guard.ConsensusSubRootPK)
	binary.BigEndian.PutUint64(buf[:], height)
	_, _ = h.Write(buf[:])
	binary.BigEndian.PutUint32(buf[:4], round)
	_, _ = h.Write(buf[:4])
	_, _ = h.Write([]byte{byte(kind)})
	binary.BigEndian.PutUint64(buf[:], ts)
	_, _ = h.Write(buf[:])
	_, _ = h.Write(doc[:])
	_, _ = h.Write(enBytes)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func (c *CommitteeSnapshot) itemWithCache(domain [32]byte, height uint64, round uint32, kind MsgKind, ts uint64, doc [32]byte, en EndorsementV2) (xmss.VerifyItem, [32]byte, bool, error) {
	var item xmss.VerifyItem
	var voteKey [32]byte
	if e := VerifyHeightWindow(height, c.StartHeight, c.EndHeight); e != nil {
		return item, voteKey, false, e
	}
	if c.RoundInfo == nil {
		return item, voteKey, false, ErrInvalid
	}
	r, proposer, e := c.RoundInfo(height, ts)
	if e != nil || r != round || ((kind == MsgKindHeaderMint || kind == MsgKindRoundProposal) && proposer != en.CandidateID) {
		return item, voteKey, false, ErrInvalid
	}
	enBytes, e := en.MarshalBinary()
	if e != nil {
		return item, voteKey, false, e
	}
	if en.TimestampNano != ts {
		return item, voteKey, false, ErrInvalid
	}
	m := c.Member(en.CandidateID)
	if !m.HasValidConsensusKey() {
		return item, voteKey, false, ErrInvalid
	}
	var cert *SubtreeCert
	for _, v := range m.SubtreeCerts {
		if v == nil || v.CandidateID != m.CandidateID || v.SubtreeSeq != en.SubtreeSeq ||
			v.Generation != m.Guard.Generation || v.SubtreeSeq < m.Guard.MinSubtreeSeqFloor ||
			c.Epoch < v.StartEpoch || c.Epoch > v.EndEpoch {
			continue
		}
		if v.CertID() == en.CertID {
			if cert != nil {
				return item, voteKey, false, ErrInvalid
			}
			cert = v
		}
	}
	if cert == nil {
		return item, voteKey, false, ErrInvalid
	}
	if (cert.SignerRole == SignerRoleRoot && m.Guard.RootAlgID != pqcrypto.AlgSLHDSA192s) || (cert.SignerRole == SignerRoleSubroot && m.Guard.SubRootAlgID != pqcrypto.AlgSLHDSA192s) {
		return item, voteKey, false, ErrInvalid
	}
	voteKey = voteVerifyCacheKey(domain, c.Epoch, m, height, round, kind, ts, doc, enBytes)
	if _, ok := globalValidVoteCache.get(voteKey); ok {
		if _, ok2 := verifyCertRoleCachedOrVerify(domain, cert, m, c.Epoch); ok2 == nil {
			return item, voteKey, true, nil
		}
	}
	pk, e := verifyCertRoleCachedOrVerify(domain, cert, m, c.Epoch)
	if e != nil {
		return item, voteKey, false, e
	}
	msg, e := VoteMsgTranscript(domain, en.CertID, height, round, kind, ts, doc)
	if e != nil {
		return item, voteKey, false, e
	}
	return xmss.VerifyItem{PK: pk, Msg: msg, Sig: en.XMSSSignature[:]}, voteKey, false, nil
}

func verifyCertRoleCachedOrVerify(domain [32]byte, cert *SubtreeCert, m *CommitteeMember, epoch uint64) (*xmss.PublicKey, error) {
	return verifyAndParseSubtreeCert(domain, cert, m.Guard.RootPubKey, m.Guard.ConsensusSubRootPK, m.Guard.Generation, m.Guard.MinSubtreeSeqFloor, epoch)
}

func (c *CommitteeSnapshot) item(domain [32]byte, height uint64, round uint32, kind MsgKind, ts uint64, doc [32]byte, en EndorsementV2) (xmss.VerifyItem, error) {
	item, _, hit, err := c.itemWithCache(domain, height, round, kind, ts, doc, en)
	if err != nil {
		return item, err
	}
	if hit {
		pk, e := xmss.ParsePublicKey(c.lookupCertXMSSPubKey(en.CandidateID, en.CertID))
		if e != nil {
			return item, e
		}
		msg, e := VoteMsgTranscript(domain, en.CertID, height, round, kind, ts, doc)
		if e != nil {
			return item, e
		}
		return xmss.VerifyItem{PK: pk, Msg: msg, Sig: en.XMSSSignature[:]}, nil
	}
	return item, nil
}

func (c *CommitteeSnapshot) lookupCertXMSSPubKey(candID [20]byte, certID [32]byte) []byte {
	m := c.Member(candID)
	if m == nil {
		return nil
	}
	for _, v := range m.SubtreeCerts {
		if v != nil && v.CertID() == certID {
			return v.XMSSPubKey[:]
		}
	}
	return nil
}

func VerifyVoteStageC(domain [32]byte, c *CommitteeSnapshot, height uint64, round uint32, kind MsgKind, ts uint64, doc [32]byte, en EndorsementV2) error {
	if e := c.Validate(); e != nil {
		return e
	}
	v, voteKey, hit, e := c.itemWithCache(domain, height, round, kind, ts, doc, en)
	if e != nil {
		return e
	}
	if hit {
		return nil
	}
	voteXMSSVerifyCount.Add(1)
	if !xmss.Verify(v.PK, v.Msg, v.Sig) {
		return ErrInvalid
	}
	globalValidVoteCache.put(voteKey, struct{}{})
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
	seen := make(map[[20]byte]bool, len(votes))
	items := make([]xmss.VerifyItem, 0, len(votes))
	uncachedKeys := make([][32]byte, 0, len(votes))
	for _, v := range votes {
		if seen[v.Endorsement.CandidateID] {
			return ErrInvalid
		}
		seen[v.Endorsement.CandidateID] = true
		item, voteKey, hit, e := c.itemWithCache(domain, v.Height, v.Round, v.Kind, v.Endorsement.TimestampNano, v.DocumentHash, v.Endorsement)
		if e != nil {
			return e
		}
		if hit {
			continue
		}
		items = append(items, item)
		uncachedKeys = append(uncachedKeys, voteKey)
	}
	if len(items) > 0 {
		voteXMSSVerifyCount.Add(uint64(len(items)))
		if !xmss.VerifyBatchAll(items, workers) {
			return ErrInvalid
		}
		for _, vk := range uncachedKeys {
			globalValidVoteCache.put(vk, struct{}{})
		}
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
	InlineCerts                []*SubtreeCert
	Endorsement                EndorsementV2
}

func (c *CommitteeSnapshot) verifyVoteWithCert(domain [32]byte, m *CommitteeMember, cert *SubtreeCert, height uint64, round uint32, kind MsgKind, ts uint64, doc [32]byte, en EndorsementV2) error {
	if !m.HasValidConsensusKey() || cert == nil || en.TimestampNano != ts {
		return ErrInvalid
	}
	if cert.CandidateID != m.CandidateID || cert.SubtreeSeq != en.SubtreeSeq ||
		cert.Generation != m.Guard.Generation || cert.SubtreeSeq < m.Guard.MinSubtreeSeqFloor ||
		c.Epoch < cert.StartEpoch || c.Epoch > cert.EndEpoch || cert.CertID() != en.CertID {
		return ErrInvalid
	}
	if (cert.SignerRole == SignerRoleRoot && m.Guard.RootAlgID != pqcrypto.AlgSLHDSA192s) ||
		(cert.SignerRole == SignerRoleSubroot && m.Guard.SubRootAlgID != pqcrypto.AlgSLHDSA192s) {
		return ErrInvalid
	}
	enBytes, e := en.MarshalBinary()
	if e != nil {
		return e
	}
	voteKey := voteVerifyCacheKey(domain, c.Epoch, m, height, round, kind, ts, doc, enBytes)
	if _, ok := globalValidVoteCache.get(voteKey); ok {
		if _, e := verifyCertRoleCachedOrVerify(domain, cert, m, c.Epoch); e == nil {
			return nil
		}
	}
	pk, e := verifyCertRoleCachedOrVerify(domain, cert, m, c.Epoch)
	if e != nil {
		return e
	}
	msg, e := VoteMsgTranscript(domain, en.CertID, height, round, kind, ts, doc)
	if e != nil {
		return e
	}
	voteXMSSVerifyCount.Add(1)
	if !xmss.Verify(pk, msg, en.XMSSSignature[:]) {
		return ErrInvalid
	}
	globalValidVoteCache.put(voteKey, struct{}{})
	return nil
}

func (c *CommitteeSnapshot) verifyAndAttachInlineCerts(domain [32]byte, inline []*SubtreeCert) (*CommitteeSnapshot, error) {
	if len(inline) == 0 {
		return c, nil
	}
	overlay := *c
	overlay.Members = make([]CommitteeMember, len(c.Members))
	copy(overlay.Members, c.Members)
	idxByCand := make(map[[20]byte]int, len(overlay.Members))
	copiedCerts := make([]bool, len(overlay.Members))
	for i := range overlay.Members {
		idxByCand[overlay.Members[i].CandidateID] = i
	}
	seenInline := make(map[[32]byte]struct{}, len(inline))
	for _, cert := range inline {
		if cert == nil || !cert.validFields() {
			return nil, ErrInvalid
		}
		cid := cert.CertID()
		if _, dup := seenInline[cid]; dup {
			return nil, ErrInvalid
		}
		seenInline[cid] = struct{}{}
		memberIdx, ok := idxByCand[cert.CandidateID]
		if !ok {
			return nil, ErrInvalid
		}
		m := &overlay.Members[memberIdx]
		if !m.HasValidConsensusKey() ||
			cert.Generation != m.Guard.Generation ||
			cert.SubtreeSeq < m.Guard.MinSubtreeSeqFloor ||
			c.Epoch < cert.StartEpoch || c.Epoch > cert.EndEpoch {
			return nil, ErrInvalid
		}
		if (cert.SignerRole == SignerRoleRoot && m.Guard.RootAlgID != pqcrypto.AlgSLHDSA192s) ||
			(cert.SignerRole == SignerRoleSubroot && m.Guard.SubRootAlgID != pqcrypto.AlgSLHDSA192s) {
			return nil, ErrInvalid
		}
		if _, err := verifyCertRoleCachedOrVerify(domain, cert, m, c.Epoch); err != nil {
			return nil, ErrInvalid
		}
		exists := false
		for _, existing := range m.SubtreeCerts {
			if existing != nil && existing.CertID() == cid {
				exists = true
				break
			}
		}
		if !exists {
			if !copiedCerts[memberIdx] {
				m.SubtreeCerts = append([]*SubtreeCert(nil), m.SubtreeCerts...)
				copiedCerts[memberIdx] = true
			}
			m.SubtreeCerts = append(m.SubtreeCerts, cert)
		}
	}
	return &overlay, nil
}

// VerifyProposalStageC verifies transferable evidence. The caller must enforce
// its local lock: a NONE proposal cannot release it, and an unlock proof must
// be strictly newer than that lock's round.
func VerifyProposalStageC(domain [32]byte, c *CommitteeSnapshot, p Proposal, workers int) error {
	if e := c.Validate(); e != nil {
		return e
	}
	if e := VerifyHeightWindow(p.Height, c.StartHeight, c.EndHeight); e != nil {
		return e
	}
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
	proposer := c.Member(p.Endorsement.CandidateID)
	if !proposer.HasValidConsensusKey() {
		return ErrInvalid
	}
	var proposerCert *SubtreeCert
	findMatchingCert := func(certs []*SubtreeCert) (*SubtreeCert, error) {
		var matched *SubtreeCert
		for _, v := range certs {
			if v == nil || v.CandidateID != proposer.CandidateID || v.SubtreeSeq != p.Endorsement.SubtreeSeq ||
				v.Generation != proposer.Guard.Generation || v.SubtreeSeq < proposer.Guard.MinSubtreeSeqFloor ||
				c.Epoch < v.StartEpoch || c.Epoch > v.EndEpoch {
				continue
			}
			if v.CertID() == p.Endorsement.CertID {
				if matched != nil {
					return nil, ErrInvalid
				}
				matched = v
			}
		}
		return matched, nil
	}
	if proposerCert, e = findMatchingCert(proposer.SubtreeCerts); e != nil {
		return e
	}
	if proposerCert == nil && len(p.InlineCerts) > 0 {
		if proposerCert, e = findMatchingCert(p.InlineCerts); e != nil {
			return e
		}
	}
	// Verify the proposer's certificate and outer ROUND_PROPOSAL signature FIRST
	// before checking any additional inline certificates or PoL/PoU votes.
	if e := c.verifyVoteWithCert(domain, proposer, proposerCert, p.Height, p.Round, MsgKindRoundProposal, p.Endorsement.TimestampNano, doc, p.Endorsement); e != nil {
		return e
	}
	overlay, e := c.verifyAndAttachInlineCerts(domain, p.InlineCerts)
	if e != nil {
		return e
	}
	if p.PolMode != PolModeNone {
		return verifyVotes(domain, overlay, proof, workers)
	}
	return nil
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
		m := c.Member(en.CandidateID)
		if m == nil || m.Guard == nil {
			return ErrInvalid
		}
		next[i] = cursors[en.CandidateID]
		if e := next[i].AdvanceCommitCursorWithGeneration(m.Guard.Generation, en.SubtreeSeq, en.CertID, en.LeafIndex); e != nil {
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

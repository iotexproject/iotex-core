// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"math/big"
	"sort"
	"strings"

	"encoding/hex"

	"github.com/ethereum/go-ethereum/common"
)

type promotion struct {
	Proposer            common.Address
	Target              SchemeTier
	Build               [32]byte
	Nonce, Start, End   uint64
	Bond                *big.Int
	Cancelled, Resolved bool
}

// Artifact URIs use sha256:<64 hex digits> followed optionally by a location.
// The commitment identifies public source, build recipe, ELF and ABI artifacts.
func artifactCommitment(uri string) [32]byte {
	var h [32]byte
	if !strings.HasPrefix(uri, "sha256:") || len(uri) < 71 {
		return h
	}
	b, e := hex.DecodeString(uri[7:71])
	if e == nil {
		copy(h[:], b)
	}
	return h
}

func (t *transition) end(v *vaultState) uint64 {
	end := min(t.s.BlockNumber(), v.Record.LockUntilBlock)
	if v.Record.Status == Broken {
		end = min(end, v.Record.BrokenBlock)
	}
	s, e := t.findScheme(v.Record.SchemeId)
	if e == nil && s != nil {
		if s.Record.Tier == Tier3Quarantined {
			end = min(end, s.Record.TierUpdatedBlock)
		}
		if s.Broken {
			end = min(end, s.BrokenBlock)
		}
	}
	return max(end, v.Record.CreatedBlock)
}

func (t *transition) survived(v *vaultState) uint64 {
	if !v.Qualified {
		return 0
	}
	return t.end(v) - v.Record.CreatedBlock
}

type exposureEvent struct {
	Height uint64
	Delta  *big.Int
	Count  int
}

func addTranche(tranches *[]tranche, amount *big.Int, start uint64) bool {
	ts := *tranches
	for i := len(ts) - 1; i >= 0; i-- {
		if ts[i].Start == start {
			ts[i].Amount.Add(ts[i].Amount, amount)
			return true
		}
	}
	if len(ts) >= MaxTranchesPerVault {
		return false
	}
	*tranches = append(ts, tranche{Amount: new(big.Int).Set(amount), Start: start})
	return true
}

// exposureStep advances exposure state (blocks0, integral0, and optional since blocks)
// across a sorted slice of endpoint events in (last, limit].
func exposureStep(
	events []exposureEvent,
	last uint64,
	amount *big.Int,
	count int,
	blocks0 uint64,
	integral0 *big.Int,
	since uint64,
	blocksSince uint64,
	limit uint64,
	hasLimit bool,
) (uint64, *big.Int, uint64, uint64, *big.Int, int, error) {
	advanceSpan := func(from, to uint64) error {
		if to <= from || count <= 0 {
			return nil
		}
		span := to - from
		var e error
		blocks0, e = addHeight(blocks0, span)
		if e != nil {
			return e
		}
		capAmt := new(big.Int).Set(amount)
		if capAmt.Cmp(ExposureCapRau) > 0 {
			capAmt.Set(ExposureCapRau)
		}
		integral0.Add(integral0, new(big.Int).Mul(capAmt, new(big.Int).SetUint64(span)))
		if checked(integral0) != nil {
			return ErrOverflow
		}
		if since > 0 && to > since {
			sFrom := max(from, since)
			blocksSince, e = addHeight(blocksSince, to-sFrom)
			if e != nil {
				return e
			}
		}
		return nil
	}

	sort.SliceStable(events, func(i, j int) bool { return events[i].Height < events[j].Height })
	for _, ev := range events {
		if hasLimit && ev.Height > limit {
			break
		}
		if err := advanceSpan(last, ev.Height); err != nil {
			return 0, nil, 0, 0, nil, 0, err
		}
		amount.Add(amount, ev.Delta)
		count += ev.Count
		last = ev.Height
	}
	if hasLimit && limit > last {
		if err := advanceSpan(last, limit); err != nil {
			return 0, nil, 0, 0, nil, 0, err
		}
		last = limit
	}
	return blocks0, integral0, blocksSince, last, amount, count, nil
}

func (t *transition) canRetireVault(v *vaultState, s *schemeMeta, end, targetH uint64) bool {
	if end > targetH {
		return false
	}
	for _, tr := range v.Tranches {
		if v.Record.LockUntilBlock >= tr.Start && v.Record.LockUntilBlock-tr.Start >= MinLockBlocks && tr.Start > targetH {
			return false
		}
	}
	if v.Record.Status != Active || t.s.BlockNumber() > targetH && v.Record.LockUntilBlock <= targetH {
		return true
	}
	return s != nil && (s.Broken || s.Record.Tier == Tier3Quarantined)
}

type activeVaultInfo struct {
	vid uint64
	v   *vaultState
	end uint64
}

func (t *transition) collectExposureEvents(id uint16, aqv []uint64, cpHeight, maxH uint64, hasMaxH bool) ([]activeVaultInfo, []exposureEvent, error) {
	snaps := make([]activeVaultInfo, 0, len(aqv))
	events := make([]exposureEvent, 0, len(aqv)*2)
	for _, vid := range aqv {
		v, err := t.loadVault(vid)
		if err != nil {
			return nil, nil, err
		}
		if v == nil || v.Record.SchemeId != id || !v.Qualified {
			continue
		}
		end := t.end(v)
		snaps = append(snaps, activeVaultInfo{vid: vid, v: v, end: end})
		preAmt := zero()
		preCount := 0
		for _, tr := range v.Tranches {
			if v.Record.LockUntilBlock < tr.Start || v.Record.LockUntilBlock-tr.Start < MinLockBlocks {
				continue
			}
			if tr.Start <= cpHeight {
				if end > tr.Start {
					preAmt.Add(preAmt, tr.Amount)
					preCount++
				}
			} else if (!hasMaxH || tr.Start <= maxH) && end > tr.Start {
				events = append(events, exposureEvent{tr.Start, new(big.Int).Set(tr.Amount), 1})
				if !hasMaxH || end <= maxH {
					events = append(events, exposureEvent{end, new(big.Int).Neg(tr.Amount), -1})
				}
			}
		}
		if preCount > 0 && end > cpHeight && (!hasMaxH || end <= maxH) {
			events = append(events, exposureEvent{end, new(big.Int).Neg(preAmt), -preCount})
		}
	}
	return snaps, events, nil
}

// advanceExposure folds settled history up to min(limitH, BlockNumber()-1) into
// the per-scheme exposure checkpoint and prunes settled vaults from activeQV.
func (t *transition) advanceExposure(id uint16, limitH uint64, maxEvents uint64) (uint64, error) {
	now := t.s.BlockNumber()
	if now == 0 {
		return 0, nil
	}
	safeH := now - 1
	targetH := min(limitH, safeH)
	cp, err := t.loadExposureCP(id)
	if err != nil {
		return 0, err
	}
	if targetH <= cp.Height {
		return cp.Height, nil
	}
	aqv, err := t.loadActiveQV(id)
	if err != nil {
		return 0, err
	}
	s, err := t.findScheme(id)
	if err != nil {
		return 0, err
	}

	snaps, events, err := t.collectExposureEvents(id, aqv, cp.Height, targetH, true)
	if err != nil {
		return 0, err
	}

	sort.SliceStable(events, func(i, j int) bool { return events[i].Height < events[j].Height })
	if maxEvents > 0 && uint64(len(events)) > maxEvents {
		cutoff := events[maxEvents-1].Height
		if cutoff < targetH {
			targetH = cutoff
		}
	}

	b0, int0, bTier, lastH, amt, cnt, err := exposureStep(
		events,
		cp.Height,
		new(big.Int).Set(cp.ActiveAmt),
		int(cp.ActiveCount),
		cp.Blocks0,
		new(big.Int).Set(cp.Integral0),
		cp.TierSince,
		cp.BlocksTier,
		targetH,
		true,
	)
	if err != nil {
		return 0, err
	}
	cp.Height = lastH
	cp.Blocks0 = b0
	cp.Integral0 = int0
	cp.BlocksTier = bTier
	cp.ActiveAmt = amt
	cp.ActiveCount = uint64(cnt)
	t.dirtyExpCPs[id] = true

	kept := make([]uint64, 0, len(snaps))
	for _, sn := range snaps {
		if !t.canRetireVault(sn.v, s, sn.end, targetH) {
			kept = append(kept, sn.vid)
		}
	}
	if len(kept) != len(aqv) {
		t.activeQVs[id] = kept
		t.dirtyActiveQVs[id] = true
	}
	return targetH, nil
}

const reservedRegistrantQVSlots = 32

func (t *transition) countNonRegistrantActiveQV(aqv []uint64, registrant common.Address) (int, error) {
	nonReg := 0
	for _, existingVid := range aqv {
		existingVault, err := t.loadVault(existingVid)
		if err != nil {
			return 0, err
		}
		if existingVault != nil && existingVault.Record.Creator != registrant {
			nonReg++
		}
	}
	return nonReg, nil
}

func (t *transition) addActiveQV(id uint16, vid uint64) error {
	if t.s.BlockNumber() > 0 {
		if _, err := t.advanceExposure(id, t.s.BlockNumber()-1, 0); err != nil {
			return err
		}
	}
	aqv, err := t.loadActiveQV(id)
	if err != nil {
		return err
	}
	for _, existing := range aqv {
		if existing == vid {
			return nil
		}
	}
	if len(aqv) >= MaxActiveQualifiedVaultsPerScheme {
		return ErrInvalidInput
	}
	s, err := t.findScheme(id)
	if err != nil {
		return err
	}
	nonRegLimit := MaxActiveQualifiedVaultsPerScheme - reservedRegistrantQVSlots
	if s != nil && s.Record.Registrant != (common.Address{}) && t.ctx.Caller != s.Record.Registrant && len(aqv) >= nonRegLimit {
		nonReg, countErr := t.countNonRegistrantActiveQV(aqv, s.Record.Registrant)
		if countErr != nil {
			return countErr
		}
		if nonReg >= nonRegLimit {
			return ErrInvalidInput
		}
	}
	t.activeQVs[id] = append(aqv, vid)
	t.dirtyActiveQVs[id] = true
	return nil
}

// exposure combines the checkpointed prefix [0, cp.Height] with the live tail
// (cp.Height, BlockNumber()] over the bounded active qualified vault set.
func (t *transition) exposure(id uint16, since uint64) (uint64, *big.Int, error) {
	cp, err := t.loadExposureCP(id)
	if err != nil {
		return 0, nil, err
	}
	aqv, err := t.loadActiveQV(id)
	if err != nil {
		return 0, nil, err
	}
	_, events, err := t.collectExposureEvents(id, aqv, cp.Height, 0, false)
	if err != nil {
		return 0, nil, err
	}

	bTier := uint64(0)
	if since > 0 && since == cp.TierSince {
		bTier = cp.BlocksTier
	}
	b0, int0, bSince, _, _, _, err := exposureStep(
		events,
		cp.Height,
		new(big.Int).Set(cp.ActiveAmt),
		int(cp.ActiveCount),
		cp.Blocks0,
		new(big.Int).Set(cp.Integral0),
		since,
		bTier,
		0,
		false,
	)
	if err != nil {
		return 0, nil, err
	}
	if since > 0 {
		return bSince, int0, nil
	}
	return b0, int0, nil
}

// RecordVaultExposure records a funded, eligible top-up tranche inside the
// enclosing transaction. The amount must already be included in bounty balance.
func RecordVaultExposure(s StateBackend, id uint64, amount *big.Int) error {
	if checked(amount) != nil || amount.Sign() == 0 {
		return ErrInvalidInput
	}
	t, e := newTransition(s, CallContext{To: AddrBountyVault})
	if e != nil {
		return e
	}
	v, e := t.loadVault(id)
	if e != nil || v == nil || v.Record.Status != Active || t.s.BlockNumber() >= v.Record.LockUntilBlock || v.Record.LockUntilBlock-t.s.BlockNumber() < MinLockBlocks {
		return ErrInvalidInput
	}
	sum := zero()
	for _, tr := range v.Tranches {
		sum.Add(sum, tr.Amount)
	}
	sum.Add(sum, amount)
	if sum.Cmp(v.Record.BountyBalance) > 0 {
		return ErrInvalidInput
	}
	if !addTranche(&v.Tranches, amount, t.s.BlockNumber()) {
		return ErrInvalidInput
	}
	t.dirtyVaults[v.Record.VaultId] = true
	return t.commit()
}

func (t *transition) intactCanaries(id uint16, epoch uint64, set [32]byte) uint64 {
	ready := t.getCanaryReady(id, epoch, set)
	broken := t.getCanaryBroken(id, epoch, set)
	if ready <= broken {
		return 0
	}
	return ready - broken
}

func (t *transition) ready(s *schemeMeta) bool {
	if s.Record.Kind == Hash {
		aqv, err := t.loadActiveQV(s.Record.SchemeId)
		if err != nil {
			return false
		}
		for _, vid := range aqv {
			v, err := t.loadVault(vid)
			if err != nil || v == nil {
				continue
			}
			if v.Record.SchemeId == s.Record.SchemeId && v.Qualified && v.Record.Status == Active &&
				t.s.BlockNumber() < v.Record.LockUntilBlock && (v.Record.Mode == HashCollision || v.Record.Mode == CanonicalPreimage) {
				return true
			}
		}
		return false
	}
	epoch, set, _, e := snapshot(t.s)
	if e != nil {
		return false
	}
	return t.intactCanaries(s.Record.SchemeId, epoch, set) >= CanaryReadinessThreshold
}

func (t *transition) qualifies(s *schemeMeta, target SchemeTier) bool {
	if s.Broken || s.Record.MaxVerifyGas > 5000000 || !((s.Record.Tier == Tier0Shadow && target == Tier1Combiner) || (s.Record.Tier == Tier1Combiner && target == Tier2Active)) || !t.ready(s) {
		return false
	}
	if t.s.BlockNumber() > 0 {
		if _, err := t.advanceExposure(s.Record.SchemeId, t.s.BlockNumber()-1, 0); err != nil {
			return false
		}
	}
	n, integral, e := t.exposure(s.Record.SchemeId, 0)
	if e != nil || n < GraduationMinBlocks {
		return false
	}
	days := int64(MinBountyDaysCombiner)
	if target == Tier2Active {
		days = MinBountyDaysActive
		n, _, e = t.exposure(s.Record.SchemeId, s.Record.TierUpdatedBlock)
		if e != nil || n < GraduationMinBlocks {
			return false
		}
	}
	need := new(big.Int).Mul(rau(days), big.NewInt(BlocksPerDay))
	return integral.Cmp(need) >= 0
}

func (t *transition) propose(id uint16, target SchemeTier, build [32]byte) error {
	s, e := t.findScheme(id)
	if e != nil || s == nil || build == ([32]byte{}) || (s.Promotion != nil && !s.Promotion.Resolved) || value(t.ctx).Cmp(PromotionBond) != 0 || !t.qualifies(s, target) {
		return ErrInvalidInput
	}
	end, e := addHeight(t.s.BlockNumber(), OptimisticPromotionWindow)
	if e != nil {
		return e
	}
	if _, e = addHeight(end, OptimisticPromotionWindow); e != nil {
		return e
	}
	if s.ProposalNonce == ^uint64(0) {
		return ErrOverflow
	}
	if e = t.deposit(); e != nil {
		return e
	}
	s.ProposalNonce++
	bond := value(t.ctx)
	t.markTotalsDirty()
	t.totals.PBond.Add(t.totals.PBond, bond)
	s.Promotion = &promotion{Proposer: t.ctx.Caller, Target: target, Build: build, Nonce: s.ProposalNonce, Start: t.s.BlockNumber(), End: end, Bond: bond}
	t.markSchemeDirty(id)
	return nil
}

var vetoArgs = arguments("uint8", "uint64", "bytes32", "uint64", "bytes32", "bytes[]")

// PackPromotionVeto encodes version 1, epoch, set hash, deadline, report and signatures.
func PackPromotionVeto(epoch uint64, set [32]byte, deadline uint64, report [32]byte, sigs [][]byte) ([]byte, error) {
	return vetoArgs.Pack(uint8(1), epoch, set, deadline, report, sigs)
}

func (t *transition) veto(id uint16, b []byte) error {
	s, e := t.findScheme(id)
	if e != nil || s == nil || s.Promotion == nil || s.Promotion.Resolved || s.Promotion.Cancelled || t.s.BlockNumber() >= s.Promotion.End {
		return ErrInvalidInput
	}
	a, e := unpack(vetoArgs, b)
	if e != nil {
		return e
	}
	epoch, set, _, e := t.snapshotAndFreeze()
	if e != nil {
		return e
	}
	deadline := a[3].(uint64)
	report := a[4].([32]byte)
	if a[0].(uint8) != 1 || a[1].(uint64) != epoch || a[2].([32]byte) != set || t.s.BlockNumber() > deadline || report == ([32]byte{}) {
		return ErrUnauthorized
	}
	p := s.Promotion
	d := digest([]byte("IoTeX-IIP67-PromotionVeto-v4"), u64(t.s.ChainID()), AddrCipherRegistry[:], u16(id), s.Record.CodeHash[:], u64(epoch), set[:], u64(p.Nonce), []byte{byte(p.Target)}, p.Build[:], u64(p.End), u64(deadline), report[:])
	if e = verifyQuorum(t.s, t.limiter, d, a[5].([][]byte)); e != nil {
		return e
	}
	p.Cancelled = true
	p.Resolved = true
	t.markTotalsDirty()
	t.totals.PBond.Sub(t.totals.PBond, p.Bond)
	t.burn(p.Bond)
	t.markSchemeDirty(id)
	return nil
}

func (t *transition) finalize(id uint16, expire bool) error {
	s, e := t.findScheme(id)
	if e != nil || s == nil || s.Promotion == nil || s.Promotion.Resolved {
		return ErrInvalidInput
	}
	p := s.Promotion
	if t.s.BlockNumber() < p.End {
		return ErrInvalidInput
	}
	if !p.Cancelled {
		ready := t.qualifies(s, p.Target)
		if expire {
			if t.s.BlockNumber()-p.End < OptimisticPromotionWindow || ready {
				return ErrInvalidInput
			}
		} else {
			if !ready {
				return ErrInvalidInput
			}
			old := s.Record.Tier
			if old == Tier0Shadow && p.Target == Tier1Combiner {
				if t.s.BlockNumber() > 0 {
					if _, err := t.advanceExposure(id, t.s.BlockNumber()-1, 0); err != nil {
						return err
					}
				}
				cp, err := t.loadExposureCP(id)
				if err != nil {
					return err
				}
				cp.TierSince = t.s.BlockNumber()
				cp.BlocksTier = 0
				t.dirtyExpCPs[id] = true
			}
			s.Record.Tier = p.Target
			s.Record.TierUpdatedBlock = t.s.BlockNumber()
			t.event(AddrCipherRegistry, "SchemeTierChanged(uint16,uint8,uint8,uint64)", []common.Hash{EncodeUint64(uint64(id))}, arguments("uint8", "uint8", "uint64"), uint8(old), uint8(p.Target), t.s.BlockNumber())
		}
	}
	p.Resolved = true
	t.markTotalsDirty()
	t.totals.PBond.Sub(t.totals.PBond, p.Bond)
	if e = t.award(p.Proposer, p.Bond, 0); e != nil {
		return e
	}
	t.markSchemeDirty(id)
	return nil
}

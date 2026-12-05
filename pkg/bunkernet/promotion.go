// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"encoding/hex"
	"github.com/ethereum/go-ethereum/common"
	"math/big"
	"sort"
	"strings"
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
	s := t.r.find(v.Record.SchemeId)
	if s != nil && s.Record.Tier == Tier3Quarantined {
		end = min(end, s.Record.TierUpdatedBlock)
	}
	if s != nil && s.Broken {
		end = min(end, s.BrokenBlock)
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

// exposure scans deterministic interval endpoints, never individual blocks.
// Production integration must meter history size or checkpoint these endpoints.
func (t *transition) exposure(id uint16, since uint64) (uint64, *big.Int, error) {
	events := []exposureEvent{}
	for i := range t.l.Vaults {
		v := &t.l.Vaults[i]
		if v.Record.SchemeId != id || !v.Qualified {
			continue
		}
		end := t.end(v)
		for _, tr := range v.Tranches {
			start := max(since, tr.Start)
			if end <= start || v.Record.LockUntilBlock < tr.Start || v.Record.LockUntilBlock-tr.Start < MinLockBlocks {
				continue
			}
			events = append(events, exposureEvent{start, new(big.Int).Set(tr.Amount), 1}, exposureEvent{end, new(big.Int).Neg(tr.Amount), -1})
		}
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].Height < events[j].Height })
	amount, integral := zero(), zero()
	var blocks, last uint64
	count := 0
	for _, ev := range events {
		span := ev.Height - last
		if count > 0 {
			var e error
			blocks, e = addHeight(blocks, span)
			if e != nil {
				return 0, nil, e
			}
			cap := new(big.Int).Set(amount)
			if cap.Cmp(ExposureCapRau) > 0 {
				cap.Set(ExposureCapRau)
			}
			integral.Add(integral, new(big.Int).Mul(cap, new(big.Int).SetUint64(span)))
			if checked(integral) != nil {
				return 0, nil, ErrOverflow
			}
		}
		amount.Add(amount, ev.Delta)
		count += ev.Count
		last = ev.Height
	}
	return blocks, integral, nil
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
	v := t.l.find(id)
	if v == nil || v.Record.Status != Active || t.s.BlockNumber() >= v.Record.LockUntilBlock || v.Record.LockUntilBlock-t.s.BlockNumber() < MinLockBlocks {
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
	v.Tranches = append(v.Tranches, tranche{new(big.Int).Set(amount), t.s.BlockNumber()})
	return t.commit()
}
func (t *transition) ready(s *schemeState) bool {
	if s.Record.Kind == Hash {
		for i := range t.l.Vaults {
			v := &t.l.Vaults[i]
			if v.Record.SchemeId == s.Record.SchemeId && v.Qualified && v.Record.Status == Active && t.s.BlockNumber() < v.Record.LockUntilBlock && (v.Record.Mode == HashCollision || v.Record.Mode == CanonicalPreimage) {
				return true
			}
		}
		return false
	}
	epoch, set, _, e := snapshot(t.s)
	if e != nil {
		return false
	}
	n := 0
	for _, c := range s.Canaries {
		if c.Epoch == epoch && c.SetHash == set && c.Ready && !c.Broken {
			n++
		}
	}
	return n >= CanaryReadinessThreshold
}
func (t *transition) qualifies(s *schemeState, target SchemeTier) bool {
	if s.Broken || s.Record.MaxVerifyGas > 5000000 || !((s.Record.Tier == Tier0Shadow && target == Tier1Combiner) || (s.Record.Tier == Tier1Combiner && target == Tier2Active)) || !t.ready(s) {
		return false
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
	s := t.r.find(id)
	if s == nil || build == ([32]byte{}) || (s.Promotion != nil && !s.Promotion.Resolved) || value(t.ctx).Cmp(PromotionBond) != 0 || !t.qualifies(s, target) {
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
	s.Promotion = &promotion{Proposer: t.ctx.Caller, Target: target, Build: build, Nonce: s.ProposalNonce, Start: t.s.BlockNumber(), End: end, Bond: value(t.ctx)}
	return nil
}

var vetoArgs = arguments("uint8", "uint64", "bytes32", "uint64", "bytes32", "bytes[]")

// PackPromotionVeto encodes version 1, epoch, set hash, deadline, report and signatures.
func PackPromotionVeto(epoch uint64, set [32]byte, deadline uint64, report [32]byte, sigs [][]byte) ([]byte, error) {
	return vetoArgs.Pack(uint8(1), epoch, set, deadline, report, sigs)
}
func (t *transition) veto(id uint16, b []byte) error {
	s := t.r.find(id)
	if s == nil || s.Promotion == nil || s.Promotion.Resolved || s.Promotion.Cancelled || t.s.BlockNumber() >= s.Promotion.End {
		return ErrInvalidInput
	}
	a, e := unpack(vetoArgs, b)
	if e != nil {
		return e
	}
	epoch, set, _, e := snapshot(t.s)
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
	if e = verifyQuorum(t.s, d, a[5].([][]byte)); e != nil {
		return e
	}
	p.Cancelled = true
	p.Resolved = true
	t.burn(p.Bond)
	return nil
}
func (t *transition) finalize(id uint16, expire bool) error {
	s := t.r.find(id)
	if s == nil || s.Promotion == nil || s.Promotion.Resolved {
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
			s.Record.Tier = p.Target
			s.Record.TierUpdatedBlock = t.s.BlockNumber()
			t.event(AddrCipherRegistry, "SchemeTierChanged(uint16,uint8,uint8,uint64)", []common.Hash{EncodeUint64(uint64(id))}, arguments("uint8", "uint8", "uint64"), uint8(old), uint8(p.Target), t.s.BlockNumber())
		}
	}
	p.Resolved = true
	t.award(p.Proposer, p.Bond, 0)
	return nil
}

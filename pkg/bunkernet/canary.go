// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"bytes"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type canary struct {
	Epoch         uint64
	SetHash       [32]byte
	Delegates     [24]DelegateKeyInfo
	Slot          uint64
	Key           []byte
	Anchor        uint64
	AnchorHash    [32]byte
	TestA, TestB  [32]byte
	Ready, Broken bool
	Slots         [16]*bondCommit
	NextCommit    uint64
}

var canaryRegistrationArgs = arguments("uint8", "uint8", "uint64", "uint64", "bytes", "uint64", "bytes", "bytes")
var canaryProofArgs = arguments("uint8", "uint8", "uint64", "uint64", "uint64", "bytes32", "bytes32", "bytes")

// PackCanaryRegistration encodes version 1. Action 0 reserves a key; action 1
// supplies its anchored self-tests. Slot is the authenticated snapshot index.
func PackCanaryRegistration(action uint8, epoch, slot uint64, key []byte, anchor uint64, a, b []byte) ([]byte, error) {
	return canaryRegistrationArgs.Pack(uint8(1), action, epoch, slot, key, anchor, a, b)
}

// PackCanaryProof encodes version 1. Action 0 commits with a payable bond;
// action 1 reveals; action 2 prunes expired slots without admitting a claim.
func PackCanaryProof(action uint8, epoch, slot, id uint64, hash, salt [32]byte, proof []byte) ([]byte, error) {
	return canaryProofArgs.Pack(uint8(1), action, epoch, slot, id, hash, salt, proof)
}

func (t *transition) registerCanary(id uint16, b []byte) error {
	s, e := t.findScheme(id)
	if e != nil || s == nil || s.Record.Kind != Signature || s.Record.Tier == Tier3Quarantined {
		return ErrInvalidInput
	}
	a, e := unpack(canaryRegistrationArgs, b)
	if e != nil {
		return e
	}
	epoch, set, ds, e := t.snapshotAndFreeze()
	if e != nil {
		return e
	}
	slot := a[3].(uint64)
	key := a[4].([]byte)
	if a[0].(uint8) != 1 || a[2].(uint64) != epoch || slot >= 24 || t.ctx.Caller != ds[slot].OperatorAddr || len(key) < int(s.Record.PubKeyMinBytes) || len(key) > int(s.Record.PubKeyMaxBytes) {
		return ErrUnauthorized
	}
	c, e := t.loadCanary(id, epoch, slot)
	if e != nil {
		return e
	}
	ck := canaryKey{SchemeId: id, Epoch: epoch, Slot: slot}
	switch a[1].(uint8) {
	case 0:
		if c != nil || a[5].(uint64) != 0 || len(a[6].([]byte)) != 0 || len(a[7].([]byte)) != 0 {
			return ErrInvalidInput
		}
		uk := keyCanaryUniqueHash(key)
		if t.canaryKeyAdds[uk] || DecodeUint64(t.s.GetState(AddrCipherRegistry, uk)) != 0 {
			return ErrInvalidInput
		}
		anchor, e := addHeight(t.s.BlockNumber(), AnchorDelayBlocks)
		if e != nil {
			return e
		}
		t.canaryKeyAdds[uk] = true
		t.canaries[ck] = &canary{
			Epoch:      epoch,
			SetHash:    set,
			Delegates:  ds,
			Slot:       slot,
			Key:        bytes.Clone(key),
			Anchor:     anchor,
			NextCommit: 1,
		}
		t.dirtyCanaries[ck] = true
		return nil
	case 1:
		if c == nil || c.Ready || c.SetHash != set || !bytes.Equal(key, c.Key) || a[5].(uint64) != c.Anchor {
			return ErrInvalidInput
		}
		if e = anchorValid(t.s, c.Anchor, s.Record.RegisteredBlock); e != nil {
			return e
		}
		var code []byte
		if s.Record.SchemeId >= 0x100 {
			code, e = t.loadCode(id)
			if e != nil || len(code) == 0 {
				return ErrInvalidInput
			}
		}
		ok, _, stErr := selfTestsMeteredWithErr(t.limiter, t.s, s.Record, code, key, a[6].([]byte), a[7].([]byte), c.Anchor, t.isBunkerNet, t.cache)
		if stErr != nil {
			return stErr
		}
		if !ok {
			return ErrInvalidInput
		}
		c.Ready = true
		c.AnchorHash = t.s.BlockHash(c.Anchor)
		c.TestA, c.TestB = SelfTestDigests(t.s.ChainID(), id, c.AnchorHash, key)
		t.dirtyCanaries[ck] = true
		t.incCanaryReady(id, epoch, set)
		return nil
	}
	return ErrInvalidInput
}

func CanaryTarget(chain uint64, r SchemeRecord, epoch uint64, set [32]byte, slot uint64, claimant common.Address) [32]byte {
	return digest([]byte("IoTeX-IIP67-CanaryTarget-v4"), u64(chain), AddrCipherRegistry[:], u16(r.SchemeId), r.CodeHash[:], u64(epoch), set[:], u64(slot), claimant[:])
}

func CanaryCommit(target, salt [32]byte, proof []byte) [32]byte {
	return digest([]byte("IoTeX-IIP67-CanaryCommit-v4"), target[:], salt[:], u32(uint32(len(proof))), proof)
}

func (t *transition) slashCanary(c *bondCommit) error {
	tip := new(big.Int).Div(c.Bond, big.NewInt(10))
	t.markTotalsDirty()
	t.totals.U.Sub(t.totals.U, c.Bond)
	if e := t.award(t.ctx.Caller, tip, 0); e != nil {
		return e
	}
	t.burn(new(big.Int).Sub(c.Bond, tip))
	return nil
}

func (t *transition) canaryBreak(id uint16, b []byte) error {
	s, e := t.findScheme(id)
	if e != nil || s == nil {
		return ErrInvalidInput
	}
	a, e := unpack(canaryProofArgs, b)
	if e != nil {
		return e
	}
	epoch, set, _, e := t.snapshotAndFreeze()
	if e != nil {
		return e
	}
	op := a[1].(uint8)
	reqEpoch := a[2].(uint64)
	slot := a[3].(uint64)
	if a[0].(uint8) != 1 || (op != 2 && reqEpoch != epoch) {
		return ErrInvalidInput
	}
	c, e := t.loadCanary(id, reqEpoch, slot)
	if e != nil || c == nil || !c.Ready || c.Broken || (op != 2 && c.SetHash != set) {
		return ErrInvalidInput
	}
	ck := canaryKey{SchemeId: id, Epoch: reqEpoch, Slot: slot}
	if op != 0 && value(t.ctx).Sign() != 0 {
		return ErrInvalidInput
	}
	target := CanaryTarget(t.s.ChainID(), s.Record, epoch, set, c.Slot, t.ctx.Caller)
	switch op {
	case 0, 2:
		if a[4].(uint64) != 0 || a[6].([32]byte) != ([32]byte{}) || len(a[7].([]byte)) != 0 {
			return ErrInvalidInput
		}
		for i, slotCommit := range c.Slots {
			if slotCommit != nil {
				if expired(slotCommit, t.s.BlockNumber()) {
					if e = t.slashCanary(slotCommit); e != nil {
						return e
					}
					c.Slots[i] = nil
					t.dirtyCanaries[ck] = true
				} else if op == 2 && c.Epoch != epoch {
					if e = t.refundCommit(slotCommit.Owner, slotCommit.Bond); e != nil {
						return e
					}
					c.Slots[i] = nil
					t.dirtyCanaries[ck] = true
				}
			}
		}
		if op == 2 {
			return nil
		}
		if s.Record.Tier == Tier3Quarantined {
			return ErrInvalidInput
		}
		k := uint64(0)
		for _, slotCommit := range c.Slots {
			if slotCommit != nil {
				if slotCommit.Owner == t.ctx.Caller {
					return ErrInvalidInput
				}
				k++
			}
		}
		if k >= MaxActiveCommitsPerVault || c.NextCommit == ^uint64(0) {
			return ErrInvalidInput
		}
		if _, e = addHeight(t.s.BlockNumber(), MaxRevealBlocks); e != nil {
			return e
		}
		bond := new(big.Int).Mul(ClaimBond, new(big.Int).SetUint64((k+1)*(k+1)))
		if value(t.ctx).Cmp(bond) != 0 {
			return ErrInvalidInput
		}
		if e = t.deposit(); e != nil {
			return e
		}
		for i, slotCommit := range c.Slots {
			if slotCommit == nil {
				c.Slots[i] = &bondCommit{c.NextCommit, t.ctx.Caller, a[5].([32]byte), t.s.BlockNumber(), bond}
				break
			}
		}
		c.NextCommit++
		t.markTotalsDirty()
		t.totals.U.Add(t.totals.U, bond)
		t.dirtyCanaries[ck] = true
		return nil
	case 1:
		commitEntry, _ := findCommit(&c.Slots, a[4].(uint64))
		proof := a[7].([]byte)
		if commitEntry == nil || commitEntry.Owner != t.ctx.Caller || t.s.BlockNumber() < commitEntry.Block ||
			t.s.BlockNumber()-commitEntry.Block < MinRevealBlocks || t.s.BlockNumber()-commitEntry.Block > MaxRevealBlocks ||
			a[5].([32]byte) != ([32]byte{}) || len(proof) == 0 || len(proof) > int(s.Record.SigMaxBytes) ||
			commitEntry.Hash != CanaryCommit(target, a[6].([32]byte), proof) || target == c.TestA || target == c.TestB {
			return ErrInvalidInput
		}
		var code []byte
		if s.Record.SchemeId >= 0x100 {
			code, e = t.loadCode(id)
			if e != nil || len(code) == 0 {
				return ErrInvalidInput
			}
		}
		r := verifySignatureMetered(t.limiter, s.Record, code, c.Key, target[:], proof, t.s.ChainID(), t.isBunkerNet, t.cache)
		if r.Trap == ErrOutOfBudget {
			return ErrOutOfBudget
		}
		if !r.Success || !r.Valid {
			return ErrInvalidInput
		}
		c.Broken = true
		t.dirtyCanaries[ck] = true
		for i, loser := range c.Slots {
			if loser == nil {
				continue
			}
			if loser.Id == commitEntry.Id || !expired(loser, t.s.BlockNumber()) {
				if e = t.refundCommit(loser.Owner, loser.Bond); e != nil {
					return e
				}
			} else {
				if e = t.slashCanary(loser); e != nil {
					return e
				}
			}
			c.Slots[i] = nil
		}
		t.event(AddrCipherRegistry, "CanaryBroken(uint16,uint64,uint64,address)", []common.Hash{EncodeUint64(uint64(id)), EncodeUint64(epoch), EncodeUint64(c.Slot)}, arguments("address"), t.ctx.Caller)
		n := t.incCanaryBroken(id, epoch, set)
		if n >= CanaryQuarantineThreshold {
			return t.markBroken(s, true, t.ctx.Caller, 0)
		}
		return nil
	}
	return ErrInvalidInput
}

// DelegateSetHash computes the IIP-66 authority projection in snapshot order.
func DelegateSetHash(epoch uint64, ds [24]DelegateKeyInfo) [32]byte {
	b := append([]byte("IoTeX-IIP66-EpochValidatorSet-v1"), u64(epoch)...)
	b = append(b, 24)
	for i, d := range ds {
		h := crypto.Keccak256Hash(d.AuthPubKey)
		b = append(b, byte(i))
		b = append(b, d.OperatorAddr[:]...)
		b = append(b, u16(d.AuthAlgID)...)
		b = append(b, h[:]...)
	}
	return crypto.Keccak256Hash(b)
}

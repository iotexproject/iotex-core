// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"bytes"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"math/big"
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
	s := t.r.find(id)
	if s == nil || s.Record.Kind != Signature || s.Record.Tier == Tier3Quarantined {
		return ErrInvalidInput
	}
	a, e := unpack(canaryRegistrationArgs, b)
	if e != nil {
		return e
	}
	epoch, set, ds, e := snapshot(t.s)
	if e != nil {
		return e
	}
	slot := a[3].(uint64)
	key := a[4].([]byte)
	if a[0].(uint8) != 1 || a[2].(uint64) != epoch || slot >= 24 || t.ctx.Caller != ds[slot].OperatorAddr || len(key) < int(s.Record.PubKeyMinBytes) || len(key) > int(s.Record.PubKeyMaxBytes) {
		return ErrUnauthorized
	}
	var c *canary
	for i := range s.Canaries {
		if s.Canaries[i].Epoch == epoch && s.Canaries[i].Slot == slot {
			c = &s.Canaries[i]
			break
		}
	}
	switch a[1].(uint8) {
	case 0:
		if c != nil || a[5].(uint64) != 0 || len(a[6].([]byte)) != 0 || len(a[7].([]byte)) != 0 {
			return ErrInvalidInput
		}
		for _, r := range t.r.Schemes {
			for _, old := range r.Canaries {
				if bytes.Equal(old.Key, key) {
					return ErrInvalidInput
				}
			}
		}
		anchor, e := addHeight(t.s.BlockNumber(), 24)
		if e != nil {
			return e
		}
		s.Canaries = append(s.Canaries, canary{Epoch: epoch, SetHash: set, Delegates: ds, Slot: slot, Key: bytes.Clone(key), Anchor: anchor, NextCommit: 1})
		return nil
	case 1:
		if c == nil || c.Ready || c.SetHash != set || !bytes.Equal(key, c.Key) || a[5].(uint64) != c.Anchor {
			return ErrInvalidInput
		}
		if e = anchorValid(t.s, c.Anchor, s.Record.RegisteredBlock); e != nil {
			return e
		}
		if !selfTests(t.s, s.Record, s.Code, key, a[6].([]byte), a[7].([]byte), c.Anchor, t.isBunkerNet) {
			return ErrInvalidInput
		}
		c.Ready = true
		c.AnchorHash = t.s.BlockHash(c.Anchor)
		c.TestA, c.TestB = SelfTestDigests(t.s.ChainID(), id, c.AnchorHash, key)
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
func (t *transition) slashCanary(c *bondCommit) {
	tip := new(big.Int).Div(c.Bond, big.NewInt(10))
	t.award(t.ctx.Caller, tip, 0)
	t.burn(new(big.Int).Sub(c.Bond, tip))
}
func (t *transition) canaryBreak(id uint16, b []byte) error {
	s := t.r.find(id)
	if s == nil {
		return ErrInvalidInput
	}
	a, e := unpack(canaryProofArgs, b)
	if e != nil {
		return e
	}
	epoch, set, _, e := snapshot(t.s)
	if e != nil {
		return e
	}
	op := a[1].(uint8)
	if a[0].(uint8) != 1 || (op != 2 && a[2].(uint64) != epoch) {
		return ErrInvalidInput
	}
	var c *canary
	for i := range s.Canaries {
		if s.Canaries[i].Epoch == a[2].(uint64) && (op == 2 || s.Canaries[i].SetHash == set) && s.Canaries[i].Slot == a[3].(uint64) {
			c = &s.Canaries[i]
			break
		}
	}
	if c == nil || !c.Ready || c.Broken {
		return ErrInvalidInput
	}
	if op != 0 && value(t.ctx).Sign() != 0 {
		return ErrInvalidInput
	}
	target := CanaryTarget(t.s.ChainID(), s.Record, epoch, set, c.Slot, t.ctx.Caller)
	switch op {
	case 0, 2:
		if a[4].(uint64) != 0 || a[6].([32]byte) != ([32]byte{}) || len(a[7].([]byte)) != 0 {
			return ErrInvalidInput
		}
		for i, b := range c.Slots {
			if b != nil {
				if expired(b, t.s.BlockNumber()) {
					t.slashCanary(b)
					c.Slots[i] = nil
				} else if op == 2 && c.Epoch != epoch {
					t.award(b.Owner, b.Bond, 0)
					c.Slots[i] = nil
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
		for _, b := range c.Slots {
			if b != nil {
				if b.Owner == t.ctx.Caller {
					return ErrInvalidInput
				}
				k++
			}
		}
		if k >= 16 || c.NextCommit == ^uint64(0) {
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
		for i, b := range c.Slots {
			if b == nil {
				c.Slots[i] = &bondCommit{c.NextCommit, t.ctx.Caller, a[5].([32]byte), t.s.BlockNumber(), bond}
				break
			}
		}
		c.NextCommit++
		return nil
	case 1:
		b, _ := findCommit(&c.Slots, a[4].(uint64))
		proof := a[7].([]byte)
		if b == nil || b.Owner != t.ctx.Caller || t.s.BlockNumber() < b.Block || t.s.BlockNumber()-b.Block < 24 || t.s.BlockNumber()-b.Block > 1440 || a[5].([32]byte) != ([32]byte{}) || len(proof) == 0 || len(proof) > int(s.Record.SigMaxBytes) || b.Hash != CanaryCommit(target, a[6].([32]byte), proof) || target == c.TestA || target == c.TestB {
			return ErrInvalidInput
		}
		r := verifySignature(s.Record, s.Code, c.Key, target[:], proof, t.s.ChainID(), t.isBunkerNet, nil)
		if !r.Success || !r.Valid {
			return ErrInvalidInput
		}
		c.Broken = true
		for i, loser := range c.Slots {
			if loser == nil {
				continue
			}
			if loser.Id == b.Id || !expired(loser, t.s.BlockNumber()) {
				t.award(loser.Owner, loser.Bond, 0)
			} else {
				t.slashCanary(loser)
			}
			c.Slots[i] = nil
		}
		t.event(AddrCipherRegistry, "CanaryBroken(uint16,uint64,uint64,address)", []common.Hash{EncodeUint64(uint64(id)), EncodeUint64(epoch), EncodeUint64(c.Slot)}, arguments("address"), t.ctx.Caller)
		n := 0
		for _, other := range s.Canaries {
			if other.Epoch == epoch && other.SetHash == set && other.Broken {
				n++
			}
		}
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

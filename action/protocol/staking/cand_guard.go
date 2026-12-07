// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math/big"
	"sort"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/systemcontracts"
	"github.com/pkg/errors"
	"google.golang.org/protobuf/encoding/protowire"
)

// CandidateGuardRecord is the IIP-66 state and Erigon representation.
type CandidateGuardRecord struct{ candguard.Guard }

func (r *CandidateGuardRecord) Encode() (systemcontracts.GenericValue, error) {
	b, e := r.Serialize()
	return systemcontracts.GenericValue{PrimaryData: b}, e
}
func (r *CandidateGuardRecord) Decode(v systemcontracts.GenericValue) error {
	return r.Deserialize(v.PrimaryData)
}

var _ state.Serializer = (*CandidateGuardRecord)(nil)
var _ state.Deserializer = (*CandidateGuardRecord)(nil)
var _ systemcontracts.GenericValueContainer = (*CandidateGuardRecord)(nil)

// StoredSubtreeCert is the IIP-66 state and Erigon representation.
type StoredSubtreeCert struct{ candguard.StoredSubtreeCert }

func (r *StoredSubtreeCert) Encode() (systemcontracts.GenericValue, error) {
	b, e := r.Serialize()
	return systemcontracts.GenericValue{PrimaryData: b}, e
}
func (r *StoredSubtreeCert) Decode(v systemcontracts.GenericValue) error {
	return r.Deserialize(v.PrimaryData)
}

var _ state.Serializer = (*StoredSubtreeCert)(nil)
var _ state.Deserializer = (*StoredSubtreeCert)(nil)
var _ systemcontracts.GenericValueContainer = (*StoredSubtreeCert)(nil)

// ConsensusCursorRecord is the IIP-66 state and Erigon representation.
type ConsensusCursorRecord struct{ candguard.ConsensusCursor }

func (r *ConsensusCursorRecord) Encode() (systemcontracts.GenericValue, error) {
	b, e := r.Serialize()
	return systemcontracts.GenericValue{PrimaryData: b}, e
}
func (r *ConsensusCursorRecord) Decode(v systemcontracts.GenericValue) error {
	return r.Deserialize(v.PrimaryData)
}

var _ state.Serializer = (*ConsensusCursorRecord)(nil)
var _ state.Deserializer = (*ConsensusCursorRecord)(nil)
var _ systemcontracts.GenericValueContainer = (*ConsensusCursorRecord)(nil)

// StoredEpochCheckpoint is the IIP-66 state and Erigon representation.
type StoredEpochCheckpoint struct {
	candguard.StoredEpochCheckpoint
}

func (r *StoredEpochCheckpoint) Encode() (systemcontracts.GenericValue, error) {
	b, e := r.Serialize()
	return systemcontracts.GenericValue{PrimaryData: b}, e
}
func (r *StoredEpochCheckpoint) Decode(v systemcontracts.GenericValue) error {
	return r.Deserialize(v.PrimaryData)
}

var _ state.Serializer = (*StoredEpochCheckpoint)(nil)
var _ state.Deserializer = (*StoredEpochCheckpoint)(nil)
var _ systemcontracts.GenericValueContainer = (*StoredEpochCheckpoint)(nil)

// UsedXMSSKeyRecord permanently marks a previously certified XMSS public key
// so it cannot be re-certified under a higher SubtreeSeq.
type UsedXMSSKeyRecord struct {
	CertID   [32]byte
	Sequence uint64
}

// Serialize encodes UsedXMSSKeyRecord canonically.
func (r *UsedXMSSKeyRecord) Serialize() ([]byte, error) {
	if r.CertID == ([32]byte{}) || r.Sequence == 0 {
		return nil, candguard.ErrGuardScope
	}
	var out []byte
	out = protowire.AppendTag(out, 1, protowire.BytesType)
	out = protowire.AppendBytes(out, r.CertID[:])
	out = protowire.AppendTag(out, 2, protowire.VarintType)
	out = protowire.AppendVarint(out, r.Sequence)
	return out, nil
}

// Deserialize decodes UsedXMSSKeyRecord and verifies canonical form.
func (r *UsedXMSSKeyRecord) Deserialize(b []byte) error {
	orig := b
	var out UsedXMSSKeyRecord
	var last protowire.Number
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 || num <= last || num > 2 {
			return fmt.Errorf("used xmss key record: invalid field")
		}
		last = num
		b = b[n:]
		switch num {
		case 1:
			if typ != protowire.BytesType {
				return candguard.ErrGuardScope
			}
			v, vn := protowire.ConsumeBytes(b)
			if vn < 0 || len(v) != 32 {
				return candguard.ErrGuardScope
			}
			copy(out.CertID[:], v)
			b = b[vn:]
		case 2:
			if typ != protowire.VarintType {
				return candguard.ErrGuardScope
			}
			v, vn := protowire.ConsumeVarint(b)
			if vn < 0 {
				return protowire.ParseError(vn)
			}
			out.Sequence = v
			b = b[vn:]
		}
	}
	enc, err := out.Serialize()
	if err != nil || !bytes.Equal(enc, orig) {
		return candguard.ErrGuardScope
	}
	*r = out
	return nil
}

// Encode implements systemcontracts.GenericValueContainer.
func (r *UsedXMSSKeyRecord) Encode() (systemcontracts.GenericValue, error) {
	b, e := r.Serialize()
	return systemcontracts.GenericValue{PrimaryData: b}, e
}

// Decode implements systemcontracts.GenericValueContainer.
func (r *UsedXMSSKeyRecord) Decode(v systemcontracts.GenericValue) error {
	return r.Deserialize(v.PrimaryData)
}

var _ state.Serializer = (*UsedXMSSKeyRecord)(nil)
var _ state.Deserializer = (*UsedXMSSKeyRecord)(nil)
var _ systemcontracts.GenericValueContainer = (*UsedXMSSKeyRecord)(nil)

// ProtectedBucketRecord maps a native protected self-stake bucket index to its owning candidate.
type ProtectedBucketRecord struct {
	CandidateID [20]byte
}

// Serialize encodes ProtectedBucketRecord deterministically.
func (r *ProtectedBucketRecord) Serialize() ([]byte, error) {
	if r.CandidateID == ([20]byte{}) {
		return nil, candguard.ErrGuardScope
	}
	var out []byte
	out = protowire.AppendTag(out, 1, protowire.BytesType)
	out = protowire.AppendBytes(out, r.CandidateID[:])
	return out, nil
}

// Deserialize decodes ProtectedBucketRecord.
func (r *ProtectedBucketRecord) Deserialize(b []byte) error {
	var out ProtectedBucketRecord
	if len(b) == 0 {
		return candguard.ErrGuardScope
	}
	num, typ, n := protowire.ConsumeTag(b)
	if n < 0 || num != 1 || typ != protowire.BytesType {
		return candguard.ErrGuardScope
	}
	b = b[n:]
	v, vn := protowire.ConsumeBytes(b)
	if vn < 0 || len(v) != 20 || vn != len(b) {
		return candguard.ErrGuardScope
	}
	copy(out.CandidateID[:], v)
	*r = out
	return nil
}

// Encode implements systemcontracts.GenericValueContainer.
func (r *ProtectedBucketRecord) Encode() (systemcontracts.GenericValue, error) {
	b, e := r.Serialize()
	return systemcontracts.GenericValue{PrimaryData: b}, e
}

// Decode implements systemcontracts.GenericValueContainer.
func (r *ProtectedBucketRecord) Decode(v systemcontracts.GenericValue) error {
	return r.Deserialize(v.PrimaryData)
}

var _ state.Serializer = (*ProtectedBucketRecord)(nil)
var _ state.Deserializer = (*ProtectedBucketRecord)(nil)
var _ systemcontracts.GenericValueContainer = (*ProtectedBucketRecord)(nil)

// ProtectedBucketMetaRecord tracks whether the O(1) protected bucket index is populated.
type ProtectedBucketMetaRecord struct {
	Version uint64
}

// Serialize encodes ProtectedBucketMetaRecord deterministically.
func (r *ProtectedBucketMetaRecord) Serialize() ([]byte, error) {
	if r.Version == 0 {
		return nil, candguard.ErrGuardScope
	}
	var out []byte
	out = protowire.AppendTag(out, 1, protowire.VarintType)
	out = protowire.AppendVarint(out, r.Version)
	return out, nil
}

// Deserialize decodes ProtectedBucketMetaRecord.
func (r *ProtectedBucketMetaRecord) Deserialize(b []byte) error {
	orig := b
	num, typ, n := protowire.ConsumeTag(b)
	if n < 0 || num != 1 || typ != protowire.VarintType {
		return candguard.ErrGuardScope
	}
	b = b[n:]
	v, vn := protowire.ConsumeVarint(b)
	if vn < 0 || vn != len(b) || v == 0 {
		return candguard.ErrGuardScope
	}
	out := ProtectedBucketMetaRecord{Version: v}
	enc, err := out.Serialize()
	if err != nil || !bytes.Equal(enc, orig) {
		return candguard.ErrGuardScope
	}
	*r = out
	return nil
}

// Encode implements systemcontracts.GenericValueContainer.
func (r *ProtectedBucketMetaRecord) Encode() (systemcontracts.GenericValue, error) {
	b, e := r.Serialize()
	return systemcontracts.GenericValue{PrimaryData: b}, e
}

// Decode implements systemcontracts.GenericValueContainer.
func (r *ProtectedBucketMetaRecord) Decode(v systemcontracts.GenericValue) error {
	return r.Deserialize(v.PrimaryData)
}

var _ state.Serializer = (*ProtectedBucketMetaRecord)(nil)
var _ state.Deserializer = (*ProtectedBucketMetaRecord)(nil)
var _ systemcontracts.GenericValueContainer = (*ProtectedBucketMetaRecord)(nil)

func usedXMSSKey(id [20]byte, pkHash [32]byte) []byte {
	return append(append([]byte{_usedXMSSKey}, id[:]...), pkHash[:]...)
}
func protectedBucketKey(index uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte{_protectedBucket}, index)
}
func protectedBucketMetaKey() []byte {
	return []byte{_protectedBucketMeta}
}

func candidateGuardKey(id [20]byte) []byte { return append([]byte{_candGuard}, id[:]...) }
func subtreeCertKey(id [20]byte, certID [32]byte) []byte {
	return append(append([]byte{_subtreeCert}, id[:]...), certID[:]...)
}
func consensusCursorKey(id [20]byte) []byte { return append([]byte{_consensusCursor}, id[:]...) }
func epochCheckpointKey(epoch uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte{_epochCheckpoint}, epoch)
}
func candGuardOptions(key []byte) []protocol.StateOption {
	return []protocol.StateOption{protocol.NamespaceOption(state.StakingNamespace), protocol.KeyOption(key)}
}

// ReadCandidateGuard reads canonical state; absence returns state.ErrStateNotExist.
func ReadCandidateGuard(sr protocol.StateReader, id [20]byte) (*CandidateGuardRecord, error) {
	var out CandidateGuardRecord
	_, err := sr.State(&out, candGuardOptions(candidateGuardKey(id))...)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// PutCandidateGuard stores a canonical record and maintains the O(1) protected-bucket index.
func PutCandidateGuard(sm protocol.StateManager, id [20]byte, r *CandidateGuardRecord) error {
	var prevBuckets map[uint64]bool
	prev, err := ReadCandidateGuard(sm, id)
	if err == nil && prev != nil {
		prevBuckets = make(map[uint64]bool, len(prev.ProtectedSelfStakeBuckets))
		for _, idx := range prev.ProtectedSelfStakeBuckets {
			prevBuckets[idx] = true
		}
	} else if err != nil && errors.Cause(err) != state.ErrStateNotExist {
		return err
	}
	if _, err := sm.PutState(r, candGuardOptions(candidateGuardKey(id))...); err != nil {
		return err
	}
	nextBuckets := make(map[uint64]bool, len(r.ProtectedSelfStakeBuckets))
	for _, idx := range r.ProtectedSelfStakeBuckets {
		nextBuckets[idx] = true
		if !prevBuckets[idx] {
			if err := PutProtectedBucket(sm, idx, &ProtectedBucketRecord{CandidateID: id}); err != nil {
				return err
			}
		}
	}
	if prev != nil {
		for _, idx := range prev.ProtectedSelfStakeBuckets {
			if nextBuckets[idx] {
				continue
			}
			cur, rerr := ReadProtectedBucket(sm, idx)
			if rerr == nil && cur != nil && cur.CandidateID == id {
				if err := DelProtectedBucket(sm, idx); err != nil {
					return err
				}
			} else if rerr != nil && errors.Cause(rerr) != state.ErrStateNotExist {
				return rerr
			}
		}
	}
	return nil
}

// ReadUsedXMSSKey checks whether pkHash was previously registered in a SubtreeCert for id.
func ReadUsedXMSSKey(sr protocol.StateReader, id [20]byte, pkHash [32]byte) (*UsedXMSSKeyRecord, error) {
	var out UsedXMSSKeyRecord
	_, err := sr.State(&out, candGuardOptions(usedXMSSKey(id, pkHash))...)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// PutUsedXMSSKey permanently records pkHash as consumed for candidate id.
func PutUsedXMSSKey(sm protocol.StateManager, id [20]byte, pkHash [32]byte, r *UsedXMSSKeyRecord) error {
	_, err := sm.PutState(r, candGuardOptions(usedXMSSKey(id, pkHash))...)
	return err
}

// ReadProtectedBucket reads the O(1) protected self-stake bucket index record.
func ReadProtectedBucket(sr protocol.StateReader, index uint64) (*ProtectedBucketRecord, error) {
	var out ProtectedBucketRecord
	_, err := sr.State(&out, candGuardOptions(protectedBucketKey(index))...)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// PutProtectedBucket writes an O(1) protected self-stake bucket index record.
func PutProtectedBucket(sm protocol.StateManager, index uint64, r *ProtectedBucketRecord) error {
	_, err := sm.PutState(r, candGuardOptions(protectedBucketKey(index))...)
	return err
}

// DelProtectedBucket removes an O(1) protected self-stake bucket index record.
func DelProtectedBucket(sm protocol.StateManager, index uint64) error {
	_, err := sm.DelState(append(candGuardOptions(protectedBucketKey(index)), protocol.ObjectOption(&ProtectedBucketRecord{}))...)
	if errors.Cause(err) == state.ErrStateNotExist {
		return nil
	}
	return err
}

// ReadProtectedBucketMeta reads the O(1) protected-bucket index initialization marker.
func ReadProtectedBucketMeta(sr protocol.StateReader) (*ProtectedBucketMetaRecord, error) {
	var out ProtectedBucketMetaRecord
	_, err := sr.State(&out, candGuardOptions(protectedBucketMetaKey())...)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// PutProtectedBucketMeta writes the O(1) protected-bucket index initialization marker.
func PutProtectedBucketMeta(sm protocol.StateManager, r *ProtectedBucketMetaRecord) error {
	_, err := sm.PutState(r, candGuardOptions(protectedBucketMetaKey())...)
	return err
}

// ReadSubtreeCert reads canonical state; absence returns state.ErrStateNotExist.
func ReadSubtreeCert(sr protocol.StateReader, id [20]byte, certID [32]byte) (*StoredSubtreeCert, error) {
	var out StoredSubtreeCert
	_, err := sr.State(&out, candGuardOptions(subtreeCertKey(id, certID))...)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// PutSubtreeCert stores a canonical record.
func PutSubtreeCert(sm protocol.StateManager, id [20]byte, certID [32]byte, r *StoredSubtreeCert) error {
	_, err := sm.PutState(r, candGuardOptions(subtreeCertKey(id, certID))...)
	return err
}

// ReadConsensusCursor reads canonical state; absence returns state.ErrStateNotExist.
func ReadConsensusCursor(sr protocol.StateReader, id [20]byte) (*ConsensusCursorRecord, error) {
	var out ConsensusCursorRecord
	_, err := sr.State(&out, candGuardOptions(consensusCursorKey(id))...)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// PutConsensusCursor stores a canonical record.
func PutConsensusCursor(sm protocol.StateManager, id [20]byte, r *ConsensusCursorRecord) error {
	_, err := sm.PutState(r, candGuardOptions(consensusCursorKey(id))...)
	return err
}

// ReadEpochCheckpoint reads canonical state; absence returns state.ErrStateNotExist.
func ReadEpochCheckpoint(sr protocol.StateReader, epoch uint64) (*StoredEpochCheckpoint, error) {
	var out StoredEpochCheckpoint
	_, err := sr.State(&out, candGuardOptions(epochCheckpointKey(epoch))...)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// PutEpochCheckpoint stores a canonical record.
func PutEpochCheckpoint(sm protocol.StateManager, epoch uint64, r *StoredEpochCheckpoint) error {
	_, err := sm.PutState(r, candGuardOptions(epochCheckpointKey(epoch))...)
	return err
}

// CandidateGuardEntry includes immutable identity and the canonical guard record.
type CandidateGuardEntry struct {
	CandidateID [20]byte
	Record      CandidateGuardRecord
}

// ListCandidateGuards returns all guards in ascending candidate ID order.
func ListCandidateGuards(sr protocol.StateReader) ([]CandidateGuardEntry, error) {
	_, it, err := sr.States(protocol.NamespaceOption(state.StakingNamespace), protocol.RangeOption([]byte{_candGuard}, []byte{_candGuard + 1}), protocol.ObjectOption(&CandidateGuardRecord{}))
	if errors.Cause(err) == state.ErrStateNotExist {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []CandidateGuardEntry
	for i := 0; i < it.Size(); i++ {
		var entry CandidateGuardEntry
		k, err := it.Next(&entry.Record)
		if err != nil {
			return nil, err
		}
		if len(k) != 21 || k[0] != _candGuard {
			return nil, fmt.Errorf("invalid candidate guard key")
		}
		copy(entry.CandidateID[:], k[1:])
		out = append(out, entry)
	}
	return out, nil
}
func uniqueCandidateKeys(sr protocol.StateReader, id [20]byte, root, sub []byte) error {
	if len(sub) > 0 && bytes.Equal(root, sub) {
		return candguard.ErrDuplicateCandidatePQKey
	}
	entries, err := ListCandidateGuards(sr)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.CandidateID == id {
			continue
		}
		g := entry.Record
		for _, key := range [][]byte{root, sub} {
			if len(key) > 0 && (bytes.Equal(key, g.RootPubKey) || bytes.Equal(key, g.ConsensusSubRootPK)) {
				return candguard.ErrDuplicateCandidatePQKey
			}
		}
	}
	return nil
}

// FrozenCandidateWeight stores one candidate's frozen election weight.
type FrozenCandidateWeight struct {
	CandidateID [20]byte
	Votes       *big.Int
}

// ExcludedBucketDeposit tracks post-freeze classical deposits into a bucket so
// moving a pre-trigger PQ bucket cannot smuggle post-freeze ECDSA stake.
type ExcludedBucketDeposit struct {
	BucketIndex uint64
	Amount      *big.Int
}

// FrozenCandidateBonus tracks the active self-stake bonus currently included in
// FrozenWeights for a candidate so revocations or self-stake changes remove the
// exact bonus and never double-count across revoke/reactivate transitions.
type FrozenCandidateBonus struct {
	CandidateID [20]byte
	BucketIndex uint64
	Bonus       *big.Int
}

// EmergencyElectionFreezeState stores the on-chain emergency election freeze
// snapshot in deterministic canonical order without map iteration.
type EmergencyElectionFreezeState struct {
	Active                 bool
	TriggerHeight          uint64
	SnapshotEpoch          uint64
	SnapshotBucketCount    uint64
	FrozenWeights          []FrozenCandidateWeight
	ExcludedDeposits       []ExcludedBucketDeposit
	PreFreezeCandidates    [][20]byte
	PreFreezeBuckets       []uint64
	FrozenSelfStakeBonuses []FrozenCandidateBonus
	// PreFreezeProtectedBuckets is the immutable candidate-protection set at the trigger.
	PreFreezeProtectedBuckets []uint64
}

func marshalFrozenWeight(w *FrozenCandidateWeight) ([]byte, error) {
	if w.Votes == nil || w.Votes.Sign() < 0 {
		return nil, candguard.ErrGuardScope
	}
	var b []byte
	b = protowire.AppendTag(b, 1, protowire.BytesType)
	b = protowire.AppendBytes(b, w.CandidateID[:])
	b = protowire.AppendTag(b, 2, protowire.BytesType)
	b = protowire.AppendBytes(b, []byte(w.Votes.String()))
	return b, nil
}

func unmarshalFrozenWeight(b []byte) (FrozenCandidateWeight, error) {
	var out FrozenCandidateWeight
	var votesBytes []byte
	var last protowire.Number
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 || num <= last || num > 2 || typ != protowire.BytesType {
			return out, candguard.ErrGuardScope
		}
		last = num
		b = b[n:]
		v, vn := protowire.ConsumeBytes(b)
		if vn < 0 {
			return out, protowire.ParseError(vn)
		}
		b = b[vn:]
		switch num {
		case 1:
			if len(v) != 20 {
				return out, candguard.ErrGuardScope
			}
			copy(out.CandidateID[:], v)
		case 2:
			votesBytes = v
		}
	}
	if len(votesBytes) == 0 {
		return out, candguard.ErrGuardScope
	}
	v, ok := new(big.Int).SetString(string(votesBytes), 10)
	if !ok || v.Sign() < 0 || v.String() != string(votesBytes) {
		return out, candguard.ErrGuardScope
	}
	out.Votes = v
	return out, nil
}

func marshalFrozenBonus(fb *FrozenCandidateBonus) ([]byte, error) {
	if fb.Bonus == nil || fb.Bonus.Sign() <= 0 {
		return nil, candguard.ErrGuardScope
	}
	var b []byte
	b = protowire.AppendTag(b, 1, protowire.BytesType)
	b = protowire.AppendBytes(b, fb.CandidateID[:])
	if fb.BucketIndex != 0 {
		b = protowire.AppendTag(b, 2, protowire.VarintType)
		b = protowire.AppendVarint(b, fb.BucketIndex)
	}
	b = protowire.AppendTag(b, 3, protowire.BytesType)
	b = protowire.AppendBytes(b, []byte(fb.Bonus.String()))
	return b, nil
}

func unmarshalFrozenBonus(b []byte) (FrozenCandidateBonus, error) {
	var out FrozenCandidateBonus
	var bonusBytes []byte
	var last protowire.Number
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 || num <= last || num > 3 {
			return out, candguard.ErrGuardScope
		}
		last = num
		b = b[n:]
		switch num {
		case 1:
			if typ != protowire.BytesType {
				return out, candguard.ErrGuardScope
			}
			v, vn := protowire.ConsumeBytes(b)
			if vn < 0 {
				return out, protowire.ParseError(vn)
			}
			if len(v) != 20 {
				return out, candguard.ErrGuardScope
			}
			copy(out.CandidateID[:], v)
			b = b[vn:]
		case 2:
			if typ != protowire.VarintType {
				return out, candguard.ErrGuardScope
			}
			v, vn := protowire.ConsumeVarint(b)
			if vn < 0 {
				return out, protowire.ParseError(vn)
			}
			out.BucketIndex = v
			b = b[vn:]
		case 3:
			if typ != protowire.BytesType {
				return out, candguard.ErrGuardScope
			}
			v, vn := protowire.ConsumeBytes(b)
			if vn < 0 {
				return out, protowire.ParseError(vn)
			}
			bonusBytes = v
			b = b[vn:]
		}
	}
	if len(bonusBytes) == 0 {
		return out, candguard.ErrGuardScope
	}
	v, ok := new(big.Int).SetString(string(bonusBytes), 10)
	if !ok || v.Sign() <= 0 || v.String() != string(bonusBytes) {
		return out, candguard.ErrGuardScope
	}
	out.Bonus = v
	return out, nil
}

func marshalExcludedDeposit(d *ExcludedBucketDeposit) ([]byte, error) {
	if d.Amount == nil || d.Amount.Sign() <= 0 {
		return nil, candguard.ErrGuardScope
	}
	var b []byte
	b = protowire.AppendTag(b, 1, protowire.VarintType)
	b = protowire.AppendVarint(b, d.BucketIndex)
	b = protowire.AppendTag(b, 2, protowire.BytesType)
	b = protowire.AppendBytes(b, []byte(d.Amount.String()))
	return b, nil
}

func unmarshalExcludedDeposit(b []byte) (ExcludedBucketDeposit, error) {
	var out ExcludedBucketDeposit
	var amtBytes []byte
	var last protowire.Number
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 || num <= last || num > 2 {
			return out, candguard.ErrGuardScope
		}
		last = num
		b = b[n:]
		switch num {
		case 1:
			if typ != protowire.VarintType {
				return out, candguard.ErrGuardScope
			}
			v, vn := protowire.ConsumeVarint(b)
			if vn < 0 {
				return out, protowire.ParseError(vn)
			}
			out.BucketIndex = v
			b = b[vn:]
		case 2:
			if typ != protowire.BytesType {
				return out, candguard.ErrGuardScope
			}
			v, vn := protowire.ConsumeBytes(b)
			if vn < 0 {
				return out, protowire.ParseError(vn)
			}
			amtBytes = v
			b = b[vn:]
		}
	}
	if len(amtBytes) == 0 {
		return out, candguard.ErrGuardScope
	}
	amt, ok := new(big.Int).SetString(string(amtBytes), 10)
	if !ok || amt.Sign() <= 0 || amt.String() != string(amtBytes) {
		return out, candguard.ErrGuardScope
	}
	out.Amount = amt
	return out, nil
}

// Serialize encodes EmergencyElectionFreezeState canonically.
func (s *EmergencyElectionFreezeState) Serialize() ([]byte, error) {
	var b []byte
	if s.Active {
		if s.TriggerHeight == 0 || s.SnapshotEpoch == 0 {
			return nil, candguard.ErrGuardScope
		}
		b = protowire.AppendTag(b, 1, protowire.VarintType)
		b = protowire.AppendVarint(b, 1)
	}
	if s.TriggerHeight != 0 {
		b = protowire.AppendTag(b, 2, protowire.VarintType)
		b = protowire.AppendVarint(b, s.TriggerHeight)
	}
	if s.SnapshotEpoch != 0 {
		b = protowire.AppendTag(b, 3, protowire.VarintType)
		b = protowire.AppendVarint(b, s.SnapshotEpoch)
	}
	if s.SnapshotBucketCount != 0 {
		b = protowire.AppendTag(b, 4, protowire.VarintType)
		b = protowire.AppendVarint(b, s.SnapshotBucketCount)
	}
	for i := range s.FrozenWeights {
		if i > 0 && bytes.Compare(s.FrozenWeights[i-1].CandidateID[:], s.FrozenWeights[i].CandidateID[:]) >= 0 {
			return nil, candguard.ErrGuardScope
		}
		raw, err := marshalFrozenWeight(&s.FrozenWeights[i])
		if err != nil {
			return nil, err
		}
		b = protowire.AppendTag(b, 5, protowire.BytesType)
		b = protowire.AppendBytes(b, raw)
	}
	for i := range s.ExcludedDeposits {
		if i > 0 && s.ExcludedDeposits[i-1].BucketIndex >= s.ExcludedDeposits[i].BucketIndex {
			return nil, candguard.ErrGuardScope
		}
		raw, err := marshalExcludedDeposit(&s.ExcludedDeposits[i])
		if err != nil {
			return nil, err
		}
		b = protowire.AppendTag(b, 6, protowire.BytesType)
		b = protowire.AppendBytes(b, raw)
	}
	if len(s.PreFreezeCandidates) > 0 {
		cands := make([]byte, 0, len(s.PreFreezeCandidates)*20)
		for i := range s.PreFreezeCandidates {
			if i > 0 && bytes.Compare(s.PreFreezeCandidates[i-1][:], s.PreFreezeCandidates[i][:]) >= 0 {
				return nil, candguard.ErrGuardScope
			}
			cands = append(cands, s.PreFreezeCandidates[i][:]...)
		}
		b = protowire.AppendTag(b, 7, protowire.BytesType)
		b = protowire.AppendBytes(b, cands)
	}
	if len(s.PreFreezeBuckets) > 0 {
		bkts := make([]byte, 0, len(s.PreFreezeBuckets)*8)
		for i, idx := range s.PreFreezeBuckets {
			if i > 0 && s.PreFreezeBuckets[i-1] >= idx {
				return nil, candguard.ErrGuardScope
			}
			bkts = binary.BigEndian.AppendUint64(bkts, idx)
		}
		b = protowire.AppendTag(b, 8, protowire.BytesType)
		b = protowire.AppendBytes(b, bkts)
	}
	for i := range s.FrozenSelfStakeBonuses {
		if i > 0 && bytes.Compare(s.FrozenSelfStakeBonuses[i-1].CandidateID[:], s.FrozenSelfStakeBonuses[i].CandidateID[:]) >= 0 {
			return nil, candguard.ErrGuardScope
		}
		raw, err := marshalFrozenBonus(&s.FrozenSelfStakeBonuses[i])
		if err != nil {
			return nil, err
		}
		b = protowire.AppendTag(b, 9, protowire.BytesType)
		b = protowire.AppendBytes(b, raw)
	}
	if len(s.PreFreezeProtectedBuckets) > 0 {
		bkts := make([]byte, 0, len(s.PreFreezeProtectedBuckets)*8)
		for i, idx := range s.PreFreezeProtectedBuckets {
			if i > 0 && s.PreFreezeProtectedBuckets[i-1] >= idx {
				return nil, candguard.ErrGuardScope
			}
			bkts = binary.BigEndian.AppendUint64(bkts, idx)
		}
		b = protowire.AppendTag(b, 10, protowire.BytesType)
		b = protowire.AppendBytes(b, bkts)
	}
	return b, nil
}

// Deserialize decodes EmergencyElectionFreezeState and enforces canonical encoding.
func (s *EmergencyElectionFreezeState) Deserialize(b []byte) error {
	orig := b
	var out EmergencyElectionFreezeState
	var last protowire.Number
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 || num > 10 || (num < last) || (num == last && num != 5 && num != 6 && num != 9) {
			return candguard.ErrGuardScope
		}
		last = num
		b = b[n:]
		switch num {
		case 1, 2, 3, 4:
			if typ != protowire.VarintType {
				return candguard.ErrGuardScope
			}
			v, vn := protowire.ConsumeVarint(b)
			if vn < 0 {
				return protowire.ParseError(vn)
			}
			b = b[vn:]
			switch num {
			case 1:
				if v != 1 {
					return candguard.ErrGuardScope
				}
				out.Active = true
			case 2:
				out.TriggerHeight = v
			case 3:
				out.SnapshotEpoch = v
			case 4:
				out.SnapshotBucketCount = v
			}
		case 5, 6, 7, 8, 9, 10:
			if typ != protowire.BytesType {
				return candguard.ErrGuardScope
			}
			v, vn := protowire.ConsumeBytes(b)
			if vn < 0 {
				return protowire.ParseError(vn)
			}
			b = b[vn:]
			switch num {
			case 5:
				fw, err := unmarshalFrozenWeight(v)
				if err != nil {
					return err
				}
				out.FrozenWeights = append(out.FrozenWeights, fw)
			case 6:
				ed, err := unmarshalExcludedDeposit(v)
				if err != nil {
					return err
				}
				out.ExcludedDeposits = append(out.ExcludedDeposits, ed)
			case 7:
				if len(v) == 0 || len(v)%20 != 0 {
					return candguard.ErrGuardScope
				}
				out.PreFreezeCandidates = make([][20]byte, len(v)/20)
				for i := range out.PreFreezeCandidates {
					copy(out.PreFreezeCandidates[i][:], v[i*20:(i+1)*20])
				}
			case 8:
				if len(v) == 0 || len(v)%8 != 0 {
					return candguard.ErrGuardScope
				}
				out.PreFreezeBuckets = make([]uint64, len(v)/8)
				for i := range out.PreFreezeBuckets {
					out.PreFreezeBuckets[i] = binary.BigEndian.Uint64(v[i*8 : (i+1)*8])
				}
			case 10:
				if len(v) == 0 || len(v)%8 != 0 {
					return candguard.ErrGuardScope
				}
				out.PreFreezeProtectedBuckets = make([]uint64, len(v)/8)
				for i := range out.PreFreezeProtectedBuckets {
					out.PreFreezeProtectedBuckets[i] = binary.BigEndian.Uint64(v[i*8 : (i+1)*8])
				}
			case 9:
				fb, err := unmarshalFrozenBonus(v)
				if err != nil {
					return err
				}
				out.FrozenSelfStakeBonuses = append(out.FrozenSelfStakeBonuses, fb)
			}
		}
	}
	enc, err := out.Serialize()
	if err != nil || !bytes.Equal(enc, orig) {
		return candguard.ErrGuardScope
	}
	*s = out
	return nil
}

// Encode implements systemcontracts.GenericValueContainer.
func (s *EmergencyElectionFreezeState) Encode() (systemcontracts.GenericValue, error) {
	b, e := s.Serialize()
	return systemcontracts.GenericValue{PrimaryData: b}, e
}

// Decode implements systemcontracts.GenericValueContainer.
func (s *EmergencyElectionFreezeState) Decode(v systemcontracts.GenericValue) error {
	return s.Deserialize(v.PrimaryData)
}

var (
	_ state.Serializer                      = (*EmergencyElectionFreezeState)(nil)
	_ state.Deserializer                    = (*EmergencyElectionFreezeState)(nil)
	_ systemcontracts.GenericValueContainer = (*EmergencyElectionFreezeState)(nil)
)

func searchCandidateID(list [][20]byte, cid [20]byte) (int, bool) {
	i := sort.Search(len(list), func(i int) bool {
		return bytes.Compare(list[i][:], cid[:]) >= 0
	})
	return i, i < len(list) && list[i] == cid
}

func searchUint64(list []uint64, target uint64) (int, bool) {
	i := sort.Search(len(list), func(i int) bool {
		return list[i] >= target
	})
	return i, i < len(list) && list[i] == target
}

func (s *EmergencyElectionFreezeState) searchFrozenWeight(cid [20]byte) (int, bool) {
	i := sort.Search(len(s.FrozenWeights), func(i int) bool {
		return bytes.Compare(s.FrozenWeights[i].CandidateID[:], cid[:]) >= 0
	})
	return i, i < len(s.FrozenWeights) && s.FrozenWeights[i].CandidateID == cid
}

func (s *EmergencyElectionFreezeState) searchFrozenBonus(cid [20]byte) (int, bool) {
	i := sort.Search(len(s.FrozenSelfStakeBonuses), func(i int) bool {
		return bytes.Compare(s.FrozenSelfStakeBonuses[i].CandidateID[:], cid[:]) >= 0
	})
	return i, i < len(s.FrozenSelfStakeBonuses) && s.FrozenSelfStakeBonuses[i].CandidateID == cid
}

// IsPreFreezeCandidate reports whether cid held continuous PQ candidate guard
// protection prior to TriggerHeight.
func (s *EmergencyElectionFreezeState) IsPreFreezeCandidate(cid [20]byte) bool {
	if s == nil {
		return false
	}
	_, ok := searchCandidateID(s.PreFreezeCandidates, cid)
	return ok
}

// IsPreFreezeBucket reports whether bucket index has held continuous PQ bucket
// protection since prior to TriggerHeight.
func (s *EmergencyElectionFreezeState) IsPreFreezeBucket(index uint64) bool {
	if s == nil {
		return false
	}
	_, ok := searchUint64(s.PreFreezeBuckets, index)
	return ok
}

// IsPreFreezeProtectedBucket reports candidate protection at the freeze trigger.
// Bucket age alone does not establish protection.
func (s *EmergencyElectionFreezeState) IsPreFreezeProtectedBucket(index uint64) bool {
	if s == nil {
		return false
	}
	_, ok := searchUint64(s.PreFreezeProtectedBuckets, index)
	return ok
}

// AddPreFreezeBucket adds bucket index to PreFreezeBuckets in sorted order.
func (s *EmergencyElectionFreezeState) AddPreFreezeBucket(index uint64) {
	if s == nil {
		return
	}
	i, ok := searchUint64(s.PreFreezeBuckets, index)
	if ok {
		return
	}
	s.PreFreezeBuckets = append(s.PreFreezeBuckets, 0)
	copy(s.PreFreezeBuckets[i+1:], s.PreFreezeBuckets[i:])
	s.PreFreezeBuckets[i] = index
}

// ClearPreFreezeBucket removes bucket index from PreFreezeBuckets once its PQ
// protection is cleared or the bucket is withdrawn.
func (s *EmergencyElectionFreezeState) ClearPreFreezeBucket(index uint64) {
	if s == nil {
		return
	}
	if i, ok := searchUint64(s.PreFreezeBuckets, index); ok {
		s.PreFreezeBuckets = append(s.PreFreezeBuckets[:i], s.PreFreezeBuckets[i+1:]...)
	}
}

// FrozenSelfStakeBonus returns the tracked self-stake bonus baked into cid's
// frozen weight (0 if none).
func (s *EmergencyElectionFreezeState) FrozenSelfStakeBonus(cid [20]byte) *big.Int {
	if s == nil {
		return big.NewInt(0)
	}
	if i, ok := s.searchFrozenBonus(cid); ok {
		return new(big.Int).Set(s.FrozenSelfStakeBonuses[i].Bonus)
	}
	return big.NewInt(0)
}

// HasFrozenSelfStakeBonus reports whether cid currently carries a tracked
// frozen self-stake bonus tied to bucketIndex.
func (s *EmergencyElectionFreezeState) HasFrozenSelfStakeBonus(cid [20]byte, bucketIndex uint64) bool {
	if s == nil {
		return false
	}
	if i, ok := s.searchFrozenBonus(cid); ok {
		return s.FrozenSelfStakeBonuses[i].BucketIndex == bucketIndex && s.FrozenSelfStakeBonuses[i].Bonus.Sign() > 0
	}
	return false
}

// TakeSelfStakeBonus removes and returns (bucketIndex, bonus) for cid (0 if absent).
func (s *EmergencyElectionFreezeState) TakeSelfStakeBonus(cid [20]byte) (uint64, *big.Int) {
	if s == nil {
		return 0, big.NewInt(0)
	}
	i, ok := s.searchFrozenBonus(cid)
	if !ok {
		return 0, big.NewInt(0)
	}
	rec := s.FrozenSelfStakeBonuses[i]
	s.FrozenSelfStakeBonuses = append(s.FrozenSelfStakeBonuses[:i], s.FrozenSelfStakeBonuses[i+1:]...)
	return rec.BucketIndex, new(big.Int).Set(rec.Bonus)
}

// SetSelfStakeBonus records or removes the active frozen self-stake bonus for cid.
func (s *EmergencyElectionFreezeState) SetSelfStakeBonus(cid [20]byte, bucketIndex uint64, bonus *big.Int) {
	if s == nil {
		return
	}
	if bonus == nil || bonus.Sign() <= 0 {
		s.TakeSelfStakeBonus(cid)
		return
	}
	i, ok := s.searchFrozenBonus(cid)
	if ok {
		s.FrozenSelfStakeBonuses[i].BucketIndex = bucketIndex
		s.FrozenSelfStakeBonuses[i].Bonus = new(big.Int).Set(bonus)
		return
	}
	entry := FrozenCandidateBonus{CandidateID: cid, BucketIndex: bucketIndex, Bonus: new(big.Int).Set(bonus)}
	s.FrozenSelfStakeBonuses = append(s.FrozenSelfStakeBonuses, FrozenCandidateBonus{})
	copy(s.FrozenSelfStakeBonuses[i+1:], s.FrozenSelfStakeBonuses[i:])
	s.FrozenSelfStakeBonuses[i] = entry
}

// VoteFor returns a fresh copy of cid's frozen vote weight (0 if absent).
func (s *EmergencyElectionFreezeState) VoteFor(cid [20]byte) *big.Int {
	if s == nil {
		return big.NewInt(0)
	}
	if i, ok := s.searchFrozenWeight(cid); ok {
		return new(big.Int).Set(s.FrozenWeights[i].Votes)
	}
	return big.NewInt(0)
}

// SubVote subtracts delta (clamped at 0) from cid's frozen vote weight.
func (s *EmergencyElectionFreezeState) SubVote(cid [20]byte, delta *big.Int) {
	if s == nil || delta == nil || delta.Sign() <= 0 {
		return
	}
	i, ok := s.searchFrozenWeight(cid)
	if !ok {
		return
	}
	if s.FrozenWeights[i].Votes.Cmp(delta) <= 0 {
		s.FrozenWeights[i].Votes.SetInt64(0)
		return
	}
	s.FrozenWeights[i].Votes = new(big.Int).Sub(s.FrozenWeights[i].Votes, delta)
}

// AddVote adds delta to cid's frozen vote weight, inserting in sorted order if new.
func (s *EmergencyElectionFreezeState) AddVote(cid [20]byte, delta *big.Int) {
	if s == nil || delta == nil || delta.Sign() <= 0 {
		return
	}
	i, ok := s.searchFrozenWeight(cid)
	if ok {
		s.FrozenWeights[i].Votes = new(big.Int).Add(s.FrozenWeights[i].Votes, delta)
		return
	}
	entry := FrozenCandidateWeight{CandidateID: cid, Votes: new(big.Int).Set(delta)}
	s.FrozenWeights = append(s.FrozenWeights, FrozenCandidateWeight{})
	copy(s.FrozenWeights[i+1:], s.FrozenWeights[i:])
	s.FrozenWeights[i] = entry
}

// ExcludedDeposit returns the cumulative post-freeze ECDSA deposit amount for bucket index.
func (s *EmergencyElectionFreezeState) ExcludedDeposit(index uint64) *big.Int {
	if s == nil {
		return big.NewInt(0)
	}
	i := sort.Search(len(s.ExcludedDeposits), func(i int) bool {
		return s.ExcludedDeposits[i].BucketIndex >= index
	})
	if i < len(s.ExcludedDeposits) && s.ExcludedDeposits[i].BucketIndex == index {
		return new(big.Int).Set(s.ExcludedDeposits[i].Amount)
	}
	return big.NewInt(0)
}

// AddExcludedDeposit adds amount to bucket index's excluded post-freeze deposit total.
func (s *EmergencyElectionFreezeState) AddExcludedDeposit(index uint64, amount *big.Int) {
	if s == nil || amount == nil || amount.Sign() <= 0 {
		return
	}
	i := sort.Search(len(s.ExcludedDeposits), func(i int) bool {
		return s.ExcludedDeposits[i].BucketIndex >= index
	})
	if i < len(s.ExcludedDeposits) && s.ExcludedDeposits[i].BucketIndex == index {
		s.ExcludedDeposits[i].Amount = new(big.Int).Add(s.ExcludedDeposits[i].Amount, amount)
		return
	}
	entry := ExcludedBucketDeposit{BucketIndex: index, Amount: new(big.Int).Set(amount)}
	s.ExcludedDeposits = append(s.ExcludedDeposits, ExcludedBucketDeposit{})
	copy(s.ExcludedDeposits[i+1:], s.ExcludedDeposits[i:])
	s.ExcludedDeposits[i] = entry
}

// ClearExcludedDeposit deletes bucket index from ExcludedDeposits when withdrawn.
func (s *EmergencyElectionFreezeState) ClearExcludedDeposit(index uint64) {
	if s == nil {
		return
	}
	i := sort.Search(len(s.ExcludedDeposits), func(i int) bool {
		return s.ExcludedDeposits[i].BucketIndex >= index
	})
	if i < len(s.ExcludedDeposits) && s.ExcludedDeposits[i].BucketIndex == index {
		s.ExcludedDeposits = append(s.ExcludedDeposits[:i], s.ExcludedDeposits[i+1:]...)
	}
}

func emergencyElectionFreezeKey() []byte {
	return []byte{_emergencyElectionFreeze}
}

// ReadEmergencyElectionFreeze reads the emergency election freeze record; absence returns state.ErrStateNotExist.
func ReadEmergencyElectionFreeze(sr protocol.StateReader) (*EmergencyElectionFreezeState, error) {
	var out EmergencyElectionFreezeState
	_, err := sr.State(&out, candGuardOptions(emergencyElectionFreezeKey())...)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// PutEmergencyElectionFreeze stores the emergency election freeze state.
func PutEmergencyElectionFreeze(sm protocol.StateManager, s *EmergencyElectionFreezeState) error {
	_, err := sm.PutState(s, candGuardOptions(emergencyElectionFreezeKey())...)
	return err
}

func effectiveFreezeHeight(ctx context.Context, sr protocol.StateReader, height uint64) uint64 {
	h := height
	if blkCtx, ok := protocol.GetBlockCtx(ctx); ok && blkCtx.BlockHeight > h {
		h = blkCtx.BlockHeight
	}
	if sr != nil {
		if srH, err := sr.Height(); err == nil && srH > h {
			h = srH
		}
	}
	return h
}

func freezeFeatureStageAActive(ctx context.Context, effectiveH uint64) bool {
	if fCtx, ok := protocol.GetFeatureCtx(ctx); ok {
		return fCtx.EnableQConStageA
	}
	if fwCtx, ok := protocol.GetFeatureWithHeightCtx(ctx); ok && fwCtx.EnableQConStageA != nil {
		return fwCtx.EnableQConStageA(effectiveH)
	}
	if g, ok := genesis.ExtractGenesisContext(ctx); ok {
		return g.IsQConStageA(effectiveH)
	}
	return false
}

// loadActiveEmergencyFreeze returns the active EmergencyElectionFreezeState or nil if not active/absent.
func loadActiveEmergencyFreeze(sr protocol.StateReader) (*EmergencyElectionFreezeState, error) {
	if sr == nil {
		return nil, nil
	}
	freeze, err := ReadEmergencyElectionFreeze(sr)
	if errors.Cause(err) == state.ErrStateNotExist || errors.Is(err, state.ErrStateNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if freeze == nil || !freeze.Active {
		return nil, nil
	}
	return freeze, nil
}

func frozenElectionStateForRead(ctx context.Context, sr protocol.StateReader, height uint64) (*EmergencyElectionFreezeState, bool, error) {
	return ActiveEmergencyFreeze(ctx, sr, height)
}

// ActiveEmergencyFreeze returns the EmergencyElectionFreezeState governing height
// (and true) when QConStageA is active and an emergency freeze has been triggered at
// or before the effective evaluation height.
func ActiveEmergencyFreeze(ctx context.Context, sr protocol.StateReader, height uint64) (*EmergencyElectionFreezeState, bool, error) {
	if sr == nil {
		return nil, false, nil
	}
	effH := effectiveFreezeHeight(ctx, sr, height)
	if !freezeFeatureStageAActive(ctx, effH) {
		return nil, false, nil
	}
	freeze, err := loadActiveEmergencyFreeze(sr)
	if err != nil {
		return nil, false, err
	}
	if freeze == nil || effH < freeze.TriggerHeight {
		return nil, false, nil
	}
	return freeze, true, nil
}

// IsEmergencyElectionFrozen reports whether an active emergency election freeze governs height.
func IsEmergencyElectionFrozen(ctx context.Context, sr protocol.StateReader, height uint64) (bool, error) {
	_, frozen, err := ActiveEmergencyFreeze(ctx, sr, height)
	return frozen, err
}

func adjustFrozenCandidateWeight(sm protocol.StateManager, freeze *EmergencyElectionFreezeState, cid [20]byte, oldW, newW *big.Int) error {
	freeze.SubVote(cid, oldW)
	freeze.AddVote(cid, newW)
	return PutEmergencyElectionFreeze(sm, freeze)
}

func moveFrozenCandidateWeight(sm protocol.StateManager, freeze *EmergencyElectionFreezeState, fromCID, toCID [20]byte, w *big.Int) error {
	move := w
	if prev := freeze.VoteFor(fromCID); prev.Cmp(move) < 0 {
		move = prev
	}
	freeze.SubVote(fromCID, move)
	freeze.AddVote(toCID, move)
	return PutEmergencyElectionFreeze(sm, freeze)
}

func clearExcludedDepositIfFrozen(ctx context.Context, sm protocol.StateManager, bucketIndex uint64) error {
	return clearFreezeBucketEntries(ctx, sm, bucketIndex, true, false)
}

func clearPreFreezeBucketIfFrozen(ctx context.Context, sm protocol.StateManager, bucketIndex uint64) error {
	return clearFreezeBucketEntries(ctx, sm, bucketIndex, false, true)
}

func clearFreezeBucketEntries(ctx context.Context, sm protocol.StateManager, bucketIndex uint64, clearDeposit, clearPreFreeze bool) error {
	fCtx, ok := protocol.GetFeatureCtx(ctx)
	if !ok || !fCtx.EnableQConStageA {
		return nil
	}
	freeze, err := loadActiveEmergencyFreeze(sm)
	if err != nil || freeze == nil {
		return err
	}
	changed := false
	if clearDeposit && freeze.ExcludedDeposit(bucketIndex).Sign() > 0 {
		freeze.ClearExcludedDeposit(bucketIndex)
		changed = true
	}
	if clearPreFreeze && freeze.IsPreFreezeBucket(bucketIndex) {
		freeze.ClearPreFreezeBucket(bucketIndex)
		changed = true
	}
	if !changed {
		return nil
	}
	return PutEmergencyElectionFreeze(sm, freeze)
}

func (p *Protocol) eligibleBucketVoteWeight(b *VoteBucket, selfStake bool, freeze *EmergencyElectionFreezeState) *big.Int {
	if b == nil || b.isUnstaked() || b.StakedAmount == nil {
		return big.NewInt(0)
	}
	excluded := freeze.ExcludedDeposit(b.Index)
	if excluded.Sign() <= 0 {
		return p.calculateVoteWeight(b, selfStake)
	}
	if b.StakedAmount.Cmp(excluded) <= 0 {
		return big.NewInt(0)
	}
	adjusted := copyBucket(b)
	adjusted.StakedAmount = new(big.Int).Sub(b.StakedAmount, excluded)
	return p.calculateVoteWeight(adjusted, selfStake)
}

func (p *Protocol) recordExcludedDepositIfFrozen(ctx context.Context, sm protocol.StateManager, bucketIndex uint64, amount *big.Int) error {
	if !protocol.MustGetFeatureCtx(ctx).EnableQConStageA || amount == nil || amount.Sign() <= 0 {
		return nil
	}
	freeze, err := loadActiveEmergencyFreeze(sm)
	if err != nil || freeze == nil {
		return err
	}
	freeze.AddExcludedDeposit(bucketIndex, amount)
	return PutEmergencyElectionFreeze(sm, freeze)
}

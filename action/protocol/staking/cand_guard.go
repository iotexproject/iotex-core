// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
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

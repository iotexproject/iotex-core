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

// PutCandidateGuard stores a canonical record.
func PutCandidateGuard(sm protocol.StateManager, id [20]byte, r *CandidateGuardRecord) error {
	_, err := sm.PutState(r, candGuardOptions(candidateGuardKey(id))...)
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

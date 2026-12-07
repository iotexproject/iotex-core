// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"

	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/state"
)

const (
	// ReadMethodCandidateGuard queries CandidateGuardRecord for a candidate.
	ReadMethodCandidateGuard = "CandidateGuard"
	// ReadMethodCandidateSubtreeCerts queries all registered StoredSubtreeCerts for a candidate.
	ReadMethodCandidateSubtreeCerts = "CandidateSubtreeCerts"
	// ReadMethodConsensusCursor queries ConsensusCursorRecord for a candidate.
	ReadMethodConsensusCursor = "ConsensusCursor"
	// ReadMethodEpochCheckpoint queries StoredEpochCheckpoint for an epoch.
	ReadMethodEpochCheckpoint = "EpochCheckpoint"
	// ReadMethodEmergencyElectionFreeze queries EmergencyElectionFreezeState.
	ReadMethodEmergencyElectionFreeze = "EmergencyElectionFreeze"
)

func (p *Protocol) readCandidateGuardState(ctx context.Context, sr protocol.StateReader, method string, args ...[]byte) ([]byte, uint64, error) {
	height, err := sr.Height()
	if err != nil {
		return nil, 0, err
	}
	if method == ReadMethodEmergencyElectionFreeze {
		rec, err := ReadEmergencyElectionFreeze(sr)
		if err != nil {
			return nil, height, err
		}
		data, err := rec.Serialize()
		return data, height, err
	}
	if len(args) != 1 {
		return nil, height, errors.Errorf("invalid number of arguments %d", len(args))
	}
	switch method {
	case ReadMethodCandidateGuard:
		id, err := resolveCandidateIDArg(sr, args[0])
		if err != nil {
			return nil, height, err
		}
		rec, err := ReadCandidateGuard(sr, id)
		if err != nil {
			return nil, height, err
		}
		data, err := rec.Serialize()
		return data, height, err
	case ReadMethodCandidateSubtreeCerts:
		id, err := resolveCandidateIDArg(sr, args[0])
		if err != nil {
			return nil, height, err
		}
		certs, err := ReadCandidateSubtreeCerts(sr, id)
		if err != nil {
			return nil, height, err
		}
		data, err := EncodeSubtreeCertList(certs)
		return data, height, err
	case ReadMethodConsensusCursor:
		id, err := resolveCandidateIDArg(sr, args[0])
		if err != nil {
			return nil, height, err
		}
		rec, err := ReadConsensusCursor(sr, id)
		if err != nil {
			return nil, height, err
		}
		data, err := rec.Serialize()
		return data, height, err
	case ReadMethodEpochCheckpoint:
		epoch, err := parseEpochArg(args[0])
		if err != nil {
			return nil, height, err
		}
		rec, err := ReadEpochCheckpoint(sr, epoch)
		if err != nil {
			return nil, height, err
		}
		data, err := rec.Serialize()
		return data, height, err
	default:
		return nil, height, errors.New("corresponding method isn't found")
	}
}

func resolveCandidateIDArg(sr protocol.StateReader, arg []byte) ([20]byte, error) {
	var id [20]byte
	if len(arg) == 0 {
		return id, candguard.ErrGuardScope
	}
	if len(arg) == 20 {
		copy(id[:], arg)
		return id, nil
	}
	s := strings.TrimSpace(string(arg))
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		raw, err := hex.DecodeString(s[2:])
		if err != nil || len(raw) != 20 {
			return id, candguard.ErrGuardScope
		}
		copy(id[:], raw)
		return id, nil
	}
	csr, err := ConstructBaseView(sr)
	if err != nil {
		return id, err
	}
	if addr, err := address.FromString(s); err == nil {
		if c := csr.GetByIdentifier(addr); c != nil {
			return candidateID(c), nil
		}
		if c := csr.GetCandidateByOwner(addr); c != nil {
			return candidateID(c), nil
		}
		return rawAddress(addr), nil
	}
	if c := csr.GetCandidateByName(s); c != nil {
		return candidateID(c), nil
	}
	return id, ErrCandidateNotExist
}

func parseEpochArg(arg []byte) (uint64, error) {
	if len(arg) == 0 {
		return 0, candguard.ErrGuardScope
	}
	trimmed := strings.TrimSpace(string(arg))
	if trimmed != "" {
		allDigits := true
		for i := 0; i < len(trimmed); i++ {
			if trimmed[i] < '0' || trimmed[i] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			epoch, err := strconv.ParseUint(trimmed, 10, 64)
			if err != nil {
				return 0, errors.Wrap(candguard.ErrGuardScope, err.Error())
			}
			return epoch, nil
		}
	}
	if len(arg) == 8 {
		return binary.BigEndian.Uint64(arg), nil
	}
	return 0, candguard.ErrGuardScope
}

// ReadCandidateSubtreeCerts reads all StoredSubtreeCert records for candidate id
// in deterministic order.
func ReadCandidateSubtreeCerts(sr protocol.StateReader, id [20]byte) ([]StoredSubtreeCert, error) {
	prefix := append([]byte{_subtreeCert}, id[:]...)
	end := append(bytes.Clone(prefix), bytes.Repeat([]byte{255}, 33)...)
	_, it, err := sr.States(
		protocol.NamespaceOption(state.StakingNamespace),
		protocol.RangeOption(prefix, end),
		protocol.ObjectOption(&StoredSubtreeCert{}),
	)
	if errors.Cause(err) == state.ErrStateNotExist {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	certs := make([]StoredSubtreeCert, 0, it.Size())
	for i := 0; i < it.Size(); i++ {
		var r StoredSubtreeCert
		if _, err := it.Next(&r); err != nil {
			return nil, err
		}
		certs = append(certs, r)
	}
	sort.Slice(certs, func(i, j int) bool {
		ci, ei := candguard.ParseCertificate(certs[i].Certificate)
		cj, ej := candguard.ParseCertificate(certs[j].Certificate)
		if ei == nil && ej == nil {
			if ci.Sequence != cj.Sequence {
				return ci.Sequence < cj.Sequence
			}
			return bytes.Compare(ci.ID[:], cj.ID[:]) < 0
		}
		return bytes.Compare(certs[i].Certificate, certs[j].Certificate) < 0
	})
	return certs, nil
}

// EncodeSubtreeCertList encodes StoredSubtreeCert records as a deterministic
// length-prefixed byte stream (uint32_be(len) || serialized StoredSubtreeCert).
func EncodeSubtreeCertList(certs []StoredSubtreeCert) ([]byte, error) {
	var out []byte
	for i := range certs {
		raw, err := certs[i].Serialize()
		if err != nil {
			return nil, err
		}
		out = binary.BigEndian.AppendUint32(out, uint32(len(raw)))
		out = append(out, raw...)
	}
	return out, nil
}

// DecodeSubtreeCertList decodes a length-prefixed StoredSubtreeCert list
// produced by EncodeSubtreeCertList.
func DecodeSubtreeCertList(data []byte) ([]StoredSubtreeCert, error) {
	var certs []StoredSubtreeCert
	for len(data) > 0 {
		if len(data) < 4 {
			return nil, candguard.ErrGuardScope
		}
		n := binary.BigEndian.Uint32(data[:4])
		data = data[4:]
		if uint64(n) > uint64(len(data)) {
			return nil, candguard.ErrGuardScope
		}
		var rec StoredSubtreeCert
		if err := rec.Deserialize(data[:n]); err != nil {
			return nil, err
		}
		certs = append(certs, rec)
		data = data[n:]
	}
	return certs, nil
}

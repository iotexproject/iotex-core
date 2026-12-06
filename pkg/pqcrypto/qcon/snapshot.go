// Copyright (c) 2026 IoTeX Foundation
// Licensed under the Apache License, Version 2.0.

package qcon

import (
	"encoding/binary"
	"math"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
)

const committeeSnapshotBinaryVersion uint8 = 1

// MarshalBinary encodes an immutable CommitteeSnapshot (excluding its runtime RoundInfo closure)
// into a deterministic binary representation for persistence across node restarts.
func (c *CommitteeSnapshot) MarshalBinary() ([]byte, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	var out []byte
	out = append(out, committeeSnapshotBinaryVersion)
	out = binary.BigEndian.AppendUint64(out, c.Epoch)
	out = binary.BigEndian.AppendUint64(out, c.StartHeight)
	out = binary.BigEndian.AppendUint64(out, c.EndHeight)
	out = binary.BigEndian.AppendUint16(out, uint16(len(c.Members)))
	for _, m := range c.Members {
		out = append(out, m.CandidateID[:]...)
		out = append(out, m.OperatorAddr[:]...)
		out = append(out, m.RewardAddr[:]...)
		if m.RewardAddressUpdated {
			out = append(out, 1)
		} else {
			out = append(out, 0)
		}
		var pkBytes []byte
		if m.ECDSAPubKey != nil {
			pkBytes = m.ECDSAPubKey.Bytes()
		}
		if len(pkBytes) > math.MaxUint16 || len(m.SubtreeCerts) > math.MaxUint16 {
			return nil, ErrInvalid
		}
		out = binary.BigEndian.AppendUint16(out, uint16(len(pkBytes)))
		out = append(out, pkBytes...)

		var guardBytes []byte
		if m.Guard != nil {
			var err error
			guardBytes, err = m.Guard.Serialize()
			if err != nil {
				return nil, err
			}
		} else if len(m.SubtreeCerts) > 0 {
			return nil, ErrInvalid
		}
		out = binary.BigEndian.AppendUint32(out, uint32(len(guardBytes)))
		out = append(out, guardBytes...)

		out = binary.BigEndian.AppendUint16(out, uint16(len(m.SubtreeCerts)))
		for _, cert := range m.SubtreeCerts {
			if cert == nil {
				return nil, ErrInvalid
			}
			certBytes, err := cert.MarshalBinary()
			if err != nil {
				return nil, err
			}
			out = binary.BigEndian.AppendUint32(out, uint32(len(certBytes)))
			out = append(out, certBytes...)
		}
	}
	return out, nil
}

// UnmarshalBinary decodes a persisted CommitteeSnapshot (without setting RoundInfo).
func (c *CommitteeSnapshot) UnmarshalBinary(data []byte) error {
	if c == nil || len(data) < 27 || data[0] != committeeSnapshotBinaryVersion {
		return ErrInvalid
	}
	off := 1
	epoch := binary.BigEndian.Uint64(data[off : off+8])
	off += 8
	startHeight := binary.BigEndian.Uint64(data[off : off+8])
	off += 8
	endHeight := binary.BigEndian.Uint64(data[off : off+8])
	off += 8
	count := int(binary.BigEndian.Uint16(data[off : off+2]))
	off += 2
	if count != 24 {
		return ErrInvalid
	}
	members := make([]CommitteeMember, count)
	for i := 0; i < count; i++ {
		if len(data)-off < 63 {
			return ErrInvalid
		}
		var m CommitteeMember
		copy(m.CandidateID[:], data[off:off+20])
		off += 20
		copy(m.OperatorAddr[:], data[off:off+20])
		off += 20
		copy(m.RewardAddr[:], data[off:off+20])
		off += 20
		switch data[off] {
		case 0:
			m.RewardAddressUpdated = false
		case 1:
			m.RewardAddressUpdated = true
		default:
			return ErrInvalid
		}
		off++

		pkLen := int(binary.BigEndian.Uint16(data[off : off+2]))
		off += 2
		if len(data)-off < pkLen+4 {
			return ErrInvalid
		}
		if pkLen > 0 {
			pk, err := crypto.BytesToPublicKey(data[off : off+pkLen])
			if err != nil {
				return err
			}
			m.ECDSAPubKey = pk
			off += pkLen
		}

		guardLen := int(binary.BigEndian.Uint32(data[off : off+4]))
		off += 4
		if len(data)-off < guardLen+2 {
			return ErrInvalid
		}
		if guardLen > 0 {
			var g candguard.Guard
			if err := g.Deserialize(data[off : off+guardLen]); err != nil {
				return err
			}
			m.Guard = &g
			off += guardLen
		}

		certCount := int(binary.BigEndian.Uint16(data[off : off+2]))
		off += 2
		if m.Guard == nil && certCount > 0 {
			return ErrInvalid
		}
		m.SubtreeCerts = make([]*SubtreeCert, certCount)
		for j := 0; j < certCount; j++ {
			if len(data)-off < 4 {
				return ErrInvalid
			}
			certLen := int(binary.BigEndian.Uint32(data[off : off+4]))
			off += 4
			if len(data)-off < certLen {
				return ErrInvalid
			}
			cert, err := ParseSubtreeCert(data[off : off+certLen])
			if err != nil {
				return err
			}
			m.SubtreeCerts[j] = cert
			off += certLen
		}
		members[i] = m
	}
	if off != len(data) {
		return ErrInvalid
	}
	out := CommitteeSnapshot{
		Epoch:       epoch,
		StartHeight: startHeight,
		EndHeight:   endHeight,
		Members:     members,
	}
	if err := out.Validate(); err != nil {
		return err
	}
	*c = out
	return nil
}

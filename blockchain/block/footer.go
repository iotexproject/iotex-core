// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package block

import (
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/iotexproject/iotex-core/v2/endorsement"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
)

// Footer defines a set of proof of this block
type Footer struct {
	endorsements    []*endorsement.Endorsement
	commitTime      time.Time
	pqEndorsements  []qcon.EndorsementV2
	epochCheckpoint *qcon.EpochFinalityCheckpoint
}

// Proto converts BlockFooter
func (f *Footer) Proto() *iotextypes.BlockFooter {
	pb := iotextypes.BlockFooter{}
	commitTime := timestamppb.New(f.commitTime)
	pb.Timestamp = commitTime
	pb.Endorsements = []*iotextypes.Endorsement{}
	for _, en := range f.endorsements {
		pb.Endorsements = append(pb.Endorsements, en.Proto())
	}
	if len(f.pqEndorsements) > 0 {
		pb.PqEndorsements = make([][]byte, 0, len(f.pqEndorsements))
		for _, pq := range f.pqEndorsements {
			if raw, err := pq.MarshalBinary(); err == nil {
				pb.PqEndorsements = append(pb.PqEndorsements, raw)
			}
		}
	}
	if f.epochCheckpoint != nil {
		if raw, err := f.epochCheckpoint.MarshalBinary(); err == nil {
			pb.EpochCheckpoint = raw
		}
	}
	return &pb
}

// ConvertFromBlockFooterPb converts BlockFooter to BlockFooter
func (f *Footer) ConvertFromBlockFooterPb(pb *iotextypes.BlockFooter) error {
	if pb == nil {
		return nil
	}
	if err := pb.GetTimestamp().CheckValid(); err != nil {
		return err
	}
	f.commitTime = pb.GetTimestamp().AsTime()
	f.endorsements = nil
	f.pqEndorsements = nil
	f.epochCheckpoint = nil

	if pbEndorsements := pb.GetEndorsements(); len(pbEndorsements) > 0 {
		f.endorsements = make([]*endorsement.Endorsement, 0, len(pbEndorsements))
		for _, ePb := range pbEndorsements {
			e := &endorsement.Endorsement{}
			if err := e.LoadProto(ePb); err != nil {
				return err
			}
			f.endorsements = append(f.endorsements, e)
		}
	}
	if pqRaw := pb.GetPqEndorsements(); len(pqRaw) > 0 {
		f.pqEndorsements = make([]qcon.EndorsementV2, 0, len(pqRaw))
		for _, raw := range pqRaw {
			var ev qcon.EndorsementV2
			if err := ev.UnmarshalBinary(raw); err != nil {
				return err
			}
			f.pqEndorsements = append(f.pqEndorsements, ev)
		}
	}
	if cpRaw := pb.GetEpochCheckpoint(); len(cpRaw) > 0 {
		cp := &qcon.EpochFinalityCheckpoint{}
		if err := cp.UnmarshalBinary(cpRaw); err != nil {
			return err
		}
		f.epochCheckpoint = cp
	}

	return nil
}

// CommitTime returns the timestamp the block was committed
func (f *Footer) CommitTime() time.Time {
	return f.commitTime
}

// Endorsements returns the number of commit endorsements froms delegates
func (f *Footer) Endorsements() []*endorsement.Endorsement {
	return f.endorsements
}

// PQEndorsements returns a copy of the IIP-66 PQ commit endorsements in the footer.
func (f *Footer) PQEndorsements() []qcon.EndorsementV2 {
	if len(f.pqEndorsements) == 0 {
		return nil
	}
	out := make([]qcon.EndorsementV2, len(f.pqEndorsements))
	copy(out, f.pqEndorsements)
	return out
}

// EpochCheckpoint returns a copy of the optional epoch finality checkpoint, or nil.
func (f *Footer) EpochCheckpoint() *qcon.EpochFinalityCheckpoint {
	if f.epochCheckpoint == nil {
		return nil
	}
	cp := *f.epochCheckpoint
	cp.Signers = append([]qcon.EpochFinalSigner(nil), f.epochCheckpoint.Signers...)
	return &cp
}

// HasPQData reports whether any IIP-66 footer fields are populated.
func (f *Footer) HasPQData() bool {
	return len(f.pqEndorsements) > 0 || f.epochCheckpoint != nil
}

// Serialize returns the serialized byte stream of the block footer
func (f *Footer) Serialize() ([]byte, error) {
	return proto.Marshal(f.Proto())
}

// Deserialize loads from the serialized byte stream
func (f *Footer) Deserialize(buf []byte) error {
	pb := &iotextypes.BlockFooter{}
	if err := proto.Unmarshal(buf, pb); err != nil {
		return err
	}
	return f.ConvertFromBlockFooterPb(pb)
}

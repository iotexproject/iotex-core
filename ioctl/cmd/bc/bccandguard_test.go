// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bc

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"testing"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	pkgerrors "github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestCandGuardAndEpochCheckpointViews(t *testing.T) {
	r := require.New(t)
	owner := identityset.Address(1)
	var id [20]byte
	copy(id[:], owner.Bytes())

	cand := &iotextypes.CandidateV2{
		Id:           owner.String(),
		Name:         "cand1",
		OwnerAddress: owner.String(),
	}
	guard := &staking.CandidateGuardRecord{
		Guard: candguard.Guard{
			RootAlgID:                 pqcrypto.AlgSLHDSA192s,
			RootPubKey:                bytes.Repeat([]byte{0xaa}, 48),
			SubRootAlgID:              pqcrypto.AlgSLHDSA192s,
			ConsensusSubRootPK:        bytes.Repeat([]byte{0xbb}, 48),
			Generation:                2,
			Nonce:                     5,
			MinSubtreeSeqFloor:        3,
			BoundHeight:               100,
			RewardRoutingLocked:       true,
			ProtectedSelfStakeBuckets: []uint64{7},
			Routing: &candguard.RewardRouting{
				RewardAddress:      identityset.Address(2).Bytes(),
				BlockCommissionBps: 500,
				EpochCommissionBps: 1000,
			},
		},
	}

	rawCert := []byte{1, 2}
	rawCert = binary.BigEndian.AppendUint32(rawCert, 0x30)
	rawCert = append(rawCert, id[:]...)
	for _, v := range []uint64{2, 3, 10, 14} {
		rawCert = binary.BigEndian.AppendUint64(rawCert, v)
	}
	pk := make([]byte, 52)
	binary.BigEndian.PutUint32(pk, 14)
	rawCert = append(rawCert, pk...)
	rawCert = append(rawCert, bytes.Repeat([]byte{0x33}, 16224)...)

	certs := []staking.StoredSubtreeCert{
		{StoredSubtreeCert: candguard.StoredSubtreeCert{Certificate: rawCert}},
	}
	cursor := &staking.ConsensusCursorRecord{
		ConsensusCursor: candguard.ConsensusCursor{
			HighestSubtreeSeq:      3,
			CertID:                 [32]byte{0x44},
			LastFinalizedLeafIndex: 99,
			HasFinalizedLeaf:       true,
		},
	}

	view := buildCandGuardView("cand1", 500, cand, guard, certs, cursor)
	r.True(view.Guarded)
	r.Len(view.SubtreeCerts, 1)
	r.Equal(uint64(3), view.SubtreeCerts[0].Sequence)
	r.NotNil(view.Cursor)
	r.Equal(uint64(65536-100), view.Cursor.RemainingLeaves)

	origFmt := output.Format
	defer func() { output.Format = origFmt }()

	output.Format = ""
	text := view.String()
	r.Contains(text, "guarded=true")
	r.Contains(text, "remaining=65436/65536")

	output.Format = "json"
	jsonStr := view.String()
	var parsed map[string]any
	r.NoError(json.Unmarshal([]byte(jsonStr), &parsed))

	cp := &qcon.EpochFinalityCheckpoint{
		EpochNum:               12,
		TerminalHeight:         864,
		TerminalBlockHash:      [32]byte{0x11},
		EpochStateCommitment:   [32]byte{0x22},
		NextEpochCommitteeRoot: [32]byte{0x33},
	}
	for i := 0; i < 17; i++ {
		var s qcon.EpochFinalSigner
		copy(s.CandidateID[:], identityset.Address(i).Bytes())
		s.Generation = 1
		cp.Signers = append(cp.Signers, s)
	}
	cpView := buildEpochCheckpointView(12, 900, cp)
	r.True(cpView.Found)
	r.Equal(17, cpView.SignerCount)

	output.Format = ""
	cpText := cpView.String()
	r.Contains(cpText, "epoch checkpoint 12")
	r.Contains(cpText, "signers (17)")

	output.Format = "json"
	var cpParsed map[string]any
	r.NoError(json.Unmarshal([]byte(cpView.String()), &cpParsed))
}

func TestInterpretReadStateError(t *testing.T) {
	r := require.New(t)

	notExist := status.Error(codes.NotFound, pkgerrors.Wrap(state.ErrStateNotExist, "key missing").Error())
	found, err := interpretReadStateError(notExist)
	r.False(found)
	r.NoError(err)

	unsupported := status.Error(codes.NotFound, "corresponding method isn't found")
	found, err = interpretReadStateError(unsupported)
	r.False(found)
	r.ErrorContains(err, "corresponding method isn't found")

	badHeight := status.Error(codes.NotFound, "failed to read state at height 999999")
	found, err = interpretReadStateError(badHeight)
	r.False(found)
	r.ErrorContains(err, "failed to read state at height 999999")

	found, err = interpretReadStateError(errors.New("dial tcp timeout"))
	r.False(found)
	r.ErrorContains(err, "dial tcp timeout")
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package candguard

import (
	"bytes"
	"encoding/hex"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestCanonicalRecords(t *testing.T) {
	routing := &RewardRouting{RewardAddress: bytes.Repeat([]byte{1}, 20), BlockCommissionBps: 123, EpochCommissionBps: 456, AutoDeposit: true, AutoDepositBucketIndex: 42}
	guard := &Guard{RootAlgID: pqcrypto.AlgSLHDSA192s, RootPubKey: bytes.Repeat([]byte{2}, 48), SubRootAlgID: pqcrypto.AlgSLHDSA192s, ConsensusSubRootPK: bytes.Repeat([]byte{3}, 48), Generation: 1, Nonce: 2, MinSubtreeSeqFloor: 3, RewardRoutingLocked: true, BoundHeight: 4, Routing: routing, ProtectedSelfStakeBuckets: []uint64{0, 42, 1000}, HighestSubtreeSeq: 9}
	type codec interface {
		Serialize() ([]byte, error)
		Deserialize([]byte) error
	}
	for _, tc := range []struct {
		value codec
		fresh func() codec
	}{
		{routing, func() codec { return new(RewardRouting) }}, {guard, func() codec { return new(Guard) }}, {&StoredSubtreeCert{Certificate: []byte{1, 2, 3}}, func() codec { return new(StoredSubtreeCert) }}, {&StoredEpochCheckpoint{Checkpoint: []byte{4, 5, 6}}, func() codec { return new(StoredEpochCheckpoint) }}, {&ConsensusCursor{HighestSubtreeSeq: 1, CertID: [32]byte{1}, LastFinalizedLeafIndex: 2, HasFinalizedLeaf: true, Generation: 3}, func() codec { return new(ConsensusCursor) }},
	} {
		b, err := tc.value.Serialize()
		require.NoError(t, err)
		out := tc.fresh()
		require.NoError(t, out.Deserialize(b))
		require.Equal(t, tc.value, out)
		enc, err := out.Serialize()
		require.NoError(t, err)
		require.Equal(t, b, enc)
		for _, bad := range [][]byte{append(bytes.Clone(b), b...), append(bytes.Clone(b), 0x78, 1), append([]byte{0x08, 0}, b...), append(bytes.Clone(b), 0)} {
			require.Error(t, tc.fresh().Deserialize(bad))
		}
	}
	for _, bad := range [][]byte{{0x0a, 0}, {0x8a, 0, 1, 1}, {0x0a, 0x81, 0, 1}, {0x0a, 1, 1, 0x0a, 1, 2}, {0x12, 1, 1}, {0x08, 1}, {0x0a, 2, 1}} {
		require.Error(t, new(StoredSubtreeCert).Deserialize(bad))
	}
	require.Error(t, new(ConsensusCursor).Deserialize([]byte{0x20, 2}))
	require.Error(t, new(ConsensusCursor).Deserialize([]byte{0x20, 1, 0x08, 1}))
	guard.ProtectedSelfStakeBuckets = []uint64{1, 1}
	_, err := guard.Serialize()
	require.Error(t, err)
}
func TestCursorMonotonicity(t *testing.T) {
	c := new(ConsensusCursor)
	id := [32]byte{1}
	require.NoError(t, c.AdvanceCommitCursor(1, id, 0))
	before := *c
	for _, tc := range []struct {
		seq  uint64
		id   [32]byte
		leaf uint32
	}{{0, id, 1}, {1, id, 0}, {1, [32]byte{2}, 1}, {2, id, 65536}} {
		require.ErrorIs(t, c.AdvanceCommitCursor(tc.seq, tc.id, tc.leaf), ErrGuardMismatch)
		require.Equal(t, before, *c)
	}
	require.NoError(t, c.AdvanceCommitCursor(1, id, 1))
	require.NoError(t, c.AdvanceCommitCursor(2, [32]byte{2}, 0))

	// Generation-scoped monotonicity: generation bump resets subtree sequence space.
	gc := new(ConsensusCursor)
	require.NoError(t, gc.AdvanceCommitCursorWithGeneration(1, 50, id, 10))
	require.ErrorIs(t, gc.AdvanceCommitCursorWithGeneration(1, 49, [32]byte{2}, 0), ErrGuardMismatch)
	require.ErrorIs(t, gc.AdvanceCommitCursorWithGeneration(0, 51, [32]byte{2}, 0), ErrGuardMismatch)
	require.NoError(t, gc.AdvanceCommitCursorWithGeneration(2, 1, [32]byte{3}, 0))
	require.Equal(t, uint64(2), gc.Generation)
	require.Equal(t, uint64(1), gc.HighestSubtreeSeq)
	require.ErrorIs(t, gc.AdvanceCommitCursorWithGeneration(1, 100, [32]byte{4}, 0), ErrGuardMismatch)
}
func TestQConDomainVectors(t *testing.T) {
	for _, v := range []struct {
		id            uint32
		genesis, want string
	}{{1, "b337983730981c2d50f114eed5da9dd20b83c8c5e130beefdb3001dc858cfe8b", "4b70545d6d93cab4cb3eddcf511f892e38b45c5cf72cca9ab0b3bc1a73cbd154"}, {2, "5e31a9f95ca4de82bd6f5ed9b465c6474bba27f1c5d31747393a555ce1f41607", "7130591019bb75ee91c56664fe9716836fd6474f90f0315f25e8f4e9ccc45090"}} {
		raw, err := hex.DecodeString(v.genesis)
		require.NoError(t, err)
		var h [32]byte
		copy(h[:], raw)
		d := QConDomain(v.id, h)
		require.Equal(t, v.want, hex.EncodeToString(d[:]))
	}
}

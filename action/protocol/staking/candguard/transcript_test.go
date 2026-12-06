// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package candguard

import (
	"bytes"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestAcceptAndCall(t *testing.T) {
	root, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{1}, 72))
	require.NoError(t, err)
	sub, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{2}, 72))
	require.NoError(t, err)
	d := QConDomain(1, [32]byte{1})
	id, owner := [20]byte{1}, [20]byte{2}
	m := &BindCandidateGuard{CandidateID: id, RootAlgID: pqcrypto.AlgSLHDSA192s, RootPubKey: root.PublicKey().Bytes(), SubRootAlgID: pqcrypto.AlgSLHDSA192s, ConsensusSubRootPK: sub.PublicKey().Bytes()}
	m.AcceptSig, err = root.Sign([]byte(AcceptContext), EncodeAccept(d, id, 1, owner, m.RootAlgID, m.RootPubKey, [64]byte{}))
	require.NoError(t, err)
	m.SubRootAcceptSig, err = sub.Sign([]byte(SubRootAcceptContext), EncodeSubRootAccept(d, id, 1, m.SubRootAlgID, m.ConsensusSubRootPK, [64]byte{}))
	require.NoError(t, err)
	require.NoError(t, VerifyBind(d, owner, m))
	require.ErrorIs(t, VerifyBind(QConDomain(2, [32]byte{1}), owner, m), ErrGuardSignature)
	m.SubRootAcceptSig[0] ^= 1
	require.ErrorIs(t, VerifyBind(d, owner, m), ErrGuardSignature)
	m.SubRootAcceptSig[0] ^= 1
	cur := &Guard{RootAlgID: m.RootAlgID, RootPubKey: m.RootPubKey, Generation: 1}
	op := &GuardedCandidateOp{CandidateID: id, Generation: 1, Deadline: 10, AnchorHeight: 1, AnchorHash: [32]byte{3}, Op: OpUpdateProfile, Name: "validator"}
	msg, err := EncodeCall(d, owner, op)
	require.NoError(t, err)
	op.Sig, err = root.Sign([]byte(CallContext), msg)
	require.NoError(t, err)
	grant, err := VerifyOp(d, owner, cur, op)
	require.NoError(t, err)
	require.True(t, grant.Covers(id, cur, FieldName))
	require.False(t, grant.Covers(id, cur, FieldOwner))
	require.False(t, grant.Covers([20]byte{9}, cur, FieldName))
	require.False(t, grant.Covers(id, cur, FieldName, 42))
	op.Name = "tampered"
	_, err = VerifyOp(d, owner, cur, op)
	require.ErrorIs(t, err, ErrGuardSignature)
	op.Name = "validator"
	_, err = VerifyOp(QConDomain(2, [32]byte{1}), owner, cur, op)
	require.ErrorIs(t, err, ErrGuardSignature)
	for _, tag := range []Op{OpTransferOwnership, OpActivateSelfStake, OpDeactivate, OpSetVoterRewardOptIn, OpSetConsensusSubRoot, OpPublishSubtreeCert, OpRotateRoot, OpSetRewardRouting, OpReleaseSelfStake} {
		o := *op
		o.Op = tag
		require.ErrorIs(t, o.Validate(), ErrGuardScope)
	}
}

func TestReplayAndDeadlineChecks(t *testing.T) {
	cur := &Guard{RootAlgID: pqcrypto.AlgSLHDSA192s, RootPubKey: bytes.Repeat([]byte{1}, 48), Generation: 1, Nonce: 2}
	op := &GuardedCandidateOp{Generation: 1, Nonce: 2, AnchorHeight: 5, Deadline: 10, AnchorHash: [32]byte{1}}
	lookup := func(uint64) ([32]byte, error) { return [32]byte{1}, nil }
	require.NoError(t, CheckOp(cur, op, 10, [20]byte{}, lookup))
	for _, height := range []uint64{4, 11} {
		require.ErrorIs(t, CheckOp(cur, op, height, [20]byte{}, lookup), ErrGuardMismatch)
	}
	bad := *op
	bad.Nonce++
	require.ErrorIs(t, CheckOp(cur, &bad, 10, [20]byte{}, lookup), ErrGuardMismatch)
	bad = *op
	bad.AnchorHeight = 0
	require.ErrorIs(t, CheckOp(cur, &bad, 10, [20]byte{}, lookup), ErrGuardMismatch)
	bad = *op
	bad.Deadline = 5 + MaxDeadlineWindow + 1
	require.ErrorIs(t, CheckOp(cur, &bad, 10, [20]byte{}, lookup), ErrGuardMismatch)
	bad = *op
	bad.AnchorHash[0] ^= 1
	require.ErrorIs(t, CheckOp(cur, &bad, 10, [20]byte{}, lookup), ErrGuardMismatch)
	bad = *op
	bad.Sponsor = bytes.Repeat([]byte{1}, 20)
	require.ErrorIs(t, CheckOp(cur, &bad, 10, [20]byte{}, lookup), ErrGuardScope)
}

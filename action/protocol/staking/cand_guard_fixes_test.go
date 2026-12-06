// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"math/big"
	"testing"
	"time"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
	"github.com/iotexproject/iotex-core/v2/testutil/testdb"
)

func TestCandidateGuardOpRotatePreservesAndBlocksSubRootClearing(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	owner := identityset.Address(1)
	sm, p, _, _ := initTestStateWithHeight(
		t, ctrl,
		[]*bucketConfig{{owner, owner, "1200000000000000000000000", 30, true, true, nil, 0}},
		[]*candidateConfig{{owner, identityset.Address(7), owner, "cand1"}},
		10,
	)
	testdb.AllowRevert(sm.(*mock_chainmanager.MockStateManager))

	reg := protocol.NewRegistry()
	r.NoError(rolldpos.NewProtocol(36, 24, 3).Register(reg))
	ctx := qconStageContext(t, 10, 10, 20, 30, owner, reg)
	csm, err := NewCandidateStateManagerWithContext(ctx, sm)
	r.NoError(err)

	root := testGuardKey(t, 41)
	sub := testGuardKey(t, 42)
	id := rawAddress(owner)
	bind := &candguard.BindCandidateGuard{
		CandidateID:        id,
		RootAlgID:          pqcrypto.AlgSLHDSA192s,
		RootPubKey:         root.PublicKey().Bytes(),
		SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
		ConsensusSubRootPK: sub.PublicKey().Bytes(),
	}
	bind.AcceptSig, err = root.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qconDomain(ctx), id, 1, id, bind.RootAlgID, bind.RootPubKey, [64]byte{}))
	r.NoError(err)
	bind.SubRootAcceptSig, err = sub.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(qconDomain(ctx), id, 1, bind.SubRootAlgID, bind.ConsensusSubRootPK, [64]byte{}))
	r.NoError(err)
	_, err = p.ApplyBindCandidateGuard(ctx, csm, bind)
	r.NoError(err)

	// Attempting to wipe non-empty ConsensusSubRootPK via OpSetConsensusSubRoot must fail.
	sign := func(m *candguard.GuardedCandidateOp, k *signer.PrivateKey) {
		g, e := ReadCandidateGuard(sm, id)
		r.NoError(e)
		m.CandidateID = id
		m.Generation = g.Generation
		m.Nonce = g.Nonce
		m.AnchorHeight = 5
		m.AnchorHash, _ = testBlockHash(5)
		m.Deadline = 20
		msg, e := candguard.EncodeCall(qconDomain(ctx), rawAddress(owner), m)
		r.NoError(e)
		m.Sig, e = k.Sign([]byte(candguard.CallContext), msg)
		r.NoError(e)
	}
	clearSub := &candguard.GuardedCandidateOp{Op: candguard.OpSetConsensusSubRoot}
	sign(clearSub, root)
	_, err = p.ApplyGuardedCandidateOp(ctx, csm, clearSub)
	r.ErrorIs(err, candguard.ErrGuardScope)

	// Rotating the root key must retain ConsensusSubRootPK rather than leaving the candidate with an empty subroot.
	newRoot := testGuardKey(t, 43)
	rotate := &candguard.GuardedCandidateOp{
		Op: candguard.OpRotateRoot,
		NewRootGuard: &candguard.NewRootGuard{
			RootAlgID:  pqcrypto.AlgSLHDSA192s,
			RootPubKey: newRoot.PublicKey().Bytes(),
		},
	}
	sign(rotate, root)
	call, err := candguard.EncodeCall(qconDomain(ctx), rawAddress(owner), rotate)
	r.NoError(err)
	rotate.NewRootGuard.AcceptSig, err = newRoot.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qconDomain(ctx), id, 2, id, rotate.NewRootGuard.RootAlgID, rotate.NewRootGuard.RootPubKey, sha512.Sum512(call)))
	r.NoError(err)
	_, err = p.ApplyGuardedCandidateOp(ctx, csm, rotate)
	r.NoError(err)

	g, err := ReadCandidateGuard(sm, id)
	r.NoError(err)
	r.Equal(uint64(2), g.Generation)
	r.Equal(sub.PublicKey().Bytes(), g.ConsensusSubRootPK)
}

func TestProtectedSelfStakeBucketReleaseAndAttackResistance(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	owner := identityset.Address(1)
	sm, p, _, _ := initTestStateWithHeight(
		t, ctrl,
		[]*bucketConfig{
			{owner, owner, "1200000000000000000000000", 0, true, true, nil, 0},
			{owner, owner, "1200000000000000000000000", 0, false, false, nil, 0},
			{owner, owner, "1200000000000000000000000", 0, false, false, nil, 0},
		},
		[]*candidateConfig{{owner, identityset.Address(7), owner, "cand1"}},
		10,
	)
	testdb.AllowRevert(sm.(*mock_chainmanager.MockStateManager))

	reg := protocol.NewRegistry()
	r.NoError(rolldpos.NewProtocol(36, 24, 3).Register(reg))
	ctx := qconStageContext(t, 10, 10, 20, 30, owner, reg)
	csm, err := NewCandidateStateManagerWithContext(ctx, sm)
	r.NoError(err)

	root := testGuardKey(t, 51)
	sub := testGuardKey(t, 52)
	id := rawAddress(owner)
	bind := &candguard.BindCandidateGuard{
		CandidateID:        id,
		RootAlgID:          pqcrypto.AlgSLHDSA192s,
		RootPubKey:         root.PublicKey().Bytes(),
		SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
		ConsensusSubRootPK: sub.PublicKey().Bytes(),
	}
	bind.AcceptSig, err = root.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qconDomain(ctx), id, 1, id, bind.RootAlgID, bind.RootPubKey, [64]byte{}))
	r.NoError(err)
	bind.SubRootAcceptSig, err = sub.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(qconDomain(ctx), id, 1, bind.SubRootAlgID, bind.ConsensusSubRootPK, [64]byte{}))
	r.NoError(err)
	_, err = p.ApplyBindCandidateGuard(ctx, csm, bind)
	r.NoError(err)

	signAndApply := func(m *candguard.GuardedCandidateOp, h uint64) ([]*action.TransactionLog, error) {
		opCtx := qconStageContext(t, h, 10, 20, 30, owner, reg)
		blkCtx := protocol.MustGetBlockCtx(opCtx)
		if h > 10 {
			blkCtx.BlockTimeStamp = blkCtx.BlockTimeStamp.Add(time.Duration(h-10) * time.Second)
		}
		if h >= 100 {
			blkCtx.BlockTimeStamp = blkCtx.BlockTimeStamp.Add(p.config.WithdrawWaitingPeriod + time.Hour)
		}
		opCtx = protocol.WithBlockCtx(opCtx, blkCtx)
		g, e := ReadCandidateGuard(sm, id)
		r.NoError(e)
		m.CandidateID = id
		m.Generation = g.Generation
		m.Nonce = g.Nonce
		m.AnchorHeight = 5
		m.AnchorHash, _ = testBlockHash(5)
		m.Deadline = h + 10
		msg, e := candguard.EncodeCall(qconDomain(opCtx), rawAddress(owner), m)
		r.NoError(e)
		m.Sig, e = root.Sign([]byte(candguard.CallContext), msg)
		r.NoError(e)
		opCSM, e := NewCandidateStateManagerWithContext(opCtx, sm)
		r.NoError(e)
		_, tLogs, e := p.applyGuardedCandidateOpWithLogs(opCtx, opCSM, m)
		return tLogs, e
	}

	// Releasing the active self-stake bucket (0) must be denied.
	_, err = signAndApply(&candguard.GuardedCandidateOp{
		Op:                   candguard.OpReleaseSelfStake,
		SelfStakeBucketIndex: 0,
		DeactivateOp:         2,
	}, 11)
	r.ErrorIs(err, candguard.ErrGuardScope)

	// Switch candidate self-stake to bucket 1 so bucket 0 becomes retired,
	// and also activate bucket 2 as protected later to test sub-op 0 migration.
	_, err = signAndApply(&candguard.GuardedCandidateOp{
		Op:                   candguard.OpActivateSelfStake,
		SelfStakeBucketIndex: 1,
	}, 10)
	r.NoError(err)
	_, err = signAndApply(&candguard.GuardedCandidateOp{
		Op:                   candguard.OpActivateSelfStake,
		SelfStakeBucketIndex: 2,
	}, 10)
	r.NoError(err)

	// Classical ECDSA Owner key alone MUST remain blocked from unstaking/withdrawing retired protected buckets.
	r.NoError(p.Validate(ctx, (&action.EnvelopeBuilder{}).SetAction(action.NewUnstake(0, nil)).Build(), sm))
	_, err = p.handleUnstake(ctx, action.NewUnstake(0, nil), csm)
	r.ErrorIs(err, candguard.ErrCandidateGuarded)
	_, _, err = p.handleWithdrawStake(ctx, action.NewWithdrawStake(0, nil), csm)
	r.ErrorIs(err, candguard.ErrCandidateGuarded)

	// Path A: OpReleaseSelfStake DeactivateOp=1 (disable AutoStake) -> DeactivateOp=2 (unstake) -> DeactivateOp=3 (withdraw) emits WITHDRAW_BUCKET & clears protection.
	beforeAcc, err := accountutil.LoadAccount(sm, owner)
	r.NoError(err)
	beforeBal := new(big.Int).Set(beforeAcc.Balance)

	_, err = signAndApply(&candguard.GuardedCandidateOp{
		Op:                   candguard.OpReleaseSelfStake,
		SelfStakeBucketIndex: 0,
		DeactivateOp:         1,
	}, 10)
	r.NoError(err)
	b0, err := csm.NativeBucket(0)
	r.NoError(err)
	r.False(b0.AutoStake)

	_, err = signAndApply(&candguard.GuardedCandidateOp{
		Op:                   candguard.OpReleaseSelfStake,
		SelfStakeBucketIndex: 0,
		DeactivateOp:         2,
	}, 11)
	r.NoError(err)
	b0, err = csm.NativeBucket(0)
	r.NoError(err)
	r.True(b0.isUnstaked())

	tLogs, err := signAndApply(&candguard.GuardedCandidateOp{
		Op:                   candguard.OpReleaseSelfStake,
		SelfStakeBucketIndex: 0,
		DeactivateOp:         3,
	}, 100)
	r.NoError(err)
	r.Len(tLogs, 1)
	r.Equal(iotextypes.TransactionLogType_WITHDRAW_BUCKET, tLogs[0].Type)
	r.Equal(owner.String(), tLogs[0].Recipient)
	afterAcc, err := accountutil.LoadAccount(sm, owner)
	r.NoError(err)
	r.Equal(1, afterAcc.Balance.Cmp(beforeBal))
	_, err = csm.NativeBucket(0)
	r.Equal(state.ErrStateNotExist, errors.Cause(err))
	_, err = ReadProtectedBucket(sm, 0)
	r.Equal(state.ErrStateNotExist, errors.Cause(err))
	entry0, err := protectedCandidateBucket(sm, 0)
	r.NoError(err)
	r.Nil(entry0)

	// Path B: OpReleaseSelfStake DeactivateOp=0 migrates retired bucket 1 to BucketGuard under root PQ key.
	_, err = signAndApply(&candguard.GuardedCandidateOp{
		Op:                   candguard.OpReleaseSelfStake,
		SelfStakeBucketIndex: 1,
		DeactivateOp:         0,
	}, 101)
	r.NoError(err)
	bg1, err := getBucketGuard(sm, 1)
	r.NoError(err)
	r.True(bg1.IsGuarded())
	r.Equal(root.PublicKey().Bytes(), bg1.PublicKey)
	_, err = ReadProtectedBucket(sm, 1)
	r.Equal(state.ErrStateNotExist, errors.Cause(err))
	entry1, err := protectedCandidateBucket(sm, 1)
	r.NoError(err)
	r.Nil(entry1)
	// Classical ECDSA key is still blocked by BucketGuard!
	_, err = p.handleUnstake(ctx, action.NewUnstake(1, nil), csm)
	var re ReceiptError
	r.ErrorAs(err, &re)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrBucketGuarded), re.ReceiptStatus())
}

func TestUsedXMSSKeyTombstoneAndSubtreeCertPruning(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	owner := identityset.Address(1)
	sm, p, _, _ := initTestStateWithHeight(
		t, ctrl,
		[]*bucketConfig{{owner, owner, "1200000000000000000000000", 30, true, true, nil, 0}},
		[]*candidateConfig{{owner, identityset.Address(7), owner, "cand1"}},
		10,
	)
	testdb.AllowRevert(sm.(*mock_chainmanager.MockStateManager))

	reg := protocol.NewRegistry()
	r.NoError(rolldpos.NewProtocol(36, 24, 3).Register(reg))
	ctx := qconStageContext(t, 10, 10, 20, 30, owner, reg) // epoch 1 (heights 1..72)
	csm, err := NewCandidateStateManagerWithContext(ctx, sm)
	r.NoError(err)

	root := testGuardKey(t, 61)
	sub := testGuardKey(t, 62)
	id := rawAddress(owner)
	bind := &candguard.BindCandidateGuard{
		CandidateID:        id,
		RootAlgID:          pqcrypto.AlgSLHDSA192s,
		RootPubKey:         root.PublicKey().Bytes(),
		SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
		ConsensusSubRootPK: sub.PublicKey().Bytes(),
	}
	bind.AcceptSig, err = root.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qconDomain(ctx), id, 1, id, bind.RootAlgID, bind.RootPubKey, [64]byte{}))
	r.NoError(err)
	bind.SubRootAcceptSig, err = sub.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(qconDomain(ctx), id, 1, bind.SubRootAlgID, bind.ConsensusSubRootPK, [64]byte{}))
	r.NoError(err)
	_, err = p.ApplyBindCandidateGuard(ctx, csm, bind)
	r.NoError(err)

	makeCertWithPK := func(gen, seq, startEpoch, endEpoch uint64, pkFill byte) []byte {
		cert := []byte{1, 1}
		cert = binary.BigEndian.AppendUint32(cert, uint32(pqcrypto.AlgXMSS16_192))
		cert = append(cert, id[:]...)
		for _, v := range []uint64{gen, seq, startEpoch, endEpoch} {
			cert = binary.BigEndian.AppendUint64(cert, v)
		}
		pk := make([]byte, 52)
		binary.BigEndian.PutUint32(pk, 14)
		for i := 4; i < len(pk); i++ {
			pk[i] = pkFill
		}
		cert = append(cert, pk...)
		domain := qconDomain(ctx)
		sig, e := root.Sign([]byte(qcon.ContextSubtreeCert), append(domain[:], cert...))
		r.NoError(e)
		return append(cert, sig...)
	}
	publish := func(h uint64, raw []byte) error {
		opCtx := qconStageContext(t, h, 10, 20, 30, owner, reg)
		opCSM, e := NewCandidateStateManagerWithContext(opCtx, sm)
		r.NoError(e)
		g, e := ReadCandidateGuard(sm, id)
		r.NoError(e)
		m := &candguard.GuardedCandidateOp{
			CandidateID:  id,
			Generation:   g.Generation,
			Nonce:        g.Nonce,
			AnchorHeight: 5,
			Deadline:     h + 10,
			Op:           candguard.OpPublishSubtreeCert,
			SubtreeCert:  raw,
		}
		m.AnchorHash, _ = testBlockHash(5)
		msg, e := candguard.EncodeCall(qconDomain(opCtx), rawAddress(owner), m)
		r.NoError(e)
		m.Sig, e = root.Sign([]byte(candguard.CallContext), msg)
		r.NoError(e)
		_, e = p.ApplyGuardedCandidateOp(opCtx, opCSM, m)
		return e
	}

	// Publish cert seq=1 expiring at epoch 1.
	cert1 := makeCertWithPK(1, 1, 1, 1, 0xaa)
	r.NoError(publish(10, cert1))
	parsed1, err := candguard.ParseCertificate(cert1)
	r.NoError(err)

	// Re-certifying the exact same XMSS public key at seq=2 MUST be rejected.
	reused := makeCertWithPK(1, 2, 1, 2, 0xaa)
	r.ErrorIs(publish(10, reused), candguard.ErrDuplicateCandidatePQKey)

	// Verify tombstone exists in state.
	used, err := ReadUsedXMSSKey(sm, id, sha256.Sum256(parsed1.PublicKey))
	r.NoError(err)
	r.NotNil(used)
	r.Equal(parsed1.ID, used.CertID)

	// Advance to epoch 3 (height 145) so cert1 (EndEpoch=1) is expired, then publish maxActiveSubtreeCertsPerCandidate certs.
	for i := 0; i < maxActiveSubtreeCertsPerCandidate; i++ {
		c := makeCertWithPK(1, uint64(i+2), 3, 4, byte(i+1))
		r.NoError(publish(145, c))
	}
	// Expired cert1 must have been pruned cleanly from active state, while still rejected from reuse via tombstone.
	_, err = ReadSubtreeCert(sm, id, parsed1.ID)
	r.Equal(state.ErrStateNotExist, errors.Cause(err))
	r.ErrorIs(publish(145, makeCertWithPK(1, 99, 3, 4, 0xaa)), candguard.ErrDuplicateCandidatePQKey)

	// Publishing one more active cert above maxActiveSubtreeCertsPerCandidate must fail.
	r.ErrorIs(publish(145, makeCertWithPK(1, 100, 3, 4, 0xfe)), candguard.ErrGuardScope)
}

func TestProtectedBucketZeroScanAndMidEpochDualTransition(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)

	var delegates state.CandidateList
	var buckets []*bucketConfig
	var cands []*candidateConfig
	for i := 0; i < 24; i++ {
		addr := identityset.Address(i)
		buckets = append(buckets, &bucketConfig{addr, addr, "1200000000000000000000000", 30, true, true, nil, 0})
		cands = append(cands, &candidateConfig{addr, addr, addr, string(rune('a'+i)) + "cand"})
		delegates = append(delegates, &state.Candidate{
			Address:       addr.String(),
			Identity:      addr.String(),
			Votes:         big.NewInt(100),
			RewardAddress: addr.String(),
		})
	}
	sm, p, _, _ := initTestStateWithHeight(t, ctrl, buckets, cands, 1)
	testdb.AllowRevert(sm.(*mock_chainmanager.MockStateManager))

	reg := protocol.NewRegistry()
	r.NoError(rolldpos.NewProtocol(36, 24, 3).Register(reg)) // epoch 1: 1..72
	r.NoError((&testPollProtocol{delegates: delegates}).Register(reg))

	// First freeze epoch 1 at height 2 (before mid-epoch QConDualBlockHeight=10) with 23 guards + 1 unguarded candidate.
	// Bind guards for 0..22 before height 2 freeze.
	ctx2 := qconStageContext(t, 2, 1, 10, 50, identityset.Address(0), reg)
	csm2, err := NewCandidateStateManagerWithContext(ctx2, sm)
	r.NoError(err)
	for i := 0; i < 23; i++ {
		addr := identityset.Address(i)
		id := rawAddress(addr)
		root := testGuardKey(t, byte(80+i))
		sub := testGuardKey(t, byte(120+i))
		bind := &candguard.BindCandidateGuard{
			CandidateID:        id,
			RootAlgID:          pqcrypto.AlgSLHDSA192s,
			RootPubKey:         root.PublicKey().Bytes(),
			SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
			ConsensusSubRootPK: sub.PublicKey().Bytes(),
		}
		bind.AcceptSig, err = root.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qconDomain(ctx2), id, 1, id, bind.RootAlgID, bind.RootPubKey, [64]byte{}))
		r.NoError(err)
		bind.SubRootAcceptSig, err = sub.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(qconDomain(ctx2), id, 1, bind.SubRootAlgID, bind.ConsensusSubRootPK, [64]byte{}))
		r.NoError(err)
		actCtx := protocol.WithActionCtx(ctx2, protocol.ActionCtx{Caller: addr, GasPrice: big.NewInt(0)})
		_, err = p.ApplyBindCandidateGuard(actCtx, csm2, bind)
		r.NoError(err)
	}
	r.NoError(p.CreatePreStates(ctx2, sm))

	recPreDual, err := ReadEpochCommittee(sm, 1)
	r.NoError(err)
	r.Equal(uint64(2), recPreDual.SnapshotHeight)
	r.False(recPreDual.Members[23].HasGuard)
	snap, err := recPreDual.toCommitteeSnapshot()
	r.NoError(err)
	r.Len(snap.Members, 24)

	// Bind candidate 23 at height 9 (still in epoch 1 before QConDualBlockHeight=10).
	addr23 := identityset.Address(23)
	id23 := rawAddress(addr23)
	root23 := testGuardKey(t, 103)
	sub23 := testGuardKey(t, 143)
	ctx9 := qconStageContext(t, 9, 1, 10, 50, addr23, reg)
	csm9, err := NewCandidateStateManagerWithContext(ctx9, sm)
	r.NoError(err)
	bind23 := &candguard.BindCandidateGuard{
		CandidateID:        id23,
		RootAlgID:          pqcrypto.AlgSLHDSA192s,
		RootPubKey:         root23.PublicKey().Bytes(),
		SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
		ConsensusSubRootPK: sub23.PublicKey().Bytes(),
	}
	bind23.AcceptSig, err = root23.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qconDomain(ctx9), id23, 1, id23, bind23.RootAlgID, bind23.RootPubKey, [64]byte{}))
	r.NoError(err)
	bind23.SubRootAcceptSig, err = sub23.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(qconDomain(ctx9), id23, 1, bind23.SubRootAlgID, bind23.ConsensusSubRootPK, [64]byte{}))
	r.NoError(err)
	_, err = p.ApplyBindCandidateGuard(ctx9, csm9, bind23)
	r.NoError(err)

	// At QConDualBlockHeight=10 (mid-epoch transition), CreatePreStates must refresh EpochCommitteeRecord once!
	ctx10 := qconStageContext(t, 10, 1, 10, 50, identityset.Address(0), reg)
	r.NoError(p.CreatePreStates(ctx10, sm))
	recAtDual, err := ReadEpochCommittee(sm, 1)
	r.NoError(err)
	r.Equal(uint64(10), recAtDual.SnapshotHeight)
	r.True(recAtDual.Members[23].HasGuard)

	// Also verify partial committee (< 17 guarded) is rejected by toCommitteeSnapshot.
	lowRec := *recAtDual
	lowRec.Members = append([]EpochCommitteeMember(nil), recAtDual.Members...)
	for i := 16; i < 24; i++ {
		lowRec.Members[i].HasGuard = false
		lowRec.Members[i].Guard = candguard.Guard{}
	}
	_, err = lowRec.toCommitteeSnapshot()
	r.ErrorIs(err, candguard.ErrCandidateNotGuarded)

	// Zero-scan check: after _protectedBucketMeta is initialized by CreatePreStates,
	// protectedCandidateBucket MUST NOT invoke States() prefix scans on StateReader.
	noScanSR := &forbidStatesScanReader{StateReader: sm}
	entry0, err := protectedCandidateBucket(noScanSR, 0)
	r.NoError(err)
	r.NotNil(entry0)
	r.Equal(rawAddress(identityset.Address(0)), entry0.CandidateID)

	nonProtected, err := protectedCandidateBucket(noScanSR, 999)
	r.NoError(err)
	r.Nil(nonProtected)
}

type forbidStatesScanReader struct {
	protocol.StateReader
}

func (f *forbidStatesScanReader) States(...protocol.StateOption) (uint64, state.Iterator, error) {
	return 0, nil, errors.New("unexpected full state prefix scan")
}

// Sanity test ensuring ProtectedBucketRecord serializes/deserializes cleanly.
func TestProtectedBucketSerializationParity(t *testing.T) {
	r := require.New(t)
	id := rawAddress(identityset.Address(0))
	rec := &ProtectedBucketRecord{CandidateID: id}
	raw, err := rec.Serialize()
	r.NoError(err)
	var dec ProtectedBucketRecord
	r.NoError(dec.Deserialize(raw))
	r.Equal(*rec, dec)
}

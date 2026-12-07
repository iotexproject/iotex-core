// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"fmt"
	"math"
	"math/big"
	"sort"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/go-pkgs/hash"

	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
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

func TestSubtreeSeqJumpCapAndGenerationReset(t *testing.T) {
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

	id := rawAddress(owner)
	root := testGuardKey(t, 61)
	sub1 := testGuardKey(t, 62)
	sub2 := testGuardKey(t, 63)

	bind := &candguard.BindCandidateGuard{
		CandidateID:        id,
		RootAlgID:          pqcrypto.AlgSLHDSA192s,
		RootPubKey:         root.PublicKey().Bytes(),
		SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
		ConsensusSubRootPK: sub1.PublicKey().Bytes(),
	}
	bind.AcceptSig, err = root.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qconDomain(ctx), id, 1, id, bind.RootAlgID, bind.RootPubKey, [64]byte{}))
	r.NoError(err)
	bind.SubRootAcceptSig, err = sub1.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(qconDomain(ctx), id, 1, bind.SubRootAlgID, bind.ConsensusSubRootPK, [64]byte{}))
	r.NoError(err)
	_, err = p.ApplyBindCandidateGuard(ctx, csm, bind)
	r.NoError(err)

	nonces := map[string]uint64{}
	execOp := func(m *candguard.GuardedCandidateOp) (*action.Receipt, error) {
		g, err := ReadCandidateGuard(sm, id)
		r.NoError(err)
		csmNow, err := NewCandidateStateManagerWithContext(ctx, sm)
		r.NoError(err)
		cand := csmNow.GetByIdentifier(owner)
		r.NotNil(cand)
		m.CandidateID = id
		m.Generation = g.Generation
		m.Nonce = g.Nonce
		m.AnchorHeight = 5
		m.AnchorHash, _ = testBlockHash(5)
		m.Deadline = 50
		call, err := candguard.EncodeCall(qconDomain(ctx), rawAddress(cand.Owner), m)
		r.NoError(err)
		m.Sig, err = root.Sign([]byte(candguard.CallContext), call)
		r.NoError(err)
		if m.Op == candguard.OpSetConsensusSubRoot && len(m.ConsensusSubRootPK) > 0 {
			m.SubRootAcceptSig, err = sub2.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(qconDomain(ctx), id, g.Generation+1, m.SubRootAlgID, m.ConsensusSubRootPK, sha512.Sum512(call)))
			r.NoError(err)
		}
		act := action.NewGuardedCandidateOp(m)
		gas, err := act.IntrinsicGas()
		r.NoError(err)
		n := nonces[owner.String()]
		elp := (&action.EnvelopeBuilder{}).SetNonce(n).SetGasLimit(gas).SetGasPrice(big.NewInt(0)).SetAction(act).Build()
		r.NoError(p.Validate(ctx, elp, sm))
		nonces[owner.String()] = n + 1
		return p.Handle(protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: owner, Nonce: n, IntrinsicGas: gas, GasPrice: big.NewInt(0)}), elp, sm)
	}

	makeCertWithPK := func(gen, seq uint64, signerKey *signer.PrivateKey, seedByte byte) []byte {
		var raw [candguard.SubtreeCertSize]byte
		raw[0] = 1
		raw[1] = 2
		binary.BigEndian.PutUint32(raw[2:6], 0x30)
		copy(raw[6:26], id[:])
		binary.BigEndian.PutUint64(raw[26:34], gen)
		binary.BigEndian.PutUint64(raw[34:42], seq)
		binary.BigEndian.PutUint64(raw[42:50], 1)
		binary.BigEndian.PutUint64(raw[50:58], 2)
		binary.BigEndian.PutUint32(raw[58:62], 14)
		raw[62] = seedByte
		d := qconDomain(ctx)
		msg := append(append([]byte(nil), d[:]...), raw[:110]...)
		sig, err := signerKey.Sign([]byte("IoTeX-PQ-Subtree-Cert-v1"), msg)
		r.NoError(err)
		copy(raw[110:], sig)
		return raw[:]
	}

	// 1) Publish valid cert at gen=1, seq=1.
	certSeq1 := makeCertWithPK(1, 1, sub1, 0x01)
	rec, err := execOp(&candguard.GuardedCandidateOp{Op: candguard.OpPublishSubtreeCert, SubtreeCert: certSeq1})
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	// 2) math.MaxUint64 jump MUST be rejected without permanently bricking candidate.
	certMax := makeCertWithPK(1, math.MaxUint64, sub1, 0x02)
	rec, err = execOp(&candguard.GuardedCandidateOp{Op: candguard.OpPublishSubtreeCert, SubtreeCert: certMax})
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrGuardScope), rec.Status)

	// 3) 1 + MaxSubtreeSeqJump + 1 (=65538) MUST be rejected.
	certOver := makeCertWithPK(1, 1+candguard.MaxSubtreeSeqJump+1, sub1, 0x03)
	rec, err = execOp(&candguard.GuardedCandidateOp{Op: candguard.OpPublishSubtreeCert, SubtreeCert: certOver})
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrGuardScope), rec.Status)

	// 4) Candidate is NOT bricked: exact jump boundary 1 + MaxSubtreeSeqJump (=65537) succeeds!
	certEdge := makeCertWithPK(1, 1+candguard.MaxSubtreeSeqJump, sub1, 0x04)
	rec, err = execOp(&candguard.GuardedCandidateOp{Op: candguard.OpPublishSubtreeCert, SubtreeCert: certEdge})
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	gAfterEdge, err := ReadCandidateGuard(sm, id)
	r.NoError(err)
	r.Equal(1+candguard.MaxSubtreeSeqJump, gAfterEdge.HighestSubtreeSeq)

	// Simulate consensus cursor reaching 1 + MaxSubtreeSeqJump in gen=1.
	parsedEdge, err := candguard.ParseCertificate(certEdge)
	r.NoError(err)
	r.NoError(PutConsensusCursor(sm, id, &ConsensusCursorRecord{ConsensusCursor: candguard.ConsensusCursor{
		Generation:             1,
		HighestSubtreeSeq:      1 + candguard.MaxSubtreeSeqJump,
		CertID:                 parsedEdge.ID,
		LastFinalizedLeafIndex: 7,
		HasFinalizedLeaf:       true,
	}}))

	// 5) OpSetConsensusSubRoot bumps generation to 2 and resets HighestSubtreeSeq + sequence space!
	// Even with floor exceeding MaxSubtreeSeqJump it fails, while floor=1 succeeds despite prior seq=65537.
	rec, err = execOp(&candguard.GuardedCandidateOp{
		Op:                 candguard.OpSetConsensusSubRoot,
		SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
		ConsensusSubRootPK: sub2.PublicKey().Bytes(),
		MinSubtreeSeqFloor: candguard.MaxSubtreeSeqJump + 1,
	})
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrGuardScope), rec.Status)

	rec, err = execOp(&candguard.GuardedCandidateOp{
		Op:                 candguard.OpSetConsensusSubRoot,
		SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
		ConsensusSubRootPK: sub2.PublicKey().Bytes(),
		MinSubtreeSeqFloor: 1,
	})
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)
	gGen2, err := ReadCandidateGuard(sm, id)
	r.NoError(err)
	r.Equal(uint64(2), gGen2.Generation)
	r.Equal(uint64(0), gGen2.HighestSubtreeSeq)

	// 6) Reusing gen-1 XMSSPubKey in gen-2 MUST STILL be rejected via UsedXMSSKey tombstone!
	certReusePK := makeCertWithPK(2, 1, sub2, 0x01)
	rec, err = execOp(&candguard.GuardedCandidateOp{Op: candguard.OpPublishSubtreeCert, SubtreeCert: certReusePK})
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Failure), rec.Status)

	// 7) Fresh XMSSPubKey at seq=1 in gen=2 succeeds cleanly!
	certGen2Seq1 := makeCertWithPK(2, 1, sub2, 0x05)
	rec, err = execOp(&candguard.GuardedCandidateOp{Op: candguard.OpPublishSubtreeCert, SubtreeCert: certGen2Seq1})
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)
	gFinal, err := ReadCandidateGuard(sm, id)
	r.NoError(err)
	r.Equal(uint64(1), gFinal.HighestSubtreeSeq)
}

func TestThirdPartyEndorserConsentAndIndependentPQExit(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)

	cand1Owner := identityset.Address(1)
	cand2Owner := identityset.Address(2)
	endorser1 := identityset.Address(3)
	endorser2 := identityset.Address(4)
	withdrawDest := identityset.Address(25)

	sm, p, _, _ := initTestStateWithHeight(
		t, ctrl,
		[]*bucketConfig{
			// 0: third-party endorsed self-stake on cand1 WITHOUT BucketGuard.
			{cand1Owner, endorser1, "1200000000000000000000000", 0, true, true, nil, endorsementNotExpireHeight},
			// 1: third-party bucket voting for cand2 (will bind BucketGuard + PQ endorse).
			{cand2Owner, endorser2, "1200000000000000000000000", 0, true, false, nil, 0},
			// 2: cand2's own initial self-stake bucket.
			{cand2Owner, cand2Owner, "1200000000000000000000000", 0, true, true, nil, 0},
		},
		[]*candidateConfig{
			{cand1Owner, identityset.Address(7), cand1Owner, "cand1"},
			{cand2Owner, identityset.Address(8), cand2Owner, "cand2"},
		},
		10,
	)
	testdb.AllowRevert(sm.(*mock_chainmanager.MockStateManager))

	reg := protocol.NewRegistry()
	r.NoError(rolldpos.NewProtocol(36, 24, 3).Register(reg))

	nonces := map[string]uint64{}
	execAction := func(ctx context.Context, caller address.Address, act interface {
		action.Action
		IntrinsicGas() (uint64, error)
		FillAction(*iotextypes.ActionCore)
	}) (*action.Receipt, error) {
		gas, err := act.IntrinsicGas()
		r.NoError(err)
		n := nonces[caller.String()]
		actCtx := protocol.ActionCtx{Caller: caller, Nonce: n, IntrinsicGas: gas, GasPrice: big.NewInt(0)}
		runCtx := protocol.WithActionCtx(ctx, actCtx)
		elp := (&action.EnvelopeBuilder{}).SetNonce(n).SetGasLimit(gas).SetGasPrice(big.NewInt(0)).SetAction(act).Build()
		if err := p.Validate(runCtx, elp, sm); err != nil {
			return nil, err
		}
		if _, isSys := act.(*action.ScheduleCandidateDeactivation); !isSys {
			nonces[caller.String()] = n + 1
		}
		return p.Handle(runCtx, elp, sm)
	}

	ctxAt := func(h uint64, ts time.Time, caller address.Address) context.Context {
		c := qconStageContext(t, h, 1, 20, 30, caller, reg)
		return protocol.WithBlockCtx(c, protocol.BlockCtx{BlockHeight: h, BlockTimeStamp: ts})
	}

	// Bind CandidateGuard for cand1 (self-stake is third-party unguarded bucket 0) and cand2 (own bucket 2).
	root1 := testGuardKey(t, 71)
	root2 := testGuardKey(t, 72)
	id1, id2 := rawAddress(cand1Owner), rawAddress(cand2Owner)
	ctx10 := ctxAt(10, timeBlock, cand1Owner)
	csm10, err := NewCandidateStateManagerWithContext(ctx10, sm)
	r.NoError(err)
	poolSeed, _ := new(big.Int).SetString("3600000000000000000000000", 10)
	r.NoError(csm10.DebitBucketPool(poolSeed, true))
	r.NoError(csm10.Commit(ctx10))
	csm10, err = NewCandidateStateManagerWithContext(ctx10, sm)
	r.NoError(err)

	bind1 := &candguard.BindCandidateGuard{CandidateID: id1, RootAlgID: pqcrypto.AlgSLHDSA192s, RootPubKey: root1.PublicKey().Bytes()}
	bind1.AcceptSig, err = root1.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qconDomain(ctx10), id1, 1, id1, bind1.RootAlgID, bind1.RootPubKey, [64]byte{}))
	r.NoError(err)
	_, err = p.ApplyBindCandidateGuard(ctx10, csm10, bind1)
	r.NoError(err)

	// Part A: Unconsented third-party bucket 0 MUST NOT be trapped in ProtectedSelfStakeBuckets!
	g1, err := ReadCandidateGuard(sm, id1)
	r.NoError(err)
	r.Empty(g1.ProtectedSelfStakeBuckets)
	pb0, err := protectedCandidateBucket(sm, 0)
	r.NoError(err)
	r.Nil(pb0)

	// Compromised cand1 root CANNOT OpReleaseSelfStake on third-party bucket 0.
	csmCheck, err := NewCandidateStateManagerWithContext(ctx10, sm)
	r.NoError(err)
	relThirdParty := &candguard.GuardedCandidateOp{
		CandidateID: id1, Generation: g1.Generation, Nonce: g1.Nonce,
		AnchorHeight: 5, Deadline: 100, Op: candguard.OpReleaseSelfStake, SelfStakeBucketIndex: 0, DeactivateOp: 0,
	}
	relThirdParty.AnchorHash, _ = testBlockHash(5)
	relCall, err := candguard.EncodeCall(qconDomain(ctx10), id1, relThirdParty)
	r.NoError(err)
	relThirdParty.Sig, err = root1.Sign([]byte(candguard.CallContext), relCall)
	r.NoError(err)
	_, err = p.ApplyGuardedCandidateOp(ctx10, csmCheck, relThirdParty)
	r.ErrorIs(err, candguard.ErrGuardScope)

	// Unconsented third-party endorser1 exits cleanly via normal ECDSA IntentToRevoke -> Revoke flow!
	rec, err := execAction(ctxAt(10, timeBlock, endorser1), endorser1, mustNewEndorse(t, 0, action.CandidateEndorsementOpIntentToRevoke))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	revokeH := 10 + p.config.EndorsementWithdrawWaitingBlocks
	rec, err = execAction(ctxAt(revokeH, timeBlock, endorser1), endorser1, mustNewEndorse(t, 0, action.CandidateEndorsementOpRevoke))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	// Schedule deactivation for cand1, advance past DeactivatedAt, confirm ECDSA Revoke -> cand1 self-stake cleared!
	recSched1, err := execAction(ctxAt(revokeH, timeBlock, endorser1), endorser1, action.NewScheduleCandidateDeactivation(cand1Owner))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), recSched1.Status)
	cand1AfterSched, err := NewCandidateStateManagerWithContext(ctxAt(revokeH, timeBlock, endorser1), sm)
	r.NoError(err)
	c1 := cand1AfterSched.GetByIdentifier(cand1Owner)
	r.Greater(c1.DeactivatedAt, uint64(0))

	rec, err = execAction(ctxAt(c1.DeactivatedAt, timeBlock, endorser1), endorser1, mustNewEndorse(t, 0, action.CandidateEndorsementOpRevoke))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	csmAfterRevoke1, err := NewCandidateStateManagerWithContext(ctxAt(c1.DeactivatedAt, timeBlock, endorser1), sm)
	r.NoError(err)
	r.Equal(uint64(candidateNoSelfStakeBucketIndex), csmAfterRevoke1.GetByIdentifier(cand1Owner).SelfStakeBucketIdx)
	r.Equal(uint64(0), csmAfterRevoke1.GetByIdentifier(cand1Owner).SelfStake.Uint64())

	// Part B: Consenting PQ-guarded endorser (endorser2, bucket 1 -> cand2).
	bind2 := &candguard.BindCandidateGuard{CandidateID: id2, RootAlgID: pqcrypto.AlgSLHDSA192s, RootPubKey: root2.PublicKey().Bytes()}
	bind2.AcceptSig, err = root2.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qconDomain(ctx10), id2, 1, id2, bind2.RootAlgID, bind2.RootPubKey, [64]byte{}))
	r.NoError(err)
	csmBind2, err := NewCandidateStateManagerWithContext(ctxAt(10, timeBlock, cand2Owner), sm)
	r.NoError(err)
	_, err = p.ApplyBindCandidateGuard(ctxAt(10, timeBlock, cand2Owner), csmBind2, bind2)
	r.NoError(err)

	bktKey := testGuardKey(t, 73)
	bktBindAccept, err := bktKey.Sign([]byte(bucketguard.AcceptContext), bucketguard.EncodeAccept(guardDomain(ctx10), 1, 1, endorser2, bktKey.PublicKey().Alg(), bktKey.PublicKey().Bytes(), [bucketguard.CallHashLen]byte{}))
	r.NoError(err)
	rec, err = execAction(ctxAt(11, timeBlock, endorser2), endorser2, action.NewBindBucketGuard(&bucketguard.BindBucketGuard{
		BucketIndex: 1, AlgID: bktKey.PublicKey().Alg(), PublicKey: bktKey.PublicKey().Bytes(), AcceptSig: bktBindAccept,
	}))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	// Pre-QConStageA MUST reject OpEndorse.
	preStageACtx := guardTestCtx(t, true, timeBlock, endorser2)
	gPre := genesis.MustExtractGenesisContext(preStageACtx)
	gPre.QConStageABlockHeight = 1_000_000
	preStageACtx = protocol.WithFeatureCtx(genesis.WithGenesisContext(preStageACtx, gPre))
	bgNow, err := ReadBucketGuard(sm, 1)
	r.NoError(err)
	preEndorseOp := signGuardOp(preStageACtx, t, bktKey, endorser2, bgNow, &bucketguard.GuardedBucketOp{BucketIndex: 1, Op: bucketguard.OpEndorse})
	_, err = execAction(preStageACtx, endorser2, action.NewGuardedBucketOp(preEndorseOp))
	r.ErrorContains(err, "disabled before QConStageA")

	// Post-QConStageA OpEndorse succeeds!
	bgNow, err = ReadBucketGuard(sm, 1)
	r.NoError(err)
	endorseOp := signGuardOp(ctxAt(12, timeBlock, endorser2), t, bktKey, endorser2, bgNow, &bucketguard.GuardedBucketOp{BucketIndex: 1, Op: bucketguard.OpEndorse})
	rec, err = execAction(ctxAt(12, timeBlock, endorser2), endorser2, action.NewGuardedBucketOp(endorseOp))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	// cand2 activates consenting PQ-guarded third-party bucket 1 via OpActivateSelfStake -> bucket 1 IS protected!
	g2Now, err := ReadCandidateGuard(sm, id2)
	r.NoError(err)
	actSSOp := &candguard.GuardedCandidateOp{
		CandidateID: id2, Generation: g2Now.Generation, Nonce: g2Now.Nonce,
		AnchorHeight: 5, Deadline: 100, Op: candguard.OpActivateSelfStake, SelfStakeBucketIndex: 1,
	}
	actSSOp.AnchorHash, _ = testBlockHash(5)
	actCall, err := candguard.EncodeCall(qconDomain(ctxAt(13, timeBlock, cand2Owner)), id2, actSSOp)
	r.NoError(err)
	actSSOp.Sig, err = root2.Sign([]byte(candguard.CallContext), actCall)
	r.NoError(err)
	rec, err = execAction(ctxAt(13, timeBlock, cand2Owner), cand2Owner, action.NewGuardedCandidateOp(actSSOp))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	pb1, err := protectedCandidateBucket(sm, 1)
	r.NoError(err)
	r.NotNil(pb1)
	r.Equal(id2, pb1.CandidateID)

	// Compromised ECDSA key CANNOT revoke protected bucket 1.
	recECDSABlocked, err := execAction(ctxAt(14, timeBlock, endorser2), endorser2, mustNewEndorse(t, 1, action.CandidateEndorsementOpIntentToRevoke))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Failure), recECDSABlocked.Status)

	// Consenting third-party PQ key executes OpIntentToRevoke -> waits waiting period -> OpRevoke!
	bgNow, err = ReadBucketGuard(sm, 1)
	r.NoError(err)
	intentOp := signGuardOp(ctxAt(15, timeBlock, endorser2), t, bktKey, endorser2, bgNow, &bucketguard.GuardedBucketOp{BucketIndex: 1, Op: bucketguard.OpIntentToRevoke})
	rec, err = execAction(ctxAt(15, timeBlock, endorser2), endorser2, action.NewGuardedBucketOp(intentOp))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	// 1 block early OpRevoke MUST fail with waiting delay check!
	earlyH := 15 + p.config.EndorsementWithdrawWaitingBlocks - 1
	bgNow, err = ReadBucketGuard(sm, 1)
	r.NoError(err)
	earlyRevokeOp := signGuardOp(ctxAt(earlyH, timeBlock, endorser2), t, bktKey, endorser2, bgNow, &bucketguard.GuardedBucketOp{BucketIndex: 1, Op: bucketguard.OpRevoke})
	earlyRevokeOp.Deadline = earlyH + 100
	sigEarly, err := bktKey.Sign([]byte(bucketguard.CallContext), bucketguard.EncodeCall(guardDomain(ctxAt(earlyH, timeBlock, endorser2)), endorser2, earlyRevokeOp))
	r.NoError(err)
	earlyRevokeOp.Sig = sigEarly
	rec, err = execAction(ctxAt(earlyH, timeBlock, endorser2), endorser2, action.NewGuardedBucketOp(earlyRevokeOp))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrInvalidBucketType), rec.Status)

	// After waiting period, OpRevoke step 1 requests deactivation on cand2.
	readyRevokeH := 15 + p.config.EndorsementWithdrawWaitingBlocks
	bgNow, err = ReadBucketGuard(sm, 1)
	r.NoError(err)
	revReqOp := &bucketguard.GuardedBucketOp{BucketIndex: 1, AnchorHeight: 5, Deadline: readyRevokeH + 100, Op: bucketguard.OpRevoke}
	ah5, _ := testBlockHash(5)
	revReqOp.AnchorHash = ah5[:]
	revReqOp.Generation, revReqOp.Nonce = bgNow.Generation, bgNow.Nonce
	revReqOp.Sig, err = bktKey.Sign([]byte(bucketguard.CallContext), bucketguard.EncodeCall(guardDomain(ctxAt(readyRevokeH, timeBlock, endorser2)), endorser2, revReqOp))
	r.NoError(err)
	rec, err = execAction(ctxAt(readyRevokeH, timeBlock, endorser2), endorser2, action.NewGuardedBucketOp(revReqOp))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	recSched2, err := execAction(ctxAt(readyRevokeH, timeBlock, endorser2), endorser2, action.NewScheduleCandidateDeactivation(cand2Owner))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), recSched2.Status)
	csmWait2, err := NewCandidateStateManagerWithContext(ctxAt(readyRevokeH, timeBlock, endorser2), sm)
	r.NoError(err)
	c2 := csmWait2.GetByIdentifier(cand2Owner)
	r.Greater(c2.DeactivatedAt, readyRevokeH)

	// Complete OpRevoke at c2.DeactivatedAt: clears cand2 self-stake, removes bucket 1 protection, deletes endorsement.
	exitH := c2.DeactivatedAt
	bgNow, err = ReadBucketGuard(sm, 1)
	r.NoError(err)
	revDoneOp := &bucketguard.GuardedBucketOp{BucketIndex: 1, AnchorHeight: 5, Deadline: exitH + 100, Op: bucketguard.OpRevoke}
	revDoneOp.AnchorHash = ah5[:]
	revDoneOp.Generation, revDoneOp.Nonce = bgNow.Generation, bgNow.Nonce
	revDoneOp.Sig, err = bktKey.Sign([]byte(bucketguard.CallContext), bucketguard.EncodeCall(guardDomain(ctxAt(exitH, timeBlock, endorser2)), endorser2, revDoneOp))
	r.NoError(err)
	rec, err = execAction(ctxAt(exitH, timeBlock, endorser2), endorser2, action.NewGuardedBucketOp(revDoneOp))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	pb1After, err := protectedCandidateBucket(sm, 1)
	r.NoError(err)
	r.Nil(pb1After)
	csmAfterRevoke2, err := NewCandidateStateManagerWithContext(ctxAt(exitH, timeBlock, endorser2), sm)
	r.NoError(err)
	r.Equal(uint64(candidateNoSelfStakeBucketIndex), csmAfterRevoke2.GetByIdentifier(cand2Owner).SelfStakeBucketIdx)

	// Now endorser2 exits principal independently via PQ Restake(autoStake=false) -> Unstake -> Withdraw!
	signBucketAt := func(h uint64, op *bucketguard.GuardedBucketOp) *bucketguard.GuardedBucketOp {
		bg, gerr := ReadBucketGuard(sm, 1)
		r.NoError(gerr)
		op.BucketIndex = 1
		op.Generation, op.Nonce = bg.Generation, bg.Nonce
		op.AnchorHeight = 5
		ah, _ := testBlockHash(5)
		op.AnchorHash = ah[:]
		op.Deadline = h + 100
		op.Sig, err = bktKey.Sign([]byte(bucketguard.CallContext), bucketguard.EncodeCall(guardDomain(ctxAt(h, timeBlock, endorser2)), endorser2, op))
		r.NoError(err)
		return op
	}
	rec, err = execAction(ctxAt(exitH, timeBlock, endorser2), endorser2, action.NewGuardedBucketOp(signBucketAt(exitH, &bucketguard.GuardedBucketOp{Op: bucketguard.OpRestake, Duration: 0, AutoStake: false})))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	unstakeTime := timeBlock.Add(5 * time.Second)
	rec, err = execAction(ctxAt(exitH+1, unstakeTime, endorser2), endorser2, action.NewGuardedBucketOp(signBucketAt(exitH+1, &bucketguard.GuardedBucketOp{Op: bucketguard.OpUnstake})))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	withdrawTime := unstakeTime.Add(p.config.WithdrawWaitingPeriod + time.Second)
	rec, err = execAction(ctxAt(exitH+2, withdrawTime, endorser2), endorser2, action.NewGuardedBucketOp(signBucketAt(exitH+2, &bucketguard.GuardedBucketOp{Op: bucketguard.OpWithdraw, Recipient: withdrawDest.Bytes()})))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	destAcct, err := accountutil.LoadAccount(sm, withdrawDest)
	r.NoError(err)
	r.Equal("1200000000000000000000000", destAcct.Balance.String())
}

func TestEmergencyElectionFreezeTriggerAndWeightProtection(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)

	// 24 committee delegates (identityset 0..23):
	//   - [0..11]: CandidateGuard bound (hybrid PQ + ECDSA Stage B committee)
	//   - [12..23]: unguarded (ECDSA operator key fallback before QConPure)
	// Extra voters:
	//   - alice (identityset.Address(24)): pre-trigger PQ-guarded voter bucket voting for delegate 1
	//   - bob   (identityset.Address(25)): pre-trigger UNGUARDED ECDSA voter bucket voting for delegate 1
	//   - lateV (identityset.Address(26)): pre-trigger UNGUARDED voter bucket that binds BucketGuard POST-trigger
	//   - attacker (identityset.Address(28)): registers post-freeze malicious candidate + stakes huge IOTX
	const numDelegates = 24
	var bucketCfgs []*bucketConfig
	var candCfgs []*candidateConfig
	var delegates state.CandidateList
	for i := 0; i < numDelegates; i++ {
		owner := identityset.Address(i)
		op := identityset.Address(i)
		bucketCfgs = append(bucketCfgs, &bucketConfig{
			Candidate:       owner,
			Owner:           owner,
			StakedAmountStr: "1200000000000000000000000",
			StakedDuration:  100,
			AutoStake:       true,
			SelfStake:       true,
		})
		candCfgs = append(candCfgs, &candidateConfig{
			Owner:    owner,
			Operator: op,
			Reward:   owner,
			Name:     fmt.Sprintf("del%02d", i),
		})
		delegates = append(delegates, &state.Candidate{
			Address:       op.String(),
			Identity:      owner.String(),
			RewardAddress: owner.String(),
		})
	}
	alice := identityset.Address(24)
	bob := identityset.Address(25)
	lateV := identityset.Address(26)
	attacker := identityset.Address(28)
	del1 := identityset.Address(1)
	del2 := identityset.Address(2)

	// Pre-freeze voter buckets (indices 24, 25, 26).
	bucketCfgs = append(bucketCfgs,
		&bucketConfig{Candidate: del1, Owner: alice, StakedAmountStr: "500000000000000000000000", StakedDuration: 0, AutoStake: true},
		&bucketConfig{Candidate: del1, Owner: bob, StakedAmountStr: "700000000000000000000000", StakedDuration: 0, AutoStake: true},
		&bucketConfig{Candidate: del1, Owner: lateV, StakedAmountStr: "800000000000000000000000", StakedDuration: 0, AutoStake: true},
	)

	sm, p, _, _ := initTestStateWithHeight(t, ctrl, bucketCfgs, candCfgs, 10)
	testdb.AllowRevert(sm.(*mock_chainmanager.MockStateManager))

	// Fund attacker and bob so post-freeze ECDSA CandidateRegister / CreateStake / DepositToStake succeed in live state.
	fundAccount := func(addr address.Address, iotxAmt string) {
		acct, err := accountutil.LoadOrCreateAccount(sm, addr)
		r.NoError(err)
		amt, ok := new(big.Int).SetString(iotxAmt, 10)
		r.True(ok)
		r.NoError(acct.AddBalance(amt))
		r.NoError(accountutil.StoreAccount(sm, addr, acct))
	}
	fundAccount(attacker, "200000000000000000000000000")
	fundAccount(bob, "50000000000000000000000000")

	reg := protocol.NewRegistry()
	r.NoError(rolldpos.NewProtocol(36, 24, 3).Register(reg))
	pollProto := &testPollProtocol{delegates: delegates}
	r.NoError(pollProto.Register(reg))

	ctxAt := func(h uint64, caller address.Address, pure uint64) context.Context {
		return protocol.WithFeatureWithHeightCtx(qconStageContext(t, h, 10, 15, pure, caller, reg))
	}

	nonces := map[string]uint64{}
	execAction := func(ctx context.Context, caller address.Address, act interface {
		action.Action
		IntrinsicGas() (uint64, error)
		FillAction(*iotextypes.ActionCore)
	}) (*action.Receipt, error) {
		gas, err := act.IntrinsicGas()
		r.NoError(err)
		n := nonces[caller.String()]
		runCtx := protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: caller, Nonce: n, IntrinsicGas: gas, GasPrice: big.NewInt(0)})
		elp := (&action.EnvelopeBuilder{}).SetNonce(n).SetGasLimit(gas).SetGasPrice(big.NewInt(0)).SetAction(act).Build()
		if err := p.Validate(runCtx, elp, sm); err != nil {
			return nil, err
		}
		if _, isSys := act.(*action.ScheduleCandidateDeactivation); !isSys {
			nonces[caller.String()] = n + 1
		}
		return p.Handle(runCtx, elp, sm)
	}

	// Guard delegates 0..11 with Root + ConsensusSubRootPK at height 10.
	roots := make(map[int]*signer.PrivateKey)
	subs := make(map[int]*signer.PrivateKey)
	for i := 0; i < 12; i++ {
		owner := identityset.Address(i)
		id := rawAddress(owner)
		root := testGuardKey(t, byte(10+i))
		sub := testGuardKey(t, byte(50+i))
		roots[i] = root
		subs[i] = sub
		c := ctxAt(10, owner, 1000)
		bind := &candguard.BindCandidateGuard{
			CandidateID:        id,
			RootAlgID:          pqcrypto.AlgSLHDSA192s,
			RootPubKey:         root.PublicKey().Bytes(),
			SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
			ConsensusSubRootPK: sub.PublicKey().Bytes(),
		}
		var err error
		bind.AcceptSig, err = root.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qconDomain(c), id, 1, id, bind.RootAlgID, bind.RootPubKey, [64]byte{}))
		r.NoError(err)
		bind.SubRootAcceptSig, err = sub.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(qconDomain(c), id, 1, bind.SubRootAlgID, bind.ConsensusSubRootPK, [64]byte{}))
		r.NoError(err)
		csm, err := NewCandidateStateManagerWithContext(c, sm)
		r.NoError(err)
		_, err = p.ApplyBindCandidateGuard(c, csm, bind)
		r.NoError(err)
	}

	// Bind Alice's PQ BucketGuard on bucket 24 BEFORE TriggerHeight (BoundHeight = 12 < 20).
	aliceKey := testGuardKey(t, 90)
	aliceBindAccept, err := aliceKey.Sign([]byte(bucketguard.AcceptContext), bucketguard.EncodeAccept(guardDomain(ctxAt(12, alice, 1000)), 24, 1, alice, aliceKey.PublicKey().Alg(), aliceKey.PublicKey().Bytes(), [bucketguard.CallHashLen]byte{}))
	r.NoError(err)
	rec, err := execAction(ctxAt(12, alice, 1000), alice, action.NewBindBucketGuard(&bucketguard.BindBucketGuard{
		BucketIndex: 24, AlgID: aliceKey.PublicKey().Alg(), PublicKey: aliceKey.PublicKey().Bytes(), AcceptSig: aliceBindAccept,
	}))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	// Freeze at height 20 (epoch 1) committee setup.
	triggerHeight := uint64(20)
	triggerCtx := ctxAt(triggerHeight, alice, 1000)
	csmTrigger, err := NewCandidateStateManagerWithContext(triggerCtx, sm)
	r.NoError(err)
	r.NoError(p.ensureEpochCommitteeFrozenForHandle(triggerCtx, csmTrigger))

	commRec, err := ReadEpochCommittee(sm, 1)
	r.NoError(err)
	r.Len(commRec.Members, numDelegates)
	memberIDs := make([][20]byte, len(commRec.Members))
	for i := range commRec.Members {
		memberIDs[i] = commRec.Members[i].CandidateID
	}
	bcCtx := protocol.MustGetBlockchainCtx(triggerCtx)
	setHash := candguard.EpochCommitteeSetHash(bcCtx.ChainID, 1, memberIDs)

	buildFreezeSigners := func(idxs []int, epoch uint64, sh [32]byte, nonce uint64, overrideRole map[int]byte, wrongECDSA bool) []candguard.EmergencyFreezeSigner {
		transcript := candguard.EncodeEmergencyElectionFreezeTranscript(bcCtx.ChainID, 1, sh, epoch, nonce)
		digest := hash.Hash256b(transcript)
		out := make([]candguard.EmergencyFreezeSigner, 0, len(idxs))
		for _, i := range idxs {
			cid := rawAddress(identityset.Address(i))
			var role byte
			var sig []byte
			if rOverride, ok := overrideRole[i]; ok {
				role = rOverride
			} else if i < 10 {
				role = candguard.EmergencyFreezeRoleSubRoot
			} else if i < 12 {
				role = candguard.EmergencyFreezeRoleRoot
			} else {
				role = candguard.EmergencyFreezeRoleECDSA
			}
			switch role {
			case candguard.EmergencyFreezeRoleRoot:
				sig, err = roots[i].Sign([]byte(candguard.EmergencyElectionFreezeContext), transcript)
				r.NoError(err)
			case candguard.EmergencyFreezeRoleSubRoot:
				sig, err = subs[i].Sign([]byte(candguard.EmergencyElectionFreezeContext), transcript)
				r.NoError(err)
			case candguard.EmergencyFreezeRoleECDSA:
				keyIdx := i
				if wrongECDSA {
					keyIdx = (i + 1) % 24
				}
				sk := identityset.PrivateKey(keyIdx).EcdsaPrivateKey().(*ecdsa.PrivateKey)
				sig, err = crypto.Sign(digest[:], sk)
				r.NoError(err)
			}
			out = append(out, candguard.EmergencyFreezeSigner{CandidateID: cid, Role: role, Signature: sig})
		}
		sort.Slice(out, func(i, j int) bool {
			return bytes.Compare(out[i].CandidateID[:], out[j].CandidateID[:]) < 0
		})
		return out
	}

	// Negative 1: <17 signers rejected at Validate/SanityCheck.
	underQuorum := &candguard.EmergencyElectionFreezePayload{
		CommitteeEpoch: 1, SetHash: setHash, TriggerEpoch: 1, Nonce: 1,
		Signers: buildFreezeSigners([]int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}, 1, setHash, 1, nil, false),
	}
	_, err = underQuorum.MarshalBinary()
	r.ErrorIs(err, candguard.ErrGuardScope)

	// Negative 2: wrong SetHash / wrong TriggerEpoch rejected.
	badSetPayload := &candguard.EmergencyElectionFreezePayload{
		CommitteeEpoch: 1, SetHash: [32]byte{0xde, 0xad}, TriggerEpoch: 1, Nonce: 1,
		Signers: buildFreezeSigners([]int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, 1, [32]byte{0xde, 0xad}, 1, nil, false),
	}
	_, err = p.ApplyEmergencyElectionFreeze(triggerCtx, csmTrigger, badSetPayload)
	r.ErrorIs(err, candguard.ErrGuardMismatch)

	badEpochPayload := &candguard.EmergencyElectionFreezePayload{
		CommitteeEpoch: 1, SetHash: setHash, TriggerEpoch: 2, Nonce: 1,
		Signers: buildFreezeSigners([]int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, 2, setHash, 1, nil, false),
	}
	_, err = p.ApplyEmergencyElectionFreeze(triggerCtx, csmTrigger, badEpochPayload)
	r.ErrorIs(err, candguard.ErrGuardMismatch)

	// Negative 3: Guarded delegate 0 attempting compromised ECDSA Role=0 MUST be rejected.
	ecdsaOnGuarded := &candguard.EmergencyElectionFreezePayload{
		CommitteeEpoch: 1, SetHash: setHash, TriggerEpoch: 1, Nonce: 1,
		Signers: buildFreezeSigners([]int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, 1, setHash, 1, map[int]byte{0: candguard.EmergencyFreezeRoleECDSA}, false),
	}
	_, err = p.ApplyEmergencyElectionFreeze(triggerCtx, csmTrigger, ecdsaOnGuarded)
	r.ErrorIs(err, candguard.ErrGuardScope)

	// Negative 4: Unguarded delegate 12 signed by wrong ECDSA operator key MUST be rejected.
	wrongECDSA := &candguard.EmergencyElectionFreezePayload{
		CommitteeEpoch: 1, SetHash: setHash, TriggerEpoch: 1, Nonce: 1,
		Signers: buildFreezeSigners([]int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, 1, setHash, 1, nil, true),
	}
	_, err = p.ApplyEmergencyElectionFreeze(triggerCtx, csmTrigger, wrongECDSA)
	r.ErrorIs(err, candguard.ErrGuardSignature)

	// Negative 5: In QConPure, ECDSA Role=0 fallback for unguarded member 12 is rejected.
	purePayload := &candguard.EmergencyElectionFreezePayload{
		CommitteeEpoch: 1, SetHash: setHash, TriggerEpoch: 1, Nonce: 1,
		Signers: buildFreezeSigners([]int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, 1, setHash, 1, nil, false),
	}
	pureCtx := ctxAt(triggerHeight, alice, 10)
	csmPure, err := NewCandidateStateManagerWithContext(pureCtx, sm)
	r.NoError(err)
	_, err = p.ApplyEmergencyElectionFreeze(pureCtx, csmPure, purePayload)
	r.ErrorIs(err, candguard.ErrGuardScope)

	// Positive: 17/24 mixed SLH-DSA SubRoot (0..9) + Root (10..11) + unguarded ECDSA (12..16) activates freeze via GuardedCandidateOp!
	validRaw, err := purePayload.MarshalBinary()
	r.NoError(err)
	freezeAct := action.NewGuardedCandidateOp(&candguard.GuardedCandidateOp{
		Op:            candguard.OpEmergencyElectionFreeze,
		FreezePayload: validRaw,
	})
	rec, err = execAction(triggerCtx, alice, freezeAct)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	// Re-triggering MUST fail with ErrGuardMismatch receipt.
	recDup, err := execAction(ctxAt(triggerHeight+1, alice, 1000), alice, freezeAct)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrGuardMismatch), recDup.Status)

	// ReadState returns EmergencyElectionFreezeState.
	rawState, _, err := p.ReadState(ctxAt(triggerHeight, alice, 1000), sm, []byte(ReadMethodEmergencyElectionFreeze))
	r.NoError(err)
	var decodedFreeze EmergencyElectionFreezeState
	r.NoError(decodedFreeze.Deserialize(rawState))
	r.True(decodedFreeze.Active)
	r.Equal(triggerHeight, decodedFreeze.TriggerHeight)
	r.Equal(uint64(27), decodedFreeze.SnapshotBucketCount)

	// Record baseline frozen votes for del1 and del2.
	votesFor := func(h uint64, id address.Address) *big.Int {
		list, err := p.ActiveCandidates(ctxAt(h, alice, 1000), sm, h)
		r.NoError(err)
		for _, c := range list {
			if c.Identity == id.String() || c.Address == id.String() {
				return new(big.Int).Set(c.Votes)
			}
		}
		return big.NewInt(0)
	}
	del1Before := votesFor(triggerHeight+1, del1)
	del2Before := votesFor(triggerHeight+1, del2)

	// Post-freeze Attack 1: Compromised ECDSA key registers new candidate "mallory" + stakes 50M IOTX.
	hPost := triggerHeight + 1
	regMallory, err := action.NewCandidateRegister("mallory", attacker.String(), attacker.String(), attacker.String(), "50000000000000000000000000", 100, true, nil)
	r.NoError(err)
	rec, err = execAction(ctxAt(hPost, attacker, 1000), attacker, regMallory)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	// Mallory received live votes, but in ActiveCandidates her frozen votes MUST remain 0!
	csmPost, err := NewCandidateStateManagerWithContext(ctxAt(hPost, attacker, 1000), sm)
	r.NoError(err)
	r.Greater(csmPost.GetByIdentifier(attacker).Votes.Sign(), 0)
	r.Equal(0, votesFor(hPost, attacker).Sign())

	// Post-freeze Attack 2: Compromised ECDSA voter Bob moves bucket 25 -> "mallory".
	// Mallory MUST still get 0 frozen votes AND del1 keeps Bob's frozen weight!
	rec, err = execAction(ctxAt(hPost, bob, 1000), bob, action.NewChangeCandidate("mallory", 25, nil))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)
	r.Equal(0, votesFor(hPost, attacker).Sign())
	r.Equal(del1Before, votesFor(hPost, del1))

	// Post-freeze Attack 3: Bob binds BucketGuard POST-trigger (BoundHeight = 21 >= 20) on lateV bucket 26 and runs OpChangeCandidate -> "mallory".
	lateKey := testGuardKey(t, 91)
	lateBindAccept, err := lateKey.Sign([]byte(bucketguard.AcceptContext), bucketguard.EncodeAccept(guardDomain(ctxAt(hPost, lateV, 1000)), 26, 1, lateV, lateKey.PublicKey().Alg(), lateKey.PublicKey().Bytes(), [bucketguard.CallHashLen]byte{}))
	r.NoError(err)
	rec, err = execAction(ctxAt(hPost, lateV, 1000), lateV, action.NewBindBucketGuard(&bucketguard.BindBucketGuard{
		BucketIndex: 26, AlgID: lateKey.PublicKey().Alg(), PublicKey: lateKey.PublicKey().Bytes(), AcceptSig: lateBindAccept,
	}))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)
	bgLate, err := ReadBucketGuard(sm, 26)
	r.NoError(err)
	lateChange := signGuardOp(ctxAt(hPost, lateV, 1000), t, lateKey, lateV, bgLate, &bucketguard.GuardedBucketOp{
		BucketIndex: 26, Op: bucketguard.OpChangeCandidate, CandidateName: "mallory", ExpectedCandidateID: attacker.Bytes(),
	})
	rec, err = execAction(ctxAt(hPost, lateV, 1000), lateV, action.NewGuardedBucketOp(lateChange))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)
	r.Equal(0, votesFor(hPost, attacker).Sign())
	r.Equal(del1Before, votesFor(hPost, del1))

	// Post-freeze Attack 4: ECDSA DepositToStake inflates Alice's pre-trigger guarded bucket 24 by 10M IOTX.
	depAct, err := action.NewDepositToStake(24, "10000000000000000000000000", nil)
	r.NoError(err)
	rec, err = execAction(ctxAt(hPost, bob, 1000), bob, depAct)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)
	r.Equal(del1Before, votesFor(hPost, del1))

	// Legitimate Pre-Trigger PQ Voter Alice (BoundHeight=12 < 20) switches vote from del1 -> del2 via PQ OpChangeCandidate!
	// Wait: her pre-freeze stake MUST move (500k IOTX = 500k votes at 0 duration), EXCLUDING the 10M post-freeze ECDSA deposit!
	bgAlice, err := ReadBucketGuard(sm, 24)
	r.NoError(err)
	aliceMove := signGuardOp(ctxAt(hPost, alice, 1000), t, aliceKey, alice, bgAlice, &bucketguard.GuardedBucketOp{
		BucketIndex: 24, Op: bucketguard.OpChangeCandidate, CandidateName: "del02", ExpectedCandidateID: del2.Bytes(),
	})
	rec, err = execAction(ctxAt(hPost, alice, 1000), alice, action.NewGuardedBucketOp(aliceMove))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	preFreezeAliceVotes, ok := new(big.Int).SetString("500000000000000000000000", 10)
	r.True(ok)
	r.Equal(new(big.Int).Sub(del1Before, preFreezeAliceVotes), votesFor(hPost, del1))
	r.Equal(new(big.Int).Add(del2Before, preFreezeAliceVotes), votesFor(hPost, del2))

	// Clearing BucketGuard via OpTransfer(ClearGuard=true) strips PreFreezeBucket status so
	// rebinding later with ECDSA cannot regain pre-freeze weight mobility!
	clearDest := identityset.Address(29)
	bgAliceNow, err := ReadBucketGuard(sm, 24)
	r.NoError(err)
	clearOp := signGuardOp(ctxAt(hPost+1, alice, 1000), t, aliceKey, alice, bgAliceNow, &bucketguard.GuardedBucketOp{
		BucketIndex: 24, Op: bucketguard.OpTransfer, NewOwner: clearDest.Bytes(), ClearGuard: true,
	})
	rec, err = execAction(ctxAt(hPost+1, alice, 1000), alice, action.NewGuardedBucketOp(clearOp))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)
	freezeAfterClear, err := ReadEmergencyElectionFreeze(sm)
	r.NoError(err)
	r.False(freezeAfterClear.IsPreFreezeBucket(24))
}

func TestEmergencyFreezeEndorsementRevokeNoBonusInflation(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)

	const numDelegates = 24
	var bucketCfgs []*bucketConfig
	var candCfgs []*candidateConfig
	var delegates state.CandidateList
	for i := 0; i < numDelegates; i++ {
		owner := identityset.Address(i)
		bucketCfgs = append(bucketCfgs, &bucketConfig{
			Candidate:       owner,
			Owner:           owner,
			StakedAmountStr: "1200000000000000000000000",
			StakedDuration:  100,
			AutoStake:       true,
			SelfStake:       true,
		})
		candCfgs = append(candCfgs, &candidateConfig{
			Owner:    owner,
			Operator: owner,
			Reward:   owner,
			Name:     fmt.Sprintf("del%02d", i),
		})
		delegates = append(delegates, &state.Candidate{
			Address:       owner.String(),
			Identity:      owner.String(),
			RewardAddress: owner.String(),
		})
	}
	endorser := identityset.Address(25)
	targetOwner := identityset.Address(2) // del02
	// Bucket 24: third-party endorsed bucket owned by endorser, supporting del02 (NO BucketGuard yet).
	bucketCfgs = append(bucketCfgs, &bucketConfig{
		Candidate:       targetOwner,
		Owner:           endorser,
		StakedAmountStr: "2000000000000000000000000",
		StakedDuration:  91,
		AutoStake:       true,
	})

	sm, p, _, _ := initTestStateWithHeight(t, ctrl, bucketCfgs, candCfgs, 10)
	testdb.AllowRevert(sm.(*mock_chainmanager.MockStateManager))

	reg := protocol.NewRegistry()
	r.NoError(rolldpos.NewProtocol(36, 24, 3).Register(reg))
	pollProto := &testPollProtocol{delegates: delegates}
	r.NoError(pollProto.Register(reg))

	ctxAt := func(h uint64, caller address.Address) context.Context {
		return protocol.WithFeatureWithHeightCtx(qconStageContext(t, h, 10, 15, 1000, caller, reg))
	}
	nonces := map[string]uint64{}
	execAction := func(ctx context.Context, caller address.Address, act interface {
		action.Action
		IntrinsicGas() (uint64, error)
		FillAction(*iotextypes.ActionCore)
	}) (*action.Receipt, error) {
		gas, err := act.IntrinsicGas()
		r.NoError(err)
		n := nonces[caller.String()]
		runCtx := protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: caller, Nonce: n, IntrinsicGas: gas, GasPrice: big.NewInt(0)})
		elp := (&action.EnvelopeBuilder{}).SetNonce(n).SetGasLimit(gas).SetGasPrice(big.NewInt(0)).SetAction(act).Build()
		if err := p.Validate(runCtx, elp, sm); err != nil {
			return nil, err
		}
		if _, isSys := act.(*action.ScheduleCandidateDeactivation); !isSys {
			nonces[caller.String()] = n + 1
		}
		return p.Handle(runCtx, elp, sm)
	}

	// Guard delegates 0..16 with PQ keys at height 10.
	roots := make(map[int]*signer.PrivateKey)
	subs := make(map[int]*signer.PrivateKey)
	for i := 0; i < 17; i++ {
		owner := identityset.Address(i)
		id := rawAddress(owner)
		root := testGuardKey(t, byte(10+i))
		sub := testGuardKey(t, byte(50+i))
		roots[i], subs[i] = root, sub
		c := ctxAt(10, owner)
		bind := &candguard.BindCandidateGuard{
			CandidateID: id, RootAlgID: pqcrypto.AlgSLHDSA192s, RootPubKey: root.PublicKey().Bytes(),
			SubRootAlgID: pqcrypto.AlgSLHDSA192s, ConsensusSubRootPK: sub.PublicKey().Bytes(),
		}
		var err error
		bind.AcceptSig, err = root.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qconDomain(c), id, 1, id, bind.RootAlgID, bind.RootPubKey, [64]byte{}))
		r.NoError(err)
		bind.SubRootAcceptSig, err = sub.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(qconDomain(c), id, 1, bind.SubRootAlgID, bind.ConsensusSubRootPK, [64]byte{}))
		r.NoError(err)
		csm, err := NewCandidateStateManagerWithContext(c, sm)
		r.NoError(err)
		_, err = p.ApplyBindCandidateGuard(c, csm, bind)
		r.NoError(err)
	}

	// Endorser binds BucketGuard on bucket 24 at height 11, endorses del02 via OpEndorse, and del02 activates bucket 24 as self-stake!
	bktKey := testGuardKey(t, 95)
	ctx11 := ctxAt(11, endorser)
	bktBindAccept, err := bktKey.Sign([]byte(bucketguard.AcceptContext), bucketguard.EncodeAccept(guardDomain(ctx11), 24, 1, endorser, bktKey.PublicKey().Alg(), bktKey.PublicKey().Bytes(), [bucketguard.CallHashLen]byte{}))
	r.NoError(err)
	rec, err := execAction(ctx11, endorser, action.NewBindBucketGuard(&bucketguard.BindBucketGuard{
		BucketIndex: 24, AlgID: bktKey.PublicKey().Alg(), PublicKey: bktKey.PublicKey().Bytes(), AcceptSig: bktBindAccept,
	}))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	bgNow, err := ReadBucketGuard(sm, 24)
	r.NoError(err)
	rec, err = execAction(ctxAt(12, endorser), endorser, action.NewGuardedBucketOp(signGuardOp(ctxAt(12, endorser), t, bktKey, endorser, bgNow, &bucketguard.GuardedBucketOp{
		BucketIndex: 24, Op: bucketguard.OpEndorse,
	})))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	targetID := rawAddress(targetOwner)
	gDel2, err := ReadCandidateGuard(sm, targetID)
	r.NoError(err)
	actSS := &candguard.GuardedCandidateOp{
		CandidateID: targetID, Generation: gDel2.Generation, Nonce: gDel2.Nonce,
		AnchorHeight: 5, Deadline: 500, Op: candguard.OpActivateSelfStake, SelfStakeBucketIndex: 24,
	}
	actSS.AnchorHash, _ = testBlockHash(5)
	ssCall, err := candguard.EncodeCall(qconDomain(ctxAt(13, targetOwner)), targetID, actSS)
	r.NoError(err)
	actSS.Sig, err = roots[2].Sign([]byte(candguard.CallContext), ssCall)
	r.NoError(err)
	rec, err = execAction(ctxAt(13, targetOwner), targetOwner, action.NewGuardedCandidateOp(actSS))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	// Freeze committee at height 20 via 17 PQ SubRoot signers.
	triggerH := uint64(20)
	triggerCtx := ctxAt(triggerH, endorser)
	csmTrig, err := NewCandidateStateManagerWithContext(triggerCtx, sm)
	r.NoError(err)
	r.NoError(p.ensureEpochCommitteeFrozenForHandle(triggerCtx, csmTrig))
	commRec, err := ReadEpochCommittee(sm, 1)
	r.NoError(err)
	memberIDs := make([][20]byte, len(commRec.Members))
	for i := range commRec.Members {
		memberIDs[i] = commRec.Members[i].CandidateID
	}
	bcCtx := protocol.MustGetBlockchainCtx(triggerCtx)
	setHash := candguard.EpochCommitteeSetHash(bcCtx.ChainID, 1, memberIDs)
	transcript := candguard.EncodeEmergencyElectionFreezeTranscript(bcCtx.ChainID, 1, setHash, 1, 1)
	signers := make([]candguard.EmergencyFreezeSigner, 0, 17)
	for i := 0; i < 17; i++ {
		sig, serr := subs[i].Sign([]byte(candguard.EmergencyElectionFreezeContext), transcript)
		r.NoError(serr)
		signers = append(signers, candguard.EmergencyFreezeSigner{
			CandidateID: rawAddress(identityset.Address(i)),
			Role:        candguard.EmergencyFreezeRoleSubRoot,
			Signature:   sig,
		})
	}
	sort.Slice(signers, func(i, j int) bool { return bytes.Compare(signers[i].CandidateID[:], signers[j].CandidateID[:]) < 0 })
	freezeRaw, err := (&candguard.EmergencyElectionFreezePayload{
		CommitteeEpoch: 1, SetHash: setHash, TriggerEpoch: 1, Nonce: 1, Signers: signers,
	}).MarshalBinary()
	r.NoError(err)
	rec, err = execAction(triggerCtx, endorser, action.NewGuardedCandidateOp(&candguard.GuardedCandidateOp{
		Op: candguard.OpEmergencyElectionFreeze, FreezePayload: freezeRaw,
	}))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	frozenVotes := func(h uint64) *big.Int {
		list, err := p.ActiveCandidates(ctxAt(h, targetOwner), sm, h)
		r.NoError(err)
		for _, c := range list {
			if c.Identity == targetOwner.String() {
				return new(big.Int).Set(c.Votes)
			}
		}
		return big.NewInt(0)
	}
	csmSnap, err := NewCandidateStateManagerWithContext(triggerCtx, sm)
	r.NoError(err)
	bkt24, err := csmSnap.NativeBucket(24)
	r.NoError(err)
	expectedBonus := new(big.Int).Sub(p.calculateVoteWeight(bkt24, true), p.calculateVoteWeight(bkt24, false))
	r.Greater(expectedBonus.Sign(), 0)

	votesWithBonus := frozenVotes(triggerH + 1)
	freezeSnap, err := ReadEmergencyElectionFreeze(sm)
	r.NoError(err)
	r.True(freezeSnap.HasFrozenSelfStakeBonus(targetID, 24))
	r.Equal(expectedBonus, freezeSnap.FrozenSelfStakeBonus(targetID))

	// Run 2 full cycles of (OpIntentToRevoke -> OpRevoke(request) -> ScheduleCandidateDeactivation -> OpRevoke(complete))
	// followed by (OpEndorse -> OpActivateSelfStake), proving zero self-stake bonus inflation!
	signBucketCycle := func(h uint64, op *bucketguard.GuardedBucketOp) *bucketguard.GuardedBucketOp {
		bg, gerr := ReadBucketGuard(sm, 24)
		r.NoError(gerr)
		op.BucketIndex = 24
		op.Generation, op.Nonce = bg.Generation, bg.Nonce
		op.AnchorHeight = h - 1
		ah, _ := testBlockHash(h - 1)
		op.AnchorHash = ah[:]
		op.Deadline = h + 200
		var serr error
		op.Sig, serr = bktKey.Sign([]byte(bucketguard.CallContext), bucketguard.EncodeCall(guardDomain(ctxAt(h, endorser)), endorser, op))
		r.NoError(serr)
		return op
	}
	curH := triggerH + 1
	for cycle := 0; cycle < 2; cycle++ {
		rec, err = execAction(ctxAt(curH, endorser), endorser, action.NewGuardedBucketOp(signBucketCycle(curH, &bucketguard.GuardedBucketOp{
			Op: bucketguard.OpIntentToRevoke,
		})))
		r.NoError(err)
		r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

		curH += p.config.EndorsementWithdrawWaitingBlocks
		rec, err = execAction(ctxAt(curH, endorser), endorser, action.NewGuardedBucketOp(signBucketCycle(curH, &bucketguard.GuardedBucketOp{
			Op: bucketguard.OpRevoke,
		})))
		r.NoError(err)
		r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

		rec, err = execAction(ctxAt(curH, endorser), endorser, action.NewScheduleCandidateDeactivation(targetOwner))
		r.NoError(err)
		r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)
		csmSched, err := NewCandidateStateManagerWithContext(ctxAt(curH, endorser), sm)
		r.NoError(err)
		curH = csmSched.GetByIdentifier(targetOwner).DeactivatedAt

		rec, err = execAction(ctxAt(curH, endorser), endorser, action.NewGuardedBucketOp(signBucketCycle(curH, &bucketguard.GuardedBucketOp{
			Op: bucketguard.OpRevoke,
		})))
		r.NoError(err)
		r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

		// FrozenWeights MUST drop by exact self-stake bonus immediately upon revocation
		// (and ActiveCandidates excludes del02 while self-stake is cleared).
		freezeMid, err := ReadEmergencyElectionFreeze(sm)
		r.NoError(err)
		r.Equal(new(big.Int).Sub(votesWithBonus, expectedBonus), freezeMid.VoteFor(targetID))
		r.Equal(0, freezeMid.FrozenSelfStakeBonus(targetID).Sign())
		r.Equal(0, frozenVotes(curH).Sign())

		// Re-endorse + OpActivateSelfStake MUST restore exact baseline votesWithBonus (never inflate)!
		curH++
		rec, err = execAction(ctxAt(curH, endorser), endorser, action.NewGuardedBucketOp(signBucketCycle(curH, &bucketguard.GuardedBucketOp{
			Op: bucketguard.OpEndorse,
		})))
		r.NoError(err)
		r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

		curH++
		gDel2, err = ReadCandidateGuard(sm, targetID)
		r.NoError(err)
		ahNow, _ := testBlockHash(curH - 1)
		reAct := &candguard.GuardedCandidateOp{
			CandidateID: targetID, Generation: gDel2.Generation, Nonce: gDel2.Nonce,
			AnchorHeight: curH - 1, AnchorHash: ahNow, Deadline: curH + 200,
			Op: candguard.OpActivateSelfStake, SelfStakeBucketIndex: 24,
		}
		reCall, err := candguard.EncodeCall(qconDomain(ctxAt(curH, targetOwner)), targetID, reAct)
		r.NoError(err)
		reAct.Sig, err = roots[2].Sign([]byte(candguard.CallContext), reCall)
		r.NoError(err)
		rec, err = execAction(ctxAt(curH, targetOwner), targetOwner, action.NewGuardedCandidateOp(reAct))
		r.NoError(err)
		r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

		r.Equal(votesWithBonus, frozenVotes(curH), "revoke+reactivate cycle %d must not inflate frozen votes", cycle)
		curH++
	}
}

func TestCandidateTransferOwnershipFrozenBonusAndSelfStakeRelease(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)

	const numDelegates = 24
	var bucketCfgs []*bucketConfig
	var candCfgs []*candidateConfig
	var delegates state.CandidateList
	for i := 0; i < numDelegates; i++ {
		owner := identityset.Address(i)
		bucketCfgs = append(bucketCfgs, &bucketConfig{
			Candidate:       owner,
			Owner:           owner,
			StakedAmountStr: "1200000000000000000000000",
			StakedDuration:  91,
			AutoStake:       true,
			SelfStake:       true,
		})
		candCfgs = append(candCfgs, &candidateConfig{
			Owner:    owner,
			Operator: owner,
			Reward:   owner,
			Name:     fmt.Sprintf("del%02d", i),
		})
		delegates = append(delegates, &state.Candidate{
			Address:       owner.String(),
			Identity:      owner.String(),
			RewardAddress: owner.String(),
		})
	}
	sm, p, _, _ := initTestStateWithHeight(t, ctrl, bucketCfgs, candCfgs, 10)
	testdb.AllowRevert(sm.(*mock_chainmanager.MockStateManager))

	reg := protocol.NewRegistry()
	r.NoError(rolldpos.NewProtocol(36, 24, 3).Register(reg))
	pollProto := &testPollProtocol{delegates: delegates}
	r.NoError(pollProto.Register(reg))

	ctxAt := func(h uint64, ts time.Time, caller address.Address) context.Context {
		c := protocol.WithFeatureWithHeightCtx(qconStageContext(t, h, 10, 15, 1000, caller, reg))
		return protocol.WithBlockCtx(c, protocol.BlockCtx{BlockHeight: h, BlockTimeStamp: ts})
	}
	nonces := map[string]uint64{}
	execAction := func(ctx context.Context, caller address.Address, act interface {
		action.Action
		IntrinsicGas() (uint64, error)
		FillAction(*iotextypes.ActionCore)
	}) (*action.Receipt, error) {
		gas, err := act.IntrinsicGas()
		r.NoError(err)
		n := nonces[caller.String()]
		runCtx := protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: caller, Nonce: n, IntrinsicGas: gas, GasPrice: big.NewInt(0)})
		elp := (&action.EnvelopeBuilder{}).SetNonce(n).SetGasLimit(gas).SetGasPrice(big.NewInt(0)).SetAction(act).Build()
		if err := p.Validate(runCtx, elp, sm); err != nil {
			return nil, err
		}
		nonces[caller.String()] = n + 1
		return p.Handle(runCtx, elp, sm)
	}

	// Seed bucket pool so final OpWithdraw can credit oldOwner.
	ctx10Seed := ctxAt(10, timeBlock, identityset.Address(0))
	csmSeed, err := NewCandidateStateManagerWithContext(ctx10Seed, sm)
	r.NoError(err)
	poolAmt, ok := new(big.Int).SetString("30000000000000000000000000", 10)
	r.True(ok)
	r.NoError(csmSeed.DebitBucketPool(poolAmt, true))
	r.NoError(csmSeed.Commit(ctx10Seed))

	roots := make(map[int]*signer.PrivateKey)
	subs := make(map[int]*signer.PrivateKey)
	for i := 0; i < 17; i++ {
		owner := identityset.Address(i)
		id := rawAddress(owner)
		root := testGuardKey(t, byte(10+i))
		sub := testGuardKey(t, byte(50+i))
		roots[i], subs[i] = root, sub
		c := ctxAt(10, timeBlock, owner)
		bind := &candguard.BindCandidateGuard{
			CandidateID: id, RootAlgID: pqcrypto.AlgSLHDSA192s, RootPubKey: root.PublicKey().Bytes(),
			SubRootAlgID: pqcrypto.AlgSLHDSA192s, ConsensusSubRootPK: sub.PublicKey().Bytes(),
		}
		bind.AcceptSig, err = root.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qconDomain(c), id, 1, id, bind.RootAlgID, bind.RootPubKey, [64]byte{}))
		r.NoError(err)
		bind.SubRootAcceptSig, err = sub.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(qconDomain(c), id, 1, bind.SubRootAlgID, bind.ConsensusSubRootPK, [64]byte{}))
		r.NoError(err)
		csm, cerr := NewCandidateStateManagerWithContext(c, sm)
		r.NoError(cerr)
		_, err = p.ApplyBindCandidateGuard(c, csm, bind)
		r.NoError(err)
	}

	oldOwner := identityset.Address(2)
	newOwner := identityset.Address(26)
	targetID := rawAddress(oldOwner) // bucket 2 is del02's owner-funded self-stake bucket

	// Freeze at height 20 via 17 PQ SubRoot signers.
	triggerH := uint64(20)
	triggerCtx := ctxAt(triggerH, timeBlock, oldOwner)
	csmTrig, err := NewCandidateStateManagerWithContext(triggerCtx, sm)
	r.NoError(err)
	r.NoError(p.ensureEpochCommitteeFrozenForHandle(triggerCtx, csmTrig))
	commRec, err := ReadEpochCommittee(sm, 1)
	r.NoError(err)
	memberIDs := make([][20]byte, len(commRec.Members))
	for i := range commRec.Members {
		memberIDs[i] = commRec.Members[i].CandidateID
	}
	bcCtx := protocol.MustGetBlockchainCtx(triggerCtx)
	setHash := candguard.EpochCommitteeSetHash(bcCtx.ChainID, 1, memberIDs)
	transcript := candguard.EncodeEmergencyElectionFreezeTranscript(bcCtx.ChainID, 1, setHash, 1, 1)
	signers := make([]candguard.EmergencyFreezeSigner, 0, 17)
	for i := 0; i < 17; i++ {
		sig, serr := subs[i].Sign([]byte(candguard.EmergencyElectionFreezeContext), transcript)
		r.NoError(serr)
		signers = append(signers, candguard.EmergencyFreezeSigner{
			CandidateID: rawAddress(identityset.Address(i)),
			Role:        candguard.EmergencyFreezeRoleSubRoot,
			Signature:   sig,
		})
	}
	sort.Slice(signers, func(i, j int) bool { return bytes.Compare(signers[i].CandidateID[:], signers[j].CandidateID[:]) < 0 })
	freezeRaw, err := (&candguard.EmergencyElectionFreezePayload{
		CommitteeEpoch: 1, SetHash: setHash, TriggerEpoch: 1, Nonce: 1, Signers: signers,
	}).MarshalBinary()
	r.NoError(err)
	rec, err := execAction(triggerCtx, oldOwner, action.NewGuardedCandidateOp(&candguard.GuardedCandidateOp{
		Op: candguard.OpEmergencyElectionFreeze, FreezePayload: freezeRaw,
	}))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	bkt2, err := csmTrig.NativeBucket(2)
	r.NoError(err)
	baseVotes := p.calculateVoteWeight(bkt2, false)
	withBonus := p.calculateVoteWeight(bkt2, true)
	expectedBonus := new(big.Int).Sub(withBonus, baseVotes)
	r.Greater(expectedBonus.Sign(), 0)

	freezeBefore, err := ReadEmergencyElectionFreeze(sm)
	r.NoError(err)
	r.Equal(withBonus, freezeBefore.VoteFor(targetID))
	r.True(freezeBefore.HasFrozenSelfStakeBonus(targetID, 2))
	r.True(freezeBefore.IsPreFreezeProtectedBucket(2))

	// 1) Pre-freeze PQ candidate executes OpTransferOwnership(newOwner):
	//    clears candidate-protected owner-funded self-stake (bucket 2 has no BucketGuard),
	//    and MUST drop the tracked self-stake bonus from FrozenWeights immediately!
	ah5, _ := testBlockHash(5)
	gDel2, err := ReadCandidateGuard(sm, targetID)
	r.NoError(err)
	xferOp := &candguard.GuardedCandidateOp{
		CandidateID: targetID, Generation: gDel2.Generation, Nonce: gDel2.Nonce,
		AnchorHeight: 5, AnchorHash: ah5, Deadline: 200,
		Op: candguard.OpTransferOwnership, NewOwner: newOwner.Bytes(),
	}
	xferCall, err := candguard.EncodeCall(qconDomain(ctxAt(21, timeBlock, oldOwner)), targetID, xferOp)
	r.NoError(err)
	xferOp.Sig, err = roots[2].Sign([]byte(candguard.CallContext), xferCall)
	r.NoError(err)
	rec, err = execAction(ctxAt(21, timeBlock, oldOwner), oldOwner, action.NewGuardedCandidateOp(xferOp))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	freezeAfterXfer, err := ReadEmergencyElectionFreeze(sm)
	r.NoError(err)
	r.Equal(baseVotes, freezeAfterXfer.VoteFor(targetID), "OpTransferOwnership must remove owner-funded frozen self-stake bonus")
	r.Equal(0, freezeAfterXfer.FrozenSelfStakeBonus(targetID).Sign())

	// 2) Old owner's formerly protected bucket 2 must NOT be stranded after ownership transfer:
	//    Candidate root still authorizes OpReleaseSelfStake(DeactivateOp=0 -> BucketGuard migration),
	//    followed by GuardedBucketOp OpRestake(autoStake=false) -> OpUnstake -> OpWithdraw!
	gDel2, err = ReadCandidateGuard(sm, targetID)
	r.NoError(err)
	relMigrate := &candguard.GuardedCandidateOp{
		CandidateID: targetID, Generation: gDel2.Generation, Nonce: gDel2.Nonce,
		AnchorHeight: 5, AnchorHash: ah5, Deadline: 200,
		Op: candguard.OpReleaseSelfStake, SelfStakeBucketIndex: 2, DeactivateOp: 0,
	}
	relCall, err := candguard.EncodeCall(qconDomain(ctxAt(22, timeBlock, newOwner)), rawAddress(newOwner), relMigrate)
	r.NoError(err)
	relMigrate.Sig, err = roots[2].Sign([]byte(candguard.CallContext), relCall)
	r.NoError(err)
	rec, err = execAction(ctxAt(22, timeBlock, newOwner), newOwner, action.NewGuardedCandidateOp(relMigrate))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	freezeAfterMigration, err := ReadEmergencyElectionFreeze(sm)
	r.NoError(err)
	r.True(freezeAfterMigration.IsPreFreezeBucket(2))
	r.Equal(baseVotes, freezeAfterMigration.VoteFor(targetID))

	signBucket2 := func(h uint64, op *bucketguard.GuardedBucketOp) *bucketguard.GuardedBucketOp {
		bg, gerr := ReadBucketGuard(sm, 2)
		r.NoError(gerr)
		op.BucketIndex = 2
		op.Generation, op.Nonce = bg.Generation, bg.Nonce
		op.AnchorHeight = 5
		op.AnchorHash = ah5[:]
		op.Deadline = h + 200
		var serr error
		op.Sig, serr = roots[2].Sign([]byte(bucketguard.CallContext), bucketguard.EncodeCall(guardDomain(ctxAt(h, timeBlock, oldOwner)), oldOwner, op))
		r.NoError(serr)
		return op
	}
	rec, err = execAction(ctxAt(23, timeBlock, oldOwner), oldOwner, action.NewGuardedBucketOp(signBucket2(23, &bucketguard.GuardedBucketOp{
		Op: bucketguard.OpRestake, Duration: 91, AutoStake: false,
	})))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	freezeAfterRestake, err := ReadEmergencyElectionFreeze(sm)
	r.NoError(err)
	csmAfterRestake, err := NewCandidateStateManagerWithContext(ctxAt(23, timeBlock, oldOwner), sm)
	r.NoError(err)
	restakedBucket, err := csmAfterRestake.NativeBucket(2)
	r.NoError(err)
	r.Equal(p.calculateVoteWeight(restakedBucket, false), freezeAfterRestake.VoteFor(targetID))

	unstakeTS := timeBlock.Add(92 * 24 * time.Hour)
	rec, err = execAction(ctxAt(24, unstakeTS, oldOwner), oldOwner, action.NewGuardedBucketOp(signBucket2(24, &bucketguard.GuardedBucketOp{
		Op: bucketguard.OpUnstake,
	})))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	// After unstaking migrated pre-freeze bucket 2, FrozenWeights[targetID] drops cleanly to 0 (no stale bonus!).
	freezeAfterUnstake, err := ReadEmergencyElectionFreeze(sm)
	r.NoError(err)
	r.Equal(0, freezeAfterUnstake.VoteFor(targetID).Sign())

	withdrawTS := unstakeTS.Add(p.config.WithdrawWaitingPeriod + time.Second)
	oldAcctBefore, err := accountutil.LoadOrCreateAccount(sm, oldOwner)
	r.NoError(err)
	balBefore := new(big.Int).Set(oldAcctBefore.Balance)

	rec, err = execAction(ctxAt(25, withdrawTS, oldOwner), oldOwner, action.NewGuardedBucketOp(signBucket2(25, &bucketguard.GuardedBucketOp{
		Op: bucketguard.OpWithdraw, Recipient: oldOwner.Bytes(),
	})))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	oldAcctAfter, err := accountutil.LoadAccount(sm, oldOwner)
	r.NoError(err)
	r.Equal(new(big.Int).Add(balBefore, bkt2.StakedAmount), oldAcctAfter.Balance)
}

func mustNewEndorse(t *testing.T, bucket uint64, op action.CandidateEndorsementOp) *action.CandidateEndorsement {
	t.Helper()
	act, err := action.NewCandidateEndorsement(bucket, op)
	require.NoError(t, err)
	return act
}

func TestEmergencyFreezePostTriggerCandidateProtection(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)

	const numDelegates = 24
	var bucketCfgs []*bucketConfig
	var candCfgs []*candidateConfig
	var delegates state.CandidateList
	for i := 0; i < numDelegates; i++ {
		owner := identityset.Address(i)
		bucketCfgs = append(bucketCfgs, &bucketConfig{
			Candidate:       owner,
			Owner:           owner,
			StakedAmountStr: "1200000000000000000000000",
			StakedDuration:  91,
			AutoStake:       true,
			SelfStake:       true,
		})
		candCfgs = append(candCfgs, &candidateConfig{
			Owner:    owner,
			Operator: owner,
			Reward:   owner,
			Name:     fmt.Sprintf("del%02d", i),
		})
		delegates = append(delegates, &state.Candidate{
			Address:       owner.String(),
			Identity:      owner.String(),
			RewardAddress: owner.String(),
		})
	}
	// Bucket 24 exists before freeze but is classical and votes for del01.
	bucketCfgs = append(bucketCfgs, &bucketConfig{
		Candidate: identityset.Address(1), Owner: identityset.Address(2),
		StakedAmountStr: "1200000000000000000000000",
		StakedDuration:  91, AutoStake: true,
	})
	sm, p, _, _ := initTestStateWithHeight(t, ctrl, bucketCfgs, candCfgs, 10)
	testdb.AllowRevert(sm.(*mock_chainmanager.MockStateManager))

	reg := protocol.NewRegistry()
	r.NoError(rolldpos.NewProtocol(36, 24, 3).Register(reg))
	pollProto := &testPollProtocol{delegates: delegates}
	r.NoError(pollProto.Register(reg))

	ctxAt := func(h uint64, ts time.Time, caller address.Address) context.Context {
		c := protocol.WithFeatureWithHeightCtx(qconStageContext(t, h, 10, 15, 1000, caller, reg))
		return protocol.WithBlockCtx(c, protocol.BlockCtx{BlockHeight: h, BlockTimeStamp: ts})
	}
	nonces := map[string]uint64{}
	execAction := func(ctx context.Context, caller address.Address, act interface {
		action.Action
		IntrinsicGas() (uint64, error)
		FillAction(*iotextypes.ActionCore)
	}) (*action.Receipt, error) {
		gas, err := act.IntrinsicGas()
		r.NoError(err)
		n := nonces[caller.String()]
		runCtx := protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: caller, Nonce: n, IntrinsicGas: gas, GasPrice: big.NewInt(0)})
		elp := (&action.EnvelopeBuilder{}).SetNonce(n).SetGasLimit(gas).SetGasPrice(big.NewInt(0)).SetAction(act).Build()
		if err := p.Validate(runCtx, elp, sm); err != nil {
			return nil, err
		}
		nonces[caller.String()] = n + 1
		return p.Handle(runCtx, elp, sm)
	}

	// Seed bucket pool so final OpWithdraw can credit oldOwner.
	ctx10Seed := ctxAt(10, timeBlock, identityset.Address(0))
	csmSeed, err := NewCandidateStateManagerWithContext(ctx10Seed, sm)
	r.NoError(err)
	poolAmt, ok := new(big.Int).SetString("30000000000000000000000000", 10)
	r.True(ok)
	r.NoError(csmSeed.DebitBucketPool(poolAmt, true))
	r.NoError(csmSeed.Commit(ctx10Seed))

	roots := make(map[int]*signer.PrivateKey)
	subs := make(map[int]*signer.PrivateKey)
	for i := 0; i < 17; i++ {
		owner := identityset.Address(i)
		id := rawAddress(owner)
		root := testGuardKey(t, byte(10+i))
		sub := testGuardKey(t, byte(50+i))
		roots[i], subs[i] = root, sub
		c := ctxAt(10, timeBlock, owner)
		bind := &candguard.BindCandidateGuard{
			CandidateID: id, RootAlgID: pqcrypto.AlgSLHDSA192s, RootPubKey: root.PublicKey().Bytes(),
			SubRootAlgID: pqcrypto.AlgSLHDSA192s, ConsensusSubRootPK: sub.PublicKey().Bytes(),
		}
		bind.AcceptSig, err = root.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qconDomain(c), id, 1, id, bind.RootAlgID, bind.RootPubKey, [64]byte{}))
		r.NoError(err)
		bind.SubRootAcceptSig, err = sub.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(qconDomain(c), id, 1, bind.SubRootAlgID, bind.ConsensusSubRootPK, [64]byte{}))
		r.NoError(err)
		csm, cerr := NewCandidateStateManagerWithContext(c, sm)
		r.NoError(cerr)
		_, err = p.ApplyBindCandidateGuard(c, csm, bind)
		r.NoError(err)
	}

	oldOwner := identityset.Address(2)
	targetID := rawAddress(oldOwner) // bucket 2 is del02's owner-funded self-stake bucket

	// Freeze at height 20 via 17 PQ SubRoot signers.
	triggerH := uint64(20)
	triggerCtx := ctxAt(triggerH, timeBlock, oldOwner)
	csmTrig, err := NewCandidateStateManagerWithContext(triggerCtx, sm)
	r.NoError(err)
	r.NoError(p.ensureEpochCommitteeFrozenForHandle(triggerCtx, csmTrig))
	commRec, err := ReadEpochCommittee(sm, 1)
	r.NoError(err)
	memberIDs := make([][20]byte, len(commRec.Members))
	for i := range commRec.Members {
		memberIDs[i] = commRec.Members[i].CandidateID
	}
	bcCtx := protocol.MustGetBlockchainCtx(triggerCtx)
	setHash := candguard.EpochCommitteeSetHash(bcCtx.ChainID, 1, memberIDs)
	transcript := candguard.EncodeEmergencyElectionFreezeTranscript(bcCtx.ChainID, 1, setHash, 1, 1)
	signers := make([]candguard.EmergencyFreezeSigner, 0, 17)
	for i := 0; i < 17; i++ {
		sig, serr := subs[i].Sign([]byte(candguard.EmergencyElectionFreezeContext), transcript)
		r.NoError(serr)
		signers = append(signers, candguard.EmergencyFreezeSigner{
			CandidateID: rawAddress(identityset.Address(i)),
			Role:        candguard.EmergencyFreezeRoleSubRoot,
			Signature:   sig,
		})
	}
	sort.Slice(signers, func(i, j int) bool { return bytes.Compare(signers[i].CandidateID[:], signers[j].CandidateID[:]) < 0 })
	freezeRaw, err := (&candguard.EmergencyElectionFreezePayload{
		CommitteeEpoch: 1, SetHash: setHash, TriggerEpoch: 1, Nonce: 1, Signers: signers,
	}).MarshalBinary()
	r.NoError(err)
	rec, err := execAction(triggerCtx, oldOwner, action.NewGuardedCandidateOp(&candguard.GuardedCandidateOp{
		Op: candguard.OpEmergencyElectionFreeze, FreezePayload: freezeRaw,
	}))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	frozen, err := ReadEmergencyElectionFreeze(sm)
	r.NoError(err)
	r.Equal([]uint64{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, frozen.PreFreezeProtectedBuckets)
	r.False(frozen.IsPreFreezeProtectedBucket(24))
	originalVotes := frozen.FrozenWeights

	// Move the classical bucket after the trigger; its weight stays at del01.
	rec, err = execAction(ctxAt(21, timeBlock, oldOwner), oldOwner, action.NewChangeCandidate("del02", 24, nil))
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)
	ah5, _ := testBlockHash(5)
	candidateOp := func(h uint64, op *candguard.GuardedCandidateOp) {
		g, err := ReadCandidateGuard(sm, targetID)
		r.NoError(err)
		op.CandidateID, op.Generation, op.Nonce = targetID, g.Generation, g.Nonce
		op.AnchorHeight, op.AnchorHash, op.Deadline = 5, ah5, 200
		call, err := candguard.EncodeCall(qconDomain(ctxAt(h, timeBlock, oldOwner)), targetID, op)
		r.NoError(err)
		op.Sig, err = roots[2].Sign([]byte(candguard.CallContext), call)
		r.NoError(err)
		rec, err := execAction(ctxAt(h, timeBlock, oldOwner), oldOwner, action.NewGuardedCandidateOp(op))
		r.NoError(err)
		r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)
	}
	candidateOp(22, &candguard.GuardedCandidateOp{Op: candguard.OpActivateSelfStake, SelfStakeBucketIndex: 24})
	afterActivation, err := ReadEmergencyElectionFreeze(sm)
	r.NoError(err)
	r.False(afterActivation.HasFrozenSelfStakeBonus(targetID, 24))
	// Switching away from the original self-stake removes only its tracked bonus.
	expected := frozen.VoteFor(targetID)
	expected.Sub(expected, frozen.FrozenSelfStakeBonus(targetID))
	r.Equal(expected, afterActivation.VoteFor(targetID))

	candidateOp(23, &candguard.GuardedCandidateOp{Op: candguard.OpDeactivate, DeactivateOp: 0})
	// Simulate the exit queue scheduling the requested deactivation.
	ctx := ctxAt(24, timeBlock, oldOwner)
	csm, err := NewCandidateStateManagerWithContext(ctx, sm)
	r.NoError(err)
	cand := csm.GetByIdentifier(oldOwner)
	cand.DeactivatedAt = 24
	r.NoError(upsertCandidateSchedule(csm, cand))
	r.NoError(csm.Commit(ctx))
	candidateOp(24, &candguard.GuardedCandidateOp{Op: candguard.OpDeactivate, DeactivateOp: 1})
	baseline, err := ReadEmergencyElectionFreeze(sm)
	r.NoError(err)
	r.Equal(afterActivation.FrozenWeights, baseline.FrozenWeights)
	for _, w := range originalVotes {
		if w.CandidateID != targetID {
			r.Equal(w.Votes, baseline.VoteFor(w.CandidateID))
		}
	}

	// Direct release restake/unstake must also ignore a post-trigger protected bucket.
	// Exercise their accounting hooks without changing the live bucket used below.
	csm, err = NewCandidateStateManagerWithContext(ctx, sm)
	r.NoError(err)
	b, err := csm.NativeBucket(24)
	r.NoError(err)
	restaked := copyBucket(b)
	restaked.AutoStake = false
	for _, change := range []bucketChange{
		&restakeChange{bucket: restaked},
		&unstakeChange{},
	} {
		r.NoError(p.updateEmergencyFreezeForCandidateOp(csm,
			&candguard.GuardedCandidateOp{Op: candguard.OpReleaseSelfStake, CandidateID: targetID},
			nil, candidateNoSelfStakeBucketIndex,
			&releaseSelfStakePlan{index: 24, preBucket: b, change: change}))
		current, err := ReadEmergencyElectionFreeze(sm)
		r.NoError(err)
		r.Equal(baseline, current)
	}

	candidateOp(25, &candguard.GuardedCandidateOp{Op: candguard.OpReleaseSelfStake, SelfStakeBucketIndex: 24})
	afterRelease, err := ReadEmergencyElectionFreeze(sm)
	r.NoError(err)
	r.False(afterRelease.IsPreFreezeBucket(24))
	r.Equal(baseline, afterRelease)

	bucketOp := func(h uint64, ts time.Time, op *bucketguard.GuardedBucketOp) {
		bg, err := ReadBucketGuard(sm, 24)
		r.NoError(err)
		op.BucketIndex, op.Generation, op.Nonce = 24, bg.Generation, bg.Nonce
		op.AnchorHeight, op.AnchorHash, op.Deadline = 5, ah5[:], 200
		op.Sig, err = roots[2].Sign([]byte(bucketguard.CallContext), bucketguard.EncodeCall(guardDomain(ctxAt(h, ts, oldOwner)), oldOwner, op))
		r.NoError(err)
		rec, err := execAction(ctxAt(h, ts, oldOwner), oldOwner, action.NewGuardedBucketOp(op))
		r.NoError(err)
		r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)
		current, err := ReadEmergencyElectionFreeze(sm)
		r.NoError(err)
		r.Equal(baseline, current, "post-trigger protection must not change any frozen weight or bonus")
	}
	bucketOp(26, timeBlock, &bucketguard.GuardedBucketOp{Op: bucketguard.OpRestake, Duration: 100, AutoStake: true})
	bucketOp(27, timeBlock, &bucketguard.GuardedBucketOp{Op: bucketguard.OpChangeCandidate, CandidateName: "del03", ExpectedCandidateID: identityset.Address(3).Bytes()})
	bucketOp(28, timeBlock, &bucketguard.GuardedBucketOp{Op: bucketguard.OpRestake, Duration: 100, AutoStake: false})
	bucketOp(29, timeBlock.Add(101*24*time.Hour), &bucketguard.GuardedBucketOp{Op: bucketguard.OpUnstake})
}

func TestEmergencyFreezeProtectedBucketsEncoding(t *testing.T) {
	r := require.New(t)
	for _, indices := range [][]uint64{nil, {0, 2, 100}} {
		snapshot := EmergencyElectionFreezeState{PreFreezeProtectedBuckets: indices}
		raw, err := snapshot.Serialize()
		r.NoError(err)
		var decoded EmergencyElectionFreezeState
		r.NoError(decoded.Deserialize(raw))
		r.Equal(snapshot, decoded)
	}
	for _, indices := range [][]uint64{{2, 1}, {1, 1}} {
		snapshot := EmergencyElectionFreezeState{PreFreezeProtectedBuckets: indices}
		_, err := snapshot.Serialize()
		r.Error(err)
	}
}

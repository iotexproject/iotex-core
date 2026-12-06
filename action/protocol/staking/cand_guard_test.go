// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"context"
	"crypto/sha512"
	"encoding/binary"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"math/big"
	"testing"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
	"github.com/iotexproject/iotex-core/v2/testutil/testdb"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func candidateGuardContext(t *testing.T, height uint64) context.Context {
	ctx := guardTestCtx(t, true, timeBlock, identityset.Address(1))
	g := genesis.MustExtractGenesisContext(ctx)
	g.QConStageABlockHeight = 10
	g.DelegateProfileContractAddress = ""
	g.AutoDepositContractAddress = ""
	ctx = genesis.WithGenesisContext(ctx, g)
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: height, BlockTimeStamp: timeBlock})
	ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: identityset.Address(1), GasPrice: new(big.Int)})
	return protocol.WithFeatureCtx(ctx)
}
func TestCandidateGuardTransitions(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	owner := identityset.Address(1)
	sm, p, _, _ := initTestStateWithHeight(t, ctrl, []*bucketConfig{{owner, owner, "1200000000000000000000000", 30, true, true, nil, 0}, {owner, owner, "1200000000000000000000000", 30, true, false, nil, 0}}, []*candidateConfig{{owner, identityset.Address(7), owner, "test1"}, {identityset.Address(2), identityset.Address(8), identityset.Address(2), "test2"}}, 10)
	testdb.AllowRevert(sm.(*mock_chainmanager.MockStateManager))
	ctx := candidateGuardContext(t, 10)
	csm, err := NewCandidateStateManagerWithContext(ctx, sm)
	r.NoError(err)
	root, sub := testGuardKey(t, 11), testGuardKey(t, 12)
	id := rawAddress(owner)
	bind := &candguard.BindCandidateGuard{CandidateID: id, RootAlgID: pqcrypto.AlgSLHDSA192s, RootPubKey: root.PublicKey().Bytes(), SubRootAlgID: pqcrypto.AlgSLHDSA192s, ConsensusSubRootPK: sub.PublicKey().Bytes()}
	bind.AcceptSig, err = root.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qconDomain(ctx), id, 1, id, bind.RootAlgID, bind.RootPubKey, [64]byte{}))
	r.NoError(err)
	bind.SubRootAcceptSig, err = sub.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(qconDomain(ctx), id, 1, bind.SubRootAlgID, bind.ConsensusSubRootPK, [64]byte{}))
	r.NoError(err)
	_, err = p.ApplyBindCandidateGuard(candidateGuardContext(t, 9), csm, bind)
	r.ErrorIs(err, candguard.ErrGuardScope)
	logs, err := p.ApplyBindCandidateGuard(ctx, csm, bind)
	r.NoError(err)
	r.Len(logs, 1)
	r.Len(logs[0].Data, 256)
	g, err := ReadCandidateGuard(sm, id)
	r.NoError(err)
	r.Equal(uint64(1), g.Generation)
	r.Equal([]uint64{0}, g.ProtectedSelfStakeBuckets)
	r.Equal(owner, csm.GetByIdentifier(owner).Identifier)
	// Reject another candidate using either role's existing key, before PoP verification.
	duplicate := *bind
	duplicate.CandidateID = rawAddress(identityset.Address(2))
	ctx2 := protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: identityset.Address(2)})
	_, err = p.ApplyBindCandidateGuard(ctx2, csm, &duplicate)
	r.ErrorIs(err, candguard.ErrDuplicateCandidatePQKey)
	for _, mutate := range []func(*Candidate){func(c *Candidate) { c.Name = "changed" }, func(c *Candidate) { c.Owner = identityset.Address(3) }, func(c *Candidate) { c.Operator = identityset.Address(3) }, func(c *Candidate) { c.Reward = identityset.Address(3) }, func(c *Candidate) { c.BLSPubKey = []byte{1} }, func(c *Candidate) { c.SelfStakeBucketIdx = 1 }, func(c *Candidate) { c.DeactivatedAt = 1 }, func(c *Candidate) { c.RewardAddressUpdated = true }, func(c *Candidate) { c.VoterRewardOnchainOptIn = true }} {
		c := csm.GetByIdentifier(owner)
		mutate(c)
		r.ErrorIs(csm.Upsert(c), candguard.ErrCandidateGuarded)
	}
	c := csm.GetByIdentifier(owner)
	c.Votes.Add(c.Votes, big.NewInt(1))
	r.ErrorIs(csm.Upsert(c), candguard.ErrCandidateGuarded)
	r.NoError(upsertCandidateAccounting(csm, c))
	update, err := action.NewCandidateUpdate("changed", "", "")
	r.NoError(err)
	_, err = p.handleCandidateUpdate(ctx, update, csm)
	r.ErrorIs(err, candguard.ErrCandidateGuarded)
	transfer, err := action.NewCandidateTransferOwnership(identityset.Address(3).String(), nil)
	r.NoError(err)
	_, _, err = p.handleCandidateTransferOwnership(ctx, transfer, csm)
	r.ErrorIs(err, candguard.ErrCandidateGuarded)
	_, _, err = p.handleCandidateActivate(ctx, action.NewCandidateActivate(0), csm)
	r.ErrorIs(err, candguard.ErrCandidateGuarded)
	_, _, err = p.handleCandidateDeactivate(ctx, action.NewCandidateDeactivate(action.CandidateDeactivateOpRequest), csm)
	r.ErrorIs(err, candguard.ErrCandidateGuarded)
	endorse, err := action.NewCandidateEndorsement(0, action.CandidateEndorsementOpIntentToRevoke)
	r.NoError(err)
	_, _, err = p.handleCandidateEndorsement(ctx, endorse, csm)
	r.ErrorIs(err, candguard.ErrCandidateGuarded)
	concrete := csm.(*candSM)
	direct := csm.GetByIdentifier(owner)
	direct.Name = "direct"
	_, err = concrete.PutState(direct, protocol.NamespaceOption(_candidateNameSpace), protocol.KeyOption(owner.Bytes()))
	r.ErrorIs(err, candguard.ErrCandidateGuarded)
	_, err = concrete.DelState(protocol.NamespaceOption(_candidateNameSpace), protocol.KeyOption(owner.Bytes()))
	r.ErrorIs(err, candguard.ErrCandidateGuarded)
	// A signed update succeeds, while tampering leaves counters and the local view unchanged.
	sign := func(m *candguard.GuardedCandidateOp, k *signer.PrivateKey) {
		g, e := ReadCandidateGuard(sm, id)
		r.NoError(e)
		m.CandidateID = id
		m.Generation = g.Generation
		m.Nonce = g.Nonce
		m.AnchorHeight = 5
		m.AnchorHash, _ = testBlockHash(5)
		m.Deadline = 20
		msg, e := candguard.EncodeCall(qconDomain(ctx), rawAddress(csm.GetByIdentifier(owner).Owner), m)
		r.NoError(e)
		m.Sig, e = k.Sign([]byte(candguard.CallContext), msg)
		r.NoError(e)
	}
	apply := func(m *candguard.GuardedCandidateOp, k *signer.PrivateKey) {
		sign(m, k)
		_, e := p.ApplyGuardedCandidateOp(ctx, csm, m)
		r.NoError(e)
	}
	op := &candguard.GuardedCandidateOp{Op: candguard.OpUpdateProfile, Name: "renamed"}
	sign(op, root)
	op.Sig[0] ^= 1
	_, err = p.ApplyGuardedCandidateOp(ctx, csm, op)
	r.ErrorIs(err, candguard.ErrGuardSignature)
	r.Equal("test1", csm.GetByIdentifier(owner).Name)
	op.Sig[0] ^= 1
	_, err = p.ApplyGuardedCandidateOp(ctx, csm, op)
	r.NoError(err)
	r.Equal("renamed", csm.GetByIdentifier(owner).Name)
	apply(&candguard.GuardedCandidateOp{Op: candguard.OpSetVoterRewardOptIn}, root)
	apply(&candguard.GuardedCandidateOp{Op: candguard.OpDeactivate}, root)
	confirm := &candguard.GuardedCandidateOp{Op: candguard.OpDeactivate, DeactivateOp: 1}
	sign(confirm, root)
	_, err = p.ApplyGuardedCandidateOp(ctx, csm, confirm)
	r.ErrorIs(err, ErrExitNotScheduled)
	scheduled := csm.GetByIdentifier(owner)
	scheduled.DeactivatedAt = 10
	r.NoError(upsertCandidateSchedule(csm, scheduled))
	apply(&candguard.GuardedCandidateOp{Op: candguard.OpDeactivate, DeactivateOp: 1}, root)
	apply(&candguard.GuardedCandidateOp{Op: candguard.OpActivateSelfStake, SelfStakeBucketIndex: 1}, root)
	apply(&candguard.GuardedCandidateOp{Op: candguard.OpTransferOwnership, NewOwner: identityset.Address(3).Bytes()}, root)
	r.Equal(identityset.Address(3), csm.GetByIdentifier(owner).Owner)
	g, err = ReadCandidateGuard(sm, id)
	r.NoError(err)
	r.Equal([]uint64{0, 1}, g.ProtectedSelfStakeBuckets)
	apply(&candguard.GuardedCandidateOp{Op: candguard.OpSetRewardRouting, RewardRouting: &candguard.RewardRouting{RewardAddress: identityset.Address(4).Bytes(), BlockCommissionBps: 123, EpochCommissionBps: 456}}, root)
	g, err = ReadCandidateGuard(sm, id)
	r.NoError(err)
	r.True(g.RewardRoutingLocked)
	replacement := testGuardKey(t, 13)
	rotate := &candguard.GuardedCandidateOp{Op: candguard.OpRotateRoot, NewRootGuard: &candguard.NewRootGuard{RootAlgID: pqcrypto.AlgSLHDSA192s, RootPubKey: replacement.PublicKey().Bytes()}}
	sign(rotate, root)
	call, err := candguard.EncodeCall(qconDomain(ctx), rawAddress(identityset.Address(3)), rotate)
	r.NoError(err)
	rotate.NewRootGuard.AcceptSig, err = replacement.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qconDomain(ctx), id, g.Generation+1, rawAddress(identityset.Address(3)), rotate.NewRootGuard.RootAlgID, rotate.NewRootGuard.RootPubKey, sha512.Sum512(call)))
	r.NoError(err)
	_, err = p.ApplyGuardedCandidateOp(ctx, csm, rotate)
	r.NoError(err)
	g, err = ReadCandidateGuard(sm, id)
	r.NoError(err)
	r.Equal(uint64(2), g.Generation)
	r.Equal(sub.PublicKey().Bytes(), g.ConsensusSubRootPK)
	set := &candguard.GuardedCandidateOp{Op: candguard.OpSetConsensusSubRoot, SubRootAlgID: pqcrypto.AlgSLHDSA192s, ConsensusSubRootPK: sub.PublicKey().Bytes(), MinSubtreeSeqFloor: 7}
	sign(set, replacement)
	call, err = candguard.EncodeCall(qconDomain(ctx), rawAddress(identityset.Address(3)), set)
	r.NoError(err)
	set.SubRootAcceptSig, err = sub.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(qconDomain(ctx), id, 3, set.SubRootAlgID, set.ConsensusSubRootPK, sha512.Sum512(call)))
	r.NoError(err)
	_, err = p.ApplyGuardedCandidateOp(ctx, csm, set)
	r.NoError(err)
	// Register a root-issued fixed certificate without advancing the commit cursor.
	registry := protocol.NewRegistry()
	r.NoError(registry.Register("rolldpos", rolldpos.NewProtocol(36, 24, 30)))
	ctx = protocol.WithRegistry(ctx, registry)
	cert := []byte{1, 1}
	cert = binary.BigEndian.AppendUint32(cert, 0x30)
	cert = append(cert, id[:]...)
	for _, v := range []uint64{3, 7, 1, 1} {
		cert = binary.BigEndian.AppendUint64(cert, v)
	}
	key := make([]byte, 52)
	binary.BigEndian.PutUint32(key, 14)
	key[4] = 1
	cert = append(cert, key...)
	domain := qconDomain(ctx)
	certSig, e := replacement.Sign([]byte("IoTeX-PQ-Subtree-Cert-v1"), append(domain[:], cert...))
	r.NoError(e)
	cert = append(cert, certSig...)
	apply(&candguard.GuardedCandidateOp{Op: candguard.OpPublishSubtreeCert, SubtreeCert: cert}, replacement)
	parsed, e := candguard.ParseCertificate(cert)
	r.NoError(e)
	stored, e := ReadSubtreeCert(sm, id, parsed.ID)
	r.NoError(e)
	r.Equal(cert, stored.Certificate)
	apply(&candguard.GuardedCandidateOp{Op: candguard.OpPublishSubtreeCert, SubtreeCert: cert}, replacement)
	// The same persisted guard is inert immediately before activation.
	before, err := NewCandidateStateManagerWithContext(candidateGuardContext(t, 9), sm)
	r.NoError(err)
	c = before.GetByIdentifier(owner)
	c.Name = "prefork"
	r.NoError(before.Upsert(c))
}

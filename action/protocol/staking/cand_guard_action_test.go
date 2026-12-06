// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/binary"
	"fmt"
	"math/big"
	"sort"
	"sync"
	"testing"

	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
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

type testPollProtocol struct {
	delegates state.CandidateList
}

func (p *testPollProtocol) Handle(context.Context, action.Envelope, protocol.StateManager) (*action.Receipt, error) {
	return nil, nil
}

func (p *testPollProtocol) Delegates(context.Context, protocol.StateReader) (state.CandidateList, error) {
	return p.delegates, nil
}

func (p *testPollProtocol) ReadState(_ context.Context, sr protocol.StateReader, method []byte, _ ...[]byte) ([]byte, uint64, error) {
	h, err := sr.Height()
	if err != nil {
		return nil, 0, err
	}
	return nil, h, errors.New("consensus must not use indexer-backed poll.ReadState")
}

func (p *testPollProtocol) Register(r *protocol.Registry) error {
	return r.Register("poll", p)
}

func (p *testPollProtocol) ForceRegister(r *protocol.Registry) error {
	return r.ForceRegister("poll", p)
}

func (p *testPollProtocol) Name() string { return "poll" }

func qconStageContext(t *testing.T, height, stageA, dual, pure uint64, caller address.Address, reg *protocol.Registry) context.Context {
	ctx := guardTestCtx(t, true, timeBlock, caller)
	g := genesis.MustExtractGenesisContext(ctx)
	g.QConStageABlockHeight = stageA
	g.QConDualBlockHeight = dual
	g.QConPureBlockHeight = pure
	g.DelegateProfileContractAddress = ""
	g.AutoDepositContractAddress = ""
	ctx = genesis.WithGenesisContext(ctx, g)
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: height, BlockTimeStamp: timeBlock})
	ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: caller, GasPrice: big.NewInt(0)})
	if reg != nil {
		ctx = protocol.WithRegistry(ctx, reg)
	}
	return protocol.WithFeatureCtx(ctx)
}

func makeSignedSubtreeCert(t *testing.T, domain [32]byte, id [20]byte, gen, seq, startEpoch, endEpoch uint64, role byte, k *signer.PrivateKey) []byte {
	t.Helper()
	cert := []byte{1, role}
	cert = binary.BigEndian.AppendUint32(cert, uint32(pqcrypto.AlgXMSS16_192))
	cert = append(cert, id[:]...)
	for _, v := range []uint64{gen, seq, startEpoch, endEpoch} {
		cert = binary.BigEndian.AppendUint64(cert, v)
	}
	pk := make([]byte, 52)
	binary.BigEndian.PutUint32(pk, 14)
	pk[4] = byte(seq)
	cert = append(cert, pk...)
	sig, err := k.Sign([]byte(qcon.ContextSubtreeCert), append(append([]byte(nil), domain[:]...), cert...))
	require.NoError(t, err)
	return append(cert, sig...)
}

func TestCandidateGuardActionsPreAndPostFork(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	owner := identityset.Address(1)
	sponsor := identityset.Address(5)
	sm, p, _, _ := initTestStateWithHeight(
		t, ctrl,
		[]*bucketConfig{
			{owner, owner, "1200000000000000000000000", 30, true, true, nil, 0},
			{owner, owner, "1200000000000000000000000", 30, true, false, nil, 0},
		},
		[]*candidateConfig{
			{owner, identityset.Address(7), owner, "cand1"},
		},
		10,
	)
	testdb.AllowRevert(sm.(*mock_chainmanager.MockStateManager))

	for _, addr := range []address.Address{owner, sponsor} {
		acc, err := accountutil.LoadOrCreateAccount(sm, addr)
		r.NoError(err)
		r.NoError(acc.AddBalance(big.NewInt(1e18)))
		r.NoError(accountutil.StoreAccount(sm, addr, acc))
	}

	reg := protocol.NewRegistry()
	r.NoError(rolldpos.NewProtocol(36, 24, 3).Register(reg))

	preCtx := qconStageContext(t, 9, 10, 20, 30, owner, reg)
	postCtx := qconStageContext(t, 10, 10, 20, 30, owner, reg)
	pureCtx := qconStageContext(t, 30, 10, 20, 30, owner, reg)

	root := testGuardKey(t, 21)
	sub := testGuardKey(t, 22)
	id := rawAddress(owner)

	bind := &candguard.BindCandidateGuard{
		CandidateID:        id,
		RootAlgID:          pqcrypto.AlgSLHDSA192s,
		RootPubKey:         root.PublicKey().Bytes(),
		SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
		ConsensusSubRootPK: sub.PublicKey().Bytes(),
	}
	var err error
	bind.AcceptSig, err = root.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qconDomain(postCtx), id, 1, id, bind.RootAlgID, bind.RootPubKey, [64]byte{}))
	r.NoError(err)
	bind.SubRootAcceptSig, err = sub.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(qconDomain(postCtx), id, 1, bind.SubRootAlgID, bind.ConsensusSubRootPK, [64]byte{}))
	r.NoError(err)

	bindAct := action.NewBindCandidateGuard(bind)
	bindGas, err := bindAct.IntrinsicGas()
	r.NoError(err)
	buildEnv := func(payload interface {
		IntrinsicGas() (uint64, error)
		SanityCheck() error
		FillAction(*iotextypes.ActionCore)
	}, nonce, gas uint64) action.Envelope {
		return (&action.EnvelopeBuilder{}).SetNonce(nonce).SetGasLimit(gas).SetGasPrice(big.NewInt(0)).SetAction(payload).Build()
	}
	bindElp := buildEnv(bindAct, 1, bindGas)

	// Pre-fork Validate and Handle must reject all three actions.
	r.ErrorContains(p.Validate(preCtx, bindElp, sm), "disabled")
	_, err = p.Handle(preCtx, bindElp, sm)
	r.ErrorContains(err, "disabled")

	dummyOp := &candguard.GuardedCandidateOp{
		CandidateID:  id,
		Generation:   1,
		Nonce:        0,
		AnchorHeight: 5,
		Deadline:     20,
		Op:           candguard.OpSetVoterRewardOptIn,
		Sig:          make([]byte, pqcrypto.AlgSLHDSA192s.SignatureSize()),
	}
	dummyOp.AnchorHash, _ = testBlockHash(5)
	dummyOpAct := action.NewGuardedCandidateOp(dummyOp)
	opGas, _ := dummyOpAct.IntrinsicGas()
	dummyOpElp := buildEnv(dummyOpAct, 1, opGas)
	r.ErrorContains(p.Validate(preCtx, dummyOpElp, sm), "disabled")
	_, err = p.Handle(preCtx, dummyOpElp, sm)
	r.ErrorContains(err, "disabled")

	dummyCP := &qcon.EpochFinalityCheckpoint{EpochNum: 1, TerminalHeight: 72, TerminalBlockHash: [32]byte{1}}
	for i := 0; i < 17; i++ {
		var s qcon.EpochFinalSigner
		s.CandidateID[0] = byte(i + 1)
		s.Generation = 1
		dummyCP.Signers = append(dummyCP.Signers, s)
	}
	cpAct := action.NewSubmitEpochCheckpoint(dummyCP)
	cpGas, _ := cpAct.IntrinsicGas()
	cpElp := buildEnv(cpAct, 1, cpGas)
	r.ErrorContains(p.Validate(preCtx, cpElp, sm), "disabled")
	_, err = p.Handle(preCtx, cpElp, sm)
	r.ErrorContains(err, "disabled")

	// Post-fork BindCandidateGuard succeeds via Validate + Handle.
	r.NoError(p.Validate(postCtx, bindElp, sm))
	ctxWithNonce := func(base context.Context, caller address.Address, nonce, gas uint64) context.Context {
		return protocol.WithActionCtx(base, protocol.ActionCtx{
			Caller:       caller,
			Nonce:        nonce,
			IntrinsicGas: gas,
			GasPrice:     big.NewInt(0),
		})
	}
	nonces := map[string]uint64{
		owner.String():   0,
		sponsor.String(): 0,
	}
	nextNonce := func(a address.Address) uint64 {
		n := nonces[a.String()]
		nonces[a.String()] = n + 1
		return n
	}
	bindNonce := nextNonce(owner)
	receipt, err := p.Handle(ctxWithNonce(postCtx, owner, bindNonce, bindGas), bindElp, sm)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), receipt.Status)
	r.Len(receipt.Logs(), 1)

	// ReadState("CandidateGuard") roundtrip via 20-byte ID, io1 address, and name.
	for _, arg := range [][]byte{id[:], []byte(owner.String()), []byte("cand1")} {
		rawGuard, h, err := p.ReadState(postCtx, sm, []byte(ReadMethodCandidateGuard), arg)
		r.NoError(err)
		r.Equal(uint64(10), h)
		var rec CandidateGuardRecord
		r.NoError(rec.Deserialize(rawGuard))
		r.Equal(uint64(1), rec.Generation)
		r.Equal(root.PublicKey().Bytes(), rec.RootPubKey)
		r.Equal(sub.PublicKey().Bytes(), rec.ConsensusSubRootPK)
	}

	// Helper to sign and dispatch GuardedCandidateOp through Validate + Handle.
	execOp := func(ctx context.Context, caller address.Address, m *candguard.GuardedCandidateOp, k *signer.PrivateKey) (*action.Receipt, error) {
		g, err := ReadCandidateGuard(sm, id)
		r.NoError(err)
		csm, err := NewCandidateStateManagerWithContext(ctx, sm)
		r.NoError(err)
		cand := csm.GetByIdentifier(idAddr(t, id))
		r.NotNil(cand)
		m.CandidateID = id
		m.Generation = g.Generation
		m.Nonce = g.Nonce
		m.AnchorHeight = 5
		m.AnchorHash, _ = testBlockHash(5)
		m.Deadline = 50
		call, err := candguard.EncodeCall(qconDomain(ctx), rawAddress(cand.Owner), m)
		r.NoError(err)
		m.Sig, err = k.Sign([]byte(candguard.CallContext), call)
		r.NoError(err)
		act := action.NewGuardedCandidateOp(m)
		gas, err := act.IntrinsicGas()
		r.NoError(err)
		n := nonces[caller.String()]
		elp := buildEnv(act, n, gas)
		if err := p.Validate(ctx, elp, sm); err != nil {
			return nil, err
		}
		nonces[caller.String()] = n + 1
		return p.Handle(ctxWithNonce(ctx, caller, n, gas), elp, sm)
	}

	// 1. OpPublishSubtreeCert (two certs, verified via ReadState("CandidateSubtreeCerts")).
	cert1 := makeSignedSubtreeCert(t, qconDomain(postCtx), id, 1, 2, 1, 2, qcon.SignerRoleSubroot, sub)
	rec, err := execOp(postCtx, sponsor, &candguard.GuardedCandidateOp{Op: candguard.OpPublishSubtreeCert, SubtreeCert: cert1, Sponsor: sponsor.Bytes()}, root)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	cert2 := makeSignedSubtreeCert(t, qconDomain(postCtx), id, 1, 1, 1, 2, qcon.SignerRoleRoot, root)
	rec, err = execOp(postCtx, owner, &candguard.GuardedCandidateOp{Op: candguard.OpPublishSubtreeCert, SubtreeCert: cert2}, root)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	certsRaw, _, err := p.ReadState(postCtx, sm, []byte(ReadMethodCandidateSubtreeCerts), id[:])
	r.NoError(err)
	certs, err := DecodeSubtreeCertList(certsRaw)
	r.NoError(err)
	r.Len(certs, 2)
	// Sorted by sequence ascending: seq 1 then seq 2.
	r.Equal(cert2, certs[0].Certificate)
	r.Equal(cert1, certs[1].Certificate)

	// 2. ConsensusCursor ReadState roundtrip.
	parsed1, err := candguard.ParseCertificate(cert1)
	r.NoError(err)
	cursor := &ConsensusCursorRecord{ConsensusCursor: candguard.ConsensusCursor{
		HighestSubtreeSeq:      2,
		CertID:                 parsed1.ID,
		LastFinalizedLeafIndex: 42,
		HasFinalizedLeaf:       true,
	}}
	r.NoError(PutConsensusCursor(sm, id, cursor))
	cursorRaw, _, err := p.ReadState(postCtx, sm, []byte(ReadMethodConsensusCursor), []byte("cand1"))
	r.NoError(err)
	var gotCursor ConsensusCursorRecord
	r.NoError(gotCursor.Deserialize(cursorRaw))
	r.Equal(cursor.ConsensusCursor, gotCursor.ConsensusCursor)

	// 3. OpUpdateProfile (name + reward + BLS, plus QConPure rejection of BLS).
	rec, err = execOp(postCtx, owner, &candguard.GuardedCandidateOp{
		Op:            candguard.OpUpdateProfile,
		Name:          "cand1new",
		RewardAddress: identityset.Address(4).Bytes(),
	}, root)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)
	csmCheck, err := NewCandidateStateManagerWithContext(postCtx, sm)
	r.NoError(err)
	r.Equal("cand1new", csmCheck.GetByIdentifier(idAddr(t, id)).Name)

	_, err = execOp(pureCtx, owner, &candguard.GuardedCandidateOp{
		Op:        candguard.OpUpdateProfile,
		BLSPubKey: bytes.Repeat([]byte{0x11}, 48),
		BLSPop:    bytes.Repeat([]byte{0x22}, 96),
	}, root)
	r.ErrorContains(err, "QConPure")

	// 4. OpSetRewardRouting.
	rec, err = execOp(postCtx, owner, &candguard.GuardedCandidateOp{
		Op: candguard.OpSetRewardRouting,
		RewardRouting: &candguard.RewardRouting{
			RewardAddress:      identityset.Address(4).Bytes(),
			BlockCommissionBps: 250,
			EpochCommissionBps: 500,
		},
	}, root)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	// 5. OpSetConsensusSubRoot.
	sub2 := testGuardKey(t, 23)
	gNow, err := ReadCandidateGuard(sm, id)
	r.NoError(err)
	csmNow, err := NewCandidateStateManagerWithContext(postCtx, sm)
	r.NoError(err)
	candNow := csmNow.GetByIdentifier(idAddr(t, id))
	setSubOp := &candguard.GuardedCandidateOp{
		CandidateID:        id,
		Generation:         gNow.Generation,
		Nonce:              gNow.Nonce,
		AnchorHeight:       5,
		Deadline:           50,
		Op:                 candguard.OpSetConsensusSubRoot,
		SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
		ConsensusSubRootPK: sub2.PublicKey().Bytes(),
		MinSubtreeSeqFloor: 5,
	}
	setSubOp.AnchorHash, _ = testBlockHash(5)
	callBytes, err := candguard.EncodeCall(qconDomain(postCtx), rawAddress(candNow.Owner), setSubOp)
	r.NoError(err)
	setSubOp.Sig, err = root.Sign([]byte(candguard.CallContext), callBytes)
	r.NoError(err)
	setSubOp.SubRootAcceptSig, err = sub2.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(qconDomain(postCtx), id, gNow.Generation+1, setSubOp.SubRootAlgID, setSubOp.ConsensusSubRootPK, sha512.Sum512(callBytes)))
	r.NoError(err)
	setSubAct := action.NewGuardedCandidateOp(setSubOp)
	setSubGas, _ := setSubAct.IntrinsicGas()
	nSub := nextNonce(owner)
	setSubElp := buildEnv(setSubAct, nSub, setSubGas)
	r.NoError(p.Validate(postCtx, setSubElp, sm))
	rec, err = p.Handle(ctxWithNonce(postCtx, owner, nSub, setSubGas), setSubElp, sm)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	// 6. OpRotateRoot.
	root2 := testGuardKey(t, 24)
	gNow, err = ReadCandidateGuard(sm, id)
	r.NoError(err)
	rotOp := &candguard.GuardedCandidateOp{
		CandidateID:  id,
		Generation:   gNow.Generation,
		Nonce:        gNow.Nonce,
		AnchorHeight: 5,
		Deadline:     50,
		Op:           candguard.OpRotateRoot,
		NewRootGuard: &candguard.NewRootGuard{
			RootAlgID:  pqcrypto.AlgSLHDSA192s,
			RootPubKey: root2.PublicKey().Bytes(),
		},
	}
	rotOp.AnchorHash, _ = testBlockHash(5)
	rotCall, err := candguard.EncodeCall(qconDomain(postCtx), rawAddress(candNow.Owner), rotOp)
	r.NoError(err)
	rotOp.Sig, err = root.Sign([]byte(candguard.CallContext), rotCall)
	r.NoError(err)
	rotOp.NewRootGuard.AcceptSig, err = root2.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qconDomain(postCtx), id, gNow.Generation+1, rawAddress(candNow.Owner), rotOp.NewRootGuard.RootAlgID, rotOp.NewRootGuard.RootPubKey, sha512.Sum512(rotCall)))
	r.NoError(err)
	rotAct := action.NewGuardedCandidateOp(rotOp)
	rotGas, _ := rotAct.IntrinsicGas()
	nRot := nextNonce(owner)
	rotElp := buildEnv(rotAct, nRot, rotGas)
	r.NoError(p.Validate(postCtx, rotElp, sm))
	rec, err = p.Handle(ctxWithNonce(postCtx, owner, nRot, rotGas), rotElp, sm)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	// Tampered signature with new root fails with ErrGuardSignature receipt (not block abort).
	badOp := *rotOp
	badOp.Op = candguard.OpSetVoterRewardOptIn
	badOp.NewRootGuard = nil
	badOp.Generation = gNow.Generation + 1
	badOp.Nonce = gNow.Nonce + 1
	badCall, err := candguard.EncodeCall(qconDomain(postCtx), rawAddress(candNow.Owner), &badOp)
	r.NoError(err)
	badOp.Sig, err = root2.Sign([]byte(candguard.CallContext), badCall)
	r.NoError(err)
	badOp.Sig[0] ^= 1
	badAct := action.NewGuardedCandidateOp(&badOp)
	badGas, _ := badAct.IntrinsicGas()
	nBad := nextNonce(owner)
	rec, err = p.Handle(ctxWithNonce(postCtx, owner, nBad, badGas), buildEnv(badAct, nBad, badGas), sm)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrGuardSignature), rec.Status)

	// 7. OpDeactivate (request + scheduled confirm) and OpActivateSelfStake.
	rec, err = execOp(postCtx, owner, &candguard.GuardedCandidateOp{Op: candguard.OpDeactivate, DeactivateOp: 0}, root2)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	csmSched, err := NewCandidateStateManagerWithContext(postCtx, sm)
	r.NoError(err)
	schedCand := csmSched.GetByIdentifier(idAddr(t, id))
	schedCand.DeactivatedAt = 10
	r.NoError(upsertCandidateSchedule(csmSched, schedCand))

	rec, err = execOp(postCtx, owner, &candguard.GuardedCandidateOp{Op: candguard.OpDeactivate, DeactivateOp: 1}, root2)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	rec, err = execOp(postCtx, owner, &candguard.GuardedCandidateOp{Op: candguard.OpActivateSelfStake, SelfStakeBucketIndex: 1}, root2)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	// 8. OpTransferOwnership updates the owner seen across subsequent Handle calls.
	newOwner := identityset.Address(8)
	rec, err = execOp(postCtx, owner, &candguard.GuardedCandidateOp{Op: candguard.OpTransferOwnership, NewOwner: newOwner.Bytes()}, root2)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)
	csmAfterXfer, err := NewCandidateStateManagerWithContext(postCtx, sm)
	r.NoError(err)
	r.True(address.Equal(newOwner, csmAfterXfer.GetByIdentifier(idAddr(t, id)).Owner))
}

func idAddr(t *testing.T, id [20]byte) address.Address {
	t.Helper()
	a, err := address.FromBytes(id[:])
	require.NoError(t, err)
	return a
}

func TestSubmitEpochCheckpointAction(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)

	var bktCfgs []*bucketConfig
	var candCfgs []*candidateConfig
	for i := 0; i < 24; i++ {
		owner := identityset.Address(i)
		bktCfgs = append(bktCfgs, &bucketConfig{owner, owner, "1200000000000000000000000", 30, true, true, nil, 0})
		candCfgs = append(candCfgs, &candidateConfig{owner, owner, owner, fmt.Sprintf("cand%02d", i)})
	}
	// Epoch 1 with numDelegates=24, numSubEpochs=3 ends at height 72. Test at height 73.
	sm, p, _, _ := initTestStateWithHeight(t, ctrl, bktCfgs, candCfgs, 73)
	testdb.AllowRevert(sm.(*mock_chainmanager.MockStateManager))

	caller := identityset.Address(0)
	acc, err := accountutil.LoadOrCreateAccount(sm, caller)
	r.NoError(err)
	r.NoError(acc.AddBalance(big.NewInt(1e18)))
	r.NoError(accountutil.StoreAccount(sm, caller, acc))

	var delegates state.CandidateList
	for i := 0; i < 24; i++ {
		addr := identityset.Address(i).String()
		delegates = append(delegates, &state.Candidate{
			Identity:      addr,
			Address:       addr,
			Votes:         big.NewInt(int64(100 - i)),
			RewardAddress: addr,
		})
	}
	reg := protocol.NewRegistry()
	r.NoError(rolldpos.NewProtocol(36, 24, 3).Register(reg))
	r.NoError((&testPollProtocol{delegates: delegates}).Register(reg))

	ctx := qconStageContext(t, 73, 10, 50, 100, caller, reg)
	csm, err := NewCandidateStateManagerWithContext(ctx, sm)
	r.NoError(err)

	subKeys := make([]*signer.PrivateKey, 24)
	rootKeys := make([]*signer.PrivateKey, 24)
	binds := make([]*candguard.BindCandidateGuard, 24)
	bindErrs := make([]error, 24)
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			root := testGuardKey(t, byte(40+i))
			sub := testGuardKey(t, byte(80+i))
			rootKeys[i] = root
			subKeys[i] = sub
			id := rawAddress(identityset.Address(i))
			bind := &candguard.BindCandidateGuard{
				CandidateID:        id,
				RootAlgID:          pqcrypto.AlgSLHDSA192s,
				RootPubKey:         root.PublicKey().Bytes(),
				SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
				ConsensusSubRootPK: sub.PublicKey().Bytes(),
			}
			var e error
			bind.AcceptSig, e = root.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qconDomain(ctx), id, 1, id, bind.RootAlgID, bind.RootPubKey, [64]byte{}))
			if e != nil {
				bindErrs[i] = e
				return
			}
			bind.SubRootAcceptSig, e = sub.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(qconDomain(ctx), id, 1, bind.SubRootAlgID, bind.ConsensusSubRootPK, [64]byte{}))
			if e != nil {
				bindErrs[i] = e
				return
			}
			binds[i] = bind
		}(i)
	}
	wg.Wait()
	for i := 0; i < 24; i++ {
		r.NoError(bindErrs[i])
		_, err = p.ApplyBindCandidateGuard(protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: identityset.Address(i), GasPrice: big.NewInt(0)}), csm, binds[i])
		r.NoError(err)
	}

	signCheckpoint := func(targetCtx context.Context, target *qcon.EpochFinalityCheckpoint) {
		signers := make([]qcon.EpochFinalSigner, 17)
		signErrs := make([]error, 17)
		var swg sync.WaitGroup
		for i := 0; i < 17; i++ {
			swg.Add(1)
			go func(i int) {
				defer swg.Done()
				signers[i], signErrs[i] = qcon.SignEpochFinal(qconDomain(targetCtx), target, rawAddress(identityset.Address(i)), 1, subKeys[i])
			}(i)
		}
		swg.Wait()
		for i := 0; i < 17; i++ {
			r.NoError(signErrs[i])
		}
		sort.Slice(signers, func(i, j int) bool {
			return string(signers[i].CandidateID[:]) < string(signers[j].CandidateID[:])
		})
		target.Signers = signers
	}

	termHash, err := testBlockHash(72)
	r.NoError(err)
	cp := &qcon.EpochFinalityCheckpoint{
		EpochNum:               1,
		TerminalHeight:         72,
		TerminalBlockHash:      termHash,
		EpochStateCommitment:   [32]byte{0xaa},
		NextEpochCommitteeRoot: [32]byte{0xbb},
	}
	signCheckpoint(ctx, cp)

	cpAct := action.NewSubmitEpochCheckpoint(cp)
	cpGas, err := cpAct.IntrinsicGas()
	r.NoError(err)
	nonce := uint64(0)
	nextNonce := func() uint64 {
		n := nonce
		nonce++
		return n
	}

	// Missing frozen committee snapshot fails cleanly with ErrGuardMismatch.
	nMissing := nextNonce()
	elpMissing := (&action.EnvelopeBuilder{}).SetNonce(nMissing).SetGasLimit(cpGas).SetGasPrice(big.NewInt(0)).SetAction(cpAct).Build()
	recMissing, err := p.Handle(protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: caller, Nonce: nMissing, IntrinsicGas: cpGas, GasPrice: big.NewInt(0)}), elpMissing, sm)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrGuardMismatch), recMissing.Status)

	// Freeze epoch 1 committee at height 2 (> epoch 1 startHeight 1) from consensus state.
	ctxEpoch1 := qconStageContext(t, 2, 1, 50, 100, caller, reg)
	r.NoError(p.CreatePreStates(ctxEpoch1, sm))
	frozen1, err := ReadEpochCommittee(sm, 1)
	r.NoError(err)
	var roundtrip EpochCommitteeRecord
	frozenRaw, err := frozen1.Serialize()
	r.NoError(err)
	r.NoError(roundtrip.Deserialize(frozenRaw))
	r.Equal(*frozen1, roundtrip)

	// Delegate 0 rotates its ConsensusSubRootPK to generation 2 during epoch 1 (height 10)
	// AFTER epoch 1's snapshot was frozen; epoch 1 checkpoint verification must still use
	// the immutable epoch 1 snapshot (gen 1) and epoch 2 will pick up gen 2.
	ctxRot := qconStageContext(t, 10, 1, 50, 100, caller, reg)
	rotatedSub0 := testGuardKey(t, 150)
	rotSubOp := &candguard.GuardedCandidateOp{
		CandidateID:        rawAddress(identityset.Address(0)),
		Generation:         1,
		Nonce:              0,
		AnchorHeight:       5,
		Deadline:           100,
		Op:                 candguard.OpSetConsensusSubRoot,
		SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
		ConsensusSubRootPK: rotatedSub0.PublicKey().Bytes(),
		MinSubtreeSeqFloor: 1,
	}
	rotSubOp.AnchorHash, _ = testBlockHash(5)
	rotSubCall, err := candguard.EncodeCall(qconDomain(ctxRot), rawAddress(identityset.Address(0)), rotSubOp)
	r.NoError(err)
	rotSubOp.Sig, err = rootKeys[0].Sign([]byte(candguard.CallContext), rotSubCall)
	r.NoError(err)
	rotSubOp.SubRootAcceptSig, err = rotatedSub0.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(qconDomain(ctxRot), rotSubOp.CandidateID, 2, rotSubOp.SubRootAlgID, rotSubOp.ConsensusSubRootPK, sha512.Sum512(rotSubCall)))
	r.NoError(err)
	rotSubAct := action.NewGuardedCandidateOp(rotSubOp)
	rotSubGas, err := rotSubAct.IntrinsicGas()
	r.NoError(err)
	nRotSub := nextNonce()
	recRot, err := p.Handle(
		protocol.WithActionCtx(ctxRot, protocol.ActionCtx{Caller: caller, Nonce: nRotSub, IntrinsicGas: rotSubGas, GasPrice: big.NewInt(0)}),
		(&action.EnvelopeBuilder{}).SetNonce(nRotSub).SetGasLimit(rotSubGas).SetGasPrice(big.NewInt(0)).SetAction(rotSubAct).Build(),
		sm,
	)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), recRot.Status)

	// Checkpoint for epoch 1 signed with post-rotation generation 2 key must be rejected.
	wrongGenCP := *cp
	wrongGenCP.Signers = append([]qcon.EpochFinalSigner(nil), cp.Signers...)
	gen2Sig0, err := qcon.SignEpochFinal(qconDomain(ctx), &wrongGenCP, rawAddress(identityset.Address(0)), 2, rotatedSub0)
	r.NoError(err)
	for i := range wrongGenCP.Signers {
		if wrongGenCP.Signers[i].CandidateID == gen2Sig0.CandidateID {
			wrongGenCP.Signers[i] = gen2Sig0
			break
		}
	}
	wrongGenAct := action.NewSubmitEpochCheckpoint(&wrongGenCP)
	wrongGenGas, _ := wrongGenAct.IntrinsicGas()
	nWrongGen := nextNonce()
	recWrongGen, err := p.Handle(
		protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: caller, Nonce: nWrongGen, IntrinsicGas: wrongGenGas, GasPrice: big.NewInt(0)}),
		(&action.EnvelopeBuilder{}).SetNonce(nWrongGen).SetGasLimit(wrongGenGas).SetGasPrice(big.NewInt(0)).SetAction(wrongGenAct).Build(),
		sm,
	)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrGuardSignature), recWrongGen.Status)

	nSubmit := nextNonce()
	elp := (&action.EnvelopeBuilder{}).SetNonce(nSubmit).SetGasLimit(cpGas).SetGasPrice(big.NewInt(0)).SetAction(cpAct).Build()
	r.NoError(p.Validate(ctx, elp, sm))

	handleCtx := protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: caller, Nonce: nSubmit, IntrinsicGas: cpGas, GasPrice: big.NewInt(0)})
	rec, err := p.Handle(handleCtx, elp, sm)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)
	r.Len(rec.Logs(), 1)

	// ReadState("EpochCheckpoint") via decimal string and 8-byte big-endian uint64.
	gotEpoch10M, err := parseEpochArg([]byte("10000000"))
	r.NoError(err)
	r.Equal(uint64(10_000_000), gotEpoch10M)
	gotEpoch10MBE, err := parseEpochArg(binary.BigEndian.AppendUint64(nil, 10_000_000))
	r.NoError(err)
	r.Equal(uint64(10_000_000), gotEpoch10MBE)
	var epochBE [8]byte
	binary.BigEndian.PutUint64(epochBE[:], 1)
	for _, arg := range [][]byte{[]byte("1"), epochBE[:]} {
		gotRaw, h, err := p.ReadState(ctx, sm, []byte(ReadMethodEpochCheckpoint), arg)
		r.NoError(err)
		r.Equal(uint64(73), h)
		var stored StoredEpochCheckpoint
		r.NoError(stored.Deserialize(gotRaw))
		var decoded qcon.EpochFinalityCheckpoint
		r.NoError(decoded.UnmarshalBinary(stored.Checkpoint))
		r.Equal(*cp, decoded)
	}

	// Idempotent resubmission succeeds.
	nIdem := nextNonce()
	elp2 := (&action.EnvelopeBuilder{}).SetNonce(nIdem).SetGasLimit(cpGas).SetGasPrice(big.NewInt(0)).SetAction(cpAct).Build()
	rec2, err := p.Handle(protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: caller, Nonce: nIdem, IntrinsicGas: cpGas, GasPrice: big.NewInt(0)}), elp2, sm)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec2.Status)

	// Conflicting checkpoint for epoch 1 is rejected with ErrGuardMismatch.
	conflict := *cp
	conflict.EpochStateCommitment = [32]byte{0xcc}
	conflict.Signers = nil
	signCheckpoint(ctx, &conflict)
	conflictAct := action.NewSubmitEpochCheckpoint(&conflict)
	conflictGas, _ := conflictAct.IntrinsicGas()
	nConflict := nextNonce()
	rec3, err := p.Handle(
		protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: caller, Nonce: nConflict, IntrinsicGas: conflictGas, GasPrice: big.NewInt(0)}),
		(&action.EnvelopeBuilder{}).SetNonce(nConflict).SetGasLimit(conflictGas).SetGasPrice(big.NewInt(0)).SetAction(conflictAct).Build(),
		sm,
	)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrGuardMismatch), rec3.Status)

	// Freeze epoch 2 committee at height 74 (> epoch 2 startHeight 73), picking up delegate 0's generation 2 key.
	ctxEpoch2 := qconStageContext(t, 74, 1, 50, 100, caller, reg)
	r.NoError(p.CreatePreStates(ctxEpoch2, sm))

	// Checkpoint for epoch 2 signed with stale generation-1 key for delegate 0 fails with ErrGuardSignature.
	ctx145 := qconStageContext(t, 145, 1, 50, 100, caller, reg)
	staleCP := &qcon.EpochFinalityCheckpoint{
		EpochNum:               2,
		TerminalHeight:         144,
		TerminalBlockHash:      [32]byte{0xdd},
		EpochStateCommitment:   [32]byte{0xee},
		NextEpochCommitteeRoot: [32]byte{0xff},
	}
	staleCP.TerminalBlockHash, _ = testBlockHash(144)
	signCheckpoint(ctx145, staleCP)
	staleAct := action.NewSubmitEpochCheckpoint(staleCP)
	staleGas, _ := staleAct.IntrinsicGas()
	nStale := nextNonce()
	rec4, err := p.Handle(
		protocol.WithActionCtx(ctx145, protocol.ActionCtx{Caller: caller, Nonce: nStale, IntrinsicGas: staleGas, GasPrice: big.NewInt(0)}),
		(&action.EnvelopeBuilder{}).SetNonce(nStale).SetGasLimit(staleGas).SetGasPrice(big.NewInt(0)).SetAction(staleAct).Build(),
		sm,
	)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrGuardSignature), rec4.Status)
}

func TestEpochCommitteeSnapshotWithoutNativeStakingCandidate(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	sm, p, _, _ := initTestStateWithHeight(t, ctrl, nil, nil, 2)
	testdb.AllowRevert(sm.(*mock_chainmanager.MockStateManager))

	var delegates state.CandidateList
	for i := 0; i < 24; i++ {
		op := identityset.Address(i).String()
		delegates = append(delegates, &state.Candidate{
			Address:       op,
			Votes:         big.NewInt(100),
			RewardAddress: op,
		})
	}
	reg := protocol.NewRegistry()
	r.NoError(rolldpos.NewProtocol(36, 24, 3).Register(reg))
	r.NoError((&testPollProtocol{delegates: delegates}).Register(reg))

	ctx := qconStageContext(t, 2, 1, 50, 100, identityset.Address(0), reg)
	r.NoError(p.CreatePreStates(ctx, sm))

	rec, err := ReadEpochCommittee(sm, 1)
	r.NoError(err)
	r.Len(rec.Members, 24)
	r.False(rec.Members[0].HasGuard)
	r.Equal(rawAddress(identityset.Address(0)), rec.Members[0].CandidateID)
	_, err = rec.toCommitteeSnapshot()
	r.ErrorIs(err, candguard.ErrCandidateNotGuarded)
}

func TestSlashGuardedCandidateAndProtectedBucket(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	owner := identityset.Address(1)
	sm, p, _, _ := initTestStateWithHeight(
		t, ctrl,
		[]*bucketConfig{
			{owner, owner, "2000000000000000000000000", 30, true, true, nil, 0},
		},
		[]*candidateConfig{
			{owner, owner, owner, "cand0"},
		},
		10,
	)
	testdb.AllowRevert(sm.(*mock_chainmanager.MockStateManager))

	reg := protocol.NewRegistry()
	r.NoError(rolldpos.NewProtocol(36, 24, 3).Register(reg))
	ctx := qconStageContext(t, 10, 10, 20, 30, owner, reg)

	root := testGuardKey(t, 31)
	sub := testGuardKey(t, 32)
	id := rawAddress(owner)
	bind := &candguard.BindCandidateGuard{
		CandidateID:        id,
		RootAlgID:          pqcrypto.AlgSLHDSA192s,
		RootPubKey:         root.PublicKey().Bytes(),
		SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
		ConsensusSubRootPK: sub.PublicKey().Bytes(),
	}
	var err error
	bind.AcceptSig, err = root.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qconDomain(ctx), id, 1, id, bind.RootAlgID, bind.RootPubKey, [64]byte{}))
	r.NoError(err)
	bind.SubRootAcceptSig, err = sub.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(qconDomain(ctx), id, 1, bind.SubRootAlgID, bind.ConsensusSubRootPK, [64]byte{}))
	r.NoError(err)

	bindAct := action.NewBindCandidateGuard(bind)
	bindGas, err := bindAct.IntrinsicGas()
	r.NoError(err)
	bindElp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasLimit(bindGas).SetGasPrice(big.NewInt(0)).SetAction(bindAct).Build()
	r.NoError(p.Validate(ctx, bindElp, sm))
	rec, err := p.Handle(ctx, bindElp, sm)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)

	// User-level PutState reduction of the protected self-stake bucket remains blocked.
	csm, err := NewCandidateStateManagerWithContext(ctx, sm)
	r.NoError(err)
	bkt, err := csm.NativeBucket(0)
	r.NoError(err)
	tampered := *bkt
	tampered.StakedAmount = new(big.Int).Sub(bkt.StakedAmount, big.NewInt(1))
	_, err = csm.(*candSM).PutState(&tampered, nativeBucketStateOpts(0)...)
	r.ErrorIs(err, candguard.ErrCandidateGuarded)

	// Protocol-initiated unproductive delegate slashing must succeed on a guarded candidate.
	slashAmt, ok := new(big.Int).SetString("16000000000000000000", 10)
	r.True(ok)
	r.NoError(p.SlashCandidateByID(ctx, sm, owner, slashAmt))
	afterBkt, err := csm.NativeBucket(0)
	r.NoError(err)
	r.Equal(0, new(big.Int).Sub(bkt.StakedAmount, slashAmt).Cmp(afterBkt.StakedAmount))
	afterCand := csm.GetByIdentifier(owner)
	r.Equal(afterBkt.StakedAmount.String(), afterCand.SelfStake.String())
}

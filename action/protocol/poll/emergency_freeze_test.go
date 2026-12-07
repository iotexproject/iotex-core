// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package poll

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha512"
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
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/action/protocol/vote"
	"github.com/iotexproject/iotex-core/v2/action/protocol/vote/candidatesutil"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
	"github.com/iotexproject/iotex-core/v2/testutil/testdb"
)

func TestEmergencyElectionFreezeCommitteeProtection(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)

	g := genesis.TestDefault()
	g.ToBeEnabledBlockHeight = 1
	testutil.NormalizeGenesisHeights(&g.Blockchain)
	g.NumDelegates = 24
	g.NumCandidateDelegates = 24
	g.NumSubEpochs = 3
	g.DardanellesNumSubEpochs = 3
	g.WakeNumSubEpochs = 3
	g.GreenlandBlockHeight = 1
	g.EasterBlockHeight = 1
	g.HawaiiBlockHeight = 1000
	g.QConStageABlockHeight = 10
	g.QConDualBlockHeight = 15
	g.QConPureBlockHeight = 1000
	g.VoteWeightCalConsts = genesis.VoteWeightCalConsts{
		DurationLg: 1.2,
		AutoStake:  1,
		SelfStake:  1.06,
	}
	g.BootstrapCandidates = make([]genesis.BootstrapCandidate, 0, 24)
	for i := 0; i < 24; i++ {
		addr := identityset.Address(i).String()
		g.BootstrapCandidates = append(g.BootstrapCandidates, genesis.BootstrapCandidate{
			OwnerAddress:      addr,
			OperatorAddress:   addr,
			RewardAddress:     addr,
			Name:              fmt.Sprintf("del%02d", i),
			SelfStakingTokens: "2500000000000000000000000",
		})
	}

	sm := testdb.NewMockStateManagerWithoutHeightFunc(ctrl)
	testdb.AllowRevert(sm)
	curHeight := uint64(0)
	sm.EXPECT().Height().DoAndReturn(func() (uint64, error) { return curHeight, nil }).AnyTimes()

	reg := protocol.NewRegistry()
	rp := rolldpos.NewProtocol(36, 24, 3) // Epoch 1: [1..72], midpoint = 37
	r.NoError(rp.Register(reg))

	stkProto, err := staking.NewProtocol(
		staking.HelperCtx{
			BlockInterval: func(uint64) time.Duration { return 5 * time.Second },
			DepositGas: func(context.Context, protocol.StateManager, *big.Int, ...protocol.DepositOption) ([]*action.TransactionLog, error) {
				return nil, nil
			},
		},
		&staking.BuilderConfig{
			Staking:                       g.Staking,
			PersistStakingPatchBlock:      math.MaxUint64,
			SkipContractStakingViewHeight: math.MaxUint64,
			Revise:                        staking.ReviseConfig{VoteWeight: g.Staking.VoteWeightCalConsts},
		},
		nil, nil, nil, nil,
	)
	r.NoError(err)

	sh, err := NewSlasher(
		nil,
		candidatesutil.CandidatesFromDB,
		candidatesutil.ProbationListFromDB,
		candidatesutil.UnproductiveDelegateFromDB,
		nil,
		24, 24, 50, 1, 10, 90,
	)
	r.NoError(err)
	threshold, ok := new(big.Int).SetString(g.ScoreThreshold, 10)
	r.True(ok)
	pollProto, err := newNativeStakingV2(nil, sh, threshold, stkProto)
	r.NoError(err)
	r.NoError(pollProto.Register(reg))

	anchorH := uint64(5)
	anchorHash := hash.Hash256b([]byte("poll-b1-anchor-5"))
	makeCtx := func(h uint64, caller address.Address) context.Context {
		ctx := genesis.WithGenesisContext(context.Background(), g)
		ctx = protocol.WithRegistry(ctx, reg)
		ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{
			ChainID: 1,
			Tip:     protocol.TipInfo{Height: h, Timestamp: time.Unix(1700000000+int64(h*5), 0)},
			GetBlockHash: func(bh uint64) (hash.Hash256, error) {
				if bh == anchorH {
					return anchorHash, nil
				}
				return hash.ZeroHash256, nil
			},
		})
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
			BlockHeight:    h,
			BlockTimeStamp: time.Unix(1700000000+int64(h*5), 0),
			Producer:       identityset.Address(0),
		})
		ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: caller, GasPrice: big.NewInt(0)})
		ctx = protocol.WithFeatureCtx(ctx)
		return protocol.WithFeatureWithHeightCtx(ctx)
	}

	// Fund accounts for Alice (24), Bob (25), Mallory (28).
	alice := identityset.Address(24)
	bob := identityset.Address(25)
	mallory := identityset.Address(28)
	fund := func(addr address.Address, amtStr string) {
		acct, ferr := accountutil.LoadOrCreateAccount(sm, addr)
		r.NoError(ferr)
		amt, valid := new(big.Int).SetString(amtStr, 10)
		r.True(valid)
		r.NoError(acct.AddBalance(amt))
		r.NoError(accountutil.StoreAccount(sm, addr, acct))
	}
	fund(alice, "5000000000000000000000000")
	fund(bob, "5000000000000000000000000")
	fund(mallory, "200000000000000000000000000")

	// Genesis + start staking/poll at block 0 and block 1 pre-states.
	ctx0 := makeCtx(0, identityset.Address(0))
	v, err := stkProto.Start(ctx0, sm)
	r.NoError(err)
	if pv, ok := v.(protocol.View); ok {
		r.NoError(sm.WriteView("staking", pv))
	}
	r.NoError(stkProto.CreateGenesisStates(ctx0, sm))
	r.NoError(pollProto.CreateGenesisStates(ctx0, sm))

	curHeight = 1
	r.NoError(stkProto.CreatePreStates(makeCtx(1, identityset.Address(0)), sm))
	r.NoError(pollProto.(protocol.PreStatesCreator).CreatePreStates(makeCtx(1, identityset.Address(0)), sm))
	nxtProbKey := candidatesutil.ConstructKey(candidatesutil.NxtProbationKey)
	_, err = sm.PutState(vote.NewProbationList(90), protocol.KeyOption(nxtProbKey[:]), protocol.NamespaceOption(protocol.SystemNamespace))
	r.NoError(err)
	curProbKey := candidatesutil.ConstructKey(candidatesutil.CurProbationKey)
	_, err = sm.PutState(vote.NewProbationList(90), protocol.KeyOption(curProbKey[:]), protocol.NamespaceOption(protocol.SystemNamespace))
	r.NoError(err)

	nonces := map[string]uint64{}
	execStaking := func(h uint64, caller address.Address, act interface {
		action.Action
		IntrinsicGas() (uint64, error)
		FillAction(*iotextypes.ActionCore)
	}) *action.Receipt {
		curHeight = h
		gas, gerr := act.IntrinsicGas()
		r.NoError(gerr)
		n := nonces[caller.String()]
		runCtx := protocol.WithActionCtx(makeCtx(h, caller), protocol.ActionCtx{Caller: caller, Nonce: n, IntrinsicGas: gas, GasPrice: big.NewInt(0)})
		elp := (&action.EnvelopeBuilder{}).SetNonce(n).SetGasLimit(gas).SetGasPrice(big.NewInt(0)).SetAction(act).Build()
		r.NoError(stkProto.Validate(runCtx, elp, sm))
		nonces[caller.String()] = n + 1
		rec, herr := stkProto.Handle(runCtx, elp, sm)
		r.NoError(herr)
		r.Equal(uint64(iotextypes.ReceiptStatus_Success), rec.Status)
		return rec
	}

	// Pre-trigger (h=8): Alice stakes 600k IOTX on del01 (bucket 24), Bob stakes 500k IOTX on del01 (bucket 25).
	stkAlice, err := action.NewCreateStake("del01", "600000000000000000000000", 0, true, nil)
	r.NoError(err)
	execStaking(8, alice, stkAlice)
	stkBob, err := action.NewCreateStake("del01", "500000000000000000000000", 0, true, nil)
	r.NoError(err)
	execStaking(8, bob, stkBob)

	// Guard delegates 0..11 with SLH-DSA Root+SubRoot at h=10, and Alice's bucket 24 with PQ BucketGuard at h=10.
	qDomain := candguard.QConDomain(1, g.Hash())
	bDomain := bucketguard.NewDomain(1, g.Hash())
	roots := make([]*signer.PrivateKey, 12)
	subs := make([]*signer.PrivateKey, 12)
	for i := 0; i < 12; i++ {
		owner := identityset.Address(i)
		var cid [20]byte
		copy(cid[:], owner.Bytes())
		root, rerr := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{byte(10 + i)}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
		r.NoError(rerr)
		sub, serr := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{byte(60 + i)}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
		r.NoError(serr)
		roots[i] = root
		subs[i] = sub
		bind := &candguard.BindCandidateGuard{
			CandidateID: cid, RootAlgID: pqcrypto.AlgSLHDSA192s, RootPubKey: root.PublicKey().Bytes(),
			SubRootAlgID: pqcrypto.AlgSLHDSA192s, ConsensusSubRootPK: sub.PublicKey().Bytes(),
		}
		bind.AcceptSig, err = root.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qDomain, cid, 1, cid, bind.RootAlgID, bind.RootPubKey, [64]byte{}))
		r.NoError(err)
		bind.SubRootAcceptSig, err = sub.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(qDomain, cid, 1, bind.SubRootAlgID, bind.ConsensusSubRootPK, [64]byte{}))
		r.NoError(err)
		execStaking(10, owner, action.NewBindCandidateGuard(bind))
	}

	aliceKey, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{99}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
	r.NoError(err)
	aliceBindSig, err := aliceKey.Sign([]byte(bucketguard.AcceptContext), bucketguard.EncodeAccept(bDomain, 24, 1, alice, aliceKey.PublicKey().Alg(), aliceKey.PublicKey().Bytes(), [bucketguard.CallHashLen]byte{}))
	r.NoError(err)
	execStaking(10, alice, action.NewBindBucketGuard(&bucketguard.BindBucketGuard{
		BucketIndex: 24, AlgID: aliceKey.PublicKey().Alg(), PublicKey: aliceKey.PublicKey().Bytes(), AcceptSig: aliceBindSig,
	}))

	// Height 20: Trigger EmergencyElectionFreeze via 17/24 committee quorum (12 PQ SubRoot + 5 ECDSA operator fallback).
	curHeight = 20
	r.NoError(stkProto.CreatePreStates(makeCtx(20, alice), sm))
	commRec, err := staking.ReadEpochCommittee(sm, 1)
	r.NoError(err)
	memberIDs := make([][20]byte, len(commRec.Members))
	for i := range commRec.Members {
		memberIDs[i] = commRec.Members[i].CandidateID
	}
	setHash := candguard.EpochCommitteeSetHash(1, 1, memberIDs)
	transcript := candguard.EncodeEmergencyElectionFreezeTranscript(1, 1, setHash, 1, 1)
	digest := hash.Hash256b(transcript)

	signers := make([]candguard.EmergencyFreezeSigner, 0, 17)
	for i := 0; i < 17; i++ {
		var cid [20]byte
		copy(cid[:], identityset.Address(i).Bytes())
		if i < 12 {
			sig, serr := subs[i].Sign([]byte(candguard.EmergencyElectionFreezeContext), transcript)
			r.NoError(serr)
			signers = append(signers, candguard.EmergencyFreezeSigner{CandidateID: cid, Role: candguard.EmergencyFreezeRoleSubRoot, Signature: sig})
		} else {
			sk := identityset.PrivateKey(i).EcdsaPrivateKey().(*ecdsa.PrivateKey)
			sig, serr := crypto.Sign(digest[:], sk)
			r.NoError(serr)
			signers = append(signers, candguard.EmergencyFreezeSigner{CandidateID: cid, Role: candguard.EmergencyFreezeRoleECDSA, Signature: sig})
		}
	}
	sort.Slice(signers, func(i, j int) bool { return bytes.Compare(signers[i].CandidateID[:], signers[j].CandidateID[:]) < 0 })
	freezeBytes, err := (&candguard.EmergencyElectionFreezePayload{
		CommitteeEpoch: 1, SetHash: setHash, TriggerEpoch: 1, Nonce: 1, Signers: signers,
	}).MarshalBinary()
	r.NoError(err)
	execStaking(20, alice, action.NewGuardedCandidateOp(&candguard.GuardedCandidateOp{
		Op: candguard.OpEmergencyElectionFreeze, FreezePayload: freezeBytes,
	}))

	// Height 21 (post-freeze):
	// 1) Mallory registers with 50M IOTX via ECDSA AND binds a post-freeze CandidateGuard (BoundHeight=21 >= 20).
	regMal, err := action.NewCandidateRegister("mallory", mallory.String(), mallory.String(), mallory.String(), "50000000000000000000000000", 100, true, nil)
	r.NoError(err)
	execStaking(21, mallory, regMal)

	var malCID [20]byte
	copy(malCID[:], mallory.Bytes())
	malRoot, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{201}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
	r.NoError(err)
	malSub, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{202}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
	r.NoError(err)
	malBind := &candguard.BindCandidateGuard{
		CandidateID: malCID, RootAlgID: pqcrypto.AlgSLHDSA192s, RootPubKey: malRoot.PublicKey().Bytes(),
		SubRootAlgID: pqcrypto.AlgSLHDSA192s, ConsensusSubRootPK: malSub.PublicKey().Bytes(),
	}
	malBind.AcceptSig, err = malRoot.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qDomain, malCID, 1, malCID, malBind.RootAlgID, malBind.RootPubKey, [64]byte{}))
	r.NoError(err)
	malBind.SubRootAcceptSig, err = malSub.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(qDomain, malCID, 1, malBind.SubRootAlgID, malBind.ConsensusSubRootPK, [64]byte{}))
	r.NoError(err)
	execStaking(21, mallory, action.NewBindCandidateGuard(malBind))

	// 2) Compromised ECDSA voter Bob moves bucket 25 (del01 -> mallory).
	execStaking(21, bob, action.NewChangeCandidate("mallory", 25, nil))

	// 3) Pre-trigger PQ voter Alice rotates her BucketGuard PQ key (BoundHeight=22 >= 20)
	//    and then moves bucket 24 (del01 -> del03) via the rotated PQ key!
	aliceRotKey, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{149}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
	r.NoError(err)
	bgAlice, err := staking.ReadBucketGuard(sm, 24)
	r.NoError(err)
	aliceRotOp := &bucketguard.GuardedBucketOp{
		BucketIndex: 24, Generation: bgAlice.Generation, Nonce: bgAlice.Nonce,
		AnchorHeight: anchorH, AnchorHash: anchorHash[:], Deadline: 50,
		Op: bucketguard.OpRotate,
		NewGuard: &bucketguard.NewGuard{
			AlgID:     aliceRotKey.PublicKey().Alg(),
			PublicKey: aliceRotKey.PublicKey().Bytes(),
		},
	}
	rotCall := bucketguard.EncodeCall(bDomain, alice, aliceRotOp)
	aliceRotOp.Sig, err = aliceKey.Sign([]byte(bucketguard.CallContext), rotCall)
	r.NoError(err)
	aliceRotOp.NewGuard.AcceptSig, err = aliceRotKey.Sign([]byte(bucketguard.AcceptContext), bucketguard.EncodeAccept(bDomain, 24, bgAlice.Generation+1, alice, aliceRotKey.PublicKey().Alg(), aliceRotKey.PublicKey().Bytes(), sha512.Sum512(rotCall)))
	r.NoError(err)
	execStaking(22, alice, action.NewGuardedBucketOp(aliceRotOp))

	bgAlice, err = staking.ReadBucketGuard(sm, 24)
	r.NoError(err)
	r.GreaterOrEqual(bgAlice.BoundHeight, uint64(20))

	del03 := identityset.Address(3)
	aliceOp := &bucketguard.GuardedBucketOp{
		BucketIndex: 24, Generation: bgAlice.Generation, Nonce: bgAlice.Nonce,
		AnchorHeight: anchorH, AnchorHash: anchorHash[:], Deadline: 50,
		Op: bucketguard.OpChangeCandidate, CandidateName: "del03", ExpectedCandidateID: del03.Bytes(),
	}
	aliceOp.Sig, err = aliceRotKey.Sign([]byte(bucketguard.CallContext), bucketguard.EncodeCall(bDomain, alice, aliceOp))
	r.NoError(err)
	execStaking(23, alice, action.NewGuardedBucketOp(aliceOp))

	// 4) Pre-trigger PQ delegate del03 rotates both ConsensusSubRootPK and RootPubKey post-freeze (BoundHeight >= 20).
	//    del03 MUST retain pre-freeze QCon eligibility and stay elected!
	var del03CID [20]byte
	copy(del03CID[:], del03.Bytes())
	del03Sub2, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{163}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
	r.NoError(err)
	gDel3, err := staking.ReadCandidateGuard(sm, del03CID)
	r.NoError(err)
	subRotOp := &candguard.GuardedCandidateOp{
		CandidateID: del03CID, Generation: gDel3.Generation, Nonce: gDel3.Nonce,
		AnchorHeight: anchorH, AnchorHash: anchorHash, Deadline: 50,
		Op: candguard.OpSetConsensusSubRoot, SubRootAlgID: pqcrypto.AlgSLHDSA192s, ConsensusSubRootPK: del03Sub2.PublicKey().Bytes(),
		MinSubtreeSeqFloor: 1,
	}
	subRotCall, err := candguard.EncodeCall(qDomain, del03CID, subRotOp)
	r.NoError(err)
	subRotOp.Sig, err = roots[3].Sign([]byte(candguard.CallContext), subRotCall)
	r.NoError(err)
	subRotOp.SubRootAcceptSig, err = del03Sub2.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(qDomain, del03CID, gDel3.Generation+1, subRotOp.SubRootAlgID, subRotOp.ConsensusSubRootPK, sha512.Sum512(subRotCall)))
	r.NoError(err)
	execStaking(23, del03, action.NewGuardedCandidateOp(subRotOp))

	del03Root2, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{173}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
	r.NoError(err)
	gDel3, err = staking.ReadCandidateGuard(sm, del03CID)
	r.NoError(err)
	rootRotOp := &candguard.GuardedCandidateOp{
		CandidateID: del03CID, Generation: gDel3.Generation, Nonce: gDel3.Nonce,
		AnchorHeight: anchorH, AnchorHash: anchorHash, Deadline: 50,
		Op: candguard.OpRotateRoot,
		NewRootGuard: &candguard.NewRootGuard{
			RootAlgID:  pqcrypto.AlgSLHDSA192s,
			RootPubKey: del03Root2.PublicKey().Bytes(),
		},
	}
	rootRotCall, err := candguard.EncodeCall(qDomain, del03CID, rootRotOp)
	r.NoError(err)
	rootRotOp.Sig, err = roots[3].Sign([]byte(candguard.CallContext), rootRotCall)
	r.NoError(err)
	rootRotOp.NewRootGuard.AcceptSig, err = del03Root2.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(qDomain, del03CID, gDel3.Generation+1, del03CID, pqcrypto.AlgSLHDSA192s, del03Root2.PublicKey().Bytes(), sha512.Sum512(rootRotCall)))
	r.NoError(err)
	execStaking(24, del03, action.NewGuardedCandidateOp(rootRotOp))

	gDel3After, err := staking.ReadCandidateGuard(sm, del03CID)
	r.NoError(err)
	r.GreaterOrEqual(gDel3After.BoundHeight, uint64(20))

	// Epoch 1 midpoint (height 37): poll.CreatePostSystemActions computes Epoch 2's committee.
	curHeight = 37
	midCtx := makeCtx(37, identityset.Address(0))
	postActs, err := pollProto.(protocol.PostSystemActionsCreator).CreatePostSystemActions(midCtx, sm)
	r.NoError(err)
	r.Len(postActs, 1)
	ppr, ok := postActs[0].Action().(*action.PutPollResult)
	r.True(ok)

	// Verify Mallory is EXCLUDED from the elected top-24 delegates AND has 0 frozen weight / unready!
	elected := ppr.Candidates()
	r.Len(elected, 24)
	byAddr := make(map[string]*state.Candidate, len(elected))
	for _, c := range elected {
		byAddr[c.Address] = c
	}
	r.NotContains(byAddr, mallory.String(), "post-freeze ECDSA attacker must not enter elected committee")
	readyMal, err := isCandidateQConReady(midCtx, sm, &state.Candidate{Identity: mallory.String(), Address: mallory.String()}, 37)
	r.NoError(err)
	r.False(readyMal, "post-freeze bound CandidateGuard must not qualify for QCon readiness")
	readyDel3, err := isCandidateQConReady(midCtx, sm, &state.Candidate{Identity: del03.String(), Address: del03.String()}, 37)
	r.NoError(err)
	r.True(readyDel3, "pre-freeze CandidateGuard must preserve QCon readiness across post-freeze key rotations")

	// del03 received Alice's pre-trigger PQ switch while del01 retained Bob's ECDSA stake!
	r.Contains(byAddr, identityset.Address(1).String())
	r.Contains(byAddr, identityset.Address(2).String())
	r.Contains(byAddr, del03.String())
	r.Greater(byAddr[del03.String()].Votes.Cmp(byAddr[identityset.Address(1).String()].Votes), 0)
	r.Greater(byAddr[identityset.Address(1).String()].Votes.Cmp(byAddr[identityset.Address(2).String()].Votes), 0)
}

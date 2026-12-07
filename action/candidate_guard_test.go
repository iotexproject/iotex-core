// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"bytes"
	"encoding/binary"
	"math/big"
	"testing"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func testSubtreeCertBytes(candID [20]byte) []byte {
	cert := []byte{1, 2}
	cert = binary.BigEndian.AppendUint32(cert, uint32(pqcrypto.AlgXMSS16_192))
	cert = append(cert, candID[:]...)
	for _, v := range []uint64{1, 1, 1, 4} {
		cert = binary.BigEndian.AppendUint64(cert, v)
	}
	pk := make([]byte, 52)
	binary.BigEndian.PutUint32(pk, 14) // OID_XMSS_SHA2_16_192
	pk[4] = 1
	cert = append(cert, pk...)
	cert = append(cert, bytes.Repeat([]byte{0x55}, pqcrypto.AlgSLHDSA192s.SignatureSize())...)
	return cert
}

func TestBindCandidateGuardProtoAndGas(t *testing.T) {
	r := require.New(t)
	alg := pqcrypto.AlgSLHDSA192s
	rootPK := bytes.Repeat([]byte{0x11}, alg.PublicKeySize())
	subPK := bytes.Repeat([]byte{0x22}, alg.PublicKeySize())
	sig := bytes.Repeat([]byte{0x33}, alg.SignatureSize())
	id := [20]byte(bytes.Repeat([]byte{0xaa}, 20))

	for _, tc := range []struct {
		name     string
		m        *candguard.BindCandidateGuard
		verifies uint64
	}{
		{
			name: "root-only",
			m: &candguard.BindCandidateGuard{
				CandidateID: id,
				RootAlgID:   alg,
				RootPubKey:  rootPK,
				AcceptSig:   sig,
			},
			verifies: 1,
		},
		{
			name: "root-and-subroot",
			m: &candguard.BindCandidateGuard{
				CandidateID:         id,
				RootAlgID:           alg,
				RootPubKey:          rootPK,
				AcceptSig:           sig,
				SubRootAlgID:        alg,
				ConsensusSubRootPK:  subPK,
				SubRootAcceptSig:    sig,
				RewardRoutingLocked: true,
			},
			verifies: 2,
		},
	} {
		act := NewBindCandidateGuard(tc.m)
		r.NoError(act.SanityCheck(), tc.name)
		gas, err := act.IntrinsicGas()
		r.NoError(err, tc.name)
		expectedGas := CandidateGuardBaseGas + CandidateGuardByteGas*uint64(act.Size()) + tc.verifies*CandidateGuardVerifyGas
		r.Equal(expectedGas, gas, tc.name)

		core := &iotextypes.ActionCore{}
		act.FillAction(core)
		wire, err := proto.Marshal(core)
		r.NoError(err)
		decoded := &iotextypes.ActionCore{}
		r.NoError(proto.Unmarshal(wire, decoded))
		elp := &envelope{}
		r.NoError(elp.loadProtoActionPayload(decoded), tc.name)
		back, ok := elp.payload.(*BindCandidateGuard)
		r.True(ok, tc.name)
		r.True(proto.Equal(act.Proto(), back.Proto()), tc.name)
		g2, err := back.IntrinsicGas()
		r.NoError(err)
		r.Equal(gas, g2, tc.name)

		built, err := (&EnvelopeBuilder{}).SetNonce(1).SetGasLimit(gas).SetGasPrice(big.NewInt(1)).BuildBindCandidateGuard(tc.m)
		r.NoError(err, tc.name)
		selp, err := Sign(built, identityset.PrivateKey(0))
		r.NoError(err)
		roundTrip, err := (&Deserializer{}).ActionToSealedEnvelope(selp.Proto())
		r.NoError(err)
		h1, err := selp.Hash()
		r.NoError(err)
		h2, err := roundTrip.Hash()
		r.NoError(err)
		r.Equal(h1, h2)
	}

	r.ErrorIs((&BindCandidateGuard{}).LoadProto(nil), ErrNilProto)
	r.ErrorIs((&BindCandidateGuard{}).LoadProto(&iotextypes.BindCandidateGuard{CandidateID: []byte{1, 2}}), ErrInvalidAct)

	for name, bad := range map[string]*candguard.BindCandidateGuard{
		"zero candidateID": {RootAlgID: alg, RootPubKey: rootPK, AcceptSig: sig},
		"zero pubkey":      {CandidateID: id, RootAlgID: alg, RootPubKey: make([]byte, 48), AcceptSig: sig},
		"bad sig len":      {CandidateID: id, RootAlgID: alg, RootPubKey: rootPK, AcceptSig: []byte{1}},
		"same root sub":    {CandidateID: id, RootAlgID: alg, RootPubKey: rootPK, AcceptSig: sig, SubRootAlgID: alg, ConsensusSubRootPK: rootPK, SubRootAcceptSig: sig},
		"stray sub alg":    {CandidateID: id, RootAlgID: alg, RootPubKey: rootPK, AcceptSig: sig, SubRootAlgID: alg},
	} {
		r.ErrorIs(NewBindCandidateGuard(bad).SanityCheck(), ErrInvalidAct, name)
	}
}

func TestGuardedCandidateOpProtoAndGas(t *testing.T) {
	r := require.New(t)
	alg := pqcrypto.AlgSLHDSA192s
	sig := bytes.Repeat([]byte{0x44}, alg.SignatureSize())
	pk := bytes.Repeat([]byte{0x55}, alg.PublicKeySize())
	id := [20]byte(bytes.Repeat([]byte{0xab}, 20))
	addr := bytes.Repeat([]byte{0xcd}, 20)
	anchorHash := [32]byte(bytes.Repeat([]byte{0xef}, 32))
	newRoot := &candguard.NewRootGuard{RootAlgID: alg, RootPubKey: pk, AcceptSig: sig}

	makeOp := func(o candguard.Op, f func(*candguard.GuardedCandidateOp)) *candguard.GuardedCandidateOp {
		m := &candguard.GuardedCandidateOp{
			CandidateID:  id,
			Generation:   2,
			Nonce:        3,
			Deadline:     200,
			AnchorHeight: 100,
			AnchorHash:   anchorHash,
			Op:           o,
			Sig:          sig,
			Sponsor:      bytes.Repeat([]byte{0x77}, 20),
		}
		f(m)
		return m
	}

	ops := map[string]struct {
		m        *candguard.GuardedCandidateOp
		verifies uint64
	}{
		"updateProfile": {
			m: makeOp(candguard.OpUpdateProfile, func(m *candguard.GuardedCandidateOp) {
				m.Name = "cand1"
				m.OperatorAddress = addr
				m.RewardAddress = addr
				m.BLSPubKey = bytes.Repeat([]byte{0x12}, 48)
				m.BLSPop = bytes.Repeat([]byte{0x34}, 96)
			}),
			verifies: 1,
		},
		"transfer": {
			m: makeOp(candguard.OpTransferOwnership, func(m *candguard.GuardedCandidateOp) {
				m.NewOwner = addr
				m.NewRootGuard = newRoot
			}),
			verifies: 2,
		},
		"activateSelfStake": {
			m: makeOp(candguard.OpActivateSelfStake, func(m *candguard.GuardedCandidateOp) {
				m.SelfStakeBucketIndex = 9
			}),
			verifies: 1,
		},
		"deactivate": {
			m: makeOp(candguard.OpDeactivate, func(m *candguard.GuardedCandidateOp) {
				m.DeactivateOp = 1
			}),
			verifies: 1,
		},
		"voterRewardOptIn": {
			m:        makeOp(candguard.OpSetVoterRewardOptIn, func(*candguard.GuardedCandidateOp) {}),
			verifies: 1,
		},
		"setSubRoot": {
			m: makeOp(candguard.OpSetConsensusSubRoot, func(m *candguard.GuardedCandidateOp) {
				m.SubRootAlgID = alg
				m.ConsensusSubRootPK = pk
				m.SubRootAcceptSig = sig
				m.MinSubtreeSeqFloor = 7
			}),
			verifies: 2,
		},
		"publishCert": {
			m: makeOp(candguard.OpPublishSubtreeCert, func(m *candguard.GuardedCandidateOp) {
				m.SubtreeCert = testSubtreeCertBytes(id)
			}),
			verifies: 2,
		},
		"rotateRoot": {
			m: makeOp(candguard.OpRotateRoot, func(m *candguard.GuardedCandidateOp) {
				m.NewRootGuard = newRoot
			}),
			verifies: 2,
		},
		"setRouting": {
			m: makeOp(candguard.OpSetRewardRouting, func(m *candguard.GuardedCandidateOp) {
				m.RewardRouting = &candguard.RewardRouting{
					RewardAddress:          addr,
					BlockCommissionBps:     500,
					EpochCommissionBps:     1000,
					AutoDeposit:            true,
					AutoDepositBucketIndex: 42,
				}
			}),
			verifies: 1,
		},
		"releaseSelfStake": {
			m: makeOp(candguard.OpReleaseSelfStake, func(m *candguard.GuardedCandidateOp) {
				m.SelfStakeBucketIndex = 9
				m.DeactivateOp = 3
			}),
			verifies: 1,
		},
	}

	for name, tc := range ops {
		act := NewGuardedCandidateOp(tc.m)
		r.NoError(act.SanityCheck(), name)
		gas, err := act.IntrinsicGas()
		r.NoError(err, name)
		wantGas := CandidateGuardBaseGas + CandidateGuardByteGas*uint64(act.Size()) + tc.verifies*CandidateGuardVerifyGas
		r.Equal(wantGas, gas, name)

		built, err := (&EnvelopeBuilder{}).SetNonce(2).SetGasLimit(gas).SetGasPrice(big.NewInt(1)).BuildGuardedCandidateOp(tc.m)
		r.NoError(err, name)
		selp, err := Sign(built, identityset.PrivateKey(1))
		r.NoError(err, name)
		roundTrip, err := (&Deserializer{}).ActionToSealedEnvelope(selp.Proto())
		r.NoError(err, name)
		r.True(proto.Equal(act.Proto(), roundTrip.Action().(*GuardedCandidateOp).Proto()), name)
		g2, err := roundTrip.IntrinsicGas()
		r.NoError(err)
		r.Equal(gas, g2, name)
	}

	r.ErrorIs((&GuardedCandidateOp{}).LoadProto(nil), ErrNilProto)
	r.ErrorIs((&GuardedCandidateOp{}).LoadProto(&iotextypes.GuardedCandidateOp{CandidateID: []byte{1}}), ErrInvalidAct)
	r.ErrorIs((&GuardedCandidateOp{}).LoadProto(&iotextypes.GuardedCandidateOp{AnchorHash: []byte{1}}), ErrInvalidAct)

	badCert := makeOp(candguard.OpPublishSubtreeCert, func(m *candguard.GuardedCandidateOp) {
		m.SubtreeCert = []byte{1, 2, 3}
	})
	r.ErrorIs(NewGuardedCandidateOp(badCert).SanityCheck(), ErrInvalidAct)

	badWindow := makeOp(candguard.OpSetVoterRewardOptIn, func(m *candguard.GuardedCandidateOp) {
		m.Deadline = m.AnchorHeight + candguard.MaxDeadlineWindow + 1
	})
	r.ErrorIs(NewGuardedCandidateOp(badWindow).SanityCheck(), ErrInvalidAct)

	// EmergencyElectionFreeze op proto roundtrip and gas pricing.
	signers := make([]candguard.EmergencyFreezeSigner, candguard.MinEmergencyFreezeQuorum)
	for i := range signers {
		var cid [20]byte
		cid[19] = byte(i + 1)
		signers[i] = candguard.EmergencyFreezeSigner{
			CandidateID: cid,
			Role:        candguard.EmergencyFreezeRoleSubRoot,
			Signature:   bytes.Repeat([]byte{byte(i + 1)}, alg.SignatureSize()),
		}
	}
	freezePayload := &candguard.EmergencyElectionFreezePayload{
		CommitteeEpoch: 3,
		SetHash:        [32]byte{0x99},
		TriggerEpoch:   3,
		Nonce:          1,
		Signers:        signers,
	}
	freezeBytes, err := freezePayload.MarshalBinary()
	r.NoError(err)
	freezeAct := NewGuardedCandidateOp(&candguard.GuardedCandidateOp{
		Op:            candguard.OpEmergencyElectionFreeze,
		FreezePayload: freezeBytes,
	})
	r.NoError(freezeAct.SanityCheck())
	freezeGas, err := freezeAct.IntrinsicGas()
	r.NoError(err)
	r.Equal(CandidateGuardBaseGas+EpochCheckpointByteGas*uint64(freezeAct.Size())+uint64(len(signers))*CandidateGuardVerifyGas, freezeGas)
	freezeBuilt := (&EnvelopeBuilder{}).SetNonce(5).SetGasLimit(freezeGas).SetGasPrice(big.NewInt(1)).SetAction(freezeAct).Build()
	freezeSelp, err := Sign(freezeBuilt, identityset.PrivateKey(2))
	r.NoError(err)
	freezeRT, err := (&Deserializer{}).ActionToSealedEnvelope(freezeSelp.Proto())
	r.NoError(err)
	r.True(proto.Equal(freezeAct.Proto(), freezeRT.Action().(*GuardedCandidateOp).Proto()))
}

func TestSubmitEpochCheckpointProtoAndGas(t *testing.T) {
	r := require.New(t)
	makeCP := func(numSigners int) *qcon.EpochFinalityCheckpoint {
		cp := &qcon.EpochFinalityCheckpoint{
			EpochNum:               10,
			TerminalHeight:         8640,
			TerminalBlockHash:      [32]byte{0x11},
			EpochStateCommitment:   [32]byte{0x22},
			NextEpochCommitteeRoot: [32]byte{0x33},
		}
		for i := 0; i < numSigners; i++ {
			var s qcon.EpochFinalSigner
			s.CandidateID[0] = byte(i + 1)
			s.Generation = 1
			s.SLHSignature[0] = byte(i + 1)
			cp.Signers = append(cp.Signers, s)
		}
		return cp
	}

	for _, count := range []int{17, 24} {
		cp := makeCP(count)
		act := NewSubmitEpochCheckpoint(cp)
		r.NoError(act.SanityCheck())
		gas, err := act.IntrinsicGas()
		r.NoError(err)
		// Must comfortably fit within WakeBlockGasLimit (25M).
		r.Less(gas, uint64(25_000_000))
		raw, err := cp.MarshalBinary()
		r.NoError(err)
		r.Equal(CandidateGuardBaseGas+EpochCheckpointByteGas*uint64(len(raw))+uint64(count)*CandidateGuardVerifyGas, gas)

		built, err := (&EnvelopeBuilder{}).SetNonce(1).SetGasLimit(gas).SetGasPrice(big.NewInt(1)).BuildSubmitEpochCheckpoint(cp)
		r.NoError(err)
		selp, err := Sign(built, identityset.PrivateKey(2))
		r.NoError(err)
		roundTrip, err := (&Deserializer{}).ActionToSealedEnvelope(selp.Proto())
		r.NoError(err)
		back, ok := roundTrip.Action().(*SubmitEpochCheckpoint)
		r.True(ok)
		r.True(proto.Equal(act.Proto(), back.Proto()))
		r.Equal(cp, back.Checkpoint())
	}

	r.ErrorIs((&SubmitEpochCheckpoint{}).LoadProto(nil), ErrNilProto)

	badAct := &SubmitEpochCheckpoint{}
	r.NoError(badAct.LoadProto(&iotextypes.SubmitEpochCheckpoint{Checkpoint: []byte{1, 2, 3}}))
	r.ErrorIs(badAct.SanityCheck(), ErrInvalidAct)

	zeroEpoch := makeCP(17)
	zeroEpoch.EpochNum = 0
	r.ErrorIs(NewSubmitEpochCheckpoint(zeroEpoch).SanityCheck(), ErrInvalidAct)

	tooFew := makeCP(16)
	r.ErrorIs(NewSubmitEpochCheckpoint(tooFew).SanityCheck(), ErrInvalidAct)

	tooMany := makeCP(25)
	r.ErrorIs(NewSubmitEpochCheckpoint(tooMany).SanityCheck(), ErrInvalidAct)
}

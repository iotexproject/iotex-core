// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"bytes"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
)

func testGuardedOps() map[string]*bucketguard.GuardedBucketOp {
	alg := bucketguard.AlgSLHDSA192s
	sig := make([]byte, bucketguard.AlgSignatureSize(alg))
	coSig := bytes.Repeat([]byte{0x77}, bucketguard.AlgSignatureSize(alg))
	coPub := bytes.Repeat([]byte{0x55}, bucketguard.AlgPublicKeySize(alg))
	addr := bytes.Repeat([]byte{0xab}, 20)
	newGuard := &bucketguard.NewGuard{AlgID: alg, PublicKey: make([]byte, bucketguard.AlgPublicKeySize(alg)), AcceptSig: sig}
	op := func(o bucketguard.Op, f func(*bucketguard.GuardedBucketOp)) *bucketguard.GuardedBucketOp {
		m := &bucketguard.GuardedBucketOp{
			BucketIndex: 7, Generation: 2, Nonce: 3, Deadline: 100,
			AnchorHeight: 90, AnchorHash: bytes.Repeat([]byte{0x33}, 32), Op: o, Sig: sig,
		}
		f(m)
		return m
	}
	return map[string]*bucketguard.GuardedBucketOp{
		"unstake":        op(bucketguard.OpUnstake, func(*bucketguard.GuardedBucketOp) {}),
		"withdraw":       op(bucketguard.OpWithdraw, func(m *bucketguard.GuardedBucketOp) { m.Recipient = addr }),
		"transfer+guard": op(bucketguard.OpTransfer, func(m *bucketguard.GuardedBucketOp) { m.NewOwner, m.NewGuard = addr, newGuard }),
		"transfer+clear": op(bucketguard.OpTransfer, func(m *bucketguard.GuardedBucketOp) { m.NewOwner, m.ClearGuard = addr, true }),
		"candidate":      op(bucketguard.OpChangeCandidate, func(m *bucketguard.GuardedBucketOp) { m.CandidateName, m.ExpectedCandidateID = "cand1", addr }),
		"restake":        op(bucketguard.OpRestake, func(m *bucketguard.GuardedBucketOp) { m.Duration, m.AutoStake = 91, true }),
		"rotate":         op(bucketguard.OpRotate, func(m *bucketguard.GuardedBucketOp) { m.NewGuard = newGuard }),
		"sponsored":      op(bucketguard.OpUnstake, func(m *bucketguard.GuardedBucketOp) { m.Sponsor = bytes.Repeat([]byte{0xcd}, 20) }),
		"set-cosigner": op(bucketguard.OpSetCoSigner, func(m *bucketguard.GuardedBucketOp) {
			m.CoSignerAlgID, m.CoSignerPubKey, m.CoSignerExpiryHeight, m.CoSignerAcceptSig = alg, coPub, 5000, coSig
		}),
		"renew-cosigner":      op(bucketguard.OpRenewCoSigner, func(m *bucketguard.GuardedBucketOp) { m.CoSignerExpiryHeight, m.CoSignerSig = 9000, coSig }),
		"clear-cosigner":      op(bucketguard.OpClearCoSigner, func(m *bucketguard.GuardedBucketOp) { m.CoSignerSig = coSig }),
		"cosigned-unstake":    op(bucketguard.OpUnstake, func(m *bucketguard.GuardedBucketOp) { m.CoSignerSig = coSig }),
		"cosigned-withdraw":   op(bucketguard.OpWithdraw, func(m *bucketguard.GuardedBucketOp) { m.Recipient, m.CoSignerSig = addr, coSig }),
		"cosigned-xfer-clear": op(bucketguard.OpTransfer, func(m *bucketguard.GuardedBucketOp) { m.NewOwner, m.ClearGuard, m.CoSignerSig = addr, true, coSig }),
		"cosigned-candidate": op(bucketguard.OpChangeCandidate, func(m *bucketguard.GuardedBucketOp) {
			m.CandidateName, m.ExpectedCandidateID, m.CoSignerSig = "cand1", addr, coSig
		}),
		"cosigned-restake": op(bucketguard.OpRestake, func(m *bucketguard.GuardedBucketOp) { m.Duration, m.AutoStake, m.CoSignerSig = 30, true, coSig }),
	}
}

func TestGuardedBucketOpProtoRoundTrip(t *testing.T) {
	r := require.New(t)
	for name, m := range testGuardedOps() {
		act := NewGuardedBucketOp(m)
		r.NoError(act.SanityCheck(), name)
		core := &iotextypes.ActionCore{}
		act.FillAction(core)
		wire, err := proto.Marshal(core)
		r.NoError(err)
		decoded := &iotextypes.ActionCore{}
		r.NoError(proto.Unmarshal(wire, decoded))
		elp := &envelope{}
		r.NoError(elp.loadProtoActionPayload(decoded), name)
		back, ok := elp.payload.(*GuardedBucketOp)
		r.True(ok, name)
		r.Equal(act.Guard().CanonicalSize(), back.Guard().CanonicalSize(), name)
		g1, _ := act.IntrinsicGas()
		g2, _ := back.IntrinsicGas()
		r.Equal(g1, g2, name)
		r.True(proto.Equal(act.Proto(), back.Proto()), name)
	}
}

func TestBindBucketGuardProtoRoundTrip(t *testing.T) {
	r := require.New(t)
	alg := bucketguard.AlgSLHDSA192s
	for name, bind := range map[string]*bucketguard.BindBucketGuard{
		"1-sig": {
			BucketIndex: 7, AlgID: alg,
			PublicKey: make([]byte, bucketguard.AlgPublicKeySize(alg)),
			AcceptSig: make([]byte, bucketguard.AlgSignatureSize(alg)),
		},
		"2-sig-cosigner": {
			BucketIndex: 7, AlgID: alg,
			PublicKey:            make([]byte, bucketguard.AlgPublicKeySize(alg)),
			AcceptSig:            make([]byte, bucketguard.AlgSignatureSize(alg)),
			CoSignerAlgID:        alg,
			CoSignerPubKey:       bytes.Repeat([]byte{1}, bucketguard.AlgPublicKeySize(alg)),
			CoSignerExpiryHeight: 9999,
			CoSignerAcceptSig:    bytes.Repeat([]byte{2}, bucketguard.AlgSignatureSize(alg)),
		},
	} {
		act := NewBindBucketGuard(bind)
		r.NoError(act.SanityCheck(), name)
		core := &iotextypes.ActionCore{}
		act.FillAction(core)
		elp := &envelope{}
		r.NoError(elp.loadProtoActionPayload(core), name)
		back := elp.payload.(*BindBucketGuard)
		r.True(proto.Equal(act.Proto(), back.Proto()), name)
	}

	bad := NewBindBucketGuard(&bucketguard.BindBucketGuard{BucketIndex: 7, AlgID: alg, PublicKey: make([]byte, 3)})
	r.True(errors.Is(bad.SanityCheck(), ErrInvalidAct))
}

func TestBucketGuardWeb3Entry(t *testing.T) {
	r := require.New(t)
	build := func(data []byte) Envelope {
		tx := types.NewTx(&types.LegacyTx{Nonce: 1, GasPrice: big.NewInt(1), Gas: 4_000_000, To: &_stakingProtocolEthAddr, Data: data})
		elp, err := (&EnvelopeBuilder{}).BuildStakingAction(tx)
		r.NoError(err)
		return elp
	}
	for name, m := range testGuardedOps() {
		act := NewGuardedBucketOp(m)
		data, err := act.EthData()
		r.NoError(err, name)
		got, ok := build(data).Action().(*GuardedBucketOp)
		r.True(ok, name)
		r.True(proto.Equal(act.Proto(), got.Proto()), name)
		want, _ := act.IntrinsicGas()
		have, _ := got.IntrinsicGas()
		r.Equal(want, have, name)
	}
	alg := bucketguard.AlgSLHDSA192s
	for name, bind := range map[string]*BindBucketGuard{
		"bind-1sig": NewBindBucketGuard(&bucketguard.BindBucketGuard{
			BucketIndex: 7, AlgID: alg,
			PublicKey: make([]byte, bucketguard.AlgPublicKeySize(alg)),
			AcceptSig: make([]byte, bucketguard.AlgSignatureSize(alg)),
		}),
		"bind-2sig": NewBindBucketGuard(&bucketguard.BindBucketGuard{
			BucketIndex: 7, AlgID: alg,
			PublicKey:            make([]byte, bucketguard.AlgPublicKeySize(alg)),
			AcceptSig:            make([]byte, bucketguard.AlgSignatureSize(alg)),
			CoSignerAlgID:        alg,
			CoSignerPubKey:       bytes.Repeat([]byte{0x22}, bucketguard.AlgPublicKeySize(alg)),
			CoSignerExpiryHeight: 5000,
			CoSignerAcceptSig:    bytes.Repeat([]byte{0x33}, bucketguard.AlgSignatureSize(alg)),
		}),
	} {
		data, err := bind.EthData()
		r.NoError(err, name)
		got, ok := build(data).Action().(*BindBucketGuard)
		r.True(ok, name)
		r.True(proto.Equal(bind.Proto(), got.Proto()), name)
	}
}

func TestNativeStakingABIGuardedMethods(t *testing.T) {
	r := require.New(t)
	alg := bucketguard.AlgSLHDSA192s
	fill := func(b byte, n int) []byte { return bytes.Repeat([]byte{b}, n) }
	sig := fill(1, bucketguard.AlgSignatureSize(alg))
	pub := fill(2, bucketguard.AlgPublicKeySize(alg))
	accept := fill(3, bucketguard.AlgSignatureSize(alg))
	coPub := fill(4, bucketguard.AlgPublicKeySize(alg))
	coSig := fill(5, bucketguard.AlgSignatureSize(alg))
	addrA, addrB, sponsor := fill(0xaa, 20), fill(0xbb, 20), fill(0xcc, 20)
	anchor := [32]byte(fill(0xdd, 32))
	newGuard := &bucketguard.NewGuard{AlgID: alg, PublicKey: pub, AcceptSig: accept}

	type testCase struct {
		method string
		act    interface{ EthData() ([]byte, error) }
		args   map[string]any
	}
	guarded := func(method string, o bucketguard.Op, f func(*bucketguard.GuardedBucketOp), args map[string]any) testCase {
		m := &bucketguard.GuardedBucketOp{
			BucketIndex: 7, Generation: 2, Nonce: 3, Deadline: 100,
			AnchorHeight: 90, AnchorHash: anchor[:], Op: o, Sig: sig, Sponsor: sponsor,
		}
		f(m)
		args["bucketIndex"], args["generation"], args["nonce"], args["deadline"], args["sig"] =
			uint64(7), uint64(2), uint64(3), uint64(100), sig
		args["anchorHeight"], args["anchorHash"], args["sponsor"] = uint64(90), anchor, common.BytesToAddress(sponsor)
		return testCase{method, NewGuardedBucketOp(m), args}
	}
	tests := []testCase{
		{
			"bindBucketGuard",
			NewBindBucketGuard(&bucketguard.BindBucketGuard{BucketIndex: 7, AlgID: alg, PublicKey: pub, AcceptSig: accept}),
			map[string]any{"bucketIndex": uint64(7), "algID": alg, "publicKey": pub, "acceptSig": accept},
		},
		{
			"bindBucketGuardWithCoSigner",
			NewBindBucketGuard(&bucketguard.BindBucketGuard{
				BucketIndex: 7, AlgID: alg, PublicKey: pub, AcceptSig: accept,
				CoSignerAlgID: alg, CoSignerPubKey: coPub, CoSignerExpiryHeight: 5000, CoSignerAcceptSig: coSig,
			}),
			map[string]any{
				"bucketIndex": uint64(7), "algID": alg, "publicKey": pub, "acceptSig": accept,
				"coSignerAlgID": alg, "coSignerPubKey": coPub, "coSignerExpiryHeight": uint64(5000), "coSignerAcceptSig": coSig,
			},
		},
		guarded("guardedUnstake", bucketguard.OpUnstake, func(*bucketguard.GuardedBucketOp) {}, map[string]any{}),
		guarded("guardedWithdraw", bucketguard.OpWithdraw,
			func(m *bucketguard.GuardedBucketOp) { m.Recipient = addrA },
			map[string]any{"recipient": common.BytesToAddress(addrA)}),
		guarded("guardedTransfer", bucketguard.OpTransfer,
			func(m *bucketguard.GuardedBucketOp) { m.NewOwner, m.NewGuard = addrA, newGuard },
			map[string]any{"newOwner": common.BytesToAddress(addrA), "clearGuard": false, "newAlgID": alg, "newPublicKey": pub, "newAcceptSig": accept}),
		guarded("guardedChangeCandidate", bucketguard.OpChangeCandidate,
			func(m *bucketguard.GuardedBucketOp) { m.CandidateName, m.ExpectedCandidateID = "cand1", addrB },
			map[string]any{"candidateName": "cand1", "expectedCandidateID": common.BytesToAddress(addrB)}),
		guarded("guardedRestake", bucketguard.OpRestake,
			func(m *bucketguard.GuardedBucketOp) { m.Duration, m.AutoStake = 91, true },
			map[string]any{"duration": uint32(91), "autoStake": true}),
		guarded("guardedRotate", bucketguard.OpRotate,
			func(m *bucketguard.GuardedBucketOp) { m.NewGuard = newGuard },
			map[string]any{"newAlgID": alg, "newPublicKey": pub, "newAcceptSig": accept}),
		guarded("guardedSetCoSigner", bucketguard.OpSetCoSigner,
			func(m *bucketguard.GuardedBucketOp) {
				m.CoSignerAlgID, m.CoSignerPubKey, m.CoSignerExpiryHeight, m.CoSignerAcceptSig = alg, coPub, 5000, coSig
			},
			map[string]any{"coSignerAlgID": alg, "coSignerPubKey": coPub, "coSignerExpiryHeight": uint64(5000), "coSignerAcceptSig": coSig}),
		guarded("guardedRenewCoSigner", bucketguard.OpRenewCoSigner,
			func(m *bucketguard.GuardedBucketOp) { m.CoSignerExpiryHeight, m.CoSignerSig = 9000, coSig },
			map[string]any{"coSignerExpiryHeight": uint64(9000), "coSignerSig": coSig}),
		guarded("guardedClearCoSigner", bucketguard.OpClearCoSigner,
			func(m *bucketguard.GuardedBucketOp) { m.CoSignerSig = coSig },
			map[string]any{"coSignerSig": coSig}),
		guarded("guardedCoSignedUnstake", bucketguard.OpUnstake,
			func(m *bucketguard.GuardedBucketOp) { m.CoSignerSig = coSig },
			map[string]any{"coSignerSig": coSig}),
		guarded("guardedCoSignedWithdraw", bucketguard.OpWithdraw,
			func(m *bucketguard.GuardedBucketOp) { m.Recipient, m.CoSignerSig = addrA, coSig },
			map[string]any{"recipient": common.BytesToAddress(addrA), "coSignerSig": coSig}),
		guarded("guardedCoSignedTransferClear", bucketguard.OpTransfer,
			func(m *bucketguard.GuardedBucketOp) { m.NewOwner, m.ClearGuard, m.CoSignerSig = addrA, true, coSig },
			map[string]any{"newOwner": common.BytesToAddress(addrA), "coSignerSig": coSig}),
		guarded("guardedCoSignedChangeCandidate", bucketguard.OpChangeCandidate,
			func(m *bucketguard.GuardedBucketOp) {
				m.CandidateName, m.ExpectedCandidateID, m.CoSignerSig = "cand1", addrB, coSig
			},
			map[string]any{"candidateName": "cand1", "expectedCandidateID": common.BytesToAddress(addrB), "coSignerSig": coSig}),
		guarded("guardedCoSignedRestake", bucketguard.OpRestake,
			func(m *bucketguard.GuardedBucketOp) { m.Duration, m.AutoStake, m.CoSignerSig = 91, true, coSig },
			map[string]any{"duration": uint32(91), "autoStake": true, "coSignerSig": coSig}),
	}

	published := NativeStakingContractABI()
	_, hasEvent := published.Events["BucketGuard"]
	r.True(hasEvent, "BucketGuard event must be in native staking ABI")
	_, hasView1 := published.Methods["bucketGuard"]
	r.True(hasView1, "bucketGuard view must be in native staking ABI")
	_, hasView2 := published.Methods["bucketGuardCoSigner"]
	r.True(hasView2, "bucketGuardCoSigner view must be in native staking ABI")

	covered := map[string]bool{}
	for _, tc := range tests {
		method, ok := published.Methods[tc.method]
		r.True(ok, "%s is not in the native staking ABI", tc.method)
		r.Equal("nonpayable", method.StateMutability, tc.method)
		data, err := tc.act.EthData()
		r.NoError(err, tc.method)
		r.Equal(method.ID, data[:4], "%s: selector differs from %s", tc.method, method.Sig)

		vals, err := method.Inputs.Unpack(data[4:])
		r.NoError(err, tc.method)
		repacked, err := published.Pack(tc.method, vals...)
		r.NoError(err, tc.method)
		r.Equal(data, repacked, tc.method)

		got := map[string]any{}
		r.NoError(method.Inputs.UnpackIntoMap(got, data[4:]), tc.method)
		r.Len(got, len(tc.args), tc.method)
		for name, want := range tc.args {
			r.Contains(got, name, tc.method)
			r.Equal(want, got[name], "%s.%s", tc.method, name)
		}
		covered[tc.method] = true
	}
	r.Len(covered, 16, "every Scenario 1 and Scenario 2 write method is checked")
}

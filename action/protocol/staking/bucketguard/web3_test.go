// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bucketguard

import (
	"bytes"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

// TestWeb3Selectors verifies all 16 Scenario 1 & Scenario 2 method selectors
// against the exact hex values published in IIP-65 §6.
func TestWeb3Selectors(t *testing.T) {
	for _, tc := range []struct {
		method, sig, selector string
	}{
		// Scenario 1 (1-of-1)
		{"bindBucketGuard", "bindBucketGuard(uint64,uint32,bytes,bytes)", "e2a85788"},
		{"guardedUnstake", "guardedUnstake(uint64,uint64,uint64,uint64,uint64,bytes32,address,bytes)", "1a5a08f3"},
		{"guardedWithdraw", "guardedWithdraw(uint64,uint64,uint64,uint64,uint64,bytes32,address,address,bytes)", "c09d7f79"},
		{"guardedTransfer", "guardedTransfer(uint64,uint64,uint64,uint64,uint64,bytes32,address,bool,uint32,bytes,bytes,address,bytes)", "5803001c"},
		{"guardedChangeCandidate", "guardedChangeCandidate(uint64,uint64,uint64,uint64,uint64,bytes32,string,address,address,bytes)", "f1617a20"},
		{"guardedRestake", "guardedRestake(uint64,uint64,uint64,uint64,uint64,bytes32,uint32,bool,address,bytes)", "47324d58"},
		{"guardedRotate", "guardedRotate(uint64,uint64,uint64,uint64,uint64,bytes32,uint32,bytes,bytes,address,bytes)", "34e47380"},
		// Scenario 2 (optional expiring 2-of-2 co-signer)
		{"bindBucketGuardWithCoSigner", "bindBucketGuardWithCoSigner(uint64,uint32,bytes,bytes,uint32,bytes,uint64,bytes)", "09f43289"},
		{"guardedSetCoSigner", "guardedSetCoSigner(uint64,uint64,uint64,uint64,uint64,bytes32,uint32,bytes,uint64,bytes,address,bytes)", "a522eb1e"},
		{"guardedRenewCoSigner", "guardedRenewCoSigner(uint64,uint64,uint64,uint64,uint64,bytes32,uint64,address,bytes,bytes)", "26ef8136"},
		{"guardedClearCoSigner", "guardedClearCoSigner(uint64,uint64,uint64,uint64,uint64,bytes32,address,bytes,bytes)", "7ee4a887"},
		{"guardedCoSignedUnstake", "guardedCoSignedUnstake(uint64,uint64,uint64,uint64,uint64,bytes32,address,bytes,bytes)", "7fbc8122"},
		{"guardedCoSignedWithdraw", "guardedCoSignedWithdraw(uint64,uint64,uint64,uint64,uint64,bytes32,address,address,bytes,bytes)", "3a2c8bbb"},
		{"guardedCoSignedTransferClear", "guardedCoSignedTransferClear(uint64,uint64,uint64,uint64,uint64,bytes32,address,address,bytes,bytes)", "fee72153"},
		{"guardedCoSignedChangeCandidate", "guardedCoSignedChangeCandidate(uint64,uint64,uint64,uint64,uint64,bytes32,string,address,address,bytes,bytes)", "d15609f0"},
		{"guardedCoSignedRestake", "guardedCoSignedRestake(uint64,uint64,uint64,uint64,uint64,bytes32,uint32,bool,address,bytes,bytes)", "c599f61f"},
	} {
		got := web3Contract.Methods[tc.method].ID
		want := crypto.Keccak256([]byte(tc.sig))[:4]
		require.Equal(t, want, got, "%s", tc.method)
		require.Equal(t, tc.selector, hex.EncodeToString(got), "%s IIP-65 §6 selector", tc.method)
	}
}

func TestWeb3RoundTripAllMethods(t *testing.T) {
	p := ParamsV1()
	addr := bytes.Repeat([]byte{0xab}, 20)
	coPub := bytes.Repeat([]byte{0x02}, AlgPublicKeySize(alg))

	for name, bind := range map[string]*BindBucketGuard{
		"bind-1sig": {BucketIndex: 9, AlgID: alg, PublicKey: zeroPub(), AcceptSig: zeroSig()},
		"bind-2sig": {
			BucketIndex: 9, AlgID: alg, PublicKey: zeroPub(), AcceptSig: zeroSig(),
			CoSignerAlgID: alg, CoSignerPubKey: coPub, CoSignerExpiryHeight: 5000, CoSignerAcceptSig: zeroSig(),
		},
	} {
		t.Run(name, func(t *testing.T) {
			data, err := bind.EthData()
			require.NoError(t, err)
			back, err := BindBucketGuardFromEthData(data)
			require.NoError(t, err)
			require.NoError(t, back.Validate(p))
			require.Equal(t, bind.canonicalBytes(), back.canonicalBytes())
			require.Equal(t, bind.IntrinsicGas(p), back.IntrinsicGas(p))
		})
	}

	op := func(o Op, f func(*GuardedBucketOp)) *GuardedBucketOp {
		m := &GuardedBucketOp{
			BucketIndex: 9, Generation: 3, Nonce: 4, Deadline: 1010,
			AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: o, Sig: zeroSig(),
		}
		f(m)
		return m
	}
	for name, m := range map[string]*GuardedBucketOp{
		"unstake":        op(OpUnstake, func(*GuardedBucketOp) {}),
		"withdraw":       op(OpWithdraw, func(m *GuardedBucketOp) { m.Recipient = addr }),
		"transfer+clear": op(OpTransfer, func(m *GuardedBucketOp) { m.NewOwner, m.ClearGuard = addr, true }),
		"transfer+guard": op(OpTransfer, func(m *GuardedBucketOp) { m.NewOwner, m.NewGuard = addr, zeroNewGuard() }),
		"candidate":      op(OpChangeCandidate, func(m *GuardedBucketOp) { m.CandidateName, m.ExpectedCandidateID = "delegateab", addr }),
		"restake":        op(OpRestake, func(m *GuardedBucketOp) { m.Duration, m.AutoStake = 91, true }),
		"rotate":         op(OpRotate, func(m *GuardedBucketOp) { m.NewGuard = zeroNewGuard() }),
		"set-cosigner": op(OpSetCoSigner, func(m *GuardedBucketOp) {
			m.CoSignerAlgID, m.CoSignerPubKey, m.CoSignerExpiryHeight, m.CoSignerAcceptSig = alg, coPub, 5000, zeroSig()
		}),
		"renew-cosigner":      op(OpRenewCoSigner, func(m *GuardedBucketOp) { m.CoSignerExpiryHeight, m.CoSignerSig = 9000, zeroSig() }),
		"clear-cosigner":      op(OpClearCoSigner, func(m *GuardedBucketOp) { m.CoSignerSig = zeroSig() }),
		"cosigned-unstake":    op(OpUnstake, func(m *GuardedBucketOp) { m.CoSignerSig = zeroSig() }),
		"cosigned-withdraw":   op(OpWithdraw, func(m *GuardedBucketOp) { m.Recipient, m.CoSignerSig = addr, zeroSig() }),
		"cosigned-xfer-clear": op(OpTransfer, func(m *GuardedBucketOp) { m.NewOwner, m.ClearGuard, m.CoSignerSig = addr, true, zeroSig() }),
		"cosigned-candidate": op(OpChangeCandidate, func(m *GuardedBucketOp) {
			m.CandidateName, m.ExpectedCandidateID, m.CoSignerSig = "delegateab", addr, zeroSig()
		}),
		"cosigned-restake": op(OpRestake, func(m *GuardedBucketOp) { m.Duration, m.AutoStake, m.CoSignerSig = 30, true, zeroSig() }),
	} {
		t.Run(name, func(t *testing.T) {
			data, err := m.EthData()
			require.NoError(t, err)
			back, err := GuardedBucketOpFromEthData(data)
			require.NoError(t, err)
			require.NoError(t, back.Validate(p))
			require.Equal(t, m.canonicalBytes(), back.canonicalBytes())
			require.Equal(t, m.IntrinsicGas(p), back.IntrinsicGas(p))
		})
	}
}

func TestWeb3RejectsMalformed(t *testing.T) {
	_, err := GuardedBucketOpFromEthData([]byte{1, 2})
	require.True(t, errors.Is(err, ErrWeb3Decode))
	_, err = GuardedBucketOpFromEthData([]byte{0xde, 0xad, 0xbe, 0xef, 0})
	require.True(t, errors.Is(err, ErrWeb3Decode))

	bind, err := (&BindBucketGuard{BucketIndex: 1, AlgID: alg, PublicKey: zeroPub(), AcceptSig: zeroSig()}).EthData()
	require.NoError(t, err)
	_, err = GuardedBucketOpFromEthData(bind)
	require.True(t, errors.Is(err, ErrWeb3Decode))
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bucketguard

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func FuzzGuardDeserialize(f *testing.F) {
	pk := bytes.Repeat([]byte{0x11}, 48)
	coPk := bytes.Repeat([]byte{0x22}, 48)
	for _, g := range []*Guard{
		{AlgID: alg, PublicKey: pk, Generation: 1, Nonce: 2, BoundHeight: 10, FirstBoundHeight: 10},
		{AlgID: alg, PublicKey: pk, Generation: 2, Nonce: 4, BoundHeight: 20, FirstBoundHeight: 10, CoSignerAlgID: alg, CoSignerPubKey: coPk, CoSignerExpiryHeight: 500},
		{Generation: 3, Nonce: 5, BoundHeight: 30},
	} {
		data, err := g.Serialize()
		require.NoError(f, err)
		f.Add(data)
	}
	f.Add([]byte{})
	f.Add([]byte{0x80})
	f.Fuzz(func(t *testing.T, data []byte) {
		var g Guard
		if err := g.Deserialize(data); err == nil {
			// A pre-Draft-7 record without field 6 read-normalizes FirstBoundHeight
			// to BoundHeight; restore 0 if field 6 was absent on wire before checking
			// byte-for-byte round-trip.
			enc, err := g.Serialize()
			require.NoError(t, err)
			if !bytes.Equal(data, enc) {
				g.FirstBoundHeight = 0
				encLegacy, err := g.Serialize()
				require.NoError(t, err)
				require.Equal(t, data, encLegacy, "accepted non-canonical Guard record")
			}
		}
	})
}

func FuzzGuardedBucketOpFromEthData(f *testing.F) {
	addr := bytes.Repeat([]byte{1}, 20)
	coPub := bytes.Repeat([]byte{2}, 48)
	for _, bind := range []*BindBucketGuard{
		{BucketIndex: 9, AlgID: alg, PublicKey: zeroPub(), AcceptSig: zeroSig()},
		{BucketIndex: 9, AlgID: alg, PublicKey: zeroPub(), AcceptSig: zeroSig(), CoSignerAlgID: alg, CoSignerPubKey: coPub, CoSignerExpiryHeight: 5000, CoSignerAcceptSig: zeroSig()},
	} {
		data, err := bind.EthData()
		require.NoError(f, err)
		f.Add(data)
	}
	for _, op := range []*GuardedBucketOp{
		{BucketIndex: 9, Generation: 1, Deadline: 1010, AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: OpUnstake, Sig: zeroSig()},
		{BucketIndex: 9, Generation: 1, Deadline: 1010, AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: OpWithdraw, Recipient: addr, Sig: zeroSig()},
		{BucketIndex: 9, Generation: 1, Deadline: 1010, AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: OpTransfer, NewOwner: addr, ClearGuard: true, Sig: zeroSig()},
		{BucketIndex: 9, Generation: 1, Deadline: 1010, AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: OpChangeCandidate, CandidateName: "delegateab", ExpectedCandidateID: addr, Sig: zeroSig()},
		{BucketIndex: 9, Generation: 1, Deadline: 1010, AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: OpRestake, Duration: 91, AutoStake: true, Sig: zeroSig()},
		{BucketIndex: 9, Generation: 1, Deadline: 1010, AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: OpRotate, NewGuard: zeroNewGuard(), Sig: zeroSig()},
		{BucketIndex: 9, Generation: 1, Deadline: 1010, AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: OpSetCoSigner, CoSignerAlgID: alg, CoSignerPubKey: coPub, CoSignerExpiryHeight: 5000, CoSignerAcceptSig: zeroSig(), Sig: zeroSig()},
		{BucketIndex: 9, Generation: 1, Deadline: 1010, AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: OpRenewCoSigner, CoSignerExpiryHeight: 9000, Sig: zeroSig(), CoSignerSig: zeroSig()},
		{BucketIndex: 9, Generation: 1, Deadline: 1010, AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: OpClearCoSigner, Sig: zeroSig(), CoSignerSig: zeroSig()},
		{BucketIndex: 9, Generation: 1, Deadline: 1010, AnchorHeight: testAnchorHeight, AnchorHash: testAnchorHash(), Op: OpUnstake, Sig: zeroSig(), CoSignerSig: zeroSig()},
	} {
		require.NoError(f, op.Validate(ParamsV1()))
		data, err := op.EthData()
		require.NoError(f, err)
		f.Add(data)
	}
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		if m, err := BindBucketGuardFromEthData(data); err == nil {
			encoded, err := m.EthData()
			require.NoError(t, err)
			back, err := BindBucketGuardFromEthData(encoded)
			require.NoError(t, err)
			again, err := back.EthData()
			require.NoError(t, err)
			require.Equal(t, encoded, again)
			_ = m.Validate(ParamsV1())
		}
		if m, err := GuardedBucketOpFromEthData(data); err == nil {
			_ = m.Validate(ParamsV1())
			if encoded, err := m.EthData(); err == nil {
				back, err := GuardedBucketOpFromEthData(encoded)
				require.NoError(t, err)
				again, err := back.EthData()
				require.NoError(t, err)
				require.Equal(t, encoded, again)
			}
		}
	})
}

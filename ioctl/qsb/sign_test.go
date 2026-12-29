// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package qsb

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func checkComplete(t *testing.T, req *Request) {
	t.Helper()
	r := require.New(t)
	r.True(req.Complete())
	r.NoError(Verify(req))
	out := roundTrip(t, req)
	r.NoError(Verify(out))
	call, accept, cosign, coaccept := Signatures(out)
	r.NotEqual(SigInvalid, call)
	r.NotEqual(SigInvalid, accept)
	r.NotEqual(SigInvalid, cosign)
	r.NotEqual(SigInvalid, coaccept)
	a, err := Payload(out)
	r.NoError(err)
	r.NoError(a.SanityCheck())
	gas, err := a.IntrinsicGas()
	r.NoError(err)
	r.Greater(gas, uint64(10_000))
	data, err := a.EthData()
	r.NoError(err)
	r.NotEmpty(data)
}

func TestSignOps(t *testing.T) {
	a0, a1, _ := keys(t)
	for _, o := range []bucketguard.Op{
		bucketguard.OpUnstake, bucketguard.OpWithdraw,
		bucketguard.OpChangeCandidate, bucketguard.OpRestake,
	} {
		t.Run(o.String(), func(t *testing.T) {
			t.Parallel()
			r := require.New(t)
			req, err := NewOpRequest(testState(t), testParams(t, o))
			r.NoError(err)
			r.False(req.Complete())
			r.NoError(Verify(req))
			_, err = Payload(req)
			r.Error(err)
			r.ErrorContains(SignCall(req, a1), "not the bucket's current guard key")
			r.ErrorContains(SignAccept(req, a1), "installs no primary guard key")
			r.ErrorContains(SignCoSign(req, a1), "no active co-signer")
			r.NoError(SignCall(req, a0))
			checkComplete(t, req)

			tampered := roundTrip(t, req)
			tampered.Op.Deadline++
			r.ErrorIs(Verify(tampered), bucketguard.ErrGuardSignature)
			tampered = roundTrip(t, req)
			tampered.Bucket.Owner = identityset.Address(9)
			r.ErrorIs(Verify(tampered), bucketguard.ErrGuardSignature)
			tampered = roundTrip(t, req)
			tampered.Op.AnchorHash[0] ^= 1
			r.ErrorIs(Verify(tampered), bucketguard.ErrGuardSignature)
			tampered = roundTrip(t, req)
			tampered.Op.Sponsor = identityset.Address(9).Bytes()
			r.ErrorIs(Verify(tampered), bucketguard.ErrGuardSignature)
			tampered = roundTrip(t, req)
			tampered.Op.Sig[0] ^= 1
			call, _, _, _ := Signatures(tampered)
			r.Equal(SigInvalid, call)
		})
	}
	t.Run("TRANSFER clear", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)
		req, err := NewOpRequest(testState(t), &OpParams{
			Op: bucketguard.OpTransfer, Deadline: 1100, NewOwner: identityset.Address(3), ClearGuard: true,
		})
		r.NoError(err)
		r.False(req.NeedsAccept())
		r.NoError(SignCall(req, a0))
		checkComplete(t, req)
		r.Contains(Summary(req).String(), "clearGuard removes the guard")
	})
	t.Run("ROTATE pending", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)
		req, err := NewOpRequest(testState(t), &OpParams{Op: bucketguard.OpRotate, Deadline: 1100})
		r.NoError(err)
		r.True(req.IncomingPending())
		r.ErrorContains(SignCall(req, a0), "pending")
		r.NoError(SignAccept(req, a1))
		r.False(req.IncomingPending())
		req = roundTrip(t, req)
		r.ErrorContains(req.SetIncomingKey(a0.PublicKey()), "different key")
		r.NoError(SignCall(req, a0))
		checkComplete(t, req)
		_, accept, _, _ := Signatures(req)
		r.Equal(SigValid, accept)
	})
}

func TestSignScenario2CoSignerLifecycle(t *testing.T) {
	a0, a1, b0 := keys(t)

	t.Run("Bind with Scenario 2 co-signer", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)
		s := testState(t)
		s.Guard = nil
		req, err := NewBindRequest(s, nil, &CoSignerSpec{ExpiryHeight: 2000})
		r.NoError(err)
		r.True(req.IncomingPending())
		r.True(req.IncomingCoSignerPending())
		// Primary ACCEPT commits to CoSignerPubKey, so signing ACCEPT while co-signer key is pending fails.
		r.ErrorContains(SignAccept(req, a0), "co-signer key is pending")
		r.NoError(SignCoAccept(req, b0))
		r.False(req.Complete())
		r.NoError(SignAccept(req, a0))
		checkComplete(t, req)
		m := Summary(req)
		r.Equal(SigValid, m.Accept)
		r.Equal(SigValid, m.CoAccept)
		r.Contains(m.String(), "CO_ACCEPT:")
	})

	t.Run("SET_COSIGNER pending and complete", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)
		req, err := NewOpRequest(testState(t), &OpParams{
			Op: bucketguard.OpSetCoSigner, Deadline: 1100, CoSignerExpiryHeight: 2000,
		})
		r.NoError(err)
		r.True(req.IncomingCoSignerPending())
		r.ErrorContains(SignCall(req, a0), "co-signer key is pending")
		r.ErrorContains(SignCoAccept(req, a0), "must differ from primary guard key")
		r.NoError(SignCoAccept(req, b0))
		r.False(req.Complete())
		r.NoError(SignCall(req, a0))
		checkComplete(t, req)
	})

	t.Run("2-of-2 active co-signer ops and passive expiry", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)
		cs := testCoSignedState(t, 2000)
		for _, o := range []bucketguard.Op{
			bucketguard.OpUnstake, bucketguard.OpRenewCoSigner, bucketguard.OpClearCoSigner,
		} {
			req, err := NewOpRequest(cs, testParams(t, o))
			r.NoError(err)
			r.True(req.NeedsCoSign())
			r.NoError(SignCall(req, a0))
			r.False(req.Complete(), "1-of-1 CALL must not satisfy active 2-of-2 co-signer")
			r.ErrorContains(SignCoSign(req, a1), "not the bucket's active co-signer key")
			r.NoError(SignCoSign(req, b0))
			checkComplete(t, req)

			// Domain-separated: swapping CALL sig into CoSignerSig must fail verification.
			bad := roundTrip(t, req)
			bad.Op.CoSignerSig = bytes.Clone(bad.Op.Sig)
			r.ErrorIs(Verify(bad), bucketguard.ErrGuardSignature)
			_, _, cosign, _ := Signatures(bad)
			r.Equal(SigInvalid, cosign)
		}

		// Passive expiry at execHeight (AnchorHeight + 1) >= CoSignerExpiryHeight: 1-of-1 primary suffices.
		expired := testCoSignedState(t, 1001)
		req, err := NewOpRequest(expired, testParams(t, bucketguard.OpUnstake))
		r.NoError(err)
		r.False(req.NeedsCoSign())
		r.NoError(SignCall(req, a0))
		checkComplete(t, req)
	})
}

func reparse(r *Request) (*Request, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	var out Request
	return &out, json.Unmarshal(b, &out)
}

func TestSignTransferTwoWallets(t *testing.T) {
	r := require.New(t)
	a0, _, b0 := keys(t)
	s := testState(t)

	type result struct {
		req *Request
		err error
	}
	acceptFirst, callFirst := make(chan result, 1), make(chan result, 1)
	go func() {
		p := testParams(t, bucketguard.OpTransfer)
		req, err := NewOpRequest(s, p)
		if err == nil {
			err = SignAccept(req, b0)
		}
		if err == nil {
			req, err = reparse(req)
		}
		if err == nil {
			if call, _, _, _ := Signatures(req); call != SigMissing {
				t.Errorf("CALL = %s, want missing", call)
			}
			err = SignCall(req, a0)
		}
		acceptFirst <- result{req, err}
	}()
	go func() {
		p := testParams(t, bucketguard.OpTransfer)
		p.Deadline++
		req, err := NewOpRequest(s, p)
		if err == nil {
			err = SignCall(req, a0)
		}
		if err == nil {
			req, err = reparse(req)
		}
		if err == nil {
			if err = Verify(req); err == nil {
				err = SignAccept(req, b0)
			}
		}
		callFirst <- result{req, err}
	}()
	ra, rc := <-acceptFirst, <-callFirst
	r.NoError(ra.err)
	r.NoError(rc.err)
	checkComplete(t, ra.req)
	checkComplete(t, rc.req)
	r.Equal(identityset.Address(3).String(), Summary(ra.req).ResultingOwner)

	swapped := roundTrip(t, rc.req)
	swapped.Op.NewGuard.AcceptSig = bytes.Clone(ra.req.Op.NewGuard.AcceptSig)
	r.ErrorIs(Verify(swapped), bucketguard.ErrGuardSignature)
	_, accept, _, _ := Signatures(swapped)
	r.Equal(SigInvalid, accept)

	other := roundTrip(t, ra.req)
	other.Op.NewOwner = identityset.Address(4).Bytes()
	_, accept, _, _ = Signatures(other)
	r.Equal(SigInvalid, accept)

	unsigned, err := NewOpRequest(s, testParams(t, bucketguard.OpTransfer))
	r.NoError(err)
	r.ErrorContains(SignAccept(unsigned, a0), "different key")
}

func TestSignBind(t *testing.T) {
	r := require.New(t)
	a0, a1, _ := keys(t)
	s := testState(t)
	s.Guard = &bucketguard.Guard{Generation: 2, Nonce: 1} // tombstone
	req, err := NewBindRequest(s, nil)
	r.NoError(err)
	r.True(req.IncomingPending())
	r.ErrorContains(SignCall(req, a0), "no CALL")
	r.NoError(SignAccept(req, a0))
	checkComplete(t, req)
	m := Summary(req)
	r.Equal("BIND", m.Op)
	r.Contains(m.String(), "irreversible")

	stale := roundTrip(t, req)
	stale.Guard.Generation = 1
	r.ErrorIs(Verify(stale), bucketguard.ErrGuardSignature)
	r.ErrorContains(roundTrip(t, req).SetIncomingKey(a1.PublicKey()), "different key")
}

func TestSummary(t *testing.T) {
	r := require.New(t)
	s := testState(t)
	p := testParams(t, bucketguard.OpChangeCandidate)
	p.Deadline = s.Height + MaxSafeDeadlineBlocks + 1
	req, err := NewOpRequest(s, p)
	r.NoError(err)
	m := Summary(req)
	r.Equal("testnet", m.Network)
	r.Equal("CHANGE_CANDIDATE", m.Op)
	r.Equal(SigMissing, m.Call)
	r.Equal(SigNotNeeded, m.Accept)
	r.False(m.Complete)
	text := m.String()
	for _, want := range []string{
		"CHANGE_CANDIDATE on bucket 7", "testnet (chain 2", "1234.5 IOTX",
		"candidateName:", "bot4", "expectedCandidateID:", "generation/nonce:", "3/5", "bearer authorization",
		"blocks (≈ 12h0m0s) after the read height", "anchor:", "block 1000, hash a12b0000",
		"sponsor:", "none (anyone holding the signed op can submit it)",
	} {
		r.Contains(text, want)
	}
	r.EqualValues(1000, m.AnchorHeight)
	r.Empty(m.Sponsor)

	p.Sponsor = identityset.Address(9)
	req, err = NewOpRequest(s, p)
	r.NoError(err)
	m = Summary(req)
	r.Equal(identityset.Address(9).String(), m.Sponsor)
	r.Contains(m.String(), identityset.Address(9).String()+" (the only account that can submit it)")
	r.NotContains(m.String(), "bearer authorization")
	r.False(strings.Contains(text, "ACCEPT:"))
	b, err := json.Marshal(m)
	r.NoError(err)
	r.Contains(string(b), `"expectedCandidateID":"`+identityset.Address(4).String())

	r.Equal("1 IOTX", FormatRau("1000000000000000000"))
	r.Equal("0.000000000000000001 IOTX", FormatRau("1"))
	r.Equal("x", FormatRau("x"))
}

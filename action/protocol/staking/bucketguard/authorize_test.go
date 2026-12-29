// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bucketguard

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
)

var (
	testGenesis        = [32]byte{0x9e}
	testDomain         = NewDomain(2, testGenesis)
	otherGenesisDomain = NewDomain(2, [32]byte{0x9f})
	otherChainDomain   = NewDomain(1, testGenesis)
	testSender, _      = address.FromBytes(bytes.Repeat([]byte{0x5e}, 20))
)

func signBind(t *testing.T, k *signer.PrivateKey, bucket, newGen uint64, owner address.Address) *BindBucketGuard {
	t.Helper()
	pub := k.PublicKey().Bytes()
	sig, err := k.Sign([]byte(AcceptContext), EncodeAccept(testDomain, bucket, newGen, owner, alg, pub, [CallHashLen]byte{}))
	require.NoError(t, err)
	return &BindBucketGuard{BucketIndex: bucket, AlgID: alg, PublicKey: pub, AcceptSig: sig}
}

func signBindWithCoSigner(t *testing.T, primary, coSigner *signer.PrivateKey, bucket, newGen uint64, owner address.Address, expiry uint64) *BindBucketGuard {
	t.Helper()
	pub := primary.PublicKey().Bytes()
	coPub := coSigner.PublicKey().Bytes()
	commit := BindCoSignerCommit(alg, coPub, expiry)
	acc, err := primary.Sign([]byte(AcceptContext), EncodeAccept(testDomain, bucket, newGen, owner, alg, pub, commit))
	require.NoError(t, err)
	coAcc, err := coSigner.Sign([]byte(CoAcceptContext), EncodeCoAccept(testDomain, bucket, newGen, owner, alg, pub, alg, coPub, expiry, [CallHashLen]byte{}))
	require.NoError(t, err)
	return &BindBucketGuard{
		BucketIndex:          bucket,
		AlgID:                alg,
		PublicKey:            pub,
		AcceptSig:            acc,
		CoSignerAlgID:        alg,
		CoSignerPubKey:       coPub,
		CoSignerExpiryHeight: expiry,
		CoSignerAcceptSig:    coAcc,
	}
}

func signOp(t *testing.T, cur *signer.PrivateKey, owner address.Address, op *GuardedBucketOp, next *signer.PrivateKey, resultingOwner address.Address) {
	t.Helper()
	if next != nil {
		pub := next.PublicKey().Bytes()
		op.NewGuard = &NewGuard{AlgID: alg, PublicKey: pub}
		h := CallHash(testDomain, owner, op)
		acc, err := next.Sign([]byte(AcceptContext), EncodeAccept(testDomain, op.BucketIndex, op.Generation+1, resultingOwner, alg, pub, h))
		require.NoError(t, err)
		op.NewGuard.AcceptSig = acc
	}
	sig, err := cur.Sign([]byte(CallContext), EncodeCall(testDomain, owner, op))
	require.NoError(t, err)
	op.Sig = sig
}

func signCoSignedOp(t *testing.T, primary, coSigner *signer.PrivateKey, owner address.Address, op *GuardedBucketOp) {
	t.Helper()
	call := EncodeCall(testDomain, owner, op)
	sig, err := primary.Sign([]byte(CallContext), call)
	require.NoError(t, err)
	coSig, err := coSigner.Sign([]byte(CoSignContext), call)
	require.NoError(t, err)
	op.Sig = sig
	op.CoSignerSig = coSig
}

func signSetCoSignerOp(t *testing.T, primary, incomingCo *signer.PrivateKey, owner address.Address, op *GuardedBucketOp, expiry uint64) {
	t.Helper()
	op.Op = OpSetCoSigner
	op.CoSignerAlgID = alg
	op.CoSignerPubKey = incomingCo.PublicKey().Bytes()
	op.CoSignerExpiryHeight = expiry
	call := EncodeCall(testDomain, owner, op)
	sig, err := primary.Sign([]byte(CallContext), call)
	require.NoError(t, err)
	coAcc, err := incomingCo.Sign([]byte(CoAcceptContext), EncodeCoAccept(
		testDomain, op.BucketIndex, op.Generation+1, owner,
		alg, primary.PublicKey().Bytes(),
		alg, op.CoSignerPubKey, expiry, CallHash(testDomain, owner, op),
	))
	require.NoError(t, err)
	op.Sig = sig
	op.CoSignerAcceptSig = coAcc
}

func blockHash(h uint64) ([32]byte, error) {
	return sha256.Sum256(binary.BigEndian.AppendUint64(nil, h)), nil
}

func anchored(op *GuardedBucketOp, h uint64) *GuardedBucketOp {
	hash, _ := blockHash(h)
	op.AnchorHeight, op.AnchorHash = h, hash[:]
	return op
}

func env(height uint64, sender address.Address) OpEnv {
	return OpEnv{
		Height: height,
		Sender: sender,
		AnchorRing: func(h uint64) (AnchorEntry, error) {
			bh, err := blockHash(h)
			return AnchorEntry{RecordedHeight: h, Hash: bh, Exists: true}, err
		},
	}
}

func authorize(t *testing.T, cur *Guard, owner address.Address, op *GuardedBucketOp, height uint64) (*Guard, bool) {
	t.Helper()
	p := ParamsV1()
	require.NoError(t, op.Validate(p))
	require.NoError(t, CheckOp(p, cur, op, env(height, testSender)))
	require.NoError(t, CheckCoSignerPreconditions(p, cur, op, height))
	require.NoError(t, CheckCoSignerSigPresence(cur, op, height))
	_, err := VerifyOp(p, testDomain, owner, cur, op, height)
	require.NoError(t, err)
	return Next(cur, op, height)
}

func TestScenario1LifecycleAndFirstBoundHeight(t *testing.T) {
	p := ParamsV1()
	alice, bob := testAddr(t, 0xa1), testAddr(t, 0xb0)
	keyA, keyB, keyC, keyD := newTestKey(t, 1), newTestKey(t, 2), newTestKey(t, 3), newTestKey(t, 4)
	defer keyA.Close()
	defer keyB.Close()
	defer keyC.Close()
	defer keyD.Close()
	const bucket = 7

	// BIND at height 100 -> FirstBoundHeight = 100, BoundHeight = 100.
	bind := signBind(t, keyA, bucket, 1, alice)
	require.NoError(t, bind.Validate(p))
	g, err := AuthorizeBind(p, testDomain, alice, BindScope{}, nil, bind, 100)
	require.NoError(t, err)
	require.Equal(t, uint64(100), g.BoundHeight)
	require.Equal(t, uint64(100), g.FirstBoundHeight)

	// ROTATE at height 150 -> BoundHeight = 150, FirstBoundHeight stays 100!
	rot := anchored(&GuardedBucketOp{BucketIndex: bucket, Generation: 1, Nonce: 0, Deadline: 200, Op: OpRotate}, 140)
	signOp(t, keyA, alice, rot, keyB, alice)
	g, deleted := authorize(t, g, alice, rot, 150)
	require.False(t, deleted)
	require.Equal(t, uint64(2), g.Generation)
	require.Equal(t, uint64(1), g.Nonce)
	require.Equal(t, uint64(150), g.BoundHeight)
	require.Equal(t, uint64(100), g.FirstBoundHeight)

	// TRANSFER + newGuard at height 210 -> BoundHeight = 210, FirstBoundHeight stays 100!
	xfer := anchored(&GuardedBucketOp{BucketIndex: bucket, Generation: 2, Nonce: 1, Deadline: 250, Op: OpTransfer, NewOwner: bob.Bytes()}, 200)
	signOp(t, keyB, alice, xfer, keyC, bob)
	g, deleted = authorize(t, g, alice, xfer, 210)
	require.False(t, deleted)
	require.Equal(t, uint64(3), g.Generation)
	require.Equal(t, uint64(2), g.Nonce)
	require.Equal(t, uint64(210), g.BoundHeight)
	require.Equal(t, uint64(100), g.FirstBoundHeight)

	// TRANSFER + clearGuard at height 300 -> tombstone, FirstBoundHeight cleared to 0, counters preserved.
	clearXfer := anchored(&GuardedBucketOp{BucketIndex: bucket, Generation: 3, Nonce: 2, Deadline: 350, Op: OpTransfer, NewOwner: alice.Bytes(), ClearGuard: true}, 290)
	signOp(t, keyC, bob, clearXfer, nil, nil)
	g, deleted = authorize(t, g, bob, clearXfer, 300)
	require.False(t, deleted)
	require.False(t, g.IsGuarded())
	require.Equal(t, uint64(4), g.Generation)
	require.Equal(t, uint64(3), g.Nonce)
	require.Equal(t, uint64(300), g.BoundHeight)
	require.Zero(t, g.FirstBoundHeight)

	// Rebind from tombstone at height 400 -> Generation = 5, Nonce = 3, FirstBoundHeight = 400.
	rebind := signBind(t, keyD, bucket, 5, alice)
	g, err = AuthorizeBind(p, testDomain, alice, BindScope{}, g, rebind, 400)
	require.NoError(t, err)
	require.Equal(t, uint64(5), g.Generation)
	require.Equal(t, uint64(3), g.Nonce)
	require.Equal(t, uint64(400), g.BoundHeight)
	require.Equal(t, uint64(400), g.FirstBoundHeight)

	// Domain replay rejected.
	w := anchored(&GuardedBucketOp{BucketIndex: bucket, Generation: 5, Nonce: 3, Deadline: 450, Op: OpWithdraw, Recipient: bob.Bytes()}, 420)
	signOp(t, keyD, alice, w, nil, nil)
	_, err = VerifyOp(p, otherGenesisDomain, alice, g, w, 430)
	require.ErrorIs(t, err, ErrGuardSignature)
	_, err = VerifyOp(p, otherChainDomain, alice, g, w, 430)
	require.ErrorIs(t, err, ErrGuardSignature)
	g, deleted = authorize(t, g, alice, w, 430)
	require.True(t, deleted)
	require.Nil(t, g)
}

func TestScenario2ExpiringCoSignerLifecycleAndPassiveExpiry(t *testing.T) {
	p := ParamsV1()
	alice, bob := testAddr(t, 0xa1), testAddr(t, 0xb0)
	primary, co1, co2, rotKey := newTestKey(t, 10), newTestKey(t, 11), newTestKey(t, 12), newTestKey(t, 13)
	defer primary.Close()
	defer co1.Close()
	defer co2.Close()
	defer rotKey.Close()
	const bucket = 42

	// 1. Bind with co-signer expiring at height 500 (bound at height 100).
	bind := signBindWithCoSigner(t, primary, co1, bucket, 1, alice, 500)
	require.NoError(t, bind.Validate(p))

	// Out-of-range expiry at height 500 (expiry <= height) fails ErrGuardMismatch; tampered expiry fails ErrGuardSignature.
	_, err := AuthorizeBind(p, testDomain, alice, BindScope{}, nil, bind, 500)
	require.ErrorIs(t, err, ErrGuardMismatch)
	tampered := *bind
	tampered.CoSignerExpiryHeight = 501
	_, err = AuthorizeBind(p, testDomain, alice, BindScope{}, nil, &tampered, 100)
	require.ErrorIs(t, err, ErrGuardSignature)

	g, err := AuthorizeBind(p, testDomain, alice, BindScope{}, nil, bind, 100)
	require.NoError(t, err)
	require.True(t, g.IsCoSignerActive(100))
	require.True(t, g.IsCoSignerActive(499))
	require.False(t, g.IsCoSignerActive(500))
	require.Equal(t, uint64(100), g.FirstBoundHeight)

	// 2. While active (height 200 < 500):
	//    - 1-sig UNSTAKE fails ErrGuardSignature.
	unstake1 := anchored(&GuardedBucketOp{BucketIndex: bucket, Generation: 1, Nonce: 0, Deadline: 300, Op: OpUnstake}, 190)
	signOp(t, primary, alice, unstake1, nil, nil)
	_, err = VerifyOp(p, testDomain, alice, g, unstake1, 200)
	require.ErrorIs(t, err, ErrGuardSignature)

	//    - Swapped contexts (co-signer signing under CallContext) fails ErrGuardSignature.
	swapped := anchored(&GuardedBucketOp{BucketIndex: bucket, Generation: 1, Nonce: 0, Deadline: 300, Op: OpUnstake}, 190)
	call := EncodeCall(testDomain, alice, swapped)
	swapped.Sig, _ = primary.Sign([]byte(CallContext), call)
	swapped.CoSignerSig, _ = co1.Sign([]byte(CallContext), call)
	_, err = VerifyOp(p, testDomain, alice, g, swapped, 200)
	require.ErrorIs(t, err, ErrGuardSignature)

	//    - ROTATE, TRANSFER+newGuard, SET_COSIGNER fail ErrGuardScope while co-signer active.
	rotBlocked := anchored(&GuardedBucketOp{BucketIndex: bucket, Generation: 1, Nonce: 0, Deadline: 300, Op: OpRotate}, 190)
	signOp(t, primary, alice, rotBlocked, rotKey, alice)
	require.ErrorIs(t, CheckCoSignerPreconditions(p, g, rotBlocked, 200), ErrGuardScope)

	xferNewBlocked := anchored(&GuardedBucketOp{BucketIndex: bucket, Generation: 1, Nonce: 0, Deadline: 300, Op: OpTransfer, NewOwner: bob.Bytes()}, 190)
	signOp(t, primary, alice, xferNewBlocked, rotKey, bob)
	require.ErrorIs(t, CheckCoSignerPreconditions(p, g, xferNewBlocked, 200), ErrGuardScope)

	setBlocked := anchored(&GuardedBucketOp{BucketIndex: bucket, Generation: 1, Nonce: 0, Deadline: 300}, 190)
	signSetCoSignerOp(t, primary, co2, alice, setBlocked, 900)
	require.ErrorIs(t, CheckCoSignerPreconditions(p, g, setBlocked, 200), ErrGuardScope)

	//    - IIP-66 ENDORSER_CONSENT handoff is blocked while co-signer is active.
	require.ErrorIs(t, CheckEndorserConsentEligible(g, 200), ErrGuardScope)

	//    - 2-of-2 UNSTAKE succeeds!
	unstake2 := anchored(&GuardedBucketOp{BucketIndex: bucket, Generation: 1, Nonce: 0, Deadline: 300, Op: OpUnstake}, 190)
	signCoSignedOp(t, primary, co1, alice, unstake2)
	g, _ = authorize(t, g, alice, unstake2, 200)
	require.Equal(t, uint64(1), g.Generation)
	require.Equal(t, uint64(1), g.Nonce)
	require.Equal(t, uint64(500), g.CoSignerExpiryHeight)

	// 3. RENEW_COSIGNER at height 250 extends expiry from 500 to 800 (generation unchanged, nonce + 1).
	renew := anchored(&GuardedBucketOp{BucketIndex: bucket, Generation: 1, Nonce: 1, Deadline: 300, Op: OpRenewCoSigner, CoSignerExpiryHeight: 800}, 240)
	signCoSignedOp(t, primary, co1, alice, renew)
	g, _ = authorize(t, g, alice, renew, 250)
	require.Equal(t, uint64(1), g.Generation)
	require.Equal(t, uint64(2), g.Nonce)
	require.Equal(t, uint64(800), g.CoSignerExpiryHeight)
	require.Equal(t, uint64(100), g.FirstBoundHeight)

	// 4. Passive expiry boundary: at height 799 co-signer is still active; at height 800 it expires passively!
	require.ErrorIs(t, CheckEndorserConsentEligible(g, 799), ErrGuardScope)
	require.NoError(t, CheckEndorserConsentEligible(g, 800))

	// At height 800, a stale 2-sig op carrying coSignerSig fails ErrGuardScope.
	stale2Sig := anchored(&GuardedBucketOp{BucketIndex: bucket, Generation: 1, Nonce: 2, Deadline: 850, Op: OpRestake, Duration: 7}, 790)
	signCoSignedOp(t, primary, co1, alice, stale2Sig)
	require.ErrorIs(t, CheckCoSignerSigPresence(g, stale2Sig, 800), ErrGuardScope)

	// At height 800, a 1-sig primary RESTAKE succeeds unilaterally and deterministically clears expired co-signer fields!
	restake1 := anchored(&GuardedBucketOp{BucketIndex: bucket, Generation: 1, Nonce: 2, Deadline: 850, Op: OpRestake, Duration: 7}, 790)
	signOp(t, primary, alice, restake1, nil, nil)
	g, _ = authorize(t, g, alice, restake1, 800)
	require.Equal(t, uint64(1), g.Generation)
	require.Equal(t, uint64(3), g.Nonce)
	require.Zero(t, g.CoSignerAlgID)
	require.Empty(t, g.CoSignerPubKey)
	require.Zero(t, g.CoSignerExpiryHeight)
	require.Equal(t, uint64(100), g.FirstBoundHeight)

	// 5. SET_COSIGNER (op 10) attaches co2 until height 1200 (generation + 1, nonce + 1, FirstBoundHeight preserved).
	setCo := anchored(&GuardedBucketOp{BucketIndex: bucket, Generation: 1, Nonce: 3, Deadline: 900}, 810)
	signSetCoSignerOp(t, primary, co2, alice, setCo, 1200)
	g, _ = authorize(t, g, alice, setCo, 820)
	require.Equal(t, uint64(2), g.Generation)
	require.Equal(t, uint64(4), g.Nonce)
	require.Equal(t, uint64(820), g.BoundHeight)
	require.Equal(t, uint64(100), g.FirstBoundHeight)
	require.True(t, g.IsCoSignerActive(820))

	// 6. CLEAR_COSIGNER (op 12) clears co2 by mutual consent at height 900 (generation + 1, nonce + 1, FirstBoundHeight preserved),
	//    immediately enabling ROTATE in the next transaction!
	clearCo := anchored(&GuardedBucketOp{BucketIndex: bucket, Generation: 2, Nonce: 4, Deadline: 950, Op: OpClearCoSigner}, 890)
	signCoSignedOp(t, primary, co2, alice, clearCo)
	g, _ = authorize(t, g, alice, clearCo, 900)
	require.Equal(t, uint64(3), g.Generation)
	require.Equal(t, uint64(5), g.Nonce)
	require.Equal(t, uint64(900), g.BoundHeight)
	require.Equal(t, uint64(100), g.FirstBoundHeight)
	require.False(t, g.IsCoSignerActive(900))
	require.Empty(t, g.CoSignerPubKey)

	rotAfter := anchored(&GuardedBucketOp{BucketIndex: bucket, Generation: 3, Nonce: 5, Deadline: 980, Op: OpRotate}, 910)
	signOp(t, primary, alice, rotAfter, rotKey, alice)
	g, _ = authorize(t, g, alice, rotAfter, 920)
	require.Equal(t, uint64(4), g.Generation)
	require.Equal(t, uint64(6), g.Nonce)
	require.Equal(t, uint64(100), g.FirstBoundHeight)
}

func TestAnchorRingAndIIP66HandoffRules(t *testing.T) {
	p := ParamsV1()
	cur := &Guard{AlgID: alg, PublicKey: zeroPub(), Generation: 1, Nonce: 0, BoundHeight: 10, FirstBoundHeight: 10}
	op := anchored(&GuardedBucketOp{BucketIndex: 1, Generation: 1, Nonce: 0, Deadline: 110, Op: OpUnstake, Sig: zeroSig()}, 100)

	// 1. QSBHeight == 0 underflow safety.
	require.NoError(t, CheckOp(p, cur, op, OpEnv{
		Height: 101, QSBHeight: 0,
		AnchorRing: func(h uint64) (AnchorEntry, error) {
			bh, _ := blockHash(h)
			return AnchorEntry{RecordedHeight: h, Hash: bh, Exists: true}, nil
		},
	}))

	// 2. anchorHeight < QSBHeight - 1 fails ErrGuardMismatch without reading state.
	readCalled := false
	err := CheckOp(p, cur, op, OpEnv{
		Height: 105, QSBHeight: 102, // QSBHeight - 1 == 101 > anchorHeight 100
		AnchorRing: func(uint64) (AnchorEntry, error) {
			readCalled = true
			return AnchorEntry{}, nil
		},
	})
	require.ErrorIs(t, err, ErrGuardMismatch)
	require.False(t, readCalled)

	// 3. Absent or overwritten slot in _anchorRing fails ErrGuardMismatch (not fatal).
	err = CheckOp(p, cur, op, OpEnv{
		Height: 105, QSBHeight: 50,
		AnchorRing: func(uint64) (AnchorEntry, error) {
			return AnchorEntry{Exists: false}, nil
		},
	})
	require.ErrorIs(t, err, ErrGuardMismatch)

	err = CheckOp(p, cur, op, OpEnv{
		Height: 105, QSBHeight: 50,
		AnchorRing: func(h uint64) (AnchorEntry, error) {
			bh, _ := blockHash(h)
			return AnchorEntry{RecordedHeight: h + p.AnchorRingSize, Hash: bh, Exists: true}, nil
		},
	})
	require.ErrorIs(t, err, ErrGuardMismatch)

	// 4. Storage backend error propagates unwrapped as fatal (NOT ErrGuardMismatch).
	ioErr := errors.New("pebble disk I/O failure")
	err = CheckOp(p, cur, op, OpEnv{
		Height: 105, QSBHeight: 50,
		AnchorRing: func(uint64) (AnchorEntry, error) {
			return AnchorEntry{}, ioErr
		},
	})
	require.ErrorIs(t, err, ioErr)
	require.NotErrorIs(t, err, ErrGuardMismatch)

	// 5. Counter overflow checks.
	maxNonce := *cur
	maxNonce.Nonce = math.MaxUint64
	opMaxN := *op
	opMaxN.Nonce = math.MaxUint64
	require.ErrorIs(t, CheckOp(p, &maxNonce, &opMaxN, env(105, testSender)), ErrGuardMismatch)

	maxGen := *cur
	maxGen.Generation = math.MaxUint64
	opSet := *op
	opSet.Generation = math.MaxUint64
	opSet.Op = OpSetCoSigner
	require.ErrorIs(t, CheckOp(p, &maxGen, &opSet, env(105, testSender)), ErrGuardMismatch)

	// 6. IIP-66 MIGRATE_TO_BUCKET_GUARD algorithm gate (§2): 0x0012 succeeds, 0x0022 rejected.
	migrated, err := AuthorizeMigrationToBucketGuard(p, nil, AlgSLHDSA192s, zeroPub(), 500)
	require.NoError(t, err)
	require.Equal(t, uint64(500), migrated.FirstBoundHeight)
	_, err = AuthorizeMigrationToBucketGuard(p, nil, 0x0022, zeroPub(), 500)
	require.ErrorIs(t, err, ErrGuardScope)
}

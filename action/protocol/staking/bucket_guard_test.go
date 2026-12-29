// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/mohae/deepcopy"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/contractstaking"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

const testGuardChainID = 2

// guardTestCtx returns a context at height 10 and blkTime with every fork up
// to QSB active when qsb is true, and with QSB inactive otherwise.
func guardTestCtx(t *testing.T, qsb bool, blkTime time.Time, caller address.Address) context.Context {
	forkHeight := uint64(1)
	if !qsb {
		forkHeight = 1_000_000
	}
	return guardTestCtxAtHeight(t, forkHeight, 10, qsb, blkTime, caller)
}

func guardTestCtxAtHeight(t *testing.T, forkHeight, height uint64, wantQSB bool, blkTime time.Time, caller address.Address) context.Context {
	g := deepcopy.Copy(genesis.TestDefault()).(genesis.Genesis)
	g.ToBeEnabledBlockHeight = 1
	testutil.NormalizeGenesisHeights(&g.Blockchain)
	g.ToBeEnabledBlockHeight = forkHeight
	var tip protocol.TipInfo
	if height > 0 {
		h, _ := testBlockHash(height - 1)
		tip = protocol.TipInfo{Height: height - 1, Hash: h}
	}
	ctx := genesis.WithGenesisContext(context.Background(), g)
	ctx = protocol.WithRegistry(ctx, protocol.NewRegistry())
	ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{
		ChainID:      testGuardChainID,
		Tip:          tip,
		GetBlockHash: testBlockHash,
	})
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: height, BlockTimeStamp: blkTime})
	ctx = protocol.WithActionCtx(ctx, protocol.ActionCtx{Caller: caller, GasPrice: big.NewInt(0)})
	ctx = protocol.WithFeatureCtx(ctx)
	require.Equal(t, wantQSB, protocol.MustGetFeatureCtx(ctx).EnableAssetShelter)
	return ctx
}

// testBlockHash is the chain of the guard tests: block h has hash
// SHA-256(uint64_be(h)).
func testBlockHash(h uint64) (hash.Hash256, error) {
	return sha256.Sum256(byteutil.Uint64ToBytesBigEndian(h)), nil
}

// seedAnchorRing populates _anchorRing slots [from..to] in sm with testBlockHash.
func seedAnchorRing(t *testing.T, sm protocol.StateManager, from, to uint64) {
	t.Helper()
	for h := from; h <= to; h++ {
		bh, err := testBlockHash(h)
		require.NoError(t, err)
		require.NoError(t, putAnchorRing(sm, h, bh))
	}
}

// testAnchorHeight is the anchor block of the ops signed by signGuardOp,
// below the height 10 of guardTestCtx.
const testAnchorHeight = 5

func testGuardKey(t *testing.T, fill byte) *signer.PrivateKey {
	k, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSASHA2192s, bytes.Repeat([]byte{fill}, signer.SeedSize(pqcrypto.AlgSLHDSASHA2192s)))
	require.NoError(t, err)
	return k
}

func keyAlg(k *signer.PrivateKey) uint32 { return uint32(k.PublicKey().Alg()) }

// guardBucket stores a guard record for bucket index with key k and seeds
// _anchorRing slots 0..9 in sm.
func guardBucket(t *testing.T, sm protocol.StateManager, index uint64, k *signer.PrivateKey, generation, nonce uint64) *bucketguard.Guard {
	seedAnchorRing(t, sm, 0, 9)
	g := &bucketguard.Guard{
		AlgID:            keyAlg(k),
		PublicKey:        k.PublicKey().Bytes(),
		Generation:       generation,
		Nonce:            nonce,
		BoundHeight:      1,
		FirstBoundHeight: 1,
	}
	require.NoError(t, putBucketGuard(sm, index, g))
	return g
}

// signGuardOp fills op's counters, deadline and, unless set, its anchor
// (block testAnchorHeight) from cur, and signs its CALL with k for a bucket
// owned by owner.
func signGuardOp(ctx context.Context, t *testing.T, k *signer.PrivateKey, owner address.Address, cur *bucketguard.Guard, op *bucketguard.GuardedBucketOp) *bucketguard.GuardedBucketOp {
	op.Generation, op.Nonce, op.Deadline = cur.Generation, cur.Nonce, 100
	if op.AnchorHeight == 0 {
		h, _ := testBlockHash(testAnchorHeight)
		op.AnchorHeight, op.AnchorHash = testAnchorHeight, h[:]
	}
	sig, err := k.Sign([]byte(bucketguard.CallContext), bucketguard.EncodeCall(guardDomain(ctx), owner, op))
	require.NoError(t, err)
	op.Sig = sig
	return op
}

// grantFor verifies a CALL signed by k for op and returns its grant.
func grantFor(ctx context.Context, t *testing.T, k *signer.PrivateKey, owner address.Address, cur *bucketguard.Guard, op *bucketguard.GuardedBucketOp) *bucketguard.Grant {
	op = signGuardOp(ctx, t, k, owner, cur, op)
	grant, err := bucketguard.VerifyOp(bucketguard.ParamsV1(), guardDomain(ctx), owner, cur, op, protocol.MustGetBlockCtx(ctx).BlockHeight)
	require.NoError(t, err)
	return grant
}

func requireGuarded(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	r, ok := err.(ReceiptError)
	require.True(t, ok, "want a receipt error, got %v", err)
	require.Equal(t, uint64(iotextypes.ReceiptStatus_ErrBucketGuarded), r.ReceiptStatus(), err.Error())
}

// TestBucketWriteAuthorization covers the IIP-65 §10 checks in the candidate
// state manager: bucket writes and deletions, self-stake references and
// endorsements of a guarded bucket.
func TestBucketWriteAuthorization(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	owner1, owner2 := identityset.Address(1), identityset.Address(2)
	buckets := []*bucketConfig{
		{owner1, owner2, "1200000000000000000000000", 30, false, false, nil, 0},
		{owner1, owner2, "1200000000000000000000000", 30, false, false, nil, 0},
	}
	cands := []*candidateConfig{{owner1, identityset.Address(7), owner1, "test1"}}
	k := testGuardKey(t, 1)
	ctx := guardTestCtx(t, true, timeBlock, owner2)

	newState := func() (protocol.StateManager, CandidateStateManager, *bucketguard.Guard) {
		sm, _, _, _ := initTestStateWithHeight(t, ctrl, buckets, cands, 10)
		cur := guardBucket(t, sm, 0, k, 1, 0)
		csm, err := NewCandidateStateManagerWithContext(ctx, sm)
		r.NoError(err)
		return sm, csm, cur
	}
	bucket := func(csm CandidateStateManager, index uint64) *VoteBucket {
		b, err := csm.NativeBucket(index)
		r.NoError(err)
		return b
	}

	t.Run("legacy authority may only add stake", func(t *testing.T) {
		_, csm, _ := newState()
		b := bucket(csm, 0)
		b.StakedAmount.Add(b.StakedAmount, big.NewInt(1))
		r.NoError(csm.updateBucket(0, b, legacyAuth))

		b = bucket(csm, 0)
		b.StakedAmount.Sub(b.StakedAmount, big.NewInt(2))
		requireGuarded(t, csm.updateBucket(0, b, legacyAuth))
		b = bucket(csm, 0)
		b.Owner = identityset.Address(3)
		requireGuarded(t, csm.updateBucket(0, b, legacyAuth))
		requireGuarded(t, csm.delBucketAndIndex(owner2, owner1, 0, legacyAuth))

		// bucket 1 is not guarded
		b = bucket(csm, 1)
		b.Owner = identityset.Address(3)
		r.NoError(csm.updateBucket(1, b, legacyAuth))
	})

	t.Run("a grant covers its own bucket, counters and fields", func(t *testing.T) {
		sm, csm, cur := newState()
		unstake := grantFor(ctx, t, k, owner2, cur, &bucketguard.GuardedBucketOp{BucketIndex: 0, Op: bucketguard.OpUnstake})

		b := bucket(csm, 0)
		b.Owner = identityset.Address(3)
		requireGuarded(t, csm.updateBucket(0, b, guardAuth(unstake)))
		requireGuarded(t, csm.delBucketAndIndex(owner2, owner1, 0, guardAuth(unstake)))
		b = bucket(csm, 0)
		b.UnstakeStartTime = timeBlock
		r.NoError(csm.updateBucket(0, b, guardAuth(unstake)))

		// once the counters move, the grant no longer covers the bucket
		guardBucket(t, sm, 0, k, 1, 1)
		b = bucket(csm, 0)
		b.UnstakeStartTime = timeBlock.Add(time.Hour)
		requireGuarded(t, csm.updateBucket(0, b, guardAuth(unstake)))
	})

	t.Run("a withdraw grant deletes its bucket only", func(t *testing.T) {
		sm, csm, cur := newState()
		guardBucket(t, sm, 1, k, 1, 0)
		withdraw := grantFor(ctx, t, k, owner2, cur, &bucketguard.GuardedBucketOp{BucketIndex: 0, Op: bucketguard.OpWithdraw, Recipient: owner2.Bytes()})
		requireGuarded(t, csm.delBucketAndIndex(owner2, owner1, 1, guardAuth(withdraw)))
		r.NoError(csm.delBucketAndIndex(owner2, owner1, 0, guardAuth(withdraw)))
	})

	t.Run("a guarded bucket cannot become a self-stake bucket", func(t *testing.T) {
		_, csm, _ := newState()
		c := csm.GetByName("test1")
		c.SelfStakeBucketIdx = 0
		requireGuarded(t, csm.Upsert(c))
		c.SelfStakeBucketIdx = 1
		r.NoError(csm.Upsert(c))
	})

	t.Run("a guarded bucket cannot be endorsed or unendorsed via legacy authority", func(t *testing.T) {
		sm, _, _ := newState()
		esm := NewEndorsementStateManager(sm).enforceBucketGuard(true)
		requireGuarded(t, esm.Put(0, &Endorsement{ExpireHeight: 100}))
		requireGuarded(t, esm.Delete(0))
		r.NoError(esm.Put(1, &Endorsement{ExpireHeight: 100}))
		r.NoError(esm.Delete(1))
	})

	t.Run("nothing is enforced before the fork", func(t *testing.T) {
		sm, _, _, _ := initTestStateWithHeight(t, ctrl, buckets, cands, 10)
		guardBucket(t, sm, 0, k, 1, 0)
		csm, err := NewCandidateStateManagerWithContext(guardTestCtx(t, false, timeBlock, owner2), sm)
		r.NoError(err)
		b := bucket(csm, 0)
		b.Owner = identityset.Address(3)
		r.NoError(csm.updateBucket(0, b, legacyAuth))
		r.NoError(NewEndorsementStateManager(sm).Put(0, &Endorsement{ExpireHeight: 100}))
	})
}

// TestGuardedOpVerifiesBeforeWriting checks IIP-65 §9.2: a guarded op whose
// signature fails writes nothing at all, even before the staking snapshot is
// reverted, and the same op signed by the guard succeeds.
func TestGuardedOpVerifiesBeforeWriting(t *testing.T) {
	owner1, owner2 := identityset.Address(1), identityset.Address(2)
	fresh := identityset.Address(25) // no account yet
	cands := []*candidateConfig{
		{owner1, identityset.Address(7), owner1, "test1"},
		{owner2, identityset.Address(8), owner2, "test2"},
	}
	guardKey, otherKey := testGuardKey(t, 1), testGuardKey(t, 2)
	for _, tc := range []struct {
		name   string
		bucket *bucketConfig
		op     *bucketguard.GuardedBucketOp
	}{
		{"unstake", &bucketConfig{owner1, owner2, "1200000000000000000000000", 30, false, false, nil, 0},
			&bucketguard.GuardedBucketOp{Op: bucketguard.OpUnstake}},
		{"withdraw to a new account", &bucketConfig{owner1, owner2, "1200000000000000000000000", 30, false, false, &timeBeforeBlockII, 0},
			&bucketguard.GuardedBucketOp{Op: bucketguard.OpWithdraw, Recipient: fresh.Bytes()}},
		{"transfer", &bucketConfig{owner1, owner2, "1200000000000000000000000", 30, true, false, nil, 0},
			&bucketguard.GuardedBucketOp{Op: bucketguard.OpTransfer, NewOwner: fresh.Bytes(), ClearGuard: true}},
		{"change candidate", &bucketConfig{owner1, owner2, "1200000000000000000000000", 30, true, false, nil, 0},
			&bucketguard.GuardedBucketOp{Op: bucketguard.OpChangeCandidate, CandidateName: "test2", ExpectedCandidateID: owner2.Bytes()}},
		{"restake", &bucketConfig{owner1, owner2, "1200000000000000000000000", 30, true, false, nil, 0},
			&bucketguard.GuardedBucketOp{Op: bucketguard.OpRestake, Duration: 60, AutoStake: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			ctrl := gomock.NewController(t)
			ctx := guardTestCtx(t, true, timeBlock, identityset.Address(3))
			run := func(k *signer.PrivateKey) (error, int, protocol.StateManager, CandidateStateManager, map[string]string) {
				sm, p, _, _ := initTestStateWithHeight(t, ctrl, []*bucketConfig{tc.bucket}, cands, 10)
				cur := guardBucket(t, sm, 0, guardKey, 1, 0)
				counted := &writeCountingSM{StateManager: sm}
				csm, err := NewCandidateStateManagerWithContext(ctx, counted)
				r.NoError(err)
				b, err := csm.NativeBucket(0)
				r.NoError(err)
				r.NoError(csm.DebitBucketPool(b.StakedAmount, true))
				before := dumpStakingState(t, csm, sm)
				counted.writes = 0
				op := *tc.op
				_, _, err = p.handleGuardedBucketOp(ctx, action.NewGuardedBucketOp(signGuardOp(ctx, t, k, owner2, cur, &op)), csm)
				return err, counted.writes, sm, csm, before
			}

			err, writes, sm, csm, before := run(otherKey)
			re, ok := err.(ReceiptError)
			r.True(ok, "want a receipt error, got %v", err)
			r.Equal(uint64(iotextypes.ReceiptStatus_ErrGuardSignature), re.ReceiptStatus())
			r.Zero(writes, "nothing may be written before the signature is verified")
			r.Equal(before, dumpStakingState(t, csm, sm))

			err, writes, sm, _, _ = run(guardKey)
			r.NoError(err)
			r.NotZero(writes)
			g, err := getBucketGuard(sm, 0)
			r.NoError(err)
			if tc.op.Op == bucketguard.OpWithdraw {
				r.Nil(g, "withdraw deletes the guard record")
			} else {
				r.Equal(uint64(1), g.Nonce)
			}
		})
	}
}

// failingAnchorSM injects an I/O read failure on _anchorRing slots once armed.
type failingAnchorSM struct {
	protocol.StateManager
	armed bool
}

func (sm *failingAnchorSM) State(s interface{}, opts ...protocol.StateOption) (uint64, error) {
	if sm.armed {
		cfg, err := protocol.CreateStateConfig(opts...)
		if err == nil && cfg.Namespace == _stakingNameSpace && len(cfg.Key) > 0 && cfg.Key[0] == _anchorRing {
			return 0, errors.New("disk")
		}
	}
	return sm.StateManager.State(s, opts...)
}

// TestGuardedOpExecutionRules covers the IIP-65 execution checks that come
// before the signatures: sponsor binding (step 3), _anchorRing lookup (step 4)
// and the TRANSFER newOwner rules (step 5). Each failure writes nothing and
// reports its status.
func TestGuardedOpExecutionRules(t *testing.T) {
	owner1, owner2 := identityset.Address(1), identityset.Address(2)
	sponsor, other := identityset.Address(3), identityset.Address(4)
	contract := identityset.Address(26)
	cands := []*candidateConfig{{owner1, identityset.Address(7), owner1, "test1"}}
	guardKey := testGuardKey(t, 1)
	anchorAt := func(h uint64) func(*bucketguard.GuardedBucketOp) {
		return func(op *bucketguard.GuardedBucketOp) {
			hh, _ := testBlockHash(h)
			op.AnchorHeight, op.AnchorHash = h, hh[:]
		}
	}
	protocolAddr := func(id string) []byte {
		h := hash.Hash160b([]byte(id))
		return h[:]
	}
	unstake := func(f ...func(*bucketguard.GuardedBucketOp)) *bucketguard.GuardedBucketOp {
		op := &bucketguard.GuardedBucketOp{Op: bucketguard.OpUnstake}
		for _, f := range f {
			f(op)
		}
		return op
	}
	clearTo := func(to []byte) *bucketguard.GuardedBucketOp {
		return &bucketguard.GuardedBucketOp{Op: bucketguard.OpTransfer, NewOwner: to, ClearGuard: true}
	}
	for _, tc := range []struct {
		name   string
		sender address.Address
		op     *bucketguard.GuardedBucketOp
		status iotextypes.ReceiptStatus // Success: no error
	}{
		{"bound sponsor sends", sponsor, unstake(func(op *bucketguard.GuardedBucketOp) { op.Sponsor = sponsor.Bytes() }), iotextypes.ReceiptStatus_Success},
		{"another sender", other, unstake(func(op *bucketguard.GuardedBucketOp) { op.Sponsor = sponsor.Bytes() }), iotextypes.ReceiptStatus_ErrUnauthorizedOperator},
		{"bearer op, any sender", other, unstake(), iotextypes.ReceiptStatus_Success},
		{"anchor at the previous block", other, unstake(anchorAt(9)), iotextypes.ReceiptStatus_Success},
		{"wrong anchor hash", other, unstake(anchorAt(5), func(op *bucketguard.GuardedBucketOp) { op.AnchorHash = bytes.Repeat([]byte{1}, 32) }), iotextypes.ReceiptStatus_ErrGuardMismatch},
		{"anchor hash of another block", other, unstake(anchorAt(5), func(op *bucketguard.GuardedBucketOp) { h, _ := testBlockHash(6); op.AnchorHash = h[:] }), iotextypes.ReceiptStatus_ErrGuardMismatch},
		{"anchor is the current block", other, unstake(anchorAt(10)), iotextypes.ReceiptStatus_ErrGuardMismatch},
		{"anchor above the current block", other, unstake(anchorAt(11)), iotextypes.ReceiptStatus_ErrGuardMismatch},
		{"transfer to the owner", other, clearTo(owner2.Bytes()), iotextypes.ReceiptStatus_ErrGuardScope},
		{"clear to an EOA", other, clearTo(identityset.Address(25).Bytes()), iotextypes.ReceiptStatus_Success},
		{"clear to a contract", other, clearTo(contract.Bytes()), iotextypes.ReceiptStatus_ErrGuardScope},
		{"clear to the staking protocol", other, clearTo(protocolAddr("staking")), iotextypes.ReceiptStatus_ErrGuardScope},
		{"clear to the rewarding protocol", other, clearTo(protocolAddr("rewarding")), iotextypes.ReceiptStatus_ErrGuardScope},
		{"clear to the bucket pool", other, clearTo(protocolAddr(_stakingBucketPool)), iotextypes.ReceiptStatus_ErrGuardScope},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			ctrl := gomock.NewController(t)
			ctx := guardTestCtx(t, true, timeBlock, tc.sender)
			sm, p, _, _ := initTestStateWithHeight(t, ctrl, []*bucketConfig{
				{owner1, owner2, "1200000000000000000000000", 30, false, false, nil, 0},
			}, cands, 10)
			acct, err := accountutil.LoadAccount(sm, contract)
			r.NoError(err)
			acct.CodeHash = bytes.Repeat([]byte{0xc0}, 32)
			r.NoError(accountutil.StoreAccount(sm, contract, acct))
			cur := guardBucket(t, sm, 0, guardKey, 1, 0)
			counted := &writeCountingSM{StateManager: sm}
			csm, err := NewCandidateStateManagerWithContext(ctx, counted)
			r.NoError(err)
			op := *tc.op
			_, _, err = p.handleGuardedBucketOp(ctx, action.NewGuardedBucketOp(signGuardOp(ctx, t, guardKey, owner2, cur, &op)), csm)
			if tc.status == iotextypes.ReceiptStatus_Success {
				r.NoError(err)
				return
			}
			re, ok := err.(ReceiptError)
			r.True(ok, "want a receipt error, got %v", err)
			r.Equal(uint64(tc.status), re.ReceiptStatus(), err.Error())
			r.Zero(counted.writes)
		})
	}

	t.Run("a failed anchor ring state read is a fatal storage error", func(t *testing.T) {
		r := require.New(t)
		ctrl := gomock.NewController(t)
		ctx := guardTestCtx(t, true, timeBlock, other)
		sm, p, _, _ := initTestStateWithHeight(t, ctrl, []*bucketConfig{
			{owner1, owner2, "1200000000000000000000000", 30, true, false, nil, 0},
		}, cands, 10)
		cur := guardBucket(t, sm, 0, guardKey, 1, 0)
		failing := &failingAnchorSM{StateManager: sm}
		csm, err := NewCandidateStateManagerWithContext(ctx, failing)
		r.NoError(err)
		failing.armed = true
		_, _, err = p.handleGuardedBucketOp(ctx, action.NewGuardedBucketOp(signGuardOp(ctx, t, guardKey, owner2, cur, unstake())), csm)
		r.ErrorContains(err, "disk")
		_, isReceipt := err.(ReceiptError)
		r.False(isReceipt, "a storage error must abort the block")
	})
}

// TestAnchorRingPreStateAndSnapshotParity tests fork - 1 vs fork behavior of
// CreatePreStates, _anchorRing = 13 prologue writes, QSBHeight-1 lower bound,
// and state-only snapshot verification with GetBlockHash unavailable.
func TestAnchorRingPreStateAndSnapshotParity(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	const forkHeight = 8
	owner1, owner2 := identityset.Address(1), identityset.Address(2)
	cands := []*candidateConfig{{owner1, identityset.Address(7), owner1, "test1"}}
	sm, p, _, _ := initTestStateWithHeight(t, ctrl, []*bucketConfig{
		{owner1, owner2, "1200000000000000000000000", 30, false, false, nil, 0},
	}, cands, forkHeight)
	guardKey := testGuardKey(t, 1)

	// fork - 1: CreatePreStates does not touch _anchorRing, and Validate rejects guard actions.
	preForkCtx := guardTestCtxAtHeight(t, forkHeight, forkHeight-1, false, timeBlock, owner2)
	r.NoError(p.CreatePreStates(preForkCtx, sm))
	entry, err := ReadAnchorRing(sm, forkHeight-2)
	r.NoError(err)
	r.False(entry.Exists)

	d := guardDomain(preForkCtx)
	acceptSig, err := guardKey.Sign([]byte(bucketguard.AcceptContext),
		bucketguard.EncodeAccept(d, 0, 1, owner2, keyAlg(guardKey), guardKey.PublicKey().Bytes(), [64]byte{}))
	r.NoError(err)
	bindAct := action.NewBindBucketGuard(&bucketguard.BindBucketGuard{
		BucketIndex: 0,
		AlgID:       keyAlg(guardKey),
		PublicKey:   guardKey.PublicKey().Bytes(),
		AcceptSig:   acceptSig,
	})
	bindGas, err := bindAct.IntrinsicGas()
	r.NoError(err)
	bindElp := (&action.EnvelopeBuilder{}).SetGasLimit(bindGas).SetAction(bindAct).Build()
	r.ErrorIs(p.Validate(preForkCtx, bindElp, sm), action.ErrInvalidAct)

	// fork: CreatePreStates records (forkHeight - 1, parentBlockHash), even when GetBlockHash fails (snapshot-restored node).
	forkCtx := guardTestCtxAtHeight(t, forkHeight, forkHeight, true, timeBlock, owner2)
	bc := protocol.MustGetBlockchainCtx(forkCtx)
	bc.GetBlockHash = func(uint64) (hash.Hash256, error) {
		return hash.ZeroHash256, errors.New("historical headers pruned after snapshot restore")
	}
	forkCtx = protocol.WithBlockchainCtx(forkCtx, bc)

	r.NoError(p.CreatePreStates(forkCtx, sm))
	entry, err = ReadAnchorRing(sm, forkHeight-1)
	r.NoError(err)
	r.True(entry.Exists)
	r.Equal(uint64(forkHeight-1), entry.RecordedHeight)
	wantHash7, _ := testBlockHash(forkHeight - 1)
	r.Equal([32]byte(wantHash7), entry.Hash)
	r.NoError(p.Validate(forkCtx, bindElp, sm))

	// Preflight at upcoming block forkHeight + 1 overlays Tip (forkHeight) before CreatePreStates runs.
	csm, err := NewCandidateStateManagerWithContext(forkCtx, sm)
	r.NoError(err)
	_, _, err = p.handleBindBucketGuard(forkCtx, bindAct, csm)
	r.NoError(err)
	cur, err := ReadBucketGuard(sm, 0)
	r.NoError(err)
	r.Equal(uint64(forkHeight), cur.FirstBoundHeight)

	nextCtx := guardTestCtxAtHeight(t, forkHeight, forkHeight+1, true, timeBlock, owner2)
	bcNext := protocol.MustGetBlockchainCtx(nextCtx)
	bcNext.GetBlockHash = bc.GetBlockHash
	nextCtx = protocol.WithBlockchainCtx(nextCtx, bcNext)

	// Anchor at forkHeight - 2 (< QSBHeight - 1) fails with ErrGuardMismatch.
	badAnchorHash, _ := testBlockHash(forkHeight - 2)
	badOp := signGuardOp(nextCtx, t, guardKey, owner2, cur, &bucketguard.GuardedBucketOp{
		BucketIndex:  0,
		Op:           bucketguard.OpRestake,
		Duration:     45,
		AutoStake:    true,
		AnchorHeight: forkHeight - 2,
		AnchorHash:   badAnchorHash[:],
	})
	badOpAct := action.NewGuardedBucketOp(badOp)
	badGas, err := badOpAct.IntrinsicGas()
	r.NoError(err)
	err = p.PreflightBucketGuard(nextCtx, (&action.EnvelopeBuilder{}).SetGasLimit(badGas).SetAction(badOpAct).Build(), sm)
	re, ok := err.(ReceiptError)
	r.True(ok)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrGuardMismatch), re.ReceiptStatus())

	// Anchor at tip (forkHeight) passes PreflightBucketGuard before CreatePreStates runs,
	// and executes in consensus after CreatePreStates writes slot forkHeight.
	tipHash, _ := testBlockHash(forkHeight)
	goodOp := signGuardOp(nextCtx, t, guardKey, owner2, cur, &bucketguard.GuardedBucketOp{
		BucketIndex:  0,
		Op:           bucketguard.OpRestake,
		Duration:     45,
		AutoStake:    true,
		AnchorHeight: forkHeight,
		AnchorHash:   tipHash[:],
	})
	goodOpAct := action.NewGuardedBucketOp(goodOp)
	goodGas, err := goodOpAct.IntrinsicGas()
	r.NoError(err)
	r.NoError(p.PreflightBucketGuard(nextCtx, (&action.EnvelopeBuilder{}).SetGasLimit(goodGas).SetAction(goodOpAct).Build(), sm))

	r.NoError(p.CreatePreStates(nextCtx, sm))
	csmNext, err := NewCandidateStateManagerWithContext(nextCtx, sm)
	r.NoError(err)
	_, _, err = p.handleGuardedBucketOp(nextCtx, goodOpAct, csmNext)
	r.NoError(err)
}

// TestScenario2CoSignerLifecycleAndPassiveExpiry exercises Draft 7 Scenario 2:
// 2-of-2 BindBucketGuard, 2-of-2 GuardedBucketOp, RENEW_COSIGNER, passive
// expiry at blockHeight == coSignerExpiryHeight, SET_COSIGNER, CLEAR_COSIGNER,
// firstBoundHeight preservation, and ReadState(BUCKET_GUARD) 9-field output.
func TestScenario2CoSignerLifecycleAndPassiveExpiry(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	owner1, owner2 := identityset.Address(1), identityset.Address(2)
	cands := []*candidateConfig{{owner1, identityset.Address(7), owner1, "test1"}}
	sm, p, _, _ := initTestStateWithHeight(t, ctrl, []*bucketConfig{
		{owner1, owner2, "1200000000000000000000000", 30, true, false, nil, 0},
	}, cands, 10)
	seedAnchorRing(t, sm, 0, 50)

	primaryKey := testGuardKey(t, 0x11)
	coKey := testGuardKey(t, 0x22)
	coKey2 := testGuardKey(t, 0x33)

	ctxAt := func(h uint64) context.Context {
		return guardTestCtxAtHeight(t, 1, h, true, timeBlock, owner2)
	}

	// 1. BindBucketGuard at height 10 with Scenario 2 co-signer expiring at height 20.
	ctx10 := ctxAt(10)
	d := guardDomain(ctx10)
	commit := bucketguard.BindCoSignerCommit(keyAlg(coKey), coKey.PublicKey().Bytes(), 20)
	acceptSig, err := primaryKey.Sign([]byte(bucketguard.AcceptContext),
		bucketguard.EncodeAccept(d, 0, 1, owner2, keyAlg(primaryKey), primaryKey.PublicKey().Bytes(), commit))
	r.NoError(err)
	coAcceptSig, err := coKey.Sign([]byte(bucketguard.CoAcceptContext),
		bucketguard.EncodeCoAccept(d, 0, 1, owner2, keyAlg(primaryKey), primaryKey.PublicKey().Bytes(),
			keyAlg(coKey), coKey.PublicKey().Bytes(), 20, [64]byte{}))
	r.NoError(err)

	csm10, err := NewCandidateStateManagerWithContext(ctx10, sm)
	r.NoError(err)
	_, _, err = p.handleBindBucketGuard(ctx10, action.NewBindBucketGuard(&bucketguard.BindBucketGuard{
		BucketIndex:          0,
		AlgID:                keyAlg(primaryKey),
		PublicKey:            primaryKey.PublicKey().Bytes(),
		AcceptSig:            acceptSig,
		CoSignerAlgID:        keyAlg(coKey),
		CoSignerPubKey:       coKey.PublicKey().Bytes(),
		CoSignerExpiryHeight: 20,
		CoSignerAcceptSig:    coAcceptSig,
	}), csm10)
	r.NoError(err)

	// Verify ReadState(BUCKET_GUARD) returns all 9 fields.
	mBytes, err := proto.Marshal(&iotexapi.ReadStakingDataMethod{Method: iotexapi.ReadStakingDataMethod_BUCKET_GUARD})
	r.NoError(err)
	aBytes, err := proto.Marshal(&iotexapi.ReadStakingDataRequest{
		Request: &iotexapi.ReadStakingDataRequest_BucketGuard_{
			BucketGuard: &iotexapi.ReadStakingDataRequest_BucketGuard{Index: 0},
		},
	})
	r.NoError(err)
	rawStateData, _, err := p.ReadState(ctx10, sm, mBytes, aBytes)
	r.NoError(err)
	var pbGuard iotextypes.BucketGuard
	r.NoError(proto.Unmarshal(rawStateData, &pbGuard))
	r.Equal(uint64(10), pbGuard.GetBoundHeight())
	r.Equal(uint64(10), pbGuard.GetFirstBoundHeight())
	r.Equal(uint32(0x12), pbGuard.GetCoSignerAlgID())
	r.Equal(coKey.PublicKey().Bytes(), pbGuard.GetCoSignerPubKey())
	r.Equal(uint64(20), pbGuard.GetCoSignerExpiryHeight())

	// 2. At height 12 (active co-signer): 1-of-1 RESTAKE fails with ErrGuardSignature; 2-of-2 RENEW_COSIGNER to 25 succeeds.
	ctx12 := ctxAt(12)
	cur, err := ReadBucketGuard(sm, 0)
	r.NoError(err)
	oneSigOp := signGuardOp(ctx12, t, primaryKey, owner2, cur, &bucketguard.GuardedBucketOp{
		BucketIndex: 0,
		Op:          bucketguard.OpRestake,
		Duration:    45,
		AutoStake:   true,
	})
	csm12, err := NewCandidateStateManagerWithContext(ctx12, sm)
	r.NoError(err)
	_, _, err = p.handleGuardedBucketOp(ctx12, action.NewGuardedBucketOp(oneSigOp), csm12)
	re, ok := err.(ReceiptError)
	r.True(ok)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrGuardSignature), re.ReceiptStatus())

	renewOp := signGuardOp(ctx12, t, primaryKey, owner2, cur, &bucketguard.GuardedBucketOp{
		BucketIndex:          0,
		Op:                   bucketguard.OpRenewCoSigner,
		CoSignerExpiryHeight: 25,
	})
	coSig, err := coKey.Sign([]byte(bucketguard.CoSignContext), bucketguard.EncodeCall(d, owner2, renewOp))
	r.NoError(err)
	renewOp.CoSignerSig = coSig
	_, _, err = p.handleGuardedBucketOp(ctx12, action.NewGuardedBucketOp(renewOp), csm12)
	r.NoError(err)

	cur, err = ReadBucketGuard(sm, 0)
	r.NoError(err)
	r.Equal(uint64(1), cur.Generation)
	r.Equal(uint64(1), cur.Nonce)
	r.Equal(uint64(10), cur.FirstBoundHeight)
	r.Equal(uint64(25), cur.CoSignerExpiryHeight)

	// 3. At height 25 (passive expiry boundary): spurious coSignerSig fails with ErrGuardScope;
	// 1-of-1 primary RESTAKE succeeds and clears expired co-signer fields while keeping FirstBoundHeight = 10.
	ctx25 := ctxAt(25)
	h24, _ := testBlockHash(24)
	spuriousOp := signGuardOp(ctx25, t, primaryKey, owner2, cur, &bucketguard.GuardedBucketOp{
		BucketIndex:  0,
		Op:           bucketguard.OpRestake,
		Duration:     45,
		AutoStake:    true,
		AnchorHeight: 24,
		AnchorHash:   h24[:],
	})
	spuriousCoSig, err := coKey.Sign([]byte(bucketguard.CoSignContext), bucketguard.EncodeCall(d, owner2, spuriousOp))
	r.NoError(err)
	spuriousOp.CoSignerSig = spuriousCoSig
	csm25, err := NewCandidateStateManagerWithContext(ctx25, sm)
	r.NoError(err)
	_, _, err = p.handleGuardedBucketOp(ctx25, action.NewGuardedBucketOp(spuriousOp), csm25)
	re, ok = err.(ReceiptError)
	r.True(ok)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrGuardScope), re.ReceiptStatus())

	spuriousOp.CoSignerSig = nil
	_, _, err = p.handleGuardedBucketOp(ctx25, action.NewGuardedBucketOp(spuriousOp), csm25)
	r.NoError(err)

	cur, err = ReadBucketGuard(sm, 0)
	r.NoError(err)
	r.Equal(uint64(1), cur.Generation)
	r.Equal(uint64(2), cur.Nonce)
	r.Equal(uint64(10), cur.FirstBoundHeight)
	r.Zero(cur.CoSignerAlgID)
	r.Empty(cur.CoSignerPubKey)
	r.Zero(cur.CoSignerExpiryHeight)

	// 4. SET_COSIGNER at height 26 installs coKey2 (generation -> 2, FirstBoundHeight stays 10),
	// and CLEAR_COSIGNER at height 27 removes it jointly (generation -> 3, FirstBoundHeight stays 10).
	ctx26 := ctxAt(26)
	h25, _ := testBlockHash(25)
	setCo := &bucketguard.GuardedBucketOp{
		BucketIndex:          0,
		Generation:           cur.Generation,
		Nonce:                cur.Nonce,
		Deadline:             100,
		Op:                   bucketguard.OpSetCoSigner,
		AnchorHeight:         25,
		AnchorHash:           h25[:],
		CoSignerAlgID:        keyAlg(coKey2),
		CoSignerPubKey:       coKey2.PublicKey().Bytes(),
		CoSignerExpiryHeight: 40,
	}
	setCall := bucketguard.EncodeCall(d, owner2, setCo)
	setCo.Sig, err = primaryKey.Sign([]byte(bucketguard.CallContext), setCall)
	r.NoError(err)
	setCo.CoSignerAcceptSig, err = coKey2.Sign([]byte(bucketguard.CoAcceptContext),
		bucketguard.EncodeCoAccept(d, 0, cur.Generation+1, owner2, cur.AlgID, cur.PublicKey,
			keyAlg(coKey2), coKey2.PublicKey().Bytes(), 40, sha512.Sum512(setCall)))
	r.NoError(err)
	csm26, err := NewCandidateStateManagerWithContext(ctx26, sm)
	r.NoError(err)
	_, _, err = p.handleGuardedBucketOp(ctx26, action.NewGuardedBucketOp(setCo), csm26)
	r.NoError(err)

	cur, err = ReadBucketGuard(sm, 0)
	r.NoError(err)
	r.Equal(uint64(2), cur.Generation)
	r.Equal(uint64(10), cur.FirstBoundHeight)
	r.True(cur.IsCoSignerActive(27))

	ctx27 := ctxAt(27)
	h26, _ := testBlockHash(26)
	clearCo := signGuardOp(ctx27, t, primaryKey, owner2, cur, &bucketguard.GuardedBucketOp{
		BucketIndex:  0,
		Op:           bucketguard.OpClearCoSigner,
		AnchorHeight: 26,
		AnchorHash:   h26[:],
	})
	clearCo.CoSignerSig, err = coKey2.Sign([]byte(bucketguard.CoSignContext), bucketguard.EncodeCall(d, owner2, clearCo))
	r.NoError(err)
	csm27, err := NewCandidateStateManagerWithContext(ctx27, sm)
	r.NoError(err)
	_, _, err = p.handleGuardedBucketOp(ctx27, action.NewGuardedBucketOp(clearCo), csm27)
	r.NoError(err)

	cur, err = ReadBucketGuard(sm, 0)
	r.NoError(err)
	r.Equal(uint64(3), cur.Generation)
	r.Equal(uint64(4), cur.Nonce)
	r.Equal(uint64(27), cur.BoundHeight)
	r.Equal(uint64(10), cur.FirstBoundHeight)
	r.False(cur.IsCoSignerActive(27))
}

// TestCoordinatedEndorsementOpsForkGate verifies that endorsement ops 7–9 and
// binding endorsed buckets are rejected under standalone IIP-65, and execute
// cleanly once FeatureCtx.EnablePQConsensusGuard activates.
func TestCoordinatedEndorsementOpsForkGate(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	owner1, owner2 := identityset.Address(1), identityset.Address(2)
	cands := []*candidateConfig{{owner1, identityset.Address(7), owner1, "test1"}}
	sm, p, _, _ := initTestStateWithHeight(t, ctrl, []*bucketConfig{
		{owner1, owner2, "1200000000000000000000000", 30, true, false, nil, endorsementNotExpireHeight},
	}, cands, 10)
	seedAnchorRing(t, sm, 0, 20)
	guardKey := testGuardKey(t, 0x44)

	baseCtx := guardTestCtx(t, true, timeBlock, owner2)
	d := guardDomain(baseCtx)
	acceptSig, err := guardKey.Sign([]byte(bucketguard.AcceptContext),
		bucketguard.EncodeAccept(d, 0, 1, owner2, keyAlg(guardKey), guardKey.PublicKey().Bytes(), [64]byte{}))
	r.NoError(err)
	bindAct := action.NewBindBucketGuard(&bucketguard.BindBucketGuard{
		BucketIndex: 0,
		AlgID:       keyAlg(guardKey),
		PublicKey:   guardKey.PublicKey().Bytes(),
		AcceptSig:   acceptSig,
	})

	// Standalone IIP-65 (EnablePQConsensusGuard = false): endorsed bucket cannot bind, and Validate rejects op 7.
	csm, err := NewCandidateStateManagerWithContext(baseCtx, sm)
	r.NoError(err)
	_, _, err = p.handleBindBucketGuard(baseCtx, bindAct, csm)
	re, ok := err.(ReceiptError)
	r.True(ok)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrGuardScope), re.ReceiptStatus())

	dummyCur := &bucketguard.Guard{AlgID: keyAlg(guardKey), PublicKey: guardKey.PublicKey().Bytes(), Generation: 1}
	dummyIntent := action.NewGuardedBucketOp(signGuardOp(baseCtx, t, guardKey, owner2, dummyCur, &bucketguard.GuardedBucketOp{
		BucketIndex: 0,
		Op:          bucketguard.OpIntentToRevoke,
	}))
	intentGas, err := dummyIntent.IntrinsicGas()
	r.NoError(err)
	r.ErrorIs(p.Validate(baseCtx, (&action.EnvelopeBuilder{}).SetGasLimit(intentGas).SetAction(dummyIntent).Build(), sm), action.ErrInvalidAct)

	// EnablePQConsensusGuard = true: non-candidate-owned actively endorsed bucket binds, then INTENT_TO_REVOKE -> REVOKE -> ENDORSE work.
	fCtx := protocol.MustGetFeatureCtx(baseCtx)
	fCtx.EnablePQConsensusGuard = true
	qconCtx := protocol.WithFeatureCtxValue(baseCtx, fCtx)
	csmQ, err := NewCandidateStateManagerWithContext(qconCtx, sm)
	r.NoError(err)
	_, _, err = p.handleBindBucketGuard(qconCtx, bindAct, csmQ)
	r.NoError(err)

	for _, opCode := range []bucketguard.Op{bucketguard.OpIntentToRevoke, bucketguard.OpRevoke, bucketguard.OpEndorse} {
		cur, err := ReadBucketGuard(sm, 0)
		r.NoError(err)
		op := signGuardOp(qconCtx, t, guardKey, owner2, cur, &bucketguard.GuardedBucketOp{
			BucketIndex: 0,
			Op:          opCode,
		})
		opAct := action.NewGuardedBucketOp(op)
		gas, err := opAct.IntrinsicGas()
		r.NoError(err)
		r.NoError(p.Validate(qconCtx, (&action.EnvelopeBuilder{}).SetGasLimit(gas).SetAction(opAct).Build(), sm))
		_, _, err = p.handleGuardedBucketOp(qconCtx, opAct, csmQ)
		r.NoError(err, "op %s", opCode)
	}
	status, err := NewEndorsementStateReader(sm).Status(fCtx, 0, 10)
	r.NoError(err)
	r.Equal(Endorsed, status)
}

// The native protocol addresses refused as clearGuard owners include the
// published ones of iotex-address.
func TestNativeProtocolAddrs(t *testing.T) {
	r := require.New(t)
	for _, h := range []address.Hash160{
		address.StakingProtocolAddrHash, address.RewardingProtocolAddrHash,
		address.PollProtocolAddrHash, address.RollDPoSProtocolAddrHash,
	} {
		r.True(nativeProtocolAddrs[hash.BytesToHash160(h[:])], "%x", h)
	}
	staking, err := address.FromString(address.StakingProtocolAddr)
	r.NoError(err)
	r.True(nativeProtocolAddrs[hash.BytesToHash160(staking.Bytes())])
	r.True(nativeProtocolAddrs[hash.BytesToHash160(protocol.HashStringToAddress("account").Bytes())])
	r.False(nativeProtocolAddrs[hash.BytesToHash160(identityset.Address(1).Bytes())])
}

// TestBucketGuardEventTopic pins topic0 of the IIP-65 §11 event to the
// Keccak-256 of its canonical signature.
func TestBucketGuardEventTopic(t *testing.T) {
	want := crypto.Keccak256([]byte("BucketGuard(uint64,uint64,bytes32,uint64,uint64,address,address)"))
	require.Equal(t, want, bucketGuardEventTopic[:])
}

// TestBucketGuardRecordOutsideVoterScans stores guard and anchor-ring records
// next to the voter indexes the IIP-59 reward settlement scans.
func TestBucketGuardRecordOutsideVoterScans(t *testing.T) {
	r := require.New(t)
	ctx := forkGateCtx(eraTestFreezeHeight, true)
	sm := eraTestSM(t)
	csm := eraTestCSM(ctx, sm)
	cs := contractstaking.NewContractStakingStateManager(sm)
	cand := identityset.Address(1)
	nativeVoter := eraTestAddress(t, 0x40, 1)
	contractVoter := eraTestAddress(t, 0x80, 1)

	for i := uint64(0); i < 3; i++ {
		idx, err := csm.putBucketAndIndex(NewVoteBucket(cand, nativeVoter, big.NewInt(100), 91, time.Now(), true))
		r.NoError(err)
		r.Equal(i, idx)
	}
	r.NoError(cs.UpsertBucket(ctx, identityset.Address(20), 1, &contractstaking.Bucket{
		Owner: contractVoter, Candidate: cand, StakedAmount: big.NewInt(100),
	}))
	r.NoError(BeginEraCOWWindow(ctx, sm, eraTestFreezeHeight))
	window, err := LoadEraCOWWindow(sm)
	r.NoError(err)

	guardBucket(t, sm, 1, testGuardKey(t, 1), 1, 0)
	r.NoError(putBucketGuard(sm, 2, &bucketguard.Guard{Generation: 2, Nonce: 3, BoundHeight: 5}))

	for _, limits := range [][2]int{{0, 0}, {1, 100}, {10, 4}} {
		var (
			voters []address.Address
			resume []byte
		)
		for {
			page, err := ScanFrozenVoters(sm, window, make([]byte, _addressLength), nil, resume, limits[0], limits[1])
			r.NoError(err, "limits %v", limits)
			voters = append(voters, page.Voters...)
			if page.Complete {
				break
			}
			r.NotEqual(resume, page.ResumeAfter, "limits %v: scan made no progress", limits)
			resume = page.ResumeAfter
		}
		r.Equal([]address.Address{nativeVoter, contractVoter}, voters, "limits %v", limits)
	}
}

// TestGuardActionCheckedBeforeExecution covers a guard action that reaches
// execution without its stateless checks, as one in a TX_CONTAINER placed in
// a block by a proposer that skipped them. Execution must refuse it with a
// non-receipt error, which invalidates the block on every node, and write
// nothing.
func TestGuardActionCheckedBeforeExecution(t *testing.T) {
	owner1, owner2 := identityset.Address(1), identityset.Address(2)
	cands := []*candidateConfig{{owner1, identityset.Address(7), owner1, "test1"}}
	guardKey := testGuardKey(t, 1)
	for _, tc := range []struct {
		name string
		op   *bucketguard.GuardedBucketOp
		gas  func(uint64) uint64
	}{
		{"ROTATE without newGuard", &bucketguard.GuardedBucketOp{Op: bucketguard.OpRotate}, func(g uint64) uint64 { return g }},
		{"gas limit below the intrinsic gas", &bucketguard.GuardedBucketOp{Op: bucketguard.OpUnstake}, func(g uint64) uint64 { return g - 1 }},
		{"endorsement op before IIP-66", &bucketguard.GuardedBucketOp{Op: bucketguard.OpEndorse}, func(g uint64) uint64 { return g }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			ctrl := gomock.NewController(t)
			ctx := guardTestCtx(t, true, timeBlock, identityset.Address(3))
			sm, p, _, _ := initTestStateWithHeight(t, ctrl, []*bucketConfig{
				{owner1, owner2, "1200000000000000000000000", 30, false, false, nil, 0},
			}, cands, 10)
			cur := guardBucket(t, sm, 0, guardKey, 1, 0)
			counted := &writeCountingSM{StateManager: sm}
			csm, err := NewCandidateStateManagerWithContext(ctx, counted)
			r.NoError(err)
			op := *tc.op
			act := action.NewGuardedBucketOp(signGuardOp(ctx, t, guardKey, owner2, cur, &op))
			gas, err := act.IntrinsicGas()
			r.NoError(err)
			elp := (&action.EnvelopeBuilder{}).SetGasLimit(tc.gas(gas)).SetAction(act).Build()
			counted.writes = 0
			_, err = p.handle(ctx, elp, csm)
			r.Error(err)
			_, isReceipt := err.(ReceiptError)
			r.False(isReceipt, "the block must be invalid, got receipt %s", receiptStatusOf(err))
			r.Zero(counted.writes)
		})
	}
}

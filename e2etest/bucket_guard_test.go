// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package e2etest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"math/big"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

// guardFork is the height at which IIP-65 Asset Shelter activates in these tests.
const guardFork = 5

const (
	guardAlgU16 = pqcrypto.AlgSLHDSASHA2192s
	guardAlgU32 = bucketguard.AlgSLHDSA192s
)

var (
	guardSigSize     = bucketguard.AlgSignatureSize(guardAlgU32)
	guardEventTopic  = crypto.Keccak256([]byte("BucketGuard(uint64,uint64,bytes32,uint64,uint64,address,address)"))
	guardRegAmount   = unit.ConvertIotxToRau(1_200_000)
	guardStakeAmount = unit.ConvertIotxToRau(10_000)
)

type guardPayload interface {
	IntrinsicGas() (uint64, error)
	SanityCheck() error
	FillAction(*iotextypes.ActionCore)
}

type guardFixture struct {
	test      *e2etest
	chainID   uint32
	domain    bucketguard.Domain
	gasLimit  uint64
	gasPrice  *big.Int
	start     time.Time
	blockTime time.Time
	pending   map[*actionWithTime]pendingAct
}

type pendingAct struct {
	id    int
	nonce uint64
	build func() guardPayload
}

func newGuardFixture(t *testing.T, opts ...func(*config.Config)) *guardFixture {
	return newGuardInProcessFixture(t, opts...)
}

func (f *guardFixture) run(cases []*testcase) {
	for _, c := range cases {
		for _, exp := range c.expect {
			if basic, ok := exp.(*basicActionExpect); ok && basic.status != 0 && basic.status != uint64(iotextypes.ReceiptStatus_Success) {
				c.direct = true
			}
		}
	}
	for _, c := range cases {
		p, ok := f.pending[c.act]
		if !ok {
			continue
		}
		a, pre := c.act, c.preFunc
		c.preFunc = func(e *e2etest) {
			if pre != nil {
				pre(e)
			}
			a.act = f.sign(p.id, p.nonce, p.build())
		}
	}
	for _, c := range cases {
		if !c.direct {
			continue
		}
		a, pre := c.act, c.preFunc
		if a == nil {
			continue
		}
		c.preFunc = func(e *e2etest) {
			if pre != nil {
				pre(e)
			}
			if !staking.IsBucketGuardAction(a.act.Action()) {
				return
			}
			ctx := mustNoErr(e.cs.Blockchain().Context(context.Background()))
			require.Error(e.t, e.cs.ActionPool().Add(ctx, a.act), "deterministic guard failure must be refused at admission")
			require.Zero(e.t, e.cs.ActionPool().GetSize())
			ethAction := a.act.Action().(action.EthCompatibleAction)
			to := mustNoErr(ethAction.EthTo())
			_, err := e.ethcli.EstimateGas(context.Background(), ethereum.CallMsg{
				From: common.BytesToAddress(a.act.SenderAddress().Bytes()),
				To:   to,
				Data: mustNoErr(ethAction.EthData()),
			})
			require.Error(e.t, err, "deterministic guard failure must be refused by estimation")
		}
	}
	f.test.run(cases)
}

func guardKey(fill byte) *signer.PrivateKey {
	return mustNoErr(signer.NewKeyFromSeeds(guardAlgU16, bytes.Repeat([]byte{fill}, signer.SeedSize(guardAlgU16))))
}

func (f *guardFixture) tick() time.Time {
	f.blockTime = f.blockTime.Add(time.Second)
	return f.blockTime
}

func (f *guardFixture) nonce(id int) uint64 {
	return f.test.nonceMgr.pop(identityset.Address(id).String())
}

func (f *guardFixture) at(se *action.SealedEnvelope, err error) *actionWithTime {
	return &actionWithTime{mustNoErr(se, err), f.tick()}
}

func (f *guardFixture) sign(id int, nonce uint64, p guardPayload) *action.SealedEnvelope {
	elp := (&action.EnvelopeBuilder{}).SetNonce(nonce).
		SetGasLimit(f.gasLimit).SetGasPrice(f.gasPrice).SetChainID(f.chainID).SetAction(p).Build()
	return mustNoErr(action.Sign(elp, identityset.PrivateKey(id)))
}

func (f *guardFixture) signed(id int, p guardPayload) *actionWithTime {
	return &actionWithTime{f.sign(id, f.nonce(id), p), f.tick()}
}

func (f *guardFixture) signedLater(id int, build func() guardPayload) *actionWithTime {
	a := &actionWithTime{nil, f.tick()}
	f.pending[a] = pendingAct{id: id, nonce: f.nonce(id), build: build}
	return a
}

func (f *guardFixture) anchor() (uint64, []byte) {
	h := f.test.cs.Blockchain().TipHeight()
	return h, f.blockHash(h)
}

func (f *guardFixture) blockHash(height uint64) []byte {
	hash := mustNoErr(f.test.cs.Blockchain().BlockHeaderByHeight(height)).HashBlock()
	return hash[:]
}

func (f *guardFixture) register(id int, name string) *actionWithTime {
	a := identityset.Address(id).String()
	return f.at(action.SignedCandidateRegister(f.nonce(id), name, a, a, a, guardRegAmount.String(), 1, true, nil,
		f.gasLimit, f.gasPrice, identityset.PrivateKey(id), action.WithChainID(f.chainID)))
}

func (f *guardFixture) createStake(id int, cand string, amount *big.Int) *actionWithTime {
	return f.at(action.SignedCreateStake(f.nonce(id), cand, amount.String(), 0, false, nil,
		f.gasLimit, f.gasPrice, identityset.PrivateKey(id), action.WithChainID(f.chainID)))
}

func (f *guardFixture) createAutoStake(id int, cand string, amount *big.Int) *actionWithTime {
	return f.at(action.SignedCreateStake(f.nonce(id), cand, amount.String(), 1, true, nil,
		f.gasLimit, f.gasPrice, identityset.PrivateKey(id), action.WithChainID(f.chainID)))
}

func (f *guardFixture) bind(index uint64, k *signer.PrivateKey, newGen uint64, owner address.Address) *action.BindBucketGuard {
	pub := k.PublicKey().Bytes()
	acc := mustNoErr(k.Sign([]byte(bucketguard.AcceptContext),
		bucketguard.EncodeAccept(f.domain, index, newGen, owner, guardAlgU32, pub, [bucketguard.CallHashLen]byte{})))
	return action.NewBindBucketGuard(&bucketguard.BindBucketGuard{
		BucketIndex: index, AlgID: guardAlgU32, PublicKey: pub, AcceptSig: acc,
	})
}

func (f *guardFixture) bindWithCoSigner(index uint64, primary, coSigner *signer.PrivateKey, expiry, newGen uint64, owner address.Address) *action.BindBucketGuard {
	pub := primary.PublicKey().Bytes()
	coPub := coSigner.PublicKey().Bytes()
	commit := bucketguard.BindCoSignerCommit(guardAlgU32, coPub, expiry)
	acc := mustNoErr(primary.Sign([]byte(bucketguard.AcceptContext),
		bucketguard.EncodeAccept(f.domain, index, newGen, owner, guardAlgU32, pub, commit)))
	coAcc := mustNoErr(coSigner.Sign([]byte(bucketguard.CoAcceptContext),
		bucketguard.EncodeCoAccept(f.domain, index, newGen, owner, guardAlgU32, pub, guardAlgU32, coPub, expiry, [bucketguard.CallHashLen]byte{})))
	return action.NewBindBucketGuard(&bucketguard.BindBucketGuard{
		BucketIndex:          index,
		AlgID:                guardAlgU32,
		PublicKey:            pub,
		AcceptSig:            acc,
		CoSignerAlgID:        guardAlgU32,
		CoSignerPubKey:       coPub,
		CoSignerExpiryHeight: expiry,
		CoSignerAcceptSig:    coAcc,
	})
}

func (f *guardFixture) op(index uint64, o bucketguard.Op, gen, nonce uint64) *bucketguard.GuardedBucketOp {
	h, hash := f.anchor()
	return &bucketguard.GuardedBucketOp{
		BucketIndex: index, Generation: gen, Nonce: nonce,
		Deadline: h + 1000, AnchorHeight: h, AnchorHash: hash, Op: o,
	}
}

func (f *guardFixture) newGuard(op *bucketguard.GuardedBucketOp, owner address.Address, next *signer.PrivateKey, resultingOwner address.Address) {
	pub := next.PublicKey().Bytes()
	op.NewGuard = &bucketguard.NewGuard{AlgID: guardAlgU32, PublicKey: pub}
	h := bucketguard.CallHash(f.domain, owner, op)
	op.NewGuard.AcceptSig = mustNoErr(next.Sign([]byte(bucketguard.AcceptContext),
		bucketguard.EncodeAccept(f.domain, op.BucketIndex, op.Generation+1, resultingOwner, guardAlgU32, pub, h)))
}

func (f *guardFixture) attachCoSigner(op *bucketguard.GuardedBucketOp, owner address.Address, primary, coSigner *signer.PrivateKey, expiry uint64) {
	coPub := coSigner.PublicKey().Bytes()
	op.CoSignerAlgID = guardAlgU32
	op.CoSignerPubKey = coPub
	op.CoSignerExpiryHeight = expiry
	h := bucketguard.CallHash(f.domain, owner, op)
	op.CoSignerAcceptSig = mustNoErr(coSigner.Sign([]byte(bucketguard.CoAcceptContext),
		bucketguard.EncodeCoAccept(f.domain, op.BucketIndex, op.Generation+1, owner, guardAlgU32, primary.PublicKey().Bytes(), guardAlgU32, coPub, expiry, h)))
}

func (f *guardFixture) guarded(k *signer.PrivateKey, owner address.Address, op *bucketguard.GuardedBucketOp) *action.GuardedBucketOp {
	op.Sig = mustNoErr(k.Sign([]byte(bucketguard.CallContext), bucketguard.EncodeCall(f.domain, owner, op)))
	return action.NewGuardedBucketOp(op)
}

func (f *guardFixture) coGuarded(primary, coSigner *signer.PrivateKey, owner address.Address, op *bucketguard.GuardedBucketOp) *action.GuardedBucketOp {
	call := bucketguard.EncodeCall(f.domain, owner, op)
	op.Sig = mustNoErr(primary.Sign([]byte(bucketguard.CallContext), call))
	op.CoSignerSig = mustNoErr(coSigner.Sign([]byte(bucketguard.CoSignContext), call))
	return action.NewGuardedBucketOp(op)
}

func (f *guardFixture) balance(id int) *big.Int {
	ctx := genesis.WithGenesisContext(context.Background(), f.test.cfg.Genesis)
	acc, err := accountutil.AccountState(ctx, f.test.cs.StateFactory(), identityset.Address(id))
	require.NoError(f.test.t, err)
	return acc.Balance
}

func (f *guardFixture) readGuard(index uint64, height string) *iotextypes.BucketGuard {
	method := mustNoErr(proto.Marshal(&iotexapi.ReadStakingDataMethod{Method: iotexapi.ReadStakingDataMethod_BUCKET_GUARD}))
	arg := mustNoErr(proto.Marshal(&iotexapi.ReadStakingDataRequest{
		Request: &iotexapi.ReadStakingDataRequest_BucketGuard_{BucketGuard: &iotexapi.ReadStakingDataRequest_BucketGuard{Index: index}},
	}))
	resp, err := f.test.api.ReadState(context.Background(), &iotexapi.ReadStateRequest{
		ProtocolID: []byte("staking"), MethodName: method, Arguments: [][]byte{arg}, Height: height,
	})
	require.NoError(f.test.t, err)
	g := &iotextypes.BucketGuard{}
	require.NoError(f.test.t, proto.Unmarshal(resp.GetData(), g))
	return g
}

func (f *guardFixture) callGuard(index uint64, height *big.Int) []interface{} {
	m := mustNoErr(abi.JSON(strings.NewReader(`[{"inputs":[{"name":"index","type":"uint64"}],"name":"bucketGuard","outputs":[{"name":"guarded","type":"bool"},{"name":"algID","type":"uint32"},{"name":"publicKey","type":"bytes"},{"name":"generation","type":"uint64"},{"name":"nonce","type":"uint64"},{"name":"boundHeight","type":"uint64"}],"stateMutability":"view","type":"function"}]`))).Methods["bucketGuard"]
	stakingAddr := common.BytesToAddress(address.StakingProtocolAddrHash[:])
	data := append(append([]byte{}, m.ID...), mustNoErr(m.Inputs.Pack(index))...)
	out, err := f.test.ethcli.CallContract(context.Background(), ethereum.CallMsg{To: &stakingAddr, Data: data}, height)
	require.NoError(f.test.t, err)
	return mustNoErr(m.Outputs.Unpack(out))
}

func (f *guardFixture) callGuardCoSigner(index uint64, height *big.Int) []interface{} {
	m := mustNoErr(abi.JSON(strings.NewReader(`[{"inputs":[{"name":"index","type":"uint64"}],"name":"bucketGuardCoSigner","outputs":[{"name":"active","type":"bool"},{"name":"coSignerAlgID","type":"uint32"},{"name":"coSignerPubKey","type":"bytes"},{"name":"coSignerExpiryHeight","type":"uint64"}],"stateMutability":"view","type":"function"}]`))).Methods["bucketGuardCoSigner"]
	stakingAddr := common.BytesToAddress(address.StakingProtocolAddrHash[:])
	data := append(append([]byte{}, m.ID...), mustNoErr(m.Inputs.Pack(index))...)
	out, err := f.test.ethcli.CallContract(context.Background(), ethereum.CallMsg{To: &stakingAddr, Data: data}, height)
	require.NoError(f.test.t, err)
	return mustNoErr(m.Outputs.Unpack(out))
}

func receiptStatus(s iotextypes.ReceiptStatus) actionExpect {
	return &basicActionExpect{nil, uint64(s), ""}
}

func expectFn(fn func(test *e2etest, receipt *action.Receipt)) actionExpect {
	return &functionExpect{func(test *e2etest, _ *action.SealedEnvelope, receipt *action.Receipt, _ error) {
		fn(test, receipt)
	}}
}

func guardIs(index, gen, nonce uint64, key *signer.PrivateKey) actionExpect {
	return expectFn(func(test *e2etest, _ *action.Receipt) {
		g, err := staking.ReadBucketGuard(test.cs.StateFactory(), index)
		require.NoError(test.t, err)
		require.NotNil(test.t, g, "guard record")
		require.Equal(test.t, gen, g.Generation, "generation")
		require.Equal(test.t, nonce, g.Nonce, "nonce")
		if key == nil {
			require.False(test.t, g.IsGuarded(), "tombstone")
			require.Zero(test.t, g.FirstBoundHeight, "tombstone clears firstBoundHeight")
			return
		}
		require.Equal(test.t, key.PublicKey().Bytes(), g.PublicKey, "guard key")
		require.NotZero(test.t, g.FirstBoundHeight, "firstBoundHeight set")
	})
}

func guardAbsent(index uint64) actionExpect {
	return expectFn(func(test *e2etest, _ *action.Receipt) {
		g, err := staking.ReadBucketGuard(test.cs.StateFactory(), index)
		require.NoError(test.t, err)
		require.Nil(test.t, g, "guard record")
	})
}

func guardEventIs(index uint64, op uint32, key *signer.PrivateKey, gen, nonce uint64, sponsor, counterparty address.Address) actionExpect {
	return expectFn(func(test *e2etest, receipt *action.Receipt) {
		require.Len(test.t, receipt.Logs(), 1, "exactly one event, no legacy logs")
		l := receipt.Logs()[0]
		require.Len(test.t, l.Topics, 4)
		require.Equal(test.t, guardEventTopic, l.Topics[0][:])
		require.Equal(test.t, index, binary.BigEndian.Uint64(l.Topics[1][24:]))
		require.Equal(test.t, uint64(op), binary.BigEndian.Uint64(l.Topics[2][24:]))
		var keyID [32]byte
		if key != nil {
			keyID = sha256.Sum256(append(binary.BigEndian.AppendUint32(nil, guardAlgU32), key.PublicKey().Bytes()...))
		}
		require.Equal(test.t, keyID[:], l.Topics[3][:], "guardKeyID")
		var want []byte
		word := func(b []byte) { want = append(append(want, make([]byte, 32-len(b))...), b...) }
		word(binary.BigEndian.AppendUint64(nil, gen))
		word(binary.BigEndian.AppendUint64(nil, nonce))
		word(sponsor.Bytes())
		if counterparty != nil {
			word(counterparty.Bytes())
		} else {
			word(nil)
		}
		require.Equal(test.t, want, l.Data, "event data")
	})
}

func bucketIs(index uint64, check func(*testing.T, *iotextypes.VoteBucket)) actionExpect {
	return expectFn(func(test *e2etest, _ *action.Receipt) {
		b, err := test.getBucket(index, "")
		require.NoError(test.t, err)
		check(test.t, b)
	})
}

// TestBucketGuard drives one native bucket through the full Scenario 1 lifecycle:
// pre-fork rejection (fork - 1), activation at fork, _anchorRing in-state
// prologue recording, pre-activation anchor rejection, legacy ErrBucketGuarded
// rejections, allowed DepositToStake, sponsor-bound CHANGE_CANDIDATE, replay &
// wrong-key rollback, ROTATE preserving firstBoundHeight, UNSTAKE, and WITHDRAW
// to a signed recipient deleting both bucket and guard record.
func TestBucketGuard(t *testing.T) {
	f := newGuardFixture(t)
	defer f.teardown()
	var (
		ownerID, sponsorID, recipientID, otherID = 3, 4, 5, 6
		owner                                    = identityset.Address(ownerID)
		sponsor                                  = identityset.Address(sponsorID)
		cand2ID                                  = identityset.Address(2)
		keyA, keyB                               = guardKey(0xa), guardKey(0xb)
		recipientStart                           *big.Int
	)
	const (
		selfStakeBucket = 0
		bucket          = 2
		plainBucket     = 3
	)
	invalid := func(id int, m *bucketguard.GuardedBucketOp) *actionWithTime {
		m.Sig = make([]byte, guardSigSize)
		a := f.signed(id, action.NewGuardedBucketOp(m))
		f.test.nonceMgr[identityset.Address(id).String()]--
		return a
	}
	anchored := func(m *bucketguard.GuardedBucketOp) *bucketguard.GuardedBucketOp {
		m.AnchorHeight, m.AnchorHash, m.Deadline = guardFork, bytes.Repeat([]byte{1}, 32), guardFork+100
		return m
	}
	f.run([]*testcase{
		{
			name:    "setup: two candidates and an owner bucket",
			preActs: []*actionWithTime{f.register(1, "cand1"), f.register(2, "cand2"), f.createStake(ownerID, "cand1", guardStakeAmount)},
		},
		{
			name: "before the fork (height = fork - 1) BindBucketGuard is invalid",
			act: func() *actionWithTime {
				a := f.signed(ownerID, f.bind(bucket, keyA, 1, owner))
				f.test.nonceMgr[owner.String()]--
				return a
			}(),
			expect: []actionExpect{&basicActionExpect{action.ErrInvalidAct, 0, ""}},
		},
		{
			name: "before the fork (height = fork - 1) GuardedBucketOp is invalid",
			act: func() *actionWithTime {
				m := &bucketguard.GuardedBucketOp{
					BucketIndex: bucket, Generation: 1, Nonce: 0,
					AnchorHeight: 1, AnchorHash: bytes.Repeat([]byte{1}, 32), Deadline: 100,
					Op: bucketguard.OpUnstake, Sig: make([]byte, guardSigSize),
				}
				a := f.signed(sponsorID, action.NewGuardedBucketOp(m))
				f.test.nonceMgr[sponsor.String()]--
				return a
			}(),
			expect: []actionExpect{&basicActionExpect{action.ErrInvalidAct, 0, ""}},
		},
		{
			name: "last pre-fork block (fork - 1) has no _anchorRing entry",
			act:  f.createStake(ownerID, "cand1", guardStakeAmount),
			expect: []actionExpect{successExpect, expectFn(func(test *e2etest, _ *action.Receipt) {
				require.EqualValues(test.t, guardFork-1, test.cs.Blockchain().TipHeight())
				entry, err := staking.ReadAnchorRing(test.cs.StateFactory(), guardFork-2)
				require.NoError(test.t, err)
				require.False(test.t, entry.Exists, "no _anchorRing write prior to QSBHeight")
			})},
		},
		{
			name: "owner binds key A at fork height and _anchorRing records parent block (fork - 1)",
			act:  f.signed(ownerID, f.bind(bucket, keyA, 1, owner)),
			expect: []actionExpect{
				successExpect,
				guardIs(bucket, 1, 0, keyA),
				guardEventIs(bucket, 0, keyA, 1, 0, owner, nil),
				expectFn(func(test *e2etest, _ *action.Receipt) {
					entry, err := staking.ReadAnchorRing(test.cs.StateFactory(), guardFork-1)
					require.NoError(test.t, err)
					require.True(test.t, entry.Exists)
					require.EqualValues(test.t, guardFork-1, entry.RecordedHeight)
					require.Equal(test.t, f.blockHash(guardFork-1), entry.Hash[:])
					g, err := staking.ReadBucketGuard(test.cs.StateFactory(), bucket)
					require.NoError(test.t, err)
					require.EqualValues(test.t, guardFork, g.BoundHeight)
					require.EqualValues(test.t, guardFork, g.FirstBoundHeight)
				}),
			},
		},
		{
			name:   "a self-stake bucket cannot be guarded",
			act:    f.signed(1, f.bind(selfStakeBucket, keyA, 1, identityset.Address(1))),
			expect: []actionExpect{receiptStatus(iotextypes.ReceiptStatus_ErrGuardScope), guardAbsent(selfStakeBucket)},
		},
		{
			name:   "legacy ChangeCandidate is rejected",
			act:    f.at(action.SignedChangeCandidate(f.nonce(ownerID), "cand2", bucket, nil, f.gasLimit, f.gasPrice, identityset.PrivateKey(ownerID), action.WithChainID(f.chainID))),
			expect: []actionExpect{receiptStatus(iotextypes.ReceiptStatus_ErrBucketGuarded)},
		},
		{
			name:   "legacy Unstake is rejected",
			act:    f.at(action.SignedReclaimStake(false, f.nonce(ownerID), bucket, nil, f.gasLimit, f.gasPrice, identityset.PrivateKey(ownerID), action.WithChainID(f.chainID))),
			expect: []actionExpect{receiptStatus(iotextypes.ReceiptStatus_ErrBucketGuarded)},
		},
		{
			name:   "legacy TransferStake is rejected",
			act:    f.at(action.SignedTransferStake(f.nonce(ownerID), sponsor.String(), bucket, nil, f.gasLimit, f.gasPrice, identityset.PrivateKey(ownerID), action.WithChainID(f.chainID))),
			expect: []actionExpect{receiptStatus(iotextypes.ReceiptStatus_ErrBucketGuarded)},
		},
		{
			name:   "legacy Restake on an unguarded bucket still works",
			act:    f.at(action.SignedRestake(f.nonce(ownerID), plainBucket, 1, false, nil, f.gasLimit, f.gasPrice, identityset.PrivateKey(ownerID), action.WithChainID(f.chainID))),
			expect: []actionExpect{successExpect},
		},
		{
			name: "endorsement ops 7, 8, 9 are statelessly invalid under standalone IIP-65",
			act: invalid(sponsorID, anchored(&bucketguard.GuardedBucketOp{
				BucketIndex: bucket, Generation: 1, Op: bucketguard.OpEndorse,
			})),
			expect: []actionExpect{&basicActionExpect{action.ErrInvalidAct, 0, ""}},
		},
		{
			name: "a deadline beyond the anchor window is invalid",
			act: invalid(sponsorID, func() *bucketguard.GuardedBucketOp {
				m := anchored(&bucketguard.GuardedBucketOp{BucketIndex: bucket, Generation: 1, Op: bucketguard.OpUnstake})
				m.Deadline = m.AnchorHeight + bucketguard.ParamsV1().MaxDeadlineWindow + 1
				return m
			}()),
			expect: []actionExpect{&basicActionExpect{action.ErrInvalidAct, 0, ""}},
		},
		{
			name: "a zero recipient is invalid",
			act: invalid(sponsorID, anchored(&bucketguard.GuardedBucketOp{
				BucketIndex: bucket, Generation: 1, Op: bucketguard.OpWithdraw, Recipient: make([]byte, 20),
			})),
			expect: []actionExpect{&basicActionExpect{action.ErrInvalidAct, 0, ""}},
		},
		{
			name: "a zero sponsor is invalid",
			act: invalid(sponsorID, anchored(&bucketguard.GuardedBucketOp{
				BucketIndex: bucket, Generation: 1, Op: bucketguard.OpUnstake, Sponsor: make([]byte, 20),
			})),
			expect: []actionExpect{&basicActionExpect{action.ErrInvalidAct, 0, ""}},
		},
		{
			name: "an op anchored to a pre-activation block (< max(1, QSBHeight) - 1) is refused",
			act: f.signedLater(sponsorID, func() guardPayload {
				m := f.op(bucket, bucketguard.OpRestake, 1, 0)
				m.Duration = 30
				m.AnchorHeight = guardFork - 2
				m.AnchorHash = f.blockHash(guardFork - 2)
				return f.guarded(keyA, owner, m)
			}),
			expect: []actionExpect{receiptStatus(iotextypes.ReceiptStatus_ErrGuardMismatch), guardIs(bucket, 1, 0, keyA)},
		},
		{
			name: "an op anchored to a wrong block hash is refused",
			act: f.signedLater(sponsorID, func() guardPayload {
				m := f.op(bucket, bucketguard.OpRestake, 1, 0)
				m.Duration = 30
				m.AnchorHash = bytes.Repeat([]byte{0xee}, 32)
				return f.guarded(keyA, owner, m)
			}),
			expect: []actionExpect{receiptStatus(iotextypes.ReceiptStatus_ErrGuardMismatch), guardIs(bucket, 1, 0, keyA)},
		},
		{
			name: "an op anchored to an older block with the hash of the tip is refused",
			act: f.signedLater(sponsorID, func() guardPayload {
				m := f.op(bucket, bucketguard.OpRestake, 1, 0)
				m.Duration = 30
				m.AnchorHeight--
				return f.guarded(keyA, owner, m)
			}),
			expect: []actionExpect{receiptStatus(iotextypes.ReceiptStatus_ErrGuardMismatch), guardIs(bucket, 1, 0, keyA)},
		},
		{
			name: "an op whose short window after an old anchor has passed is refused",
			act: f.signedLater(sponsorID, func() guardPayload {
				m := f.op(bucket, bucketguard.OpRestake, 1, 0)
				m.Duration = 30
				m.AnchorHeight = guardFork - 1
				m.AnchorHash = f.blockHash(guardFork - 1)
				m.Deadline = guardFork
				return f.guarded(keyA, owner, m)
			}),
			expect: []actionExpect{receiptStatus(iotextypes.ReceiptStatus_ErrGuardMismatch), guardIs(bucket, 1, 0, keyA)},
		},
		{
			name: "an op bound to the sponsor is refused from another sender",
			act: f.signedLater(otherID, func() guardPayload {
				m := f.op(bucket, bucketguard.OpChangeCandidate, 1, 0)
				m.CandidateName, m.ExpectedCandidateID, m.Sponsor = "cand2", cand2ID.Bytes(), sponsor.Bytes()
				return f.guarded(keyA, owner, m)
			}),
			expect: []actionExpect{receiptStatus(iotextypes.ReceiptStatus_ErrUnauthorizedOperator), guardIs(bucket, 1, 0, keyA)},
		},
		{
			name: "the bound sponsor submits a guarded CHANGE_CANDIDATE signed by key A",
			act: f.signedLater(sponsorID, func() guardPayload {
				m := f.op(bucket, bucketguard.OpChangeCandidate, 1, 0)
				m.CandidateName, m.ExpectedCandidateID, m.Sponsor = "cand2", cand2ID.Bytes(), sponsor.Bytes()
				return f.guarded(keyA, owner, m)
			}),
			expect: []actionExpect{
				successExpect,
				guardIs(bucket, 1, 1, keyA),
				guardEventIs(bucket, uint32(bucketguard.OpChangeCandidate), keyA, 1, 1, sponsor, nil),
				bucketIs(bucket, func(t *testing.T, b *iotextypes.VoteBucket) {
					require.Equal(t, cand2ID.String(), b.CandidateAddress)
				}),
			},
		},
		{
			name: "replaying the same signed op fails on the counters",
			act: f.signedLater(sponsorID, func() guardPayload {
				m := f.op(bucket, bucketguard.OpChangeCandidate, 1, 0)
				m.CandidateName, m.ExpectedCandidateID = "cand2", cand2ID.Bytes()
				return f.guarded(keyA, owner, m)
			}),
			expect: []actionExpect{receiptStatus(iotextypes.ReceiptStatus_ErrGuardMismatch), guardIs(bucket, 1, 1, keyA)},
		},
		{
			name: "an op signed for another chain instance with the same chain ID is refused",
			act: f.signedLater(sponsorID, func() guardPayload {
				m := f.op(bucket, bucketguard.OpRestake, 1, 1)
				m.Duration = 30
				other := bucketguard.NewDomain(f.chainID, [32]byte{0xff})
				m.Sig = mustNoErr(keyA.Sign([]byte(bucketguard.CallContext), bucketguard.EncodeCall(other, owner, m)))
				return action.NewGuardedBucketOp(m)
			}),
			expect: []actionExpect{receiptStatus(iotextypes.ReceiptStatus_ErrGuardSignature), guardIs(bucket, 1, 1, keyA)},
		},
		{
			name: "a key that is not the guard is refused and the restake is rolled back",
			act: f.signedLater(sponsorID, func() guardPayload {
				m := f.op(bucket, bucketguard.OpRestake, 1, 1)
				m.Duration = 30
				return f.guarded(keyB, owner, m)
			}),
			expect: []actionExpect{
				receiptStatus(iotextypes.ReceiptStatus_ErrGuardSignature),
				guardIs(bucket, 1, 1, keyA),
				bucketIs(bucket, func(t *testing.T, b *iotextypes.VoteBucket) {
					require.EqualValues(t, 0, b.StakedDuration, "restake effect must be reverted")
				}),
			},
		},
		{
			name: "ROTATE from key A to key B preserves firstBoundHeight",
			act: f.signedLater(sponsorID, func() guardPayload {
				m := f.op(bucket, bucketguard.OpRotate, 1, 1)
				f.newGuard(m, owner, keyB, owner)
				return f.guarded(keyA, owner, m)
			}),
			expect: []actionExpect{
				successExpect,
				guardIs(bucket, 2, 2, keyB),
				guardEventIs(bucket, uint32(bucketguard.OpRotate), keyB, 2, 2, sponsor, nil),
				expectFn(func(test *e2etest, _ *action.Receipt) {
					g, err := staking.ReadBucketGuard(test.cs.StateFactory(), bucket)
					require.NoError(test.t, err)
					require.EqualValues(test.t, guardFork, g.FirstBoundHeight, "firstBoundHeight preserved across ROTATE")
					require.Greater(test.t, g.BoundHeight, g.FirstBoundHeight)
				}),
			},
		},
		{
			name: "UNSTAKE with key B",
			act: f.signedLater(sponsorID, func() guardPayload {
				return f.guarded(keyB, owner, f.op(bucket, bucketguard.OpUnstake, 2, 2))
			}),
			expect: []actionExpect{successExpect, guardIs(bucket, 2, 3, keyB), guardEventIs(bucket, uint32(bucketguard.OpUnstake), keyB, 2, 3, sponsor, nil)},
		},
		{
			name:    "WITHDRAW pays the signed recipient (including deposited amount) and deletes the guard",
			direct:  true,
			preFunc: func(*e2etest) { recipientStart = f.balance(recipientID) },
			act: func() *actionWithTime {
				a := f.signedLater(sponsorID, func() guardPayload {
					m := f.op(bucket, bucketguard.OpWithdraw, 2, 3)
					m.Recipient = identityset.Address(recipientID).Bytes()
					return f.guarded(keyB, owner, m)
				})
				a.t = f.start.Add(f.test.cfg.Genesis.WithdrawWaitingPeriod + 24*time.Hour)
				return a
			}(),
			expect: []actionExpect{
				successExpect,
				guardAbsent(bucket),
				guardEventIs(bucket, uint32(bucketguard.OpWithdraw), nil, 2, 4, sponsor, identityset.Address(recipientID)),
				bucketIs(bucket, func(t *testing.T, b *iotextypes.VoteBucket) { require.Nil(t, b, "bucket withdrawn") }),
				expectFn(func(test *e2etest, _ *action.Receipt) {
					got := new(big.Int).Sub(f.balance(recipientID), recipientStart)
					require.Equal(test.t, guardStakeAmount.String(), got.String(), "recipient credited whole bucket, gas paid by sponsor")
				}),
			},
		},
	})
}

// TestBucketGuardTransferAndClear covers the scope rules against endorsement
// and self-stake activation, a transfer that installs the new owner's key
// (preserving firstBoundHeight), a transfer that clears the guard into a
// tombstone (clearing firstBoundHeight to 0), rebind/legacy operations, and
// tombstone deletion on withdrawal.
func TestBucketGuardTransferAndClear(t *testing.T) {
	f := newGuardFixture(t)
	defer f.teardown()
	var (
		ownerID, newOwnerID = 3, 6
		owner               = identityset.Address(ownerID)
		newOwner            = identityset.Address(newOwnerID)
		keyA, keyC          = guardKey(0xa), guardKey(0xc)
	)
	const (
		bucket         = 1
		endorsedBucket = 2
	)
	stakingAddr := mustNoErr(address.FromString(address.StakingProtocolAddr))
	f.run([]*testcase{
		{
			name: "setup: candidate, a bucket, and an endorsed bucket",
			preActs: []*actionWithTime{
				f.register(1, "cand1"),
				f.createStake(ownerID, "cand1", guardStakeAmount),
				f.createStake(ownerID, "cand1", guardRegAmount),
			},
			act: f.at(action.SignedCandidateEndorsement(f.nonce(ownerID), endorsedBucket, action.CandidateEndorsementOpEndorse, f.gasLimit, f.gasPrice, identityset.PrivateKey(ownerID), action.WithChainID(f.chainID))),
			expect: []actionExpect{successExpect, expectFn(func(test *e2etest, _ *action.Receipt) {
				require.EqualValues(test.t, guardFork-1, test.cs.Blockchain().TipHeight())
			})},
		},
		{
			name:   "bind key A",
			act:    f.signed(ownerID, f.bind(bucket, keyA, 1, owner)),
			expect: []actionExpect{successExpect, guardIs(bucket, 1, 0, keyA)},
		},
		{
			name:   "an endorsed bucket cannot be guarded under standalone IIP-65",
			act:    f.signed(ownerID, f.bind(endorsedBucket, keyA, 1, owner)),
			expect: []actionExpect{receiptStatus(iotextypes.ReceiptStatus_ErrGuardScope), guardAbsent(endorsedBucket)},
		},
		{
			name:   "a guarded bucket cannot be endorsed via legacy CandidateEndorsement",
			act:    f.at(action.SignedCandidateEndorsement(f.nonce(ownerID), bucket, action.CandidateEndorsementOpEndorse, f.gasLimit, f.gasPrice, identityset.PrivateKey(ownerID), action.WithChainID(f.chainID))),
			expect: []actionExpect{receiptStatus(iotextypes.ReceiptStatus_ErrBucketGuarded)},
		},
		{
			name:   "a guarded bucket cannot become a self-stake bucket",
			act:    f.at(action.SignedCandidateActivate(f.nonce(1), bucket, f.gasLimit, f.gasPrice, identityset.PrivateKey(1), action.WithChainID(f.chainID))),
			expect: []actionExpect{receiptStatus(iotextypes.ReceiptStatus_ErrBucketGuarded)},
		},
		{
			name: "TRANSFER to the current owner is refused",
			act: f.signedLater(newOwnerID, func() guardPayload {
				m := f.op(bucket, bucketguard.OpTransfer, 1, 0)
				m.NewOwner, m.ClearGuard = owner.Bytes(), true
				return f.guarded(keyA, owner, m)
			}),
			expect: []actionExpect{receiptStatus(iotextypes.ReceiptStatus_ErrGuardScope), guardIs(bucket, 1, 0, keyA)},
		},
		{
			name: "TRANSFER with clearGuard to the staking protocol is refused",
			act: f.signedLater(newOwnerID, func() guardPayload {
				m := f.op(bucket, bucketguard.OpTransfer, 1, 0)
				m.NewOwner, m.ClearGuard = stakingAddr.Bytes(), true
				return f.guarded(keyA, owner, m)
			}),
			expect: []actionExpect{receiptStatus(iotextypes.ReceiptStatus_ErrGuardScope), guardIs(bucket, 1, 0, keyA)},
		},
		{
			name: "TRANSFER to the new owner installs key C and preserves firstBoundHeight",
			act: f.signedLater(newOwnerID, func() guardPayload {
				m := f.op(bucket, bucketguard.OpTransfer, 1, 0)
				m.NewOwner = newOwner.Bytes()
				f.newGuard(m, owner, keyC, newOwner)
				return f.guarded(keyA, owner, m)
			}),
			expect: []actionExpect{
				successExpect,
				guardIs(bucket, 2, 1, keyC),
				guardEventIs(bucket, uint32(bucketguard.OpTransfer), keyC, 2, 1, newOwner, newOwner),
				bucketIs(bucket, func(t *testing.T, b *iotextypes.VoteBucket) {
					require.Equal(t, newOwner.String(), b.Owner)
				}),
				expectFn(func(test *e2etest, _ *action.Receipt) {
					g, err := staking.ReadBucketGuard(test.cs.StateFactory(), bucket)
					require.NoError(test.t, err)
					require.EqualValues(test.t, guardFork, g.FirstBoundHeight)
				}),
			},
		},
		{
			name: "TRANSFER back with clearGuard leaves a tombstone with firstBoundHeight = 0",
			act: f.signedLater(newOwnerID, func() guardPayload {
				m := f.op(bucket, bucketguard.OpTransfer, 2, 1)
				m.NewOwner, m.ClearGuard = owner.Bytes(), true
				return f.guarded(keyC, newOwner, m)
			}),
			expect: []actionExpect{
				successExpect,
				guardIs(bucket, 3, 2, nil),
				guardEventIs(bucket, uint32(bucketguard.OpTransfer), nil, 3, 2, newOwner, owner),
				bucketIs(bucket, func(t *testing.T, b *iotextypes.VoteBucket) {
					require.Equal(t, owner.String(), b.Owner)
				}),
			},
		},
		{
			name:   "legacy Unstake works on the cleared bucket",
			act:    f.at(action.SignedReclaimStake(false, f.nonce(ownerID), bucket, nil, f.gasLimit, f.gasPrice, identityset.PrivateKey(ownerID), action.WithChainID(f.chainID))),
			expect: []actionExpect{successExpect, guardIs(bucket, 3, 2, nil)},
		},
		{
			name:   "legacy WithdrawStake deletes the tombstone with the bucket",
			direct: true,
			act: func() *actionWithTime {
				a := f.at(action.SignedReclaimStake(true, f.nonce(ownerID), bucket, nil, f.gasLimit, f.gasPrice, identityset.PrivateKey(ownerID), action.WithChainID(f.chainID)))
				a.t = f.start.Add(f.test.cfg.Genesis.WithdrawWaitingPeriod + 24*time.Hour)
				return a
			}(),
			expect: []actionExpect{successExpect, guardAbsent(bucket)},
		},
	})
}

// TestBucketGuardScenario2CoSigner covers IIP-65 Draft 7 §6.1 optional expiring
// 2-of-2 SLH-DSA co-signers end-to-end:
//   - BindBucketGuard with co-signer + eth_call bucketGuardCoSigner(uint64);
//   - 2-of-2 enforcement rejecting unilateral 1-of-1 ops, ROTATE, and TRANSFER+newGuard;
//   - 2-of-2 RESTAKE and RENEW_COSIGNER;
//   - passive expiry at blockHeight >= coSignerExpiryHeight (zero on-chain tx),
//     seamless fallback to Scenario 1 1-of-1 primary SLH-DSA (ROTATE succeeds),
//     and deterministic clearing of expired co-signer fields on write;
//   - SET_COSIGNER attaching a new co-signer, CLEAR_COSIGNER removing it by
//     mutual 2-of-2 consent, and 2-of-2 TRANSFER + clearGuard on a second bucket.
func TestBucketGuardScenario2CoSigner(t *testing.T) {
	f := newGuardFixture(t)
	defer f.teardown()
	var (
		ownerID, sponsorID, newOwnerID = 3, 4, 6
		owner                          = identityset.Address(ownerID)
		sponsor                        = identityset.Address(sponsorID)
		newOwner                       = identityset.Address(newOwnerID)
		keyA, keyB                     = guardKey(0x21), guardKey(0x22)
		keyCo1, keyCo2                 = guardKey(0x31), guardKey(0x32)
	)
	const (
		bucket1 = 1
		bucket2 = 2
	)
	f.run([]*testcase{
		{
			name: "setup to fork - 1 (height 4)",
			preActs: []*actionWithTime{
				f.register(1, "cand1"),
				f.createStake(ownerID, "cand1", guardStakeAmount),
				f.createAutoStake(ownerID, "cand1", guardStakeAmount),
			},
			act:    f.createStake(ownerID, "cand1", guardStakeAmount),
			expect: []actionExpect{successExpect},
		},
		{
			// Block 5 (guardFork): bind bucket1 with primary keyA and co-signer keyCo1 expiring at block 12.
			name: "bind bucket1 with Scenario 2 co-signer at height 5",
			act:  f.signed(ownerID, f.bindWithCoSigner(bucket1, keyA, keyCo1, 12, 1, owner)),
			expect: []actionExpect{
				successExpect,
				guardIs(bucket1, 1, 0, keyA),
				guardEventIs(bucket1, 0, keyA, 1, 0, owner, nil),
				expectFn(func(test *e2etest, _ *action.Receipt) {
					cs := f.callGuardCoSigner(bucket1, nil)
					require.Equal(test.t, []interface{}{true, guardAlgU32, keyCo1.PublicKey().Bytes(), uint64(12)}, cs)
					pb := f.readGuard(bucket1, "")
					require.EqualValues(test.t, guardFork, pb.GetFirstBoundHeight())
					require.EqualValues(test.t, 12, pb.GetCoSignerExpiryHeight())
				}),
			},
		},
		{
			// Block 6: 1-of-1 RESTAKE without coSignerSig fails with ErrGuardSignature and rolls back.
			name: "1-of-1 RESTAKE without coSignerSig is rejected while co-signer is active",
			act: f.signedLater(sponsorID, func() guardPayload {
				m := f.op(bucket1, bucketguard.OpRestake, 1, 0)
				m.Duration = 30
				return f.guarded(keyA, owner, m)
			}),
			expect: []actionExpect{
				receiptStatus(iotextypes.ReceiptStatus_ErrGuardSignature),
				guardIs(bucket1, 1, 0, keyA),
				bucketIs(bucket1, func(t *testing.T, b *iotextypes.VoteBucket) {
					require.Zero(t, b.StakedDuration)
				}),
			},
		},
		{
			// Block 7: ROTATE while co-signer is active fails with ErrGuardScope.
			name: "ROTATE is forbidden while co-signer is active",
			act: f.signedLater(sponsorID, func() guardPayload {
				m := f.op(bucket1, bucketguard.OpRotate, 1, 0)
				f.newGuard(m, owner, keyB, owner)
				return f.guarded(keyA, owner, m)
			}),
			expect: []actionExpect{receiptStatus(iotextypes.ReceiptStatus_ErrGuardScope), guardIs(bucket1, 1, 0, keyA)},
		},
		{
			// Block 8: TRANSFER with newGuard while co-signer is active fails with ErrGuardScope.
			name: "TRANSFER with newGuard is forbidden while co-signer is active",
			act: f.signedLater(sponsorID, func() guardPayload {
				m := f.op(bucket1, bucketguard.OpTransfer, 1, 0)
				m.NewOwner = newOwner.Bytes()
				f.newGuard(m, owner, keyB, newOwner)
				return f.guarded(keyA, owner, m)
			}),
			expect: []actionExpect{receiptStatus(iotextypes.ReceiptStatus_ErrGuardScope), guardIs(bucket1, 1, 0, keyA)},
		},
		{
			// Block 9: 2-of-2 RESTAKE signed by keyA (CALL) + keyCo1 (COSIGN) succeeds.
			name: "2-of-2 RESTAKE succeeds",
			act: f.signedLater(sponsorID, func() guardPayload {
				m := f.op(bucket1, bucketguard.OpRestake, 1, 0)
				m.Duration = 14
				return f.coGuarded(keyA, keyCo1, owner, m)
			}),
			expect: []actionExpect{
				successExpect,
				guardIs(bucket1, 1, 1, keyA),
				bucketIs(bucket1, func(t *testing.T, b *iotextypes.VoteBucket) {
					require.EqualValues(t, 14, b.StakedDuration)
				}),
			},
		},
		{
			// Block 10: 2-of-2 RENEW_COSIGNER extends expiry from 12 to 13 (nonce += 1, generation unchanged).
			name: "2-of-2 RENEW_COSIGNER extends expiry to block 13",
			act: f.signedLater(sponsorID, func() guardPayload {
				m := f.op(bucket1, bucketguard.OpRenewCoSigner, 1, 1)
				m.CoSignerExpiryHeight = 13
				return f.coGuarded(keyA, keyCo1, owner, m)
			}),
			expect: []actionExpect{
				successExpect,
				guardIs(bucket1, 1, 2, keyA),
				guardEventIs(bucket1, uint32(bucketguard.OpRenewCoSigner), keyA, 1, 2, sponsor, nil),
				expectFn(func(test *e2etest, _ *action.Receipt) {
					cs := f.callGuardCoSigner(bucket1, nil)
					require.Equal(test.t, []interface{}{true, guardAlgU32, keyCo1.PublicKey().Bytes(), uint64(13)}, cs)
				}),
			},
		},
		{
			// Blocks 11 & 12 advance tip to 12 (binding auto-stake bucket2 with co-signer expiring at 30, and depositing 100 IOTX onto guarded bucket2).
			// Block 13 == coSignerExpiryHeight (13): passive expiry! 1-of-1 ROTATE to keyB succeeds unilaterally!
			name: "passive expiry at height >= 13 reverts bucket1 to 1-of-1 primary SLH-DSA without on-chain unbind tx",
			preActs: []*actionWithTime{
				f.signed(ownerID, f.bindWithCoSigner(bucket2, keyA, keyCo1, 30, 1, owner)),
				f.at(action.SignedDepositToStake(f.nonce(sponsorID), bucket2, unit.ConvertIotxToRau(100).String(), nil, f.gasLimit, f.gasPrice, identityset.PrivateKey(sponsorID), action.WithChainID(f.chainID))),
			},
			act: f.signedLater(sponsorID, func() guardPayload {
				// Before writing at block 13, check eth_call at height 12 (still active).
				cs12 := f.callGuardCoSigner(bucket1, big.NewInt(12))
				require.Equal(f.test.t, true, cs12[0])
				m := f.op(bucket1, bucketguard.OpRotate, 1, 2)
				f.newGuard(m, owner, keyB, owner)
				return f.guarded(keyA, owner, m)
			}),
			expect: []actionExpect{
				successExpect,
				guardIs(bucket1, 2, 3, keyB),
				guardEventIs(bucket1, uint32(bucketguard.OpRotate), keyB, 2, 3, sponsor, nil),
				expectFn(func(test *e2etest, _ *action.Receipt) {
					require.EqualValues(test.t, 13, test.cs.Blockchain().TipHeight())
					g, err := staking.ReadBucketGuard(test.cs.StateFactory(), bucket1)
					require.NoError(test.t, err)
					require.EqualValues(test.t, guardFork, g.FirstBoundHeight, "firstBoundHeight preserved")
					require.Empty(test.t, g.CoSignerPubKey, "expired co-signer deterministically cleared on write")
					require.Zero(test.t, g.CoSignerExpiryHeight)
					cs := f.callGuardCoSigner(bucket1, nil)
					require.Equal(test.t, false, cs[0])
				}),
			},
		},
		{
			// Block 14: SET_COSIGNER attaches keyCo2 on bucket1 (generation 2 -> 3, nonce 3 -> 4).
			name: "SET_COSIGNER attaches keyCo2 after passive expiry",
			act: f.signedLater(sponsorID, func() guardPayload {
				m := f.op(bucket1, bucketguard.OpSetCoSigner, 2, 3)
				f.attachCoSigner(m, owner, keyB, keyCo2, 50)
				return f.guarded(keyB, owner, m)
			}),
			expect: []actionExpect{
				successExpect,
				guardIs(bucket1, 3, 4, keyB),
				guardEventIs(bucket1, uint32(bucketguard.OpSetCoSigner), keyB, 3, 4, sponsor, nil),
				expectFn(func(test *e2etest, _ *action.Receipt) {
					cs := f.callGuardCoSigner(bucket1, nil)
					require.Equal(test.t, []interface{}{true, guardAlgU32, keyCo2.PublicKey().Bytes(), uint64(50)}, cs)
				}),
			},
		},
		{
			// Block 15: 2-of-2 CLEAR_COSIGNER removes keyCo2 immediately (generation 3 -> 4, nonce 4 -> 5).
			name: "2-of-2 CLEAR_COSIGNER removes active co-signer and preserves firstBoundHeight",
			act: f.signedLater(sponsorID, func() guardPayload {
				m := f.op(bucket1, bucketguard.OpClearCoSigner, 3, 4)
				return f.coGuarded(keyB, keyCo2, owner, m)
			}),
			expect: []actionExpect{
				successExpect,
				guardIs(bucket1, 4, 5, keyB),
				guardEventIs(bucket1, uint32(bucketguard.OpClearCoSigner), keyB, 4, 5, sponsor, nil),
				expectFn(func(test *e2etest, _ *action.Receipt) {
					g, err := staking.ReadBucketGuard(test.cs.StateFactory(), bucket1)
					require.NoError(test.t, err)
					require.EqualValues(test.t, guardFork, g.FirstBoundHeight)
					require.Empty(test.t, g.CoSignerPubKey)
					cs := f.callGuardCoSigner(bucket1, nil)
					require.Equal(test.t, false, cs[0])
				}),
			},
		},
		{
			// Block 16: 2-of-2 TRANSFER + clearGuard on co-signed bucket2 clears both guard and co-signer into a tombstone.
			name: "2-of-2 TRANSFER with clearGuard clears both primary guard and active co-signer",
			act: f.signedLater(sponsorID, func() guardPayload {
				m := f.op(bucket2, bucketguard.OpTransfer, 1, 0)
				m.NewOwner, m.ClearGuard = newOwner.Bytes(), true
				return f.coGuarded(keyA, keyCo1, owner, m)
			}),
			expect: []actionExpect{
				successExpect,
				guardIs(bucket2, 2, 1, nil),
				guardEventIs(bucket2, uint32(bucketguard.OpTransfer), nil, 2, 1, sponsor, newOwner),
			},
		},
	})
}

// TestBucketGuardErigon runs a guarded bucket through bind, SET_COSIGNER,
// 2-of-2 restake, passive co-signer expiry, rotate, unstake, and withdraw on
// the Erigon dual-storage backend, then reads both _bucketGuard and _anchorRing
// state back across historical heights through ReadStakingData and eth_call
// (bucketGuard + bucketGuardCoSigner).
func TestBucketGuardErigon(t *testing.T) {
	historyIndexPath, err := os.MkdirTemp("", "historyindex")
	require.NoError(t, err)
	defer os.RemoveAll(historyIndexPath)
	f := newGuardFixture(t, func(cfg *config.Config) {
		cfg.Chain.HistoryIndexPath = historyIndexPath
		cfg.API.GRPCPort = testutil.RandomPort()
		cfg.API.HTTPPort = testutil.RandomPort()
		cfg.API.WebSocketPort = 0
		cfg.Plugins[config.GatewayPlugin] = true
	})
	defer f.teardown()
	var (
		ownerID, sponsorID = 3, 4
		owner              = identityset.Address(ownerID)
		keyA, keyB, keyCo  = guardKey(0xa), guardKey(0xb), guardKey(0xc)
	)
	const bucket = 1
	const coExpiry = uint64(guardFork + 3) // expires passively at height guardFork + 3 == 8

	type want struct {
		key               *signer.PrivateKey
		gen, nonce, bound uint64
		firstBound        uint64
		coActive          bool
		coStored          bool
	}
	history := map[uint64]want{
		guardFork:     {keyA, 1, 0, guardFork, guardFork, false, false},
		guardFork + 1: {keyA, 2, 1, guardFork + 1, guardFork, true, true},   // SET_COSIGNER (expiry 8)
		guardFork + 2: {keyA, 2, 2, guardFork + 1, guardFork, true, true},   // 2-of-2 RESTAKE at height 7 < 8
		guardFork + 3: {keyB, 3, 3, guardFork + 3, guardFork, false, false}, // passive expiry at height 8 -> 1-of-1 ROTATE
		guardFork + 4: {keyB, 3, 4, guardFork + 3, guardFork, false, false}, // UNSTAKE at height 9
	}
	f.run([]*testcase{
		{
			name:    "setup to fork - 1",
			preActs: []*actionWithTime{f.register(1, "cand1"), f.createStake(ownerID, "cand1", guardStakeAmount), f.createStake(ownerID, "cand1", guardStakeAmount)},
			act:     f.createStake(ownerID, "cand1", guardStakeAmount),
			expect:  []actionExpect{successExpect},
		},
		{
			name:   "bind at fork height",
			act:    f.signed(ownerID, f.bind(bucket, keyA, 1, owner)),
			expect: []actionExpect{successExpect},
		},
		{
			name: "set co-signer at fork + 1",
			act: f.signedLater(sponsorID, func() guardPayload {
				m := f.op(bucket, bucketguard.OpSetCoSigner, 1, 0)
				f.attachCoSigner(m, owner, keyA, keyCo, coExpiry)
				return f.guarded(keyA, owner, m)
			}),
			expect: []actionExpect{successExpect},
		},
		{
			name: "2-of-2 restake at fork + 2",
			act: f.signedLater(sponsorID, func() guardPayload {
				m := f.op(bucket, bucketguard.OpRestake, 2, 1)
				m.Duration = 7
				return f.coGuarded(keyA, keyCo, owner, m)
			}),
			expect: []actionExpect{successExpect},
		},
		{
			name: "1-of-1 rotate after passive co-signer expiry at fork + 3",
			act: f.signedLater(sponsorID, func() guardPayload {
				m := f.op(bucket, bucketguard.OpRotate, 2, 2)
				f.newGuard(m, owner, keyB, owner)
				return f.guarded(keyA, owner, m)
			}),
			expect: []actionExpect{successExpect},
		},
		{
			name:   "unstake at fork + 4",
			direct: true,
			act: func() *actionWithTime {
				a := f.signedLater(sponsorID, func() guardPayload {
					return f.guarded(keyB, owner, f.op(bucket, bucketguard.OpUnstake, 3, 3))
				})
				a.t = f.start.Add(8 * 24 * time.Hour)
				return a
			}(),
			expect: []actionExpect{successExpect},
		},
		{
			name:   "withdraw at fork + 5, then read every archive height back on Erigon",
			direct: true,
			act: func() *actionWithTime {
				a := f.signedLater(sponsorID, func() guardPayload {
					m := f.op(bucket, bucketguard.OpWithdraw, 3, 4)
					m.Recipient = identityset.Address(5).Bytes()
					return f.guarded(keyB, owner, m)
				})
				a.t = f.start.Add(8*24*time.Hour + f.test.cfg.Genesis.WithdrawWaitingPeriod + time.Hour)
				return a
			}(),
			expect: []actionExpect{successExpect, expectFn(func(test *e2etest, _ *action.Receipt) {
				tip := test.cs.Blockchain().TipHeight()
				require.EqualValues(test.t, guardFork+5, tip)
				// Verify _anchorRing was persisted cleanly on Erigon too.
				for h := uint64(guardFork - 1); h < tip; h++ {
					entry, err := staking.ReadAnchorRing(test.cs.StateFactory(), h)
					require.NoError(test.t, err)
					require.True(test.t, entry.Exists, "Erigon anchorRing height %d", h)
					require.EqualValues(test.t, h, entry.RecordedHeight)
					require.Equal(test.t, f.blockHash(h), entry.Hash[:])
				}
				for h := uint64(guardFork - 1); h <= tip; h++ {
					w := history[h]
					g := f.readGuard(bucket, strconv.FormatUint(h, 10))
					vals := f.callGuard(bucket, new(big.Int).SetUint64(h))
					coVals := f.callGuardCoSigner(bucket, new(big.Int).SetUint64(h))
					if w.key == nil {
						require.Empty(test.t, g.GetPublicKey(), "height %d: API", h)
						require.Zero(test.t, g.GetGeneration(), "height %d: API", h)
						require.Equal(test.t, false, vals[0], "height %d: eth_call guarded", h)
						require.Equal(test.t, false, coVals[0], "height %d: eth_call coSigner active", h)
						continue
					}
					pk := w.key.PublicKey().Bytes()
					require.Equal(test.t, pk, g.GetPublicKey(), "height %d: API key", h)
					require.Equal(test.t, []uint64{w.gen, w.nonce, w.bound, w.firstBound},
						[]uint64{g.GetGeneration(), g.GetNonce(), g.GetBoundHeight(), g.GetFirstBoundHeight()}, "height %d: API counters", h)
					require.Equal(test.t, []interface{}{true, guardAlgU32, pk, w.gen, w.nonce, w.bound}, vals, "height %d: eth_call", h)
					require.Equal(test.t, w.coActive, coVals[0], "height %d: eth_call coSigner active", h)
					if w.coStored {
						require.Equal(test.t, keyCo.PublicKey().Bytes(), g.GetCoSignerPubKey(), "height %d: API coSignerPubKey", h)
						require.EqualValues(test.t, coExpiry, g.GetCoSignerExpiryHeight(), "height %d: API coSignerExpiry", h)
					} else {
						require.Empty(test.t, g.GetCoSignerPubKey(), "height %d: API coSignerPubKey cleared", h)
					}
				}
				require.Empty(test.t, f.readGuard(bucket, "").GetPublicKey(), "tip: record deleted")
				require.Equal(test.t, false, f.callGuard(bucket, nil)[0], "tip: eth_call")
			})},
		},
	})
}

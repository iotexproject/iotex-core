package erigonstore

import (
	"bytes"
	"context"
	"math/big"
	"reflect"
	"testing"

	libcommon "github.com/erigontech/erigon-lib/common"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/account/accountpb"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rewarding"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rewarding/rewardingpb"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/enc"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestErigonStoreNativeState(t *testing.T) {
	r := require.New(t)
	dbpath := t.TempDir()
	edb := NewErigonDB(dbpath)
	r.NoError(edb.Start(context.Background()))
	defer func() {
		edb.Stop(context.Background())
	}()
	g := genesis.TestDefault()

	ctx := context.Background()
	ctx = genesis.WithGenesisContext(ctx, g)
	ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{})
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: 0})
	ctx = protocol.WithFeatureCtx(ctx)
	store, err := edb.NewErigonStore(ctx, 0)
	r.NoError(err)
	r.NoError(store.CreateGenesisStates(ctx))
	r.NoError(store.FinalizeTx(ctx))
	r.NoError(store.Commit(ctx, 0))

	height := uint64(1)
	t.Run("state.CandidateList", func(t *testing.T) {
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: height})
		ctx = protocol.WithFeatureCtx(ctx)
		store, err = edb.NewErigonStore(ctx, 1)
		r.NoError(err)
		candlist := &state.CandidateList{
			&state.Candidate{Address: identityset.Address(1).String(), Votes: big.NewInt(1_000_000_000), RewardAddress: identityset.Address(2).String(), BLSPubKey: []byte("cpc")},
			&state.Candidate{Address: identityset.Address(5).String(), Votes: big.NewInt(2_000_000_000), RewardAddress: identityset.Address(6).String(), BLSPubKey: []byte("iotex")},
			&state.Candidate{Address: identityset.Address(9).String(), Votes: big.NewInt(2_000_000_000), RewardAddress: identityset.Address(10).String(), BLSPubKey: []byte("dev")},
			&state.Candidate{Address: identityset.Address(13).String(), Votes: big.NewInt(2_000_000_000), RewardAddress: identityset.Address(14).String(), BLSPubKey: []byte("test")},
			&state.Candidate{Address: identityset.Address(17).String(), Votes: big.NewInt(2_000_000_000), RewardAddress: identityset.Address(18).String(), BLSPubKey: []byte("prod")},
		}
		ns := state.SystemNamespace
		key := []byte("key1")
		r.NoError(store.PutObject(ns, key, candlist))
		r.NoError(store.FinalizeTx(ctx))
		r.NoError(store.Commit(ctx, 0))

		height = 2
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: height})
		ctx = protocol.WithFeatureCtx(ctx)
		store, err = edb.NewErigonStore(ctx, height)
		r.NoError(err)
		defer store.Close()
		got := &state.CandidateList{}
		r.NoError(store.GetObject(ns, key, got))
		r.Equal(candlist, got)
	})

	t.Run("staking.Candidate", func(t *testing.T) {
		height++
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: height})
		ctx = protocol.WithFeatureCtx(ctx)
		store, err = edb.NewErigonStore(ctx, 1)
		r.NoError(err)
		candlist := &staking.CandidateList{
			&staking.Candidate{Owner: identityset.Address(1), Operator: identityset.Address(2), Reward: identityset.Address(3), Identifier: nil, BLSPubKey: []byte("pubkey"), Name: "dev", Votes: big.NewInt(1_000_000_000), SelfStake: big.NewInt(100_000_000), SelfStakeBucketIdx: 1},
			&staking.Candidate{Owner: identityset.Address(5), Operator: identityset.Address(6), Reward: identityset.Address(7), Identifier: nil, BLSPubKey: []byte("pubkey2"), Name: "iotex", Votes: big.NewInt(2_000_000_000), SelfStake: big.NewInt(200_000_000), SelfStakeBucketIdx: 2},
			&staking.Candidate{Owner: identityset.Address(9), Operator: identityset.Address(10), Reward: identityset.Address(11), Identifier: nil, BLSPubKey: []byte("pubkey3"), Name: "test", Votes: big.NewInt(3_000_000_000), SelfStake: big.NewInt(300_000_000), SelfStakeBucketIdx: 3},
			&staking.Candidate{Owner: identityset.Address(13), Operator: identityset.Address(14), Reward: identityset.Address(15), Identifier: nil, BLSPubKey: []byte("pubkey4"), Name: "prod", Votes: big.NewInt(4_000_000_000), SelfStake: big.NewInt(400_000_000), SelfStakeBucketIdx: 4},
			&staking.Candidate{Owner: identityset.Address(17), Operator: identityset.Address(18), Reward: identityset.Address(19), Identifier: nil, BLSPubKey: []byte("pubkey5"), Name: "cpc", Votes: big.NewInt(5_000_000_000), SelfStake: big.NewInt(500_000_000), SelfStakeBucketIdx: 5},
		}
		ns := state.CandsMapNamespace
		key := []byte("key1")
		r.NoError(store.PutObject(ns, key, candlist))
		r.NoError(store.FinalizeTx(ctx))
		r.NoError(store.Commit(ctx, 0))

		height++
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: height})
		ctx = protocol.WithFeatureCtx(ctx)
		store, err = edb.NewErigonStore(ctx, height)
		r.NoError(err)
		defer store.Close()
		got := &staking.CandidateList{}
		r.NoError(store.GetObject(ns, key, got))
		r.Equal(candlist, got)
	})

	t.Run("rewarding.RewardHistory", func(t *testing.T) {
		height++
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: height})
		ctx = protocol.WithFeatureCtx(ctx)
		store, err = edb.NewErigonStore(ctx, height)
		r.NoError(err)
		defer store.Close()
		rh := &rewarding.RewardHistory{}
		ns := state.AccountKVNamespace
		var indexBytes [8]byte
		enc.MachineEndian.PutUint64(indexBytes[:], height)
		key := append(state.RewardingKeyPrefix[:], state.BlockRewardHistoryKeyPrefix...)
		key = append(key, indexBytes[:]...)
		nextKey := append(state.RewardingKeyPrefix[:], state.BlockRewardHistoryKeyPrefix...)
		enc.MachineEndian.PutUint64(indexBytes[:], height+1)
		nextKey = append(nextKey, indexBytes[:]...)
		// test GetObject/DeleteObject/PutObject
		r.NoError(store.GetObject(ns, key, rh))
		r.ErrorIs(store.GetObject(ns, nextKey, rh), state.ErrStateNotExist)
		r.NoError(store.DeleteObject(ns, key, rh))
		r.ErrorIs(store.GetObject(ns, key, rh), state.ErrStateNotExist)
		r.NoError(store.PutObject(ns, key, rh))
		r.NoError(store.GetObject(ns, key, rh))
		r.NoError(store.FinalizeTx(ctx))
		r.NoError(store.Commit(ctx, 0))
	})

	t.Run("rewarding.Fund", func(t *testing.T) {
		height++
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: height})
		ctx = protocol.WithFeatureCtx(ctx)
		store, err = edb.NewErigonStore(ctx, height)
		r.NoError(err)
		defer store.Close()
		rh := &rewarding.Fund{}
		rhpb := &rewardingpb.Fund{
			TotalBalance:     "1000000000000000000",
			UnclaimedBalance: "500000000000000000",
		}
		data, err := proto.Marshal(rhpb)
		r.NoError(err)
		r.NoError(rh.Deserialize(data))
		ns := state.AccountKVNamespace
		_fundKey := []byte("fnd")
		key := append(state.RewardingKeyPrefix[:], _fundKey...)
		r.NoError(store.PutObject(ns, key, rh))
		got := &rewarding.Fund{}
		r.NoError(store.GetObject(ns, key, got))
		r.EqualValues(rh, got)
		r.NoError(store.FinalizeTx(ctx))
		r.NoError(store.Commit(ctx, 0))

		height++
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: height})
		ctx = protocol.WithFeatureCtx(ctx)
		store, err = edb.NewErigonStore(ctx, height)
		r.NoError(err)
		defer store.Close()
		rhpb = &rewardingpb.Fund{
			TotalBalance:     "1000000000000000000",
			UnclaimedBalance: "400000000000000000",
		}
		data, err = proto.Marshal(rhpb)
		r.NoError(err)
		r.NoError(rh.Deserialize(data))
		r.NoError(store.PutObject(ns, key, rh))
		got = &rewarding.Fund{}
		r.NoError(store.GetObject(ns, key, got))
		r.EqualValues(rh, got)
		r.NoError(store.FinalizeTx(ctx))
		r.NoError(store.Commit(ctx, 0))
	})

	t.Run("state.Account", func(t *testing.T) {
		height++
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: height})
		ctx = protocol.WithFeatureCtx(ctx)
		store, err = edb.NewErigonStore(ctx, height)
		r.NoError(err)
		defer store.Close()
		acctPb := &accountpb.Account{
			Type:    accountpb.AccountType_DEFAULT,
			Balance: "1000000000000000000",
			Nonce:   10,
			Root:    []byte("root"),
		}
		acct := &state.Account{}
		acct.FromProto(acctPb)
		ns := state.AccountKVNamespace
		key := identityset.Address(0).Bytes()
		gotAcct := &state.Account{}
		r.ErrorIs(store.GetObject(ns, key, gotAcct), state.ErrStateNotExist)
		r.NoError(store.PutObject(ns, key, acct))
		r.NoError(store.GetObject(ns, key, gotAcct))
		r.Equal(acct, gotAcct)
		r.NoError(store.FinalizeTx(ctx))
		r.NoError(store.Commit(ctx, 0))
	})

	t.Run("staking.BucketGuardRecord and AnchorRingRecord", func(t *testing.T) {
		r := require.New(t)
		ns := state.StakingNamespace
		guardKey := append([]byte{9}, make([]byte, 8)...) // _bucketGuard, bucket 0
		ringKey := append([]byte{13}, 0, 0, 0, 7)         // _anchorRing, slot 7
		write := func(f func(*ErigonWorkingSetStore)) uint64 {
			height++
			ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: height}))
			store, err := edb.NewErigonStore(ctx, height)
			r.NoError(err)
			f(store)
			r.NoError(store.FinalizeTx(ctx))
			r.NoError(store.Commit(ctx, 0))
			return height
		}
		readGuard := func(h uint64) (*staking.BucketGuardRecord, error) {
			store, err := edb.NewErigonStoreDryrun(ctx, h+1)
			r.NoError(err)
			defer store.Close()
			got := &staking.BucketGuardRecord{}
			return got, store.GetObject(ns, guardKey, got)
		}
		readRing := func(h uint64) (*staking.AnchorRingRecord, error) {
			store, err := edb.NewErigonStoreDryrun(ctx, h+1)
			r.NoError(err)
			defer store.Close()
			got := &staking.AnchorRingRecord{}
			return got, store.GetObject(ns, ringKey, got)
		}

		bound := &staking.BucketGuardRecord{}
		bound.AlgID = 0x12
		bound.PublicKey = bytes.Repeat([]byte{0x11}, 48)
		bound.Generation = 1
		bound.BoundHeight = 7
		bound.FirstBoundHeight = 7
		bound.CoSignerAlgID = 0x12
		bound.CoSignerPubKey = bytes.Repeat([]byte{0x22}, 48)
		bound.CoSignerExpiryHeight = 100

		rotated := &staking.BucketGuardRecord{}
		rotated.AlgID = 0x12
		rotated.PublicKey = bytes.Repeat([]byte{0x33}, 48)
		rotated.Generation = 2
		rotated.Nonce = 1
		rotated.BoundHeight = 9
		rotated.FirstBoundHeight = 7

		ring1 := &staking.AnchorRingRecord{
			RecordedHeight: 7,
			BlockHash:      hash.BytesToHash256(bytes.Repeat([]byte{0xaa}, 32)),
		}
		ring2 := &staking.AnchorRingRecord{
			RecordedHeight: 7 + staking.AnchorRingSize,
			BlockHash:      hash.BytesToHash256(bytes.Repeat([]byte{0xbb}, 32)),
		}

		hBind := write(func(s *ErigonWorkingSetStore) {
			r.NoError(s.PutObject(ns, guardKey, bound))
			r.NoError(s.PutObject(ns, ringKey, ring1))
		})
		hRotate := write(func(s *ErigonWorkingSetStore) {
			r.NoError(s.PutObject(ns, guardKey, rotated))
			r.NoError(s.PutObject(ns, ringKey, ring2))
		})
		hDelete := write(func(s *ErigonWorkingSetStore) {
			r.NoError(s.DeleteObject(ns, guardKey, &staking.BucketGuardRecord{}))
		})

		_, err := readGuard(hBind - 1)
		r.ErrorIs(err, state.ErrStateNotExist)
		got, err := readGuard(hBind)
		r.NoError(err)
		r.Equal(bound.Guard, got.Guard)
		gotRing, err := readRing(hBind)
		r.NoError(err)
		r.Equal(*ring1, *gotRing)

		got, err = readGuard(hRotate)
		r.NoError(err)
		r.Equal(rotated.Guard, got.Guard)
		gotRing, err = readRing(hRotate)
		r.NoError(err)
		r.Equal(*ring2, *gotRing)

		_, err = readGuard(hDelete)
		r.ErrorIs(err, state.ErrStateNotExist)
	})

}

// TestBucketGuardAndAnchorRingRegistration pins the Erigon contract of both
// IIP-65 §4 staking records.
func TestBucketGuardAndAnchorRingRegistration(t *testing.T) {
	r := require.New(t)
	for _, obj := range []any{&staking.BucketGuardRecord{}, &staking.AnchorRingRecord{}} {
		index, ok := GetObjectStorageRegistry().matchContractIndex(state.StakingNamespace, obj)
		r.True(ok)
		r.Equal(BucketPoolContractIndex, index)
		types := GetObjectStorageRegistry().contracts[state.StakingNamespace]
		_, explicit := types[reflect.TypeOf(obj)]
		r.True(explicit, "%T must be registered explicitly, not through the namespace entry", obj)
	}
}

func TestFinalizeTxClearsTransientStorage(t *testing.T) {
	r := require.New(t)
	edb := NewErigonDB(t.TempDir())
	r.NoError(edb.Start(context.Background()))
	defer edb.Stop(context.Background())
	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
	ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{})
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{})
	ctx = protocol.WithFeatureCtx(ctx)
	store, err := edb.NewErigonStore(ctx, 0)
	r.NoError(err)
	r.NoError(store.CreateGenesisStates(ctx))
	intra := store.backend.intraBlockState
	addr, key, value := libcommon.Address{1}, libcommon.Hash{2}, uint256.NewInt(3)
	intra.SetTransientState(addr, key, *value)
	snapshot := intra.Snapshot()
	intra.SetTransientState(addr, key, *uint256.NewInt(4))
	intra.RevertToSnapshot(snapshot)
	r.Equal(*value, intra.GetTransientState(addr, key))
	r.NoError(store.FinalizeTx(ctx))
	r.Equal(uint256.Int{}, intra.GetTransientState(addr, key))
	snapshot = intra.Snapshot()
	intra.SetTransientState(addr, key, *value)
	intra.RevertToSnapshot(snapshot)
	r.Equal(uint256.Int{}, intra.GetTransientState(addr, key))
	r.NoError(store.Commit(ctx, 0))
}

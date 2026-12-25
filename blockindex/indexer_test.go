// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package blockindex

import (
	"context"
	"fmt"
	"hash/fnv"
	"math/big"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/go-pkgs/hash"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/db/batch"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

func getTestBlocks(t *testing.T) []*block.Block {
	amount := uint64(50 << 22)
	tsf1, err := action.SignedTransfer(identityset.Address(28).String(), identityset.PrivateKey(28), 1, big.NewInt(int64(amount)), nil, testutil.TestGasLimit, big.NewInt(0))
	require.NoError(t, err)

	tsf2, err := action.SignedTransfer(identityset.Address(29).String(), identityset.PrivateKey(29), 2, big.NewInt(int64(amount)), nil, testutil.TestGasLimit, big.NewInt(0))
	require.NoError(t, err)

	tsf3, err := action.SignedTransfer(identityset.Address(30).String(), identityset.PrivateKey(30), 3, big.NewInt(int64(amount)), nil, testutil.TestGasLimit, big.NewInt(0))
	require.NoError(t, err)

	tsf4, err := action.SignedTransfer(identityset.Address(29).String(), identityset.PrivateKey(28), 2, big.NewInt(int64(amount)), nil, testutil.TestGasLimit, big.NewInt(0))
	require.NoError(t, err)

	tsf5, err := action.SignedTransfer(identityset.Address(30).String(), identityset.PrivateKey(29), 3, big.NewInt(int64(amount)), nil, testutil.TestGasLimit, big.NewInt(0))
	require.NoError(t, err)

	tsf6, err := action.SignedTransfer(identityset.Address(28).String(), identityset.PrivateKey(30), 4, big.NewInt(int64(amount)), nil, testutil.TestGasLimit, big.NewInt(0))
	require.NoError(t, err)

	// create testing executions
	execution1, err := action.SignedExecution(identityset.Address(31).String(), identityset.PrivateKey(28), 1, big.NewInt(1), 0, big.NewInt(0), nil)
	require.NoError(t, err)
	execution2, err := action.SignedExecution(identityset.Address(31).String(), identityset.PrivateKey(29), 2, big.NewInt(0), 0, big.NewInt(0), nil)
	require.NoError(t, err)
	execution3, err := action.SignedExecution(identityset.Address(31).String(), identityset.PrivateKey(30), 3, big.NewInt(2), 0, big.NewInt(0), nil)
	require.NoError(t, err)

	hash1 := hash.Hash256{}
	fnv.New32().Sum(hash1[:])
	blk1, err := block.NewTestingBuilder().
		SetHeight(1).
		SetPrevBlockHash(hash1).
		SetTimeStamp(testutil.TimestampNow()).
		AddActions(tsf1, tsf4, execution1).
		SignAndBuild(identityset.PrivateKey(27))
	require.NoError(t, err)

	hash2 := hash.Hash256{}
	fnv.New32().Sum(hash2[:])
	blk2, err := block.NewTestingBuilder().
		SetHeight(2).
		SetPrevBlockHash(hash2).
		SetTimeStamp(testutil.TimestampNow()).
		AddActions(tsf2, tsf5, execution2).
		SignAndBuild(identityset.PrivateKey(27))
	require.NoError(t, err)

	hash3 := hash.Hash256{}
	fnv.New32().Sum(hash3[:])
	blk3, err := block.NewTestingBuilder().
		SetHeight(3).
		SetPrevBlockHash(hash3).
		SetTimeStamp(testutil.TimestampNow()).
		AddActions(tsf3, tsf6, execution3).
		SignAndBuild(identityset.PrivateKey(27))
	require.NoError(t, err)
	return []*block.Block{&blk1, &blk2, &blk3}
}

func TestIndexer(t *testing.T) {
	require := require.New(t)

	blks := getTestBlocks(t)
	t1Hash, _ := blks[0].Actions[0].Hash()
	t4Hash, _ := blks[0].Actions[1].Hash()
	e1Hash, _ := blks[0].Actions[2].Hash()
	t2Hash, _ := blks[1].Actions[0].Hash()
	t5Hash, _ := blks[1].Actions[1].Hash()
	e2Hash, _ := blks[1].Actions[2].Hash()
	t3Hash, _ := blks[2].Actions[0].Hash()
	t6Hash, _ := blks[2].Actions[1].Hash()
	e3Hash, _ := blks[2].Actions[2].Hash()

	addr28 := hash.BytesToHash160(identityset.Address(28).Bytes())
	addr29 := hash.BytesToHash160(identityset.Address(29).Bytes())
	addr30 := hash.BytesToHash160(identityset.Address(30).Bytes())
	addr31 := hash.BytesToHash160(identityset.Address(31).Bytes())

	type index struct {
		addr   hash.Hash160
		hashes [][]byte
	}

	indexTests := []struct {
		total     uint64
		hashTotal [][]byte
		actions   [4]index
	}{
		{
			9,
			[][]byte{t1Hash[:], t4Hash[:], e1Hash[:], t2Hash[:], t5Hash[:], e2Hash[:], t3Hash[:], t6Hash[:], e3Hash[:]},
			[4]index{
				{addr28, [][]byte{t1Hash[:], t4Hash[:], e1Hash[:], t6Hash[:]}},
				{addr29, [][]byte{t4Hash[:], t2Hash[:], t5Hash[:], e2Hash[:]}},
				{addr30, [][]byte{t5Hash[:], t3Hash[:], t6Hash[:], e3Hash[:]}},
				{addr31, [][]byte{e1Hash[:], e2Hash[:], e3Hash[:]}},
			},
		},
		{
			6,
			[][]byte{t1Hash[:], t4Hash[:], e1Hash[:], t2Hash[:], t5Hash[:], e2Hash[:]},
			[4]index{
				{addr28, [][]byte{t1Hash[:], t4Hash[:], e1Hash[:]}},
				{addr29, [][]byte{t4Hash[:], t2Hash[:], t5Hash[:], e2Hash[:]}},
				{addr30, [][]byte{t5Hash[:]}},
				{addr31, [][]byte{e1Hash[:], e2Hash[:]}},
			},
		},
		{
			3,
			[][]byte{t1Hash[:], t4Hash[:], e1Hash[:]},
			[4]index{
				{addr28, [][]byte{t1Hash[:], t4Hash[:], e1Hash[:]}},
				{addr29, [][]byte{t4Hash[:]}},
				{addr30, nil},
				{addr31, [][]byte{e1Hash[:]}},
			},
		},
		{
			0,
			nil,
			[4]index{
				{addr28, nil},
				{addr29, nil},
				{addr30, nil},
				{addr31, nil},
			},
		},
	}

	testIndexer := func(kvStore db.KVStore, t *testing.T) {
		ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
		indexer, err := NewIndexer(kvStore, hash.ZeroHash256)
		require.NoError(err)
		require.NoError(indexer.Start(ctx))
		defer func() {
			require.NoError(indexer.Stop(ctx))
		}()

		height, err := indexer.Height()
		require.NoError(err)
		require.EqualValues(0, height)

		require.NoError(indexer.PutBlock(ctx, blks[0]))
		// cannot skip block when indexing
		err = indexer.PutBlock(context.Background(), blks[2])
		require.Equal(db.ErrInvalid, errors.Cause(err))
		require.NoError(indexer.PutBlock(ctx, blks[1]))
		height, err = indexer.Height()
		require.NoError(err)
		require.EqualValues(2, height)
		total, err := indexer.GetTotalActions()
		require.NoError(err)
		require.EqualValues(6, total)

		require.NoError(indexer.PutBlock(ctx, blks[2]))
		height, err = indexer.Height()
		require.NoError(err)
		require.EqualValues(3, height)

		// test block index
		for i := 0; i < 3; i++ {
			h, err := indexer.GetBlockHash(blks[i].Height())
			require.NoError(err)
			require.Equal(blks[i].HashBlock(), h)
			height, err := indexer.GetBlockHeight(h)
			require.NoError(err)
			require.Equal(blks[i].Height(), height)
			bd, err := indexer.GetBlockIndex(blks[i].Height())
			require.NoError(err)
			require.Equal(h[:], bd.Hash())
			require.EqualValues(len(blks[i].Actions), bd.NumAction())

			// test amount
			amount := big.NewInt(0)
			tsfs, _ := classifyActions(blks[i].Actions)
			for _, tsf := range tsfs {
				amount.Add(amount, tsf.Amount())
			}
			require.Equal(amount, bd.TsfAmount())

			// Test GetActionIndex
			for j := 0; j < 3; j++ {
				actIndex, err := indexer.GetActionIndex(indexTests[0].hashTotal[i*3+j])
				require.NoError(err)
				require.Equal(blks[i].Height(), actIndex.blkHeight)
			}
		}

		// non-existing address has 0 actions
		actionCount, err := indexer.GetActionCountByAddress(hash.BytesToHash160(identityset.Address(13).Bytes()))
		require.NoError(err)
		require.EqualValues(0, actionCount)

		// Test get actions
		total, err = indexer.GetTotalActions()
		require.NoError(err)
		require.EqualValues(indexTests[0].total, total)
		_, err = indexer.GetActionHashFromIndex(1, total)
		require.Equal(db.ErrInvalid, errors.Cause(err))
		actions, err := indexer.GetActionHashFromIndex(0, total)
		require.NoError(err)
		require.Equal(actions, indexTests[0].hashTotal)
		for i := range indexTests[0].actions {
			actionCount, err := indexer.GetActionCountByAddress(indexTests[0].actions[i].addr)
			require.NoError(err)
			require.EqualValues(len(indexTests[0].actions[i].hashes), actionCount)
			if actionCount > 0 {
				actions, err := indexer.GetActionsByAddress(indexTests[0].actions[i].addr, 0, actionCount)
				require.NoError(err)
				require.Equal(actions, indexTests[0].actions[i].hashes)
			}
		}
	}

	testDelete := func(kvStore db.KVStore, t *testing.T) {
		ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
		indexer, err := NewIndexer(kvStore, hash.ZeroHash256)
		require.NoError(err)
		require.NoError(indexer.Start(ctx))
		defer func() {
			require.NoError(indexer.Stop(ctx))
		}()

		for i := 0; i < 3; i++ {
			require.NoError(indexer.PutBlock(ctx, blks[i]))
		}

		for i := range indexTests[0].actions {
			actionCount, err := indexer.GetActionCountByAddress(indexTests[0].actions[i].addr)
			require.NoError(err)
			require.EqualValues(len(indexTests[0].actions[i].hashes), actionCount)
		}
	}

	t.Run("In-memory KV indexer", func(t *testing.T) {
		testIndexer(db.NewMemKVStore(), t)
	})
	path := "test-indexer"
	testPath, err := testutil.PathOfTempFile(path)
	require.NoError(err)
	defer testutil.CleanupPath(testPath)
	cfg := db.DefaultConfig
	cfg.DbPath = testPath

	t.Run("Bolt DB indexer", func(t *testing.T) {
		testutil.CleanupPath(testPath)
		defer testutil.CleanupPath(testPath)
		testIndexer(db.NewBoltDB(cfg), t)
	})

	t.Run("In-memory KV delete", func(t *testing.T) {
		testDelete(db.NewMemKVStore(), t)
	})
	t.Run("Bolt DB delete", func(t *testing.T) {
		testutil.CleanupPath(testPath)
		defer testutil.CleanupPath(testPath)
		testDelete(db.NewBoltDB(cfg), t)
	})
}

func TestIndexerPutBlocksRevertsOnFailure(t *testing.T) {
	require := require.New(t)
	blks := getTestBlocks(t)
	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())

	indexer, err := NewIndexer(db.NewMemKVStore(), hash.ZeroHash256)
	require.NoError(err)
	require.NoError(indexer.Start(ctx))
	defer func() {
		require.NoError(indexer.Stop(ctx))
	}()

	// blks[0] is indexed into the pending batch, then blks[2] skips a height and fails
	err = indexer.PutBlocks(ctx, []*block.Block{blks[0], blks[2]})
	require.Equal(db.ErrInvalid, errors.Cause(err))

	// nothing of the failed call is visible
	height, err := indexer.Height()
	require.NoError(err)
	require.EqualValues(0, height)
	_, err = indexer.GetBlockIndex(1)
	require.Error(err)
	count, err := indexer.GetTotalActions()
	require.NoError(err)
	require.Zero(count)

	// the same blocks can be indexed again, and the result matches a clean run
	require.NoError(indexer.PutBlocks(ctx, blks))
	height, err = indexer.Height()
	require.NoError(err)
	require.EqualValues(3, height)
	count, err = indexer.GetTotalActions()
	require.NoError(err)
	require.EqualValues(9, count)
	addr28 := hash.BytesToHash160(identityset.Address(28).Bytes())
	actionCount, err := indexer.GetActionCountByAddress(addr28)
	require.NoError(err)
	require.EqualValues(4, actionCount)
}

var errInjected = errors.New("injected fault")

// faultyKVStore fails reads or batch writes on demand
type faultyKVStore struct {
	db.KVStoreWithRange
	failGet   bool
	failWrite bool
}

func (f *faultyKVStore) Get(ns string, key []byte) ([]byte, error) {
	if f.failGet {
		return nil, errInjected
	}
	return f.KVStoreWithRange.Get(ns, key)
}

func (f *faultyKVStore) Put(ns string, key, value []byte) error {
	if f.failWrite {
		return errInjected
	}
	return f.KVStoreWithRange.Put(ns, key, value)
}

func (f *faultyKVStore) WriteBatch(b batch.KVStoreBatch) error {
	if f.failWrite {
		return errInjected
	}
	return f.KVStoreWithRange.WriteBatch(b)
}

type indexerState struct {
	height     uint64
	actions    uint64
	addrCounts []uint64
}

func getIndexerState(t *testing.T, indexer Indexer) indexerState {
	r := require.New(t)
	var (
		s   indexerState
		err error
	)
	s.height, err = indexer.Height()
	r.NoError(err)
	s.actions, err = indexer.GetTotalActions()
	r.NoError(err)
	for i := 27; i <= 31; i++ {
		count, err := indexer.GetActionCountByAddress(hash.BytesToHash160(identityset.Address(i).Bytes()))
		r.NoError(err)
		s.addrCounts = append(s.addrCounts, count)
	}
	return s
}

func TestIndexerPutBlocksFailureLeavesNoChange(t *testing.T) {
	blks := getTestBlocks(t)
	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())

	// the state after indexing the first n blocks without failure
	expected := make([]indexerState, len(blks)+1)
	for n := range expected {
		indexer, err := NewIndexer(db.NewMemKVStore(), hash.ZeroHash256)
		require.NoError(t, err)
		require.NoError(t, indexer.Start(ctx))
		if n > 0 {
			require.NoError(t, indexer.PutBlocks(ctx, blks[:n]))
		}
		expected[n] = getIndexerState(t, indexer)
		require.NoError(t, indexer.Stop(ctx))
	}

	for _, test := range []struct {
		name   string
		inject func(*faultyKVStore)
		gap    bool
	}{
		{"wrong height", func(*faultyKVStore) {}, true},
		{"write batch fails", func(f *faultyKVStore) { f.failWrite = true }, false},
		{"read fails", func(f *faultyKVStore) { f.failGet = true }, false},
		{"read and write fail", func(f *faultyKVStore) { f.failGet, f.failWrite = true, true }, false},
	} {
		for _, committed := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s after %d blocks", test.name, committed), func(t *testing.T) {
				r := require.New(t)
				kv := &faultyKVStore{KVStoreWithRange: db.NewMemKVStore().(db.KVStoreWithRange)}
				indexer, err := NewIndexer(kv, hash.ZeroHash256)
				r.NoError(err)
				r.NoError(indexer.Start(ctx))
				defer func() {
					r.NoError(indexer.Stop(ctx))
				}()
				if committed > 0 {
					r.NoError(indexer.PutBlocks(ctx, blks[:committed]))
				}
				r.Equal(expected[committed], getIndexerState(t, indexer))

				// with a gap, a valid block (if any) is put before the one skipping a height
				pending, single := blks[committed:], blks[committed]
				if test.gap {
					pending, single = []*block.Block{blks[2]}, blks[2]
					if committed == 0 {
						pending = []*block.Block{blks[0], blks[2]}
					}
				}
				test.inject(kv)
				r.Error(indexer.PutBlocks(ctx, pending))
				r.Error(indexer.PutBlock(ctx, single))
				kv.failGet, kv.failWrite = false, false

				// nothing of the failed calls is visible, in memory or in the DB
				r.Equal(expected[committed], getIndexerState(t, indexer))
				_, err = indexer.GetBlockIndex(uint64(committed + 1))
				r.Error(err)
				if committed == 0 {
					_, err = kv.Get(string(identityset.Address(31).Bytes()), db.CountKey)
					r.ErrorIs(err, db.ErrNotExist)
				}
				// and a restart loads the same state
				r.NoError(indexer.Stop(ctx))
				r.NoError(indexer.Start(ctx))
				r.Equal(expected[committed], getIndexerState(t, indexer))

				// the same blocks can be indexed again, and the result matches a clean run
				r.NoError(indexer.PutBlocks(ctx, blks[committed:]))
				r.Equal(expected[len(blks)], getIndexerState(t, indexer))
			})
		}
	}
}

func TestIndexActionNilSender(t *testing.T) {
	r := require.New(t)
	dst := identityset.Address(31)
	tx := action.NewTransfer(big.NewInt(1), dst.String(), nil)
	elp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasLimit(testutil.TestGasLimit).SetGasPrice(big.NewInt(1)).SetAction(tx).Build()
	selp := &action.SealedEnvelope{Envelope: elp}
	r.Nil(selp.SrcPubkey())
	r.Nil(selp.SenderAddress())

	p := newPendingIndex()
	actHash := hash.Hash256{0xaa, 0xbb}
	r.NoError(indexAction(p, actHash, selp, false))
	r.Len(p.addrActions, 1)
	r.Equal([][]byte{actHash[:]}, p.addrActions[hash.BytesToHash160(dst.Bytes())])
}

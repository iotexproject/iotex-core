package blockdao

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/filedao"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockdao"
)

// dupTestIndexer is an in-memory BlockIndexer that can be told to fail its next
// PutBlock either before or after it records the block.
type dupTestIndexer struct {
	mu          sync.Mutex
	height      uint64
	puts        map[uint64]int
	failBefore  int
	failAfter   int
	injectedErr error
}

func newDupTestIndexer() *dupTestIndexer {
	return &dupTestIndexer{puts: map[uint64]int{}, injectedErr: errors.New("indexer write failed")}
}

func (x *dupTestIndexer) Start(context.Context) error { return nil }
func (x *dupTestIndexer) Stop(context.Context) error  { return nil }

func (x *dupTestIndexer) Height() (uint64, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.height, nil
}

func (x *dupTestIndexer) PutBlock(_ context.Context, blk *block.Block) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.failBefore > 0 {
		x.failBefore--
		return x.injectedErr
	}
	if blk.Height() != x.height+1 {
		return errors.Errorf("indexer at %d cannot take block %d", x.height, blk.Height())
	}
	x.height = blk.Height()
	x.puts[blk.Height()]++
	if x.failAfter > 0 {
		x.failAfter--
		return x.injectedErr
	}
	return nil
}

func (x *dupTestIndexer) putCount(height uint64) int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.puts[height]
}

func dupTestBlock(t *testing.T, height uint64, signer int) *block.Block {
	blk, err := block.NewTestingBuilder().
		SetHeight(height).
		SetVersion(1).
		SetPrevBlockHash(hash.ZeroHash256).
		SignAndBuild(identityset.PrivateKey(signer))
	require.NoError(t, err)
	return &blk
}

func dupTestCtx() context.Context {
	return protocol.WithBlockchainCtx(
		genesis.WithGenesisContext(context.Background(), genesis.TestDefault()),
		protocol.BlockchainCtx{},
	)
}

func newDupTestDAO(t *testing.T, store BlockStore, blobs BlobStore, indexers ...BlockIndexer) BlockDAO {
	ctx := dupTestCtx()
	if store == nil {
		fd, err := filedao.NewFileDAOInMemForTest()
		require.NoError(t, err)
		store = fd
	}
	var opts []Option
	if blobs != nil {
		opts = append(opts, WithBlobStore(blobs))
	}
	dao := NewBlockDAOWithIndexersAndCache(store, indexers, 16, opts...)
	require.NoError(t, dao.Start(ctx))
	t.Cleanup(func() { require.NoError(t, dao.Stop(ctx)) })
	return dao
}

// putOutcomes calls PutBlock n times and counts how many calls reported a new
// write (nil) versus an already completed block.
func putOutcomes(t *testing.T, dao BlockDAO, blk *block.Block, n int) (fresh, existing int) {
	for i := 0; i < n; i++ {
		err := dao.PutBlock(context.Background(), blk)
		switch {
		case err == nil:
			fresh++
		case errors.Is(err, filedao.ErrAlreadyExist):
			existing++
		default:
			require.NoError(t, err)
		}
	}
	return
}

func TestPutBlockReportsCompletedDuplicate(t *testing.T) {
	r := require.New(t)
	idx := newDupTestIndexer()
	dao := newDupTestDAO(t, nil, nil, idx)
	blk := dupTestBlock(t, 1, 1)

	r.NoError(dao.PutBlock(context.Background(), blk))
	err := dao.PutBlock(context.Background(), blk)
	r.ErrorIs(err, filedao.ErrAlreadyExist)
	r.Equal(1, idx.putCount(1))
	h, err := dao.Height()
	r.NoError(err)
	r.EqualValues(1, h)
}

// TestPutBlockFailurePointsCompleteOnce injects a failure at each point of the
// first PutBlock and checks that exactly one later call reports the block as a
// new write, every indexer catches up, and the rest report it already exists.
func TestPutBlockFailurePointsCompleteOnce(t *testing.T) {
	for _, tc := range []struct {
		name     string
		indexers int
		inject   func(blobs *retryBlobStore, idx []*dupTestIndexer, err error)
	}{
		{"BlobStoreAfterBlockStore", 2, func(b *retryBlobStore, _ []*dupTestIndexer, err error) { b.err = err }},
		{"BlobStoreNoIndexers", 0, func(b *retryBlobStore, _ []*dupTestIndexer, err error) { b.err = err }},
		{"FirstIndexerAfterTip", 2, func(_ *retryBlobStore, idx []*dupTestIndexer, _ error) { idx[0].failBefore = 1 }},
		{"SecondIndexer", 2, func(_ *retryBlobStore, idx []*dupTestIndexer, _ error) { idx[1].failBefore = 1 }},
		{"LastIndexerPersistedThenFailed", 2, func(_ *retryBlobStore, idx []*dupTestIndexer, _ error) { idx[1].failAfter = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			ctx := context.Background()
			bs := NewBlobStore(db.NewMemKVStore(), 24)
			blobs := &retryBlobStore{BlobStore: bs}
			idx := make([]*dupTestIndexer, tc.indexers)
			indexers := make([]BlockIndexer, tc.indexers)
			for i := range idx {
				idx[i] = newDupTestIndexer()
				indexers[i] = idx[i]
			}
			dao := newDupTestDAO(t, nil, blobs, indexers...)
			blocks, err := block.CreateTestBlockWithBlob(1, 1)
			r.NoError(err)
			blk := blocks[0]

			tc.inject(blobs, idx, errors.New("injected"))
			r.Error(dao.PutBlock(ctx, blk))

			fresh, existing := putOutcomes(t, dao, blk, 3)
			r.Equal(1, fresh, "exactly one call completes the block")
			r.Equal(2, existing)
			for i := range idx {
				h, err := idx[i].Height()
				r.NoError(err)
				r.EqualValues(1, h)
				r.Equal(1, idx[i].putCount(1), "indexer %d", i)
			}
			sidecars, _, err := dao.GetBlobsByHeight(1)
			r.NoError(err)
			r.NotEmpty(sidecars)
		})
	}
}

func TestPutBlockSameHeightDifferentHash(t *testing.T) {
	t.Run("FileDAO", func(t *testing.T) {
		r := require.New(t)
		idx := newDupTestIndexer()
		dao := newDupTestDAO(t, nil, nil, idx)
		canonical := dupTestBlock(t, 1, 1)
		fork := dupTestBlock(t, 1, 2)
		r.NotEqual(canonical.HashBlock(), fork.HashBlock())

		r.NoError(dao.PutBlock(context.Background(), canonical))
		err := dao.PutBlock(context.Background(), fork)
		r.ErrorIs(err, filedao.ErrInvalidTipHeight)
		r.NotErrorIs(err, filedao.ErrAlreadyExist)

		h, err := dao.Height()
		r.NoError(err)
		r.EqualValues(1, h)
		stored, err := dao.GetBlockHash(1)
		r.NoError(err)
		r.Equal(canonical.HashBlock(), stored)
		r.Equal(1, idx.putCount(1))
	})
	t.Run("HeightKeyedStore", func(t *testing.T) {
		// stores such as the grpc/memory DAO report ErrAlreadyExist by height
		r := require.New(t)
		ctrl := gomock.NewController(t)
		store := mock_blockdao.NewMockBlockStore(ctrl)
		indexer := mock_blockdao.NewMockBlockIndexer(ctrl)
		canonical := dupTestBlock(t, 5, 1)
		fork := dupTestBlock(t, 5, 2)
		store.EXPECT().PutBlock(gomock.Any(), fork).Return(errors.Wrap(ErrAlreadyExist, "height 5"))
		store.EXPECT().GetBlockHash(uint64(5)).Return(canonical.HashBlock(), nil)
		dao := &blockDAO{blockStore: store, indexers: []BlockIndexer{indexer}, tipHeight: 5, completedHeight: 5}

		err := dao.PutBlock(context.Background(), fork)
		r.ErrorIs(err, ErrBlockHashMismatch)
		r.NotErrorIs(err, ErrAlreadyExist)
		r.EqualValues(5, dao.tipHeight)
	})
	t.Run("StoredHashUnreadable", func(t *testing.T) {
		r := require.New(t)
		ctrl := gomock.NewController(t)
		store := mock_blockdao.NewMockBlockStore(ctrl)
		blk := dupTestBlock(t, 5, 1)
		expected := errors.New("read failed")
		store.EXPECT().PutBlock(gomock.Any(), blk).Return(filedao.ErrAlreadyExist)
		store.EXPECT().GetBlockHash(uint64(5)).Return(hash.ZeroHash256, expected)
		dao := &blockDAO{blockStore: store, tipHeight: 5, completedHeight: 5}

		err := dao.PutBlock(context.Background(), blk)
		r.ErrorIs(err, expected)
		r.NotErrorIs(err, filedao.ErrAlreadyExist)
	})
}

func TestPutBlockConcurrentDuplicates(t *testing.T) {
	r := require.New(t)
	idx := newDupTestIndexer()
	dao := newDupTestDAO(t, nil, nil, idx)
	blk := dupTestBlock(t, 1, 1)

	const n = 16
	var (
		wg       sync.WaitGroup
		fresh    atomic.Int32
		existing atomic.Int32
		other    atomic.Int32
		start    = make(chan struct{})
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := dao.PutBlock(context.Background(), blk)
			switch {
			case err == nil:
				fresh.Add(1)
			case errors.Is(err, filedao.ErrAlreadyExist):
				existing.Add(1)
			default:
				other.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	r.EqualValues(1, fresh.Load())
	r.EqualValues(n-1, existing.Load())
	r.EqualValues(0, other.Load())
	r.Equal(1, idx.putCount(1))
}

func TestPutBlockAfterRestartTreatsStoredTipAsComplete(t *testing.T) {
	r := require.New(t)
	ctx := dupTestCtx()
	fd, err := filedao.NewFileDAOInMemForTest()
	r.NoError(err)
	idx := newDupTestIndexer()
	blk := dupTestBlock(t, 1, 1)
	first := NewBlockDAOWithIndexersAndCache(fd, []BlockIndexer{idx}, 0)
	r.NoError(first.Start(ctx))
	r.NoError(first.PutBlock(ctx, blk))

	// a new blockDAO over the same store and indexer, as after a restart
	second := NewBlockDAOWithIndexersAndCache(fd, []BlockIndexer{idx}, 0)
	r.NoError(second.Start(ctx))
	r.ErrorIs(second.PutBlock(ctx, blk), filedao.ErrAlreadyExist)
	r.Equal(1, idx.putCount(1))
}

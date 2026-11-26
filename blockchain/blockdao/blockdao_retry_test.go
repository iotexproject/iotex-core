package blockdao

import (
	"context"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/filedao"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_blockdao"
)

type retryBlobStore struct {
	BlobStore
	err error
}

func (s *retryBlobStore) PutBlock(blk *block.Block) error {
	if s.err != nil {
		err := s.err
		s.err = nil
		return err
	}
	return s.BlobStore.PutBlock(blk)
}

func TestPutBlockRetriesStoresAndIndexers(t *testing.T) {
	for _, stage := range []string{"BlobStore", "Indexer"} {
		t.Run(stage, func(t *testing.T) {
			ctx := context.Background()
			ctrl := gomock.NewController(t)
			store := mock_blockdao.NewMockBlockDAO(ctrl)
			first := mock_blockdao.NewMockBlockIndexer(ctrl)
			second := mock_blockdao.NewMockBlockIndexer(ctrl)
			bs := NewBlobStore(db.NewMemKVStore(), 24)
			require.NoError(t, bs.Start(ctx))
			t.Cleanup(func() { require.NoError(t, bs.Stop(ctx)) })
			blobs := &retryBlobStore{BlobStore: bs}
			expected := errors.New("write failed")
			blocks, err := block.CreateTestBlockWithBlob(1, 1)
			require.NoError(t, err)
			blk := blocks[0]
			dao := NewBlockDAOWithIndexersAndCache(store, []BlockIndexer{first, second}, 0, WithBlobStore(blobs))
			store.EXPECT().PutBlock(ctx, blk).Return(nil)
			store.EXPECT().PutBlock(ctx, blk).Return(errors.Wrap(filedao.ErrAlreadyExist, "stored")).Times(2)
			store.EXPECT().GetBlockHash(uint64(1)).Return(blk.HashBlock(), nil).Times(2)
			if stage == "BlobStore" {
				blobs.err = expected
				first.EXPECT().Height().Return(uint64(0), nil)
				first.EXPECT().PutBlock(ctx, blk).Return(nil)
				second.EXPECT().Height().Return(uint64(0), nil)
				second.EXPECT().PutBlock(ctx, blk).Return(nil)
			} else {
				first.EXPECT().Height().Return(uint64(0), nil)
				first.EXPECT().PutBlock(ctx, blk).Return(nil)
				first.EXPECT().Height().Return(uint64(1), nil)
				second.EXPECT().Height().Return(uint64(0), nil).Times(2)
				gomock.InOrder(
					second.EXPECT().PutBlock(ctx, blk).Return(expected),
					second.EXPECT().PutBlock(ctx, blk).Return(nil),
				)
			}
			first.EXPECT().Height().Return(uint64(1), nil)
			second.EXPECT().Height().Return(uint64(1), nil)
			require.ErrorIs(t, dao.PutBlock(ctx, blk), expected)
			// the retry completes the block, so it reports a new write
			require.NoError(t, dao.PutBlock(ctx, blk))
			// the block is now complete: a further call reports it already exists
			require.ErrorIs(t, dao.PutBlock(ctx, blk), filedao.ErrAlreadyExist)
			sidecars, _, err := dao.GetBlobsByHeight(1)
			require.NoError(t, err)
			require.NotEmpty(t, sidecars)
		})
	}
}

func TestPutBlockRetryPreservesTip(t *testing.T) {
	ctrl := gomock.NewController(t)
	store := mock_blockdao.NewMockBlockDAO(ctrl)
	blk := &block.Block{}
	store.EXPECT().PutBlock(gomock.Any(), blk).Return(filedao.ErrAlreadyExist)
	store.EXPECT().GetBlockHash(uint64(0)).Return(blk.HashBlock(), nil)
	dao := &blockDAO{blockStore: store, tipHeight: 10}
	require.ErrorIs(t, dao.PutBlock(context.Background(), blk), filedao.ErrAlreadyExist)
	require.EqualValues(t, 10, dao.tipHeight)
}

func TestPutBlockIndexerHeightError(t *testing.T) {
	ctrl := gomock.NewController(t)
	store := mock_blockdao.NewMockBlockDAO(ctrl)
	indexer := mock_blockdao.NewMockBlockIndexer(ctrl)
	expected := errors.New("height read failed")
	blk := &block.Block{}
	store.EXPECT().PutBlock(gomock.Any(), blk).Return(nil)
	indexer.EXPECT().Height().Return(uint64(0), expected)
	dao := &blockDAO{blockStore: store, indexers: []BlockIndexer{indexer}}
	require.ErrorIs(t, dao.PutBlock(context.Background(), blk), expected)
}

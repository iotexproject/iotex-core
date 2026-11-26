package blockchain_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/blockdao"
	"github.com/iotexproject/iotex-core/v2/blockchain/filedao"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// commitTestIndexer stands in for the state factory and other indexers: it
// advances one height at a time and can fail its next PutBlock.
type commitTestIndexer struct {
	mu       sync.Mutex
	height   uint64
	failNext bool
}

func (x *commitTestIndexer) Start(context.Context) error { return nil }
func (x *commitTestIndexer) Stop(context.Context) error  { return nil }

func (x *commitTestIndexer) Height() (uint64, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.height, nil
}

func (x *commitTestIndexer) PutBlock(_ context.Context, blk *block.Block) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.failNext {
		x.failNext = false
		return errors.New("indexer write failed")
	}
	if blk.Height() != x.height+1 {
		return errors.Errorf("indexer at %d cannot take block %d", x.height, blk.Height())
	}
	x.height = blk.Height()
	return nil
}

// recordingSubscriber records every block it is sent, in order.
type recordingSubscriber struct {
	mu     sync.Mutex
	hashes []hash.Hash256
}

func (s *recordingSubscriber) ReceiveBlock(blk *block.Block) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hashes = append(s.hashes, blk.HashBlock())
	return nil
}

func (s *recordingSubscriber) received() []hash.Hash256 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]hash.Hash256(nil), s.hashes...)
}

func commitTestBlock(t *testing.T, height uint64, prev hash.Hash256, signer int) *block.Block {
	blk, err := block.NewTestingBuilder().
		SetHeight(height).
		SetVersion(1).
		SetPrevBlockHash(prev).
		SetTimeStamp(time.Unix(1700000000+int64(height), 0)).
		SignAndBuild(identityset.PrivateKey(signer))
	require.NoError(t, err)
	return &blk
}

func newCommitTestChain(t *testing.T, idx *commitTestIndexer) (blockchain.Blockchain, *recordingSubscriber) {
	r := require.New(t)
	ctx := context.Background()
	store, err := filedao.NewFileDAOInMemForTest()
	r.NoError(err)
	dao := blockdao.NewBlockDAOWithIndexersAndCache(store, []blockdao.BlockIndexer{idx}, 16)
	bc := blockchain.NewBlockchain(blockchain.DefaultConfig, genesis.TestDefault(), dao, nil)
	r.NoError(bc.Start(ctx))
	t.Cleanup(func() { r.NoError(bc.Stop(ctx)) })
	sub := &recordingSubscriber{}
	r.NoError(bc.AddSubscriber(sub))
	return bc, sub
}

// requireReceived commits a sentinel next block and waits for it: the
// subscriber's queue is FIFO, so once the sentinel arrives everything sent
// before it has arrived too, and the full sequence can be compared exactly.
func requireReceived(t *testing.T, bc blockchain.Blockchain, sub *recordingSubscriber, want ...*block.Block) {
	r := require.New(t)
	tip := want[len(want)-1]
	sentinel := commitTestBlock(t, tip.Height()+1, tip.HashBlock(), 1)
	r.NoError(bc.CommitBlock(sentinel))
	expected := make([]hash.Hash256, 0, len(want)+1)
	for _, blk := range want {
		expected = append(expected, blk.HashBlock())
	}
	expected = append(expected, sentinel.HashBlock())
	r.Eventually(func() bool { return len(sub.received()) >= len(expected) }, 5*time.Second, 5*time.Millisecond)
	r.Equal(expected, sub.received())
}

func TestCommitBlockTwiceEmitsOnce(t *testing.T) {
	r := require.New(t)
	bc, sub := newCommitTestChain(t, &commitTestIndexer{})
	blk := commitTestBlock(t, 1, hash.ZeroHash256, 1)

	r.NoError(bc.CommitBlock(blk))
	// e.g. consensus and block sync both committing the same height
	r.NoError(bc.CommitBlock(blk))
	r.EqualValues(1, bc.TipHeight())
	requireReceived(t, bc, sub, blk)
}

func TestCommitBlockRetryAfterIndexerFailureEmitsOnce(t *testing.T) {
	r := require.New(t)
	idx := &commitTestIndexer{failNext: true}
	bc, sub := newCommitTestChain(t, idx)
	blk := commitTestBlock(t, 1, hash.ZeroHash256, 1)

	r.Error(bc.CommitBlock(blk))
	r.Empty(sub.received())
	r.NoError(bc.CommitBlock(blk))
	r.NoError(bc.CommitBlock(blk))
	h, err := idx.Height()
	r.NoError(err)
	r.EqualValues(1, h)
	requireReceived(t, bc, sub, blk)
}

func TestCommitBlockSameHeightDifferentHashRejected(t *testing.T) {
	r := require.New(t)
	bc, sub := newCommitTestChain(t, &commitTestIndexer{})
	canonical := commitTestBlock(t, 1, hash.ZeroHash256, 1)
	fork := commitTestBlock(t, 1, hash.ZeroHash256, 2)
	r.NotEqual(canonical.HashBlock(), fork.HashBlock())

	r.NoError(bc.CommitBlock(canonical))
	err := bc.CommitBlock(fork)
	r.Error(err)
	r.ErrorIs(err, blockchain.ErrInvalidTipHeight)
	r.EqualValues(1, bc.TipHeight())
	tipHash := bc.TipHash()
	r.Equal(canonical.HashBlock(), tipHash)
	requireReceived(t, bc, sub, canonical)
}

func TestCommitBlockConcurrentDuplicatesEmitOnce(t *testing.T) {
	r := require.New(t)
	bc, sub := newCommitTestChain(t, &commitTestIndexer{})
	blk := commitTestBlock(t, 1, hash.ZeroHash256, 1)

	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = bc.CommitBlock(blk)
		}(i)
	}
	close(start)
	wg.Wait()
	for _, err := range errs {
		r.NoError(err)
	}
	requireReceived(t, bc, sub, blk)
}

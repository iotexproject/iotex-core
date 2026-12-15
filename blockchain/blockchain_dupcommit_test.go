package blockchain_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/blockdao"
	"github.com/iotexproject/iotex-core/v2/blockchain/filedao"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// commitTestIndexer stands in for the state factory and other indexers: it
// takes heights one at a time and can fail its next PutBlock calls, either
// before recording the block or after recording it. It also records whether it
// was handed the block's parent as the tip, as the state factory needs.
type commitTestIndexer struct {
	mu         sync.Mutex
	height     uint64
	failBefore int
	failAfter  int
	wrongTip   []uint64
}

func (x *commitTestIndexer) Start(context.Context) error { return nil }
func (x *commitTestIndexer) Stop(context.Context) error  { return nil }

func (x *commitTestIndexer) Height() (uint64, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.height, nil
}

func (x *commitTestIndexer) PutBlock(ctx context.Context, blk *block.Block) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	if bcCtx, ok := protocol.GetBlockchainCtx(ctx); !ok || bcCtx.Tip.Height+1 != blk.Height() {
		x.wrongTip = append(x.wrongTip, blk.Height())
	}
	if x.failBefore > 0 {
		x.failBefore--
		return errors.New("indexer write failed")
	}
	if blk.Height() != x.height+1 {
		return errors.Errorf("indexer at %d cannot take block %d", x.height, blk.Height())
	}
	x.height = blk.Height()
	if x.failAfter > 0 {
		x.failAfter--
		return errors.New("indexer failed after writing")
	}
	return nil
}

func (x *commitTestIndexer) heightNow() uint64 {
	h, _ := x.Height()
	return h
}

func (x *commitTestIndexer) wrongTips() []uint64 {
	x.mu.Lock()
	defer x.mu.Unlock()
	return append([]uint64(nil), x.wrongTip...)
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

// commitTestChain builds count consecutive blocks starting at height 1.
func commitTestChain(t *testing.T, count int) []*block.Block {
	blks := make([]*block.Block, 0, count)
	prev := hash.ZeroHash256
	for i := 1; i <= count; i++ {
		blk := commitTestBlock(t, uint64(i), prev, 1)
		blks = append(blks, blk)
		prev = blk.HashBlock()
	}
	return blks
}

func newCommitTestStore(t *testing.T) filedao.FileDAO {
	store, err := filedao.NewFileDAOInMemForTest()
	require.NoError(t, err)
	return store
}

// flakyHashDAO fails the next failHash GetBlockHash calls made through it.
type flakyHashDAO struct {
	blockdao.BlockDAO
	mu       sync.Mutex
	failHash int
}

func (d *flakyHashDAO) GetBlockHash(height uint64) (hash.Hash256, error) {
	d.mu.Lock()
	if d.failHash > 0 {
		d.failHash--
		d.mu.Unlock()
		return hash.ZeroHash256, errors.New("hash read failed")
	}
	d.mu.Unlock()
	return d.BlockDAO.GetBlockHash(height)
}

func (d *flakyHashDAO) failNextHashReads(n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.failHash = n
}

func newCommitTestBlockchain(t *testing.T, store filedao.FileDAO, indexers ...*commitTestIndexer) (blockchain.Blockchain, *recordingSubscriber) {
	bc, sub, _ := newCommitTestBlockchainWithDAO(t, store, indexers...)
	return bc, sub
}

func newCommitTestBlockchainWithDAO(t *testing.T, store filedao.FileDAO, indexers ...*commitTestIndexer) (blockchain.Blockchain, *recordingSubscriber, *flakyHashDAO) {
	r := require.New(t)
	ctx := context.Background()
	idx := make([]blockdao.BlockIndexer, len(indexers))
	for i := range indexers {
		idx[i] = indexers[i]
	}
	dao := &flakyHashDAO{BlockDAO: blockdao.NewBlockDAOWithIndexersAndCache(store, idx, 16)}
	bc := blockchain.NewBlockchain(blockchain.DefaultConfig, genesis.TestDefault(), dao, nil)
	r.NoError(bc.Start(ctx))
	t.Cleanup(func() {
		r.NoError(bc.Stop(ctx))
		for _, x := range indexers {
			r.Empty(x.wrongTips(), "indexer was not handed the parent as tip")
		}
	})
	sub := &recordingSubscriber{}
	r.NoError(bc.AddSubscriber(sub))
	return bc, sub, dao
}

func newCommitTestBlockchainWith(t *testing.T, indexers ...*commitTestIndexer) (blockchain.Blockchain, *recordingSubscriber) {
	return newCommitTestBlockchain(t, newCommitTestStore(t), indexers...)
}

// requireReceived waits until the subscriber has received the given blocks and
// checks it received exactly these, in this order. Call it after committing a
// final block that is expected last: the subscriber queue is FIFO, so nothing
// sent before it can still be in flight.
func requireReceived(t *testing.T, sub *recordingSubscriber, want ...*block.Block) {
	r := require.New(t)
	expected := make([]hash.Hash256, 0, len(want))
	for _, blk := range want {
		expected = append(expected, blk.HashBlock())
	}
	r.Eventually(func() bool { return len(sub.received()) >= len(expected) }, 5*time.Second, 5*time.Millisecond)
	r.Equal(expected, sub.received())
}

func TestCommitBlockTwiceEmitsOnce(t *testing.T) {
	r := require.New(t)
	bc, sub := newCommitTestBlockchainWith(t, &commitTestIndexer{})
	blks := commitTestChain(t, 2)

	r.NoError(bc.CommitBlock(blks[0]))
	// e.g. consensus and block sync both committing the same height
	r.NoError(bc.CommitBlock(blks[0]))
	r.EqualValues(1, bc.TipHeight())
	r.NoError(bc.CommitBlock(blks[1]))
	requireReceived(t, sub, blks[0], blks[1])
}

// indexerFailures sets up a part-way failure of the next commit.
var indexerFailures = []struct {
	name  string
	setup func(first, second *commitTestIndexer)
}{
	{"FirstIndexerBeforeWrite", func(first, _ *commitTestIndexer) { first.failBefore = 1 }},
	{"SecondIndexerBeforeWrite", func(_, second *commitTestIndexer) { second.failBefore = 1 }},
	{"LastIndexerAfterWrite", func(_, second *commitTestIndexer) { second.failAfter = 1 }},
}

func TestCommitBlockRetryAfterIndexerFailureEmitsOnce(t *testing.T) {
	for _, tc := range indexerFailures {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			first, second := &commitTestIndexer{}, &commitTestIndexer{}
			bc, sub := newCommitTestBlockchainWith(t, first, second)
			blks := commitTestChain(t, 2)

			tc.setup(first, second)
			r.Error(bc.CommitBlock(blks[0]))
			r.NoError(bc.CommitBlock(blks[0]))
			r.NoError(bc.CommitBlock(blks[0]))
			r.EqualValues(1, first.heightNow())
			r.EqualValues(1, second.heightNow())
			r.NoError(bc.CommitBlock(blks[1]))
			requireReceived(t, sub, blks[0], blks[1])
		})
	}
}

// TestCommitBlockNextHeightFinishesFailedBlock covers the interleaving where a
// block fails part-way after it was stored and the next height is committed
// before the failed one is retried.
func TestCommitBlockNextHeightFinishesFailedBlock(t *testing.T) {
	for _, tc := range indexerFailures {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			first, second := &commitTestIndexer{}, &commitTestIndexer{}
			bc, sub := newCommitTestBlockchainWith(t, first, second)
			blks := commitTestChain(t, 3)

			tc.setup(first, second)
			r.Error(bc.CommitBlock(blks[0]))
			r.EqualValues(1, bc.TipHeight(), "block 1 is stored although its commit failed")
			// block 2 first finishes block 1, so subscribers get 1 before 2
			r.NoError(bc.CommitBlock(blks[1]))
			// a late retry of block 1 is a duplicate
			r.NoError(bc.CommitBlock(blks[0]))
			r.NoError(bc.CommitBlock(blks[2]))
			r.EqualValues(3, first.heightNow())
			r.EqualValues(3, second.heightNow())
			requireReceived(t, sub, blks[0], blks[1], blks[2])
		})
	}
}

// TestCommitBlockSkippedHeightStillFinishesFailedBlock: block 1 fails part-way
// and is never retried; a block two heights up arrives first. Block 1 is
// finished and sent, the gap block is rejected by the store, and the chain
// continues normally.
func TestCommitBlockSkippedHeightStillFinishesFailedBlock(t *testing.T) {
	r := require.New(t)
	idx := &commitTestIndexer{failAfter: 1}
	bc, sub := newCommitTestBlockchainWith(t, idx)
	blks := commitTestChain(t, 3)

	r.Error(bc.CommitBlock(blks[0]))
	r.ErrorIs(bc.CommitBlock(blks[2]), blockchain.ErrInvalidTipHeight)
	r.EqualValues(1, bc.TipHeight())
	r.NoError(bc.CommitBlock(blks[1]))
	r.NoError(bc.CommitBlock(blks[2]))
	requireReceived(t, sub, blks[0], blks[1], blks[2])
}

// TestCommitBlockRejectedHigherBlockDoesNotHideLaterFailure: a block that the
// store rejected (h+2 while the tip is h) must not hide a block that fails
// part-way after it. Sequence: h fails part-way, h+2 is rejected, h+1 fails
// part-way, h+2 again, h+3, then a late retry of h+1.
func TestCommitBlockRejectedHigherBlockDoesNotHideLaterFailure(t *testing.T) {
	for _, tc := range indexerFailures {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			first, second := &commitTestIndexer{}, &commitTestIndexer{}
			bc, sub := newCommitTestBlockchainWith(t, first, second)
			blks := commitTestChain(t, 4)

			tc.setup(first, second)
			r.Error(bc.CommitBlock(blks[0]))
			r.ErrorIs(bc.CommitBlock(blks[2]), blockchain.ErrInvalidTipHeight)
			tc.setup(first, second)
			r.Error(bc.CommitBlock(blks[1]))
			r.EqualValues(2, bc.TipHeight())
			r.NoError(bc.CommitBlock(blks[2]))
			r.NoError(bc.CommitBlock(blks[3]))
			r.NoError(bc.CommitBlock(blks[1]))
			r.EqualValues(4, first.heightNow())
			r.EqualValues(4, second.heightNow())
			requireReceived(t, sub, blks[0], blks[1], blks[2], blks[3])
		})
	}
}

// TestCommitBlockFinishesStoredBlockWithoutCache: when the store cannot be
// checked after a part-way failure, the block is not cached, and the next
// height reads it back from the store, finishes it and sends it first.
func TestCommitBlockFinishesStoredBlockWithoutCache(t *testing.T) {
	for _, tc := range indexerFailures {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			first, second := &commitTestIndexer{}, &commitTestIndexer{}
			bc, sub, dao := newCommitTestBlockchainWithDAO(t, newCommitTestStore(t), first, second)
			blks := commitTestChain(t, 3)

			tc.setup(first, second)
			dao.failNextHashReads(1)
			r.Error(bc.CommitBlock(blks[0]))
			r.NoError(bc.CommitBlock(blks[1]))
			r.NoError(bc.CommitBlock(blks[0]))
			r.NoError(bc.CommitBlock(blks[2]))
			r.EqualValues(3, first.heightNow())
			r.EqualValues(3, second.heightNow())
			requireReceived(t, sub, blks[0], blks[1], blks[2])
		})
	}
}

// TestCommitBlockHashReadFailureHoldsNextHeight: if the stored block below
// cannot be read, the higher block is not committed, and goes through once the
// read works again.
func TestCommitBlockHashReadFailureHoldsNextHeight(t *testing.T) {
	r := require.New(t)
	idx := &commitTestIndexer{failAfter: 1}
	bc, sub, dao := newCommitTestBlockchainWithDAO(t, newCommitTestStore(t), idx)
	blks := commitTestChain(t, 2)

	r.Error(bc.CommitBlock(blks[0]))
	dao.failNextHashReads(1)
	r.Error(bc.CommitBlock(blks[1]))
	r.EqualValues(1, bc.TipHeight())
	r.Empty(sub.received())
	r.NoError(bc.CommitBlock(blks[1]))
	requireReceived(t, sub, blks[0], blks[1])
}

// TestCommitBlockFinishFailureHoldsNextHeight: when the failed block still
// cannot be finished, the next block is not committed (so it is never sent
// ahead of the failed one) and goes through on its next attempt.
func TestCommitBlockFinishFailureHoldsNextHeight(t *testing.T) {
	r := require.New(t)
	idx := &commitTestIndexer{failBefore: 2}
	bc, sub := newCommitTestBlockchainWith(t, idx)
	blks := commitTestChain(t, 2)

	r.Error(bc.CommitBlock(blks[0]))
	r.Error(bc.CommitBlock(blks[1]))
	r.EqualValues(1, bc.TipHeight(), "block 2 is not stored while block 1 is unfinished")
	r.Empty(sub.received())
	r.NoError(bc.CommitBlock(blks[1]))
	requireReceived(t, sub, blks[0], blks[1])
}

func TestCommitBlockSameHeightDifferentHashRejected(t *testing.T) {
	t.Run("AfterComplete", func(t *testing.T) {
		r := require.New(t)
		bc, sub := newCommitTestBlockchainWith(t, &commitTestIndexer{})
		blks := commitTestChain(t, 2)
		fork := commitTestBlock(t, 1, hash.ZeroHash256, 2)
		r.NotEqual(blks[0].HashBlock(), fork.HashBlock())

		r.NoError(bc.CommitBlock(blks[0]))
		r.ErrorIs(bc.CommitBlock(fork), blockchain.ErrInvalidTipHeight)
		r.EqualValues(1, bc.TipHeight())
		r.Equal(blks[0].HashBlock(), bc.TipHash())
		r.NoError(bc.CommitBlock(blks[1]))
		requireReceived(t, sub, blks[0], blks[1])
	})
	t.Run("WhileCanonicalUnfinished", func(t *testing.T) {
		r := require.New(t)
		idx := &commitTestIndexer{failAfter: 1}
		bc, sub := newCommitTestBlockchainWith(t, idx)
		blks := commitTestChain(t, 2)
		fork := commitTestBlock(t, 1, hash.ZeroHash256, 2)

		r.Error(bc.CommitBlock(blks[0]))
		r.Error(bc.CommitBlock(fork))
		r.Equal(blks[0].HashBlock(), bc.TipHash())
		r.NoError(bc.CommitBlock(blks[1]))
		requireReceived(t, sub, blks[0], blks[1])
	})
}

func TestCommitBlockConcurrentDuplicatesEmitOnce(t *testing.T) {
	r := require.New(t)
	bc, sub := newCommitTestBlockchainWith(t, &commitTestIndexer{})
	blks := commitTestChain(t, 2)

	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = bc.CommitBlock(blks[0])
		}(i)
	}
	close(start)
	wg.Wait()
	for _, err := range errs {
		r.NoError(err)
	}
	r.NoError(bc.CommitBlock(blks[1]))
	requireReceived(t, sub, blks[0], blks[1])
}

// TestCommitBlockAfterRestartDoesNotReplay: blocks stored before Start are not
// sent again, including when one of them is committed again.
func TestCommitBlockAfterRestartDoesNotReplay(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()
	store := newCommitTestStore(t)
	r.NoError(store.Start(ctx))
	blks := commitTestChain(t, 2)
	r.NoError(store.PutBlock(ctx, blks[0]))
	idx := &commitTestIndexer{height: 1}

	bc, sub := newCommitTestBlockchain(t, store, idx)
	r.EqualValues(1, bc.TipHeight())
	r.NoError(bc.CommitBlock(blks[0]))
	r.NoError(bc.CommitBlock(blks[1]))
	requireReceived(t, sub, blks[1])
}

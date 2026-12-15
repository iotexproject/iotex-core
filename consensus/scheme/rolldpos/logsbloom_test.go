package rolldpos

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/bloom"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/endorsement"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

// _bloomTopic is the topic the test contract emits from its constructor
var _bloomTopic = hash.Hash256b([]byte("logs-bloom-check-test-topic"))

// logEmittingInitCode is EVM init code that emits one LOG1 with _bloomTopic
// and deploys empty code: PUSH32 topic, PUSH1 0, PUSH1 0, LOG1, STOP
func logEmittingInitCode() []byte {
	code := append([]byte{0x7f}, _bloomTopic[:]...)
	return append(code, 0x60, 0x00, 0x60, 0x00, 0xa1, 0x00)
}

func aleutianAt(h uint64) chain4Mods {
	return chain4Mods{
		genesis: func(g *genesis.Genesis) { g.AleutianBlockHeight = h },
		evm:     true,
	}
}

func bloomCheck(enabled bool) func(genesis.Genesis) []Option {
	return func(g genesis.Genesis) []Option {
		return []Option{WithLogsBloomCheck(enabled, g.Blockchain)}
	}
}

func newBloomNode(t *testing.T, nodeIdx int, aleutian uint64, enabled bool) *rlNode {
	keys, delegates := roundLockKeys()
	return newRLNodeWithMods(t, identityset.PrivateKey(25), delegates, keys, nodeIdx, "", aleutianAt(aleutian), bloomCheck(enabled))
}

// addLogEmittingDeploy puts into the node's actpool a contract deployment whose
// receipt carries one log, so the next minted block has a log
func addLogEmittingDeploy(t *testing.T, n *rlNode) {
	tx, err := action.SignedExecution(action.EmptyAddress, identityset.PrivateKey(20), 1, big.NewInt(0), 200000,
		new(big.Int).Mul(big.NewInt(10), big.NewInt(unit.Qev)), logEmittingInitCode())
	require.NoError(t, err)
	require.NoError(t, n.ap.Add(genesis.WithGenesisContext(context.Background(), n.g), tx))
}

// hasTopicLog reports whether a receipt of blk has a log with _bloomTopic
func hasTopicLog(blk *block.Block) bool {
	for _, r := range blk.Receipts {
		for _, l := range r.Logs() {
			for _, tp := range l.Topics {
				if tp == _bloomTopic {
					return true
				}
			}
		}
	}
	return false
}

func filledBloom(t *testing.T, fill byte) bloom.BloomFilter {
	bf, err := bloom.NewBloomFilterLegacy(2048, 3)
	require.NoError(t, err)
	buf := make([]byte, 256)
	for i := range buf {
		buf[i] = fill
	}
	require.NoError(t, bf.FromBytes(buf))
	return bf
}

// withLogsBloom rebuilds blk with every header field kept but the logs bloom,
// and signs it with the producer key
func withLogsBloom(t *testing.T, blk *block.Block, key crypto.PrivateKey, bf bloom.BloomFilter) *block.Block {
	b := block.NewBuilder(blk.RunnableActions()).
		SetVersion(blk.Version()).
		SetHeight(blk.Height()).
		SetTimestamp(blk.Timestamp()).
		SetPrevBlockHash(blk.PrevHash()).
		SetDeltaStateDigest(blk.DeltaStateDigest()).
		SetReceipts(blk.Receipts).
		SetReceiptRoot(blk.ReceiptRoot()).
		SetLogsBloom(bf).
		SetGasUsed(blk.GasUsed()).
		SetBlobGasUsed(blk.BlobGasUsed()).
		SetExcessBlobGas(blk.ExcessBlobGas())
	if blk.BaseFee() != nil {
		b.SetBaseFee(blk.BaseFee())
	}
	mismatched, err := b.SignAndBuild(key)
	require.NoError(t, err)
	require.NotEqual(t, blk.HashBlock(), mismatched.HashBlock())
	return &mismatched
}

// proposalOf wraps blk as a proposal endorsed by key at ts, in wire form
func proposalOf(t *testing.T, blk *block.Block, key crypto.PrivateKey, ts time.Time) *iotextypes.ConsensusMessage {
	bp := newBlockProposal(blk, nil)
	ens, err := endorsement.Endorse(bp, ts, key)
	require.NoError(t, err)
	cmsg, err := NewEndorsedConsensusMessage(blk.Height(), bp, ens[0]).Proto()
	require.NoError(t, err)
	return cmsg
}

// mintBlock mints a height-51 block by keys[proposer] at ts, with a log in it
// when withLog is set
func mintBlock(t *testing.T, n *rlNode, proposer int, ts time.Time, withLog bool) *block.Block {
	keys, _ := roundLockKeys()
	if withLog {
		addLogEmittingDeploy(t, n)
	}
	blk, err := n.cm.MintNewBlock(ts, keys[proposer], n.chain.TipHash())
	require.NoError(t, err)
	require.Equal(t, uint64(51), blk.Height())
	if withLog {
		require.True(t, hasTopicLog(blk), "the minted block must carry the deploy log")
	}
	return blk
}

func endorsedHash(t *testing.T, res interface{}) []byte {
	vote := voteOf(t, res)
	require.Equal(t, PROPOSAL, vote.Topic())
	return vote.BlockHash()
}

// With the check on, honest proposals are endorsed (with and without logs,
// before and after Aleutian), and a proposal with a mismatched bloom is not.
func TestLogsBloomCheckProposal(t *testing.T) {
	const (
		node     = 1
		proposer = 3 // round-0 proposer
	)
	keys, _ := roundLockKeys()
	round0 := time.Unix(rlRound0TS, 0)

	type tc struct {
		name     string
		aleutian uint64
		withLog  bool
		mismatch func(t *testing.T) bloom.BloomFilter // nil: the honest block
		wantErr  bool
	}
	none := func(*testing.T) bloom.BloomFilter { return nil }
	zeros := func(t *testing.T) bloom.BloomFilter { return filledBloom(t, 0x00) }
	ones := func(t *testing.T) bloom.BloomFilter { return filledBloom(t, 0xff) }
	cases := []tc{
		{"post-Aleutian honest with log", 1, true, nil, false},
		{"post-Aleutian honest without log", 1, false, nil, false},
		{"pre-Aleutian honest with log", 52, true, nil, false},
		{"pre-Aleutian honest without log", 52, false, nil, false},
		{"post-Aleutian empty bloom over a log", 1, true, zeros, true},
		{"post-Aleutian full bloom", 1, true, ones, true},
		{"post-Aleutian full bloom without log", 1, false, ones, true},
		{"post-Aleutian bloom left out", 1, true, none, true},
		{"post-Aleutian bloom left out without log", 1, false, none, true},
		{"pre-Aleutian bloom set", 52, true, zeros, true},
		{"pre-Aleutian full bloom without log", 52, false, ones, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := require.New(t)
			n := newBloomNode(t, node, c.aleutian, true)
			blk := mintBlock(t, n, proposer, round0, c.withLog)
			r.Equal(c.withLog, hasTopicLog(blk))
			// the honest header is what production writes
			r.Equal(c.aleutian <= 51, blk.LogsBloomfilter() != nil)
			if c.withLog && c.aleutian <= 51 {
				r.True(blk.LogsBloomfilter().Exist(_bloomTopic[:]))
			}
			if c.mismatch != nil {
				blk = withLogsBloom(t, blk, keys[proposer], c.mismatch(t))
			}
			blkHash := blk.HashBlock()
			n.setClock(round0)
			n.prepare(51, 0)
			before := refusedCount(t)
			res, err := n.ctx.NewProposalEndorsement(n.deliverProposal(proposalOf(t, blk, keys[proposer], round0)))
			if !c.wantErr {
				r.NoError(err)
				r.Equal(blkHash[:], endorsedHash(t, res))
				r.Equal(before, refusedCount(t))
				return
			}
			r.ErrorIs(err, errLogsBloomMismatch)
			r.Nil(res)
			r.Equal(before+1, refusedCount(t))
			// the block passed validation and is registered, so the node can
			// still follow a quorum on it; nothing was locked
			r.NotNil(n.ctx.round.Block(blkHash[:]))
			r.False(n.ctx.round.IsLocked())
			// the proposal phase times out: the node endorses the empty block
			res, err = n.ctx.NewProposalEndorsement(nil)
			r.NoError(err)
			r.Empty(endorsedHash(t, res))
		})
	}
}

// With the check off, a mismatched bloom is endorsed exactly as before.
func TestLogsBloomCheckDisabled(t *testing.T) {
	r := require.New(t)
	keys, _ := roundLockKeys()
	round0 := time.Unix(rlRound0TS, 0)
	for _, n := range []*rlNode{
		newBloomNode(t, 1, 1, false),
		// the harness default: no WithLogsBloomCheck at all
		newRLNodeWithMods(t, identityset.PrivateKey(25), func() []string { _, d := roundLockKeys(); return d }(), keys, 1, "", aleutianAt(1), nil),
	} {
		r.False(n.ctx.checkLogsBloom)
		blk := withLogsBloom(t, mintBlock(t, n, 3, round0, true), keys[3], filledBloom(t, 0x00))
		blkHash := blk.HashBlock()
		n.setClock(round0)
		n.prepare(51, 0)
		before := refusedCount(t)
		res, err := n.ctx.NewProposalEndorsement(n.deliverProposal(proposalOf(t, blk, keys[3], round0)))
		r.NoError(err)
		r.Equal(blkHash[:], endorsedHash(t, res))
		r.Equal(before, refusedCount(t))
	}
	r.False(DefaultConfig.RefuseLogsBloomMismatch, "the check is off by default")
}

func refusedCount(t *testing.T) float64 {
	var m dto.Metric
	require.NoError(t, _logsBloomRefusedMtc.Write(&m))
	return m.GetCounter().GetValue()
}

func gatherCounter(t *testing.T, name string) float64 {
	mfs, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() == name {
			return mf.GetMetric()[0].GetCounter().GetValue()
		}
	}
	t.Fatalf("metric %s not registered", name)
	return 0
}

// A node that refused a mismatched proposal still follows the others' quorum: it
// locks on the polka, signs LOCK and COMMIT, and commits the block; the commit
// monitor counts the mismatch and the commit succeeds.
func TestLogsBloomRefusedProposalCommittedByQuorum(t *testing.T) {
	r := require.New(t)
	keys, _ := roundLockKeys()
	const node, proposer = 1, 3
	round0 := time.Unix(rlRound0TS, 0)
	n := newBloomNode(t, node, 1, true)
	blk := withLogsBloom(t, mintBlock(t, n, proposer, round0, true), keys[proposer], filledBloom(t, 0x00))
	blkHash := blk.HashBlock()

	n.setClock(round0)
	n.prepare(51, 0)
	_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(proposalOf(t, blk, keys[proposer], round0)))
	r.ErrorIs(err, errLogsBloomMismatch)

	// PROPOSAL stage: the three others endorse it, which is a polka
	var lockRes interface{}
	for _, idx := range []int{0, 2, 3} {
		lockRes, err = n.ctx.NewLockEndorsement(rlEndorse(t, keys, idx, blkHash[:], PROPOSAL, round0))
		r.NoError(err)
	}
	// LOCK stage: the node locks on it and signs LOCK
	r.True(n.ctx.round.IsLocked())
	r.Equal(blkHash[:], n.ctx.round.HashOfBlockInLock())
	r.NotNil(lockRes)
	r.Equal(LOCK, voteOf(t, lockRes).Topic())
	r.Equal(blkHash[:], voteOf(t, lockRes).BlockHash())
	// COMMIT stage: it signs COMMIT on 2/3 LOCK
	var commitRes interface{}
	for _, idx := range []int{0, 2, 3} {
		commitRes, err = n.ctx.NewPreCommitEndorsement(rlEndorse(t, keys, idx, blkHash[:], LOCK, round0))
		r.NoError(err)
	}
	r.NotNil(commitRes)
	r.Equal(COMMIT, voteOf(t, commitRes).Topic())

	mismatches := gatherCounter(t, "iotex_block_logs_bloom_mismatch_total")
	var committed bool
	for _, idx := range []int{0, 2, 3} {
		committed, err = n.ctx.Commit(rlEndorse(t, keys, idx, blkHash[:], COMMIT, round0))
		r.NoError(err)
		if committed {
			break
		}
	}
	r.True(committed)
	r.Equal(uint64(51), n.chain.TipHeight())
	r.Equal(blkHash, n.chain.TipHash())
	r.Equal(mismatches+1, gatherCounter(t, "iotex_block_logs_bloom_mismatch_total"))
}

// A node locked on a mismatched block (a polka formed without it) never refuses it
// afterwards: a re-proposal of the locked block is endorsed, and so is the lock
// when no proposal arrives.
func TestLogsBloomCheckNeverRefusesTheLockedBlock(t *testing.T) {
	r := require.New(t)
	keys, _ := roundLockKeys()
	const node, proposer0, proposer1 = 1, 3, 0
	round0, round1 := time.Unix(rlRound0TS, 0), time.Unix(rlRound1TS, 0)
	n := newBloomNode(t, node, 1, true)
	blk := withLogsBloom(t, mintBlock(t, n, proposer0, round0, true), keys[proposer0], filledBloom(t, 0xff))
	blkHash := blk.HashBlock()
	prop := proposalOf(t, blk, keys[proposer0], round0)

	n.setClock(round0)
	n.prepare(51, 0)
	_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(prop))
	r.ErrorIs(err, errLogsBloomMismatch)
	for _, idx := range []int{0, 2, 3} {
		n.feedVote(keys, idx, blkHash[:], PROPOSAL, round0)
	}
	r.True(n.ctx.round.IsLocked())
	r.Equal(blkHash[:], n.ctx.round.HashOfBlockInLock())

	// round 1: no commit happened; the round-1 proposer re-proposes the block
	// with its round-0 polka
	n.setClock(round1)
	n.prepare(51, 1)
	r.True(n.ctx.round.IsLocked())
	pol := proposalPOL(t, keys, []int{0, 2, 3}, blkHash[:], round0)
	before := refusedCount(t)
	res, err := n.ctx.NewProposalEndorsement(n.deliverProposal(reProposal(t, prop, keys[proposer1], round1, pol)))
	r.NoError(err, "the locked block must not be refused")
	r.Equal(blkHash[:], endorsedHash(t, res))
	r.Equal(before, refusedCount(t))

	// and with no proposal at all the lock is endorsed
	res, err = n.ctx.NewProposalEndorsement(nil)
	r.NoError(err)
	r.Equal(blkHash[:], endorsedHash(t, res))
}

// A proposal carrying a proof of lock that moves this node's lock to it is not
// refused either: the node locks on it and endorses it.
func TestLogsBloomCheckFollowsProofOfLock(t *testing.T) {
	r := require.New(t)
	keys, _ := roundLockKeys()
	const node = 1
	round0, round1, round2 := time.Unix(rlRound0TS, 0), time.Unix(rlRound1TS, 0), time.Unix(roundLockRound2TS, 0)
	n := newBloomNode(t, node, 1, true)
	honestA := mintBlock(t, n, 3, round0, false)
	hashA := honestA.HashBlock()
	mismatchB := withLogsBloom(t, mintBlock(t, n, 0, round1, false), keys[0], filledBloom(t, 0xff))
	hashB := mismatchB.HashBlock()
	propB := proposalOf(t, mismatchB, keys[0], round1)

	// round 0: lock on A
	n.setClock(round0)
	n.prepare(51, 0)
	_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(proposalOf(t, honestA, keys[3], round0)))
	r.NoError(err)
	for _, idx := range []int{0, 2, 3} {
		n.feedVote(keys, idx, hashA[:], PROPOSAL, round0)
	}
	r.Equal(hashA[:], n.ctx.round.HashOfBlockInLock())

	// round 1: mismatched B conflicts with the lock and is refused by the lock
	n.setClock(round1)
	n.prepare(51, 1)
	_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(propB))
	r.Error(err)

	// round 2: B is re-proposed with a round-1 polka of B: the lock moves to B
	// and B is endorsed, bloom or not
	n.setClock(round2)
	n.prepare(51, 2)
	pol := proposalPOL(t, keys, []int{0, 2, 3}, hashB[:], round1)
	res, err := n.ctx.NewProposalEndorsement(n.deliverProposal(reProposal(t, propB, keys[1], round2, pol)))
	r.NoError(err)
	r.Equal(hashB[:], endorsedHash(t, res))
	r.Equal(hashB[:], n.ctx.round.HashOfBlockInLock())
}

// Validation, commit and block sync take a block with a mismatched bloom as
// before: a node that never saw the proposal (block sync: ValidateBlock, then
// CommitBlock) validates and commits it, and only the monitor counts it; an
// honest block is not counted.
func TestLogsBloomMismatchedBlockValidatesAndCommits(t *testing.T) {
	keys, _ := roundLockKeys()
	round0 := time.Unix(rlRound0TS, 0)
	for _, c := range []struct {
		name     string
		aleutian uint64
		withLog  bool
		mismatch bool
		fill     byte
	}{
		{"post-Aleutian honest with log", 1, true, false, 0},
		{"pre-Aleutian honest with log", 52, true, false, 0},
		{"post-Aleutian empty bloom over a log", 1, true, true, 0x00},
		{"post-Aleutian full bloom", 1, false, true, 0xff},
		{"pre-Aleutian bloom set", 52, true, true, 0x00},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := require.New(t)
			// the producer builds the block, with a mismatched bloom, on its own node
			src := newBloomNode(t, 3, c.aleutian, true)
			mismatched := mintBlock(t, src, 3, round0, c.withLog)
			if c.mismatch {
				mismatched = withLogsBloom(t, mismatched, keys[3], filledBloom(t, c.fill))
			}
			r.NoError(mismatched.Finalize(nil, round0))
			pb := mismatched.ConvertToBlockPb()

			// a syncing node with the check on: the block from the wire
			// validates and commits
			dst := newBloomNode(t, 1, c.aleutian, true)
			blk, err := dst.deser.FromBlockProto(pb)
			r.NoError(err)
			r.NoError(dst.chain.ValidateBlock(blk))
			mismatches := gatherCounter(t, "iotex_block_logs_bloom_mismatch_total")
			r.NoError(dst.chain.CommitBlock(blk))
			r.Equal(mismatched.HashBlock(), dst.chain.TipHash())
			want := mismatches
			if c.mismatch {
				want++
			}
			r.Equal(want, gatherCounter(t, "iotex_block_logs_bloom_mismatch_total"))
		})
	}
}

// countingChain counts the proposals this node executes
type countingChain struct {
	ChainManager
	validated int
}

func (c *countingChain) ValidateBlock(blk *block.Block) error {
	c.validated++
	return c.ChainManager.ValidateBlock(blk)
}

// countingKV counts the writes of the endorsement manager to the consensus DB
type countingKV struct {
	db.KVStore
	puts, bytes int
}

func (c *countingKV) Put(ns string, k, v []byte) error {
	c.puts++
	c.bytes += len(v)
	return c.KVStore.Put(ns, k, v)
}

// newBudgetNode builds a node with the check on, a consensus DB, and counters
// on execution and on consensus DB writes
func newBudgetNode(t *testing.T, nodeIdx int, enabled bool) (*rlNode, *countingChain, *countingKV) {
	keys, delegates := roundLockKeys()
	dbPath, err := testutil.PathOfTempFile("consensus.db")
	require.NoError(t, err)
	t.Cleanup(func() { testutil.CleanupPath(dbPath) })
	n := newRLNodeWithMods(t, identityset.PrivateKey(25), delegates, keys, nodeIdx, dbPath, aleutianAt(1), bloomCheck(enabled))
	cc := &countingChain{ChainManager: n.ctx.chain}
	n.ctx.chain = cc
	kv := &countingKV{KVStore: n.ctx.round.eManager.eManagerDB}
	n.ctx.round.eManager.eManagerDB = kv
	return n, cc, kv
}

// A round proposer that had a proposal refused for its bloom gets nothing more
// executed or stored in the round: other blooms, other blocks and repeats are
// dropped before validation, and the consensus DB is written once.
func TestLogsBloomRoundBudget(t *testing.T) {
	r := require.New(t)
	keys, _ := roundLockKeys()
	const node, proposer = 1, 3
	round0, round1 := time.Unix(rlRound0TS, 0), time.Unix(rlRound1TS, 0)
	n, cc, kv := newBudgetNode(t, node, true)
	honest := mintBlock(t, n, proposer, round0, true)
	honest1 := mintBlock(t, n, 0, round1, false)

	n.setClock(round0)
	n.prepare(51, 0)
	blocks0, puts0, refused0 := n.ctx.round.eManager.SizeWithBlock(), kv.puts, refusedCount(t)
	first := withLogsBloom(t, honest, keys[proposer], filledBloom(t, 0x00))
	firstHash := first.HashBlock()
	_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(proposalOf(t, first, keys[proposer], round0)))
	r.ErrorIs(err, errLogsBloomMismatch)
	r.Equal(1, cc.validated)
	r.Equal(blocks0+1, n.ctx.round.eManager.SizeWithBlock())
	r.Equal(puts0+1, kv.puts, "registering the refused block writes the consensus DB once")

	// the same proposer re-signs the block with other blooms, and sends the
	// honest block and a repeat of the refused one: all dropped unexecuted
	for _, fill := range []byte{0xff, 0x01, 0x80, 0x7f} {
		mismatched := withLogsBloom(t, honest, keys[proposer], filledBloom(t, fill))
		_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(proposalOf(t, mismatched, keys[proposer], round0)))
		r.ErrorIs(err, errLogsBloomRoundSpent)
		r.Nil(n.ctx.round.Block(func() []byte { h := mismatched.HashBlock(); return h[:] }()))
	}
	_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(proposalOf(t, honest, keys[proposer], round0)))
	r.ErrorIs(err, errLogsBloomRoundSpent)
	for i := 0; i < 3; i++ {
		_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(proposalOf(t, first, keys[proposer], round0)))
		r.ErrorIs(err, errLogsBloomMismatch)
	}
	r.Equal(1, cc.validated, "nothing else of the round is executed")
	r.Equal(blocks0+1, n.ctx.round.eManager.SizeWithBlock(), "nothing else of the round is stored")
	r.Equal(puts0+1, kv.puts, "nothing else of the round is written")
	r.Equal(refused0+1, refusedCount(t))
	r.Equal(firstHash[:], n.ctx.round.bloomRefused)

	// the proposal phase times out: the node endorses the empty block, and
	// the next round takes in a proposal again
	res, err := n.ctx.NewProposalEndorsement(nil)
	r.NoError(err)
	r.Empty(endorsedHash(t, res))
	n.setClock(round1)
	n.prepare(51, 1)
	r.Nil(n.ctx.round.bloomRefused)
	h1 := honest1.HashBlock()
	res, err = n.ctx.NewProposalEndorsement(n.deliverProposal(proposalOf(t, honest1, keys[0], round1)))
	r.NoError(err)
	r.Equal(h1[:], endorsedHash(t, res))
	r.Equal(2, cc.validated)
}

// Blocks refused for their bloom stay registered within a bound per height;
// past it they are refused unregistered. A block the others locked on is still
// taken in on its proof of lock, registered past the bound, and committed.
func TestLogsBloomHeightBoundAndProofOfLock(t *testing.T) {
	r := require.New(t)
	keys, _ := roundLockKeys()
	// node 2: the proposers of rounds 0, 1, 2 are delegates 3, 0, 1
	const node = 2
	round0, round1, round2 := time.Unix(rlRound0TS, 0), time.Unix(rlRound1TS, 0), time.Unix(roundLockRound2TS, 0)
	n, cc, kv := newBudgetNode(t, node, true)
	base0 := mintBlock(t, n, 3, round0, true)
	f0 := withLogsBloom(t, base0, keys[3], filledBloom(t, 0x00))
	// x: what the round-0 proposer sent the others, who endorse it
	x := withLogsBloom(t, base0, keys[3], filledBloom(t, 0xff))
	xHash := x.HashBlock()
	f1 := withLogsBloom(t, mintBlock(t, n, 0, round1, false), keys[0], filledBloom(t, 0xff))
	f2 := withLogsBloom(t, mintBlock(t, n, 1, round2, false), keys[1], filledBloom(t, 0xff))
	blocks0 := n.ctx.round.eManager.SizeWithBlock()

	// round 0: f0 refused and kept; x dropped unexecuted
	n.setClock(round0)
	n.prepare(51, 0)
	_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(proposalOf(t, f0, keys[3], round0)))
	r.ErrorIs(err, errLogsBloomMismatch)
	_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(proposalOf(t, x, keys[3], round0)))
	r.ErrorIs(err, errLogsBloomRoundSpent)
	r.Nil(n.ctx.round.Block(xHash[:]))
	// round 1: f1 refused and kept
	n.setClock(round1)
	n.prepare(51, 1)
	_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(proposalOf(t, f1, keys[0], round1)))
	r.ErrorIs(err, errLogsBloomMismatch)
	r.Equal(blocks0+2, n.ctx.round.eManager.SizeWithBlock())
	// round 2: f2 refused, past the height's bound: not kept
	n.setClock(round2)
	n.prepare(51, 2)
	puts := kv.puts
	_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(proposalOf(t, f2, keys[1], round2)))
	r.ErrorIs(err, errLogsBloomMismatch)
	f2Hash := f2.HashBlock()
	r.Nil(n.ctx.round.Block(f2Hash[:]))
	r.Equal(blocks0+2, n.ctx.round.eManager.SizeWithBlock())
	r.Equal(puts, kv.puts)
	r.Equal(3, cc.validated)
	// a repeat of f2 is dropped unexecuted
	_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(proposalOf(t, f2, keys[1], round2)))
	r.Error(err)
	r.Equal(3, cc.validated)
	// a proof of lock that does not back the block buys no execution: on a
	// re-proposal CheckBlockProposer already rejects it on receipt, and on the
	// proposer's own new block (where it does not look) the budget check does
	bad := proposalPOL(t, keys, []int{0, 1, 3}, f2Hash[:], round0)
	ecm := &EndorsedConsensusMessage{}
	r.NoError(ecm.LoadProto(reProposal(t, proposalOf(t, x, keys[3], round0), keys[1], round2, bad), n.deser))
	r.Error(n.ctx.CheckBlockProposer(ecm.Height(), ecm.Document().(*blockProposal), ecm.Endorsement()))
	f2b := withLogsBloom(t, f2, keys[1], filledBloom(t, 0x01))
	_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(reProposal(t, proposalOf(t, f2b, keys[1], round2), keys[1], round2, bad)))
	r.ErrorIs(err, errLogsBloomRoundSpent)
	r.Equal(3, cc.validated)

	// the others had a round-0 polka on x; the round-2 proposer re-proposes x
	// with it: taken in although the round's budget is spent, registered
	// although the height's bound is reached, refused (not locked on it)
	pol := proposalPOL(t, keys, []int{0, 1, 3}, xHash[:], round0)
	_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(reProposal(t, proposalOf(t, x, keys[3], round0), keys[1], round2, pol)))
	r.ErrorIs(err, errLogsBloomMismatch)
	r.Equal(4, cc.validated)
	r.NotNil(n.ctx.round.Block(xHash[:]))
	r.Equal(blocks0+3, n.ctx.round.eManager.SizeWithBlock())

	// the others commit x in round 2: this node follows and commits it
	var committed bool
	for _, idx := range []int{0, 1, 3} {
		committed, err = n.ctx.Commit(rlEndorse(t, keys, idx, xHash[:], COMMIT, round2))
		r.NoError(err)
		if committed {
			break
		}
	}
	r.True(committed)
	r.Equal(xHash, n.chain.TipHash())
}

// With the check off, several proposals of a round behave as on the base: the
// first is endorsed and signed, a different one is refused by the signing
// record, and no bloom state is kept.
func TestLogsBloomBudgetOffUnchanged(t *testing.T) {
	r := require.New(t)
	keys, _ := roundLockKeys()
	round0 := time.Unix(rlRound0TS, 0)
	n, cc, _ := newBudgetNode(t, 1, false)
	honest := mintBlock(t, n, 3, round0, true)
	f0 := withLogsBloom(t, honest, keys[3], filledBloom(t, 0x00))
	f1 := withLogsBloom(t, honest, keys[3], filledBloom(t, 0xff))
	n.setClock(round0)
	n.prepare(51, 0)
	h0 := f0.HashBlock()
	res, err := n.ctx.NewProposalEndorsement(n.deliverProposal(proposalOf(t, f0, keys[3], round0)))
	r.NoError(err)
	r.Equal(h0[:], endorsedHash(t, res))
	_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(proposalOf(t, f1, keys[3], round0)))
	r.Error(err)
	r.NotErrorIs(err, errLogsBloomMismatch)
	r.NotErrorIs(err, errLogsBloomRoundSpent)
	r.Contains(err.Error(), "already signed")
	r.Equal(1, cc.validated)
	r.Nil(n.ctx.round.bloomRefused)
	r.Zero(n.ctx.round.bloomRefusedKept)
	r.Nil(n.ctx.round.bloomRefusedBlocks)
}

// Blocks of the height already refused for their bloom are not validated
// again, whatever proof they come back with: replaying two of them with their
// real old proofs of lock, alternately, executes nothing.
func TestLogsBloomKnownBlockReplay(t *testing.T) {
	r := require.New(t)
	keys, _ := roundLockKeys()
	// rounds 0, 4 and 8 of height 51 are all proposed by delegate 3
	r0 := time.Unix(rlRound0TS, 0)
	r4, r8 := r0.Add(80*time.Second), r0.Add(160*time.Second)
	n, cc, kv := newBudgetNode(t, 2, true)
	x := withLogsBloom(t, mintBlock(t, n, 3, r0, false), keys[3], filledBloom(t, 0xff))
	y := withLogsBloom(t, mintBlock(t, n, 3, r4, false), keys[3], filledBloom(t, 0xff))
	z := withLogsBloom(t, mintBlock(t, n, 3, r8, false), keys[3], filledBloom(t, 0xff))
	hx, hy := x.HashBlock(), y.HashBlock()

	n.setClock(r8)
	n.prepare(51, 8)
	blocks0, puts0, refused0 := n.ctx.round.eManager.SizeWithBlock(), kv.puts, refusedCount(t)
	_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(proposalOf(t, z, keys[3], r8)))
	r.ErrorIs(err, errLogsBloomMismatch)
	// x and y had real polkas in rounds 0 and 4 among the others
	px := reProposal(t, proposalOf(t, x, keys[3], r0), keys[3], r8, proposalPOL(t, keys, []int{0, 1, 3}, hx[:], r0))
	py := reProposal(t, proposalOf(t, y, keys[3], r4), keys[3], r8, proposalPOL(t, keys, []int{0, 1, 3}, hy[:], r4))
	for i := 0; i < 5; i++ {
		_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(px))
		r.ErrorIs(err, errLogsBloomMismatch)
		_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(py))
		r.ErrorIs(err, errLogsBloomMismatch)
	}
	// z, x and y each validated once, then registered and known
	r.Equal(3, cc.validated)
	r.Equal(blocks0+3, n.ctx.round.eManager.SizeWithBlock())
	r.Equal(puts0+3, kv.puts)
	r.Equal(refused0+3, refusedCount(t))
	r.False(n.ctx.round.IsLocked())
	r.Len(n.ctx.round.bloomRefusedBlocks, 3)
	r.NotNil(n.ctx.round.Block(hx[:]))
	r.NotNil(n.ctx.round.Block(hy[:]))
}

// A known refused block that comes back with a new proof of lock moves the
// lock to it without being validated again, is endorsed, and is committed with
// the block registered when it was validated.
func TestLogsBloomKnownBlockProofMovesLock(t *testing.T) {
	r := require.New(t)
	keys, _ := roundLockKeys()
	// node 2: the proposers of rounds 0, 1, 2, 3 are delegates 3, 0, 1, 2
	const node = 2
	round0, round1, round2 := time.Unix(rlRound0TS, 0), time.Unix(rlRound1TS, 0), time.Unix(roundLockRound2TS, 0)
	round3 := round2.Add(20 * time.Second)
	n, cc, _ := newBudgetNode(t, node, true)
	x := withLogsBloom(t, mintBlock(t, n, 3, round0, false), keys[3], filledBloom(t, 0xff))
	hashX := x.HashBlock()
	propX := proposalOf(t, x, keys[3], round0)
	honestA := mintBlock(t, n, 0, round1, false)
	hashA := honestA.HashBlock()

	// round 0: x refused for its bloom, unlocked: validated, kept, known
	n.setClock(round0)
	n.prepare(51, 0)
	_, err := n.ctx.NewProposalEndorsement(n.deliverProposal(propX))
	r.ErrorIs(err, errLogsBloomMismatch)
	r.True(n.ctx.round.isLogsBloomRefused(hashX[:]))
	r.Equal(1, cc.validated)

	// round 1: honest A endorsed, and a polka on it locks the node on A
	n.setClock(round1)
	n.prepare(51, 1)
	_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(proposalOf(t, honestA, keys[0], round1)))
	r.NoError(err)
	for _, idx := range []int{0, 1, 3} {
		n.feedVote(keys, idx, hashA[:], PROPOSAL, round1)
	}
	r.Equal(hashA[:], n.ctx.round.HashOfBlockInLock())
	r.Equal(uint32(1), n.ctx.round.LockRound())
	r.Equal(2, cc.validated)

	// round 2: x again with its round-0 polka, older than the lock: refused
	// by the lock, not validated again
	n.setClock(round2)
	n.prepare(51, 2)
	_, err = n.ctx.NewProposalEndorsement(n.deliverProposal(
		reProposal(t, propX, keys[1], round2, proposalPOL(t, keys, []int{0, 1, 3}, hashX[:], round0))))
	r.Error(err)
	r.NotErrorIs(err, errLogsBloomMismatch)
	r.Equal(hashA[:], n.ctx.round.HashOfBlockInLock())
	r.Equal(2, cc.validated)

	// round 3: x with the others' round-2 polka, newer than the lock: the lock
	// moves to x and x is endorsed, without validating it again; a repeat of
	// it is endorsed the same way
	n.setClock(round3)
	n.prepare(51, 3)
	pol := proposalPOL(t, keys, []int{0, 1, 3}, hashX[:], round2)
	for i := 0; i < 2; i++ {
		res, err := n.ctx.NewProposalEndorsement(n.deliverProposal(reProposal(t, propX, keys[2], round3, pol)))
		r.NoError(err)
		r.Equal(hashX[:], endorsedHash(t, res))
		r.Equal(hashX[:], n.ctx.round.HashOfBlockInLock())
		r.Equal(uint32(2), n.ctx.round.LockRound())
	}
	r.Equal(2, cc.validated)

	// the others commit x: this node commits it, from the block it validated
	var committed bool
	for _, idx := range []int{0, 1, 3} {
		committed, err = n.ctx.Commit(rlEndorse(t, keys, idx, hashX[:], COMMIT, round3))
		r.NoError(err)
		if committed {
			break
		}
	}
	r.True(committed)
	r.Equal(hashX, n.chain.TipHash())
}

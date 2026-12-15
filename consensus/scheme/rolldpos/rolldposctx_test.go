// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"context"
	"testing"
	"time"

	"github.com/facebookgo/clock"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/consensus/consensusfsm"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/endorsement"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/state/factory"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

var dummyCandidatesByHeightFunc = func(uint64, []byte) ([]string, error) { return nil, nil }

func TestRollDPoSCtx(t *testing.T) {
	require := require.New(t)
	cfg := DefaultConfig
	g := genesis.TestDefault()
	dbConfig := db.DefaultConfig
	dbConfig.DbPath = DefaultConfig.ConsensusDBPath
	b, sf, _, _, _ := makeChain(t)

	t.Run("case 1:panic because of chain is nil", func(t *testing.T) {
		_, err := NewRollDPoSCtx(consensusfsm.NewConsensusConfig(cfg.FSM, consensusfsm.DefaultDardanellesUpgradeConfig, consensusfsm.DefaultWakeUpgradeConfig, g, cfg.Delay), dbConfig, true, time.Second, true, nil, block.NewDeserializer(0), nil, nil, dummyCandidatesByHeightFunc, dummyCandidatesByHeightFunc, nil, nil, 0)
		require.Error(err)
	})

	t.Run("case 2:panic because of rp is nil", func(t *testing.T) {
		_, err := NewRollDPoSCtx(consensusfsm.NewConsensusConfig(cfg.FSM, consensusfsm.DefaultDardanellesUpgradeConfig, consensusfsm.DefaultWakeUpgradeConfig, g, cfg.Delay), dbConfig, true, time.Second, true, NewChainManager(b, sf, &dummyBlockBuildFactory{}), block.NewDeserializer(0), nil, nil, dummyCandidatesByHeightFunc, dummyCandidatesByHeightFunc, nil, nil, 0)
		require.Error(err)
	})

	rp := rolldpos.NewProtocol(
		g.NumCandidateDelegates,
		g.NumDelegates,
		g.NumSubEpochs,
	)
	t.Run("case 3:panic because of clock is nil", func(t *testing.T) {
		_, err := NewRollDPoSCtx(consensusfsm.NewConsensusConfig(cfg.FSM, consensusfsm.DefaultDardanellesUpgradeConfig, consensusfsm.DefaultWakeUpgradeConfig, g, cfg.Delay), dbConfig, true, time.Second, true, NewChainManager(b, sf, &dummyBlockBuildFactory{}), block.NewDeserializer(0), rp, nil, dummyCandidatesByHeightFunc, dummyCandidatesByHeightFunc, nil, nil, 0)
		require.Error(err)
	})

	c := clock.New()
	cfg.FSM.AcceptBlockTTL = time.Second * 10
	cfg.FSM.AcceptProposalEndorsementTTL = time.Second
	cfg.FSM.AcceptLockEndorsementTTL = time.Second
	cfg.FSM.CommitTTL = time.Second
	t.Run("case 4:panic because of fsm time bigger than block interval", func(t *testing.T) {
		_, err := NewRollDPoSCtx(consensusfsm.NewConsensusConfig(cfg.FSM, consensusfsm.DefaultDardanellesUpgradeConfig, consensusfsm.DefaultWakeUpgradeConfig, g, cfg.Delay), dbConfig, true, time.Second, true, NewChainManager(b, sf, &dummyBlockBuildFactory{}), block.NewDeserializer(0), rp, nil, dummyCandidatesByHeightFunc, dummyCandidatesByHeightFunc, nil, c, 0)
		require.Error(err)
	})

	g.Blockchain.BlockInterval = time.Second * 20
	t.Run("case 5:panic because of nil CandidatesByHeight function", func(t *testing.T) {
		_, err := NewRollDPoSCtx(consensusfsm.NewConsensusConfig(cfg.FSM, consensusfsm.DefaultDardanellesUpgradeConfig, consensusfsm.DefaultWakeUpgradeConfig, g, cfg.Delay), dbConfig, true, time.Second, true, NewChainManager(b, sf, &dummyBlockBuildFactory{}), block.NewDeserializer(0), rp, nil, nil, nil, nil, c, 0)
		require.Error(err)
	})

	t.Run("case 6:normal", func(t *testing.T) {
		bh := g.BeringBlockHeight
		rctx, err := NewRollDPoSCtx(consensusfsm.NewConsensusConfig(cfg.FSM, consensusfsm.DefaultDardanellesUpgradeConfig, consensusfsm.DefaultWakeUpgradeConfig, g, cfg.Delay), dbConfig, true, time.Second, true, NewChainManager(b, sf, &dummyBlockBuildFactory{}), block.NewDeserializer(0), rp, nil, dummyCandidatesByHeightFunc, dummyCandidatesByHeightFunc, nil, c, bh)
		require.NoError(err)
		require.Equal(bh, rctx.RoundCalculator().beringHeight)
		require.NotNil(rctx)
	})
}

func TestDisablePremint(t *testing.T) {
	g := genesis.TestDefault()
	g.Blockchain.BlockInterval = time.Second * 20
	cfg := DefaultConfig
	cfg.FSM.AcceptBlockTTL = time.Second * 10
	cfg.FSM.AcceptProposalEndorsementTTL = time.Second
	cfg.FSM.AcceptLockEndorsementTTL = time.Second
	cfg.FSM.CommitTTL = time.Second

	build := func(t *testing.T, opts ...Option) (*rollDPoSCtx, uint64) {
		t.Helper()
		require := require.New(t)
		b, sf, _, rp, _ := makeChain(t)
		rctx, err := NewRollDPoSCtx(
			consensusfsm.NewConsensusConfig(cfg.FSM, consensusfsm.DefaultDardanellesUpgradeConfig, consensusfsm.DefaultWakeUpgradeConfig, g, cfg.Delay),
			db.DefaultConfig,
			true,
			time.Second,
			true,
			NewChainManager(b, sf, &dummyBlockBuildFactory{}),
			block.NewDeserializer(0),
			rp,
			nil,
			dummyCandidatesByHeightFunc,
			dummyCandidatesByHeightFunc,
			nil,
			clock.New(),
			g.BeringBlockHeight,
			opts...,
		)
		require.NoError(err)
		require.NoError(rctx.Start(context.Background()))
		return rctx.(*rollDPoSCtx), b.TipHeight()
	}

	// Production callers reach prepareNextProposal via NewProposalEndorsement, which holds
	// ctx.mutex.RLock(). The direct calls below bypass that; safe here because each subtest
	// constructs its own context and runs sequentially in a single goroutine.

	t.Run("default-premint-enabled", func(t *testing.T) {
		require := require.New(t)
		inner, tip := build(t)
		require.False(inner.disablePremint)
		// prepareNextProposal hits chain.Fork with a zero hash and returns the wrapped error
		err := inner.prepareNextProposal(tip, hash.ZeroHash256)
		require.Error(err)
		require.Contains(err.Error(), "failed to check fork")
	})

	t.Run("with-premint-disabled", func(t *testing.T) {
		require := require.New(t)
		inner, tip := build(t, WithPremintDisabled())
		require.True(inner.disablePremint)
		// short-circuits to nil without consulting the chain
		require.NoError(inner.prepareNextProposal(tip, hash.ZeroHash256))
	})
}

func TestCheckVoteEndorser(t *testing.T) {
	require := require.New(t)
	b, sf, _, rp, pp := makeChain(t)
	c := clock.NewMock()
	g := genesis.TestDefault()
	g.Blockchain.BlockInterval = time.Second * 20
	delegatesByEpochFunc := func(epochnum uint64, _ []byte) ([]string, error) {
		re := protocol.NewRegistry()
		if err := rp.Register(re); err != nil {
			return nil, err
		}
		tipHeight := b.TipHeight()
		ctx := genesis.WithGenesisContext(
			protocol.WithBlockchainCtx(
				protocol.WithRegistry(context.Background(), re),
				protocol.BlockchainCtx{
					Tip: protocol.TipInfo{
						Height: tipHeight,
					},
				},
			), g)
		tipEpochNum := rp.GetEpochNum(tipHeight)
		var candidatesList state.CandidateList
		var addrs []string
		var err error
		switch epochnum {
		case tipEpochNum:
			candidatesList, err = pp.Delegates(ctx, sf)
		case tipEpochNum + 1:
			candidatesList, err = pp.NextDelegates(ctx, sf)
		default:
			err = errors.Errorf("invalid epoch number %d compared to tip epoch number %d", epochnum, tipEpochNum)
		}
		if err != nil {
			return nil, err
		}
		for _, cand := range candidatesList {
			addrs = append(addrs, cand.Address)
		}
		return addrs, nil
	}
	rctx, err := NewRollDPoSCtx(
		consensusfsm.NewConsensusConfig(DefaultConfig.FSM, consensusfsm.DefaultDardanellesUpgradeConfig, consensusfsm.DefaultWakeUpgradeConfig, g, DefaultConfig.Delay),
		db.DefaultConfig,
		true,
		time.Second,
		true,
		NewChainManager(b, sf, &dummyBlockBuildFactory{}),
		block.NewDeserializer(0),
		rp,
		nil,
		delegatesByEpochFunc,
		delegatesByEpochFunc,
		nil,
		c,
		g.BeringBlockHeight,
	)
	require.NoError(err)
	require.NotNil(rctx)
	require.NoError(rctx.Start(context.Background()))

	// case 1:endorser nil caused panic
	require.Panics(func() { rctx.CheckVoteEndorser(0, nil, nil) }, "")

	// case 2:endorser address error
	en := endorsement.NewEndorsement(c.Now(), identityset.PrivateKey(3).PublicKey(), nil)
	require.Error(rctx.CheckVoteEndorser(51, nil, en))

	// case 3:normal
	en = endorsement.NewEndorsement(c.Now(), identityset.PrivateKey(10).PublicKey(), nil)
	require.NoError(rctx.CheckVoteEndorser(51, nil, en))
	// The exact clock-skew bound is accepted; one nanosecond beyond is rejected.
	en = endorsement.NewEndorsement(c.Now().Add(maxFutureProposalTimestamp), identityset.PrivateKey(10).PublicKey(), nil)
	require.NoError(rctx.CheckVoteEndorser(51, nil, en))
	en = endorsement.NewEndorsement(c.Now().Add(maxFutureProposalTimestamp+time.Nanosecond), identityset.PrivateKey(10).PublicKey(), nil)
	require.ErrorContains(rctx.CheckVoteEndorser(51, nil, en), "too far in the future")
	// Expiry depends on the injected clock, not host time.
	c.Add(time.Nanosecond)
	require.NoError(rctx.CheckVoteEndorser(51, nil, en))

}

func TestCheckBlockProposer(t *testing.T) {
	require := require.New(t)
	g := genesis.TestDefault()
	b, sf, ap, rp, pp := makeChain(t)
	c := clock.New()
	g.Blockchain.BlockInterval = time.Second * 20
	delegatesByEpochFunc := func(epochnum uint64, _ []byte) ([]string, error) {
		re := protocol.NewRegistry()
		if err := rp.Register(re); err != nil {
			return nil, err
		}
		tipHeight := b.TipHeight()
		ctx := genesis.WithGenesisContext(
			protocol.WithBlockchainCtx(
				protocol.WithRegistry(context.Background(), re),
				protocol.BlockchainCtx{
					Tip: protocol.TipInfo{
						Height: tipHeight,
					},
				},
			), g)
		tipEpochNum := rp.GetEpochNum(tipHeight)
		var candidatesList state.CandidateList
		var addrs []string
		var err error
		switch epochnum {
		case tipEpochNum:
			candidatesList, err = pp.Delegates(ctx, sf)
		case tipEpochNum + 1:
			candidatesList, err = pp.NextDelegates(ctx, sf)
		default:
			err = errors.Errorf("invalid epoch number %d compared to tip epoch number %d", epochnum, tipEpochNum)
		}
		if err != nil {
			return nil, err
		}
		for _, cand := range candidatesList {
			addrs = append(addrs, cand.Address)
		}
		return addrs, nil
	}
	rctx, err := NewRollDPoSCtx(
		consensusfsm.NewConsensusConfig(DefaultConfig.FSM, consensusfsm.DefaultDardanellesUpgradeConfig, consensusfsm.DefaultWakeUpgradeConfig, g, DefaultConfig.Delay),
		db.DefaultConfig,
		true,
		time.Second,
		true,
		NewChainManager(b, sf, factory.NewMinter(sf, ap)),
		block.NewDeserializer(0),
		rp,
		nil,
		delegatesByEpochFunc,
		delegatesByEpochFunc,
		nil,
		c,
		g.BeringBlockHeight,
	)
	require.NoError(err)
	require.NotNil(rctx)
	prevHash := b.TipHash()
	block := getBlockforctx(t, 0, false, prevHash)
	en := endorsement.NewEndorsement(time.Unix(1596329600, 0), identityset.PrivateKey(10).PublicKey(), nil)
	bp := newBlockProposal(&block, []*endorsement.Endorsement{en})

	// case 1:panic caused by blockproposal is nil
	require.Panics(func() {
		rctx.CheckBlockProposer(51, nil, nil)
	}, "blockproposal is nil")

	// case 2:height != proposal.block.Height()
	require.Error(rctx.CheckBlockProposer(1, bp, nil))

	// case 3:panic caused by endorsement is nil
	require.Panics(func() {
		rctx.CheckBlockProposer(51, bp, nil)
	}, "endorsement is nil")

	// case 4:en's address is not proposer of the corresponding round
	require.Error(rctx.CheckBlockProposer(51, bp, en))

	// case 5:endorsor is not proposer of the corresponding round
	en = endorsement.NewEndorsement(time.Unix(1596329600, 0), identityset.PrivateKey(22).PublicKey(), nil)
	require.Error(rctx.CheckBlockProposer(51, bp, en))

	// case 6:invalid block signature
	block = getBlockforctx(t, 1, false, prevHash)
	en = endorsement.NewEndorsement(time.Unix(1596329600, 0), identityset.PrivateKey(1).PublicKey(), nil)
	bp = newBlockProposal(&block, []*endorsement.Endorsement{en})
	require.Error(rctx.CheckBlockProposer(51, bp, en))

	// case 7:invalid endorsement for the vote when call AddVoteEndorsement
	block = getBlockforctx(t, 1, true, prevHash)
	en = endorsement.NewEndorsement(time.Unix(1596329600, 0), identityset.PrivateKey(1).PublicKey(), nil)
	en2 := endorsement.NewEndorsement(time.Unix(1596329600, 0), identityset.PrivateKey(7).PublicKey(), nil)
	bp = newBlockProposal(&block, []*endorsement.Endorsement{en2, en})
	require.Error(rctx.CheckBlockProposer(51, bp, en2))

	// case 8:Insufficient endorsements
	block = getBlockforctx(t, 1, true, prevHash)
	hash := block.HashBlock()
	vote := NewConsensusVote(hash[:], COMMIT)
	ens, err := endorsement.Endorse(vote, time.Unix(1562382592, 0), identityset.PrivateKey(7))
	require.Equal(1, len(ens))
	require.NoError(err)
	bp = newBlockProposal(&block, ens)
	require.Error(rctx.CheckBlockProposer(51, bp, ens[0]))

	// case 9:normal
	block = getBlockforctx(t, 1, true, prevHash)
	bp = newBlockProposal(&block, []*endorsement.Endorsement{en})
	require.NoError(rctx.CheckBlockProposer(51, bp, en))
}

func TestNotProducingMultipleBlocks(t *testing.T) {
	require := require.New(t)
	b, sf, _, rp, pp := makeChain(t)
	c := clock.New()
	g := genesis.TestDefault()
	g.Blockchain.BlockInterval = time.Second * 20
	delegatesByEpoch := func(epochnum uint64, _ []byte) ([]string, error) {
		re := protocol.NewRegistry()
		if err := rp.Register(re); err != nil {
			return nil, err
		}
		tipHeight := b.TipHeight()
		ctx := genesis.WithGenesisContext(
			protocol.WithBlockchainCtx(
				protocol.WithRegistry(context.Background(), re),
				protocol.BlockchainCtx{
					Tip: protocol.TipInfo{
						Height: tipHeight,
					},
				},
			), g)
		tipEpochNum := rp.GetEpochNum(tipHeight)
		var candidatesList state.CandidateList
		var addrs []string
		var err error
		switch epochnum {
		case tipEpochNum:
			candidatesList, err = pp.Delegates(ctx, sf)
		case tipEpochNum + 1:
			candidatesList, err = pp.NextDelegates(ctx, sf)
		default:
			err = errors.Errorf("invalid epoch number %d compared to tip epoch number %d", epochnum, tipEpochNum)
		}
		if err != nil {
			return nil, err
		}
		for _, cand := range candidatesList {
			addrs = append(addrs, cand.Address)
		}
		return addrs, nil
	}
	rctx, err := NewRollDPoSCtx(
		consensusfsm.NewConsensusConfig(DefaultConfig.FSM, consensusfsm.DefaultDardanellesUpgradeConfig, consensusfsm.DefaultWakeUpgradeConfig, g, DefaultConfig.Delay),
		db.DefaultConfig,
		true,
		time.Second,
		true,
		NewChainManager(b, sf, &dummyBlockBuildFactory{}),
		block.NewDeserializer(0),
		rp,
		nil,
		delegatesByEpoch,
		delegatesByEpoch,
		[]crypto.PrivateKey{identityset.PrivateKey(10)},
		c,
		g.BeringBlockHeight,
	)
	require.NoError(err)
	require.NotNil(rctx)
	require.NoError(rctx.Start(context.Background()))
	defer rctx.Stop(context.Background())

	res, err := rctx.Proposal()
	require.NoError(err)
	ecm, ok := res.(*EndorsedConsensusMessage)
	require.True(ok)
	hash1, err := ecm.Document().Hash()
	require.NoError(err)
	height1 := ecm.Height()

	res2, err := rctx.Proposal()
	require.NoError(err)
	ecm2, ok := res2.(*EndorsedConsensusMessage)
	require.True(ok)
	hash2, err := ecm2.Document().Hash()
	require.NoError(err)
	require.Equal(hash1, hash2)
	height2 := ecm2.Height()
	require.Equal(height1, height2)
}

func getBlockforctx(t *testing.T, i int, sign bool, prevHash hash.Hash256) block.Block {
	require := require.New(t)
	ts := &timestamppb.Timestamp{Seconds: 1596329600, Nanos: 10}
	hcore := &iotextypes.BlockHeaderCore{
		Version:          1,
		Height:           51,
		Timestamp:        ts,
		PrevBlockHash:    prevHash[:],
		TxRoot:           []byte(""),
		DeltaStateDigest: []byte(""),
		ReceiptRoot:      []byte(""),
	}
	header := block.Header{}
	protoHeader := &iotextypes.BlockHeader{Core: hcore, ProducerPubkey: identityset.PrivateKey(i).PublicKey().Bytes()}
	require.NoError(header.LoadFromBlockHeaderProto(protoHeader))

	if sign {
		hash := header.HashHeaderCore()
		sig, err := identityset.PrivateKey(i).Sign(hash[:])
		require.NoError(err)
		protoHeader = &iotextypes.BlockHeader{Core: hcore, ProducerPubkey: identityset.PrivateKey(i).PublicKey().Bytes(), Signature: sig}
		require.NoError(header.LoadFromBlockHeaderProto(protoHeader))
	}

	b := block.Block{Header: header}
	return b
}

// commitTestEnv is a rollDPoSCtx whose round sits at the chain tip + 1 with a pending
// block registered, ready to be driven to consensus by reachConsensus.
type commitTestEnv struct {
	rctx    *rollDPoSCtx
	chain   blockchain.Blockchain
	pending *block.Block
	keys    map[string]crypto.PrivateKey
	ts      time.Time
}

// newCommitTestEnv builds the environment above. wrap, when not nil, may replace the
// chain manager that the consensus context commits through.
func newCommitTestEnv(t *testing.T, wrap func(ChainManager) ChainManager) *commitTestEnv {
	require := require.New(t)
	b, sf, _, rp, _ := makeChain(t)
	g := genesis.TestDefault()
	g.Blockchain.BlockInterval = time.Second * 20
	delegates := make([]string, 0, rp.NumDelegates())
	keys := make(map[string]crypto.PrivateKey, rp.NumDelegates())
	for i := 0; i < int(rp.NumDelegates()); i++ {
		addr := identityset.Address(i).String()
		delegates = append(delegates, addr)
		keys[addr] = identityset.PrivateKey(i)
	}
	delegatesByEpoch := func(uint64, []byte) ([]string, error) { return delegates, nil }
	var cm ChainManager = NewChainManager(b, sf, &dummyBlockBuildFactory{})
	if wrap != nil {
		cm = wrap(cm)
	}
	rdctx, err := NewRollDPoSCtx(
		consensusfsm.NewConsensusConfig(DefaultConfig.FSM, consensusfsm.DefaultDardanellesUpgradeConfig, consensusfsm.DefaultWakeUpgradeConfig, g, DefaultConfig.Delay),
		db.DefaultConfig,
		true,
		time.Second,
		true,
		cm,
		block.NewDeserializer(0),
		rp,
		nil,
		delegatesByEpoch,
		delegatesByEpoch,
		[]crypto.PrivateKey{identityset.PrivateKey(10)},
		clock.New(),
		g.BeringBlockHeight,
	)
	require.NoError(err)
	rctx, ok := rdctx.(*rollDPoSCtx)
	require.True(ok)
	require.NoError(rctx.Start(context.Background()))
	t.Cleanup(func() { rctx.Stop(context.Background()) })
	require.NoError(rctx.Prepare())
	require.Equal(b.TipHeight()+1, rctx.round.Height())

	ts := time.Unix(1562382372+100, 0)
	pending, err := b.MintNewBlock(ts)
	require.NoError(err)
	require.Equal(rctx.round.Height(), pending.Height())
	require.NoError(rctx.round.AddBlock(pending))
	return &commitTestEnv{rctx: rctx, chain: b, pending: pending, keys: keys, ts: ts}
}

// reachConsensus feeds COMMIT endorsements from the round's delegates and returns the
// outcome of the Commit call that crosses the majority, i.e. the one that commits.
func (env *commitTestEnv) reachConsensus(t *testing.T) (bool, error) {
	require := require.New(t)
	blkHash := env.pending.HashBlock()
	vote := NewConsensusVote(blkHash[:], COMMIT)
	for _, delegate := range env.rctx.round.Delegates() {
		ens, err := endorsement.Endorse(vote, env.ts, env.keys[delegate])
		require.NoError(err)
		done, err := env.rctx.Commit(NewEndorsedConsensusMessage(env.pending.Height(), vote, ens[0]))
		if err != nil || env.rctx.round.EndorsedByMajority(blkHash[:], []ConsensusVoteTopic{COMMIT}) {
			return done, err
		}
	}
	require.FailNow("the round never reached a majority of COMMIT endorsements")
	return false, nil
}

// TestCommitAlreadyCommittedHeight covers the case where block sync commits a block at
// the round's height while the round is still collecting endorsements. Committing the
// round's own block is then refused by the block store, and the consensus context must
// report the round as done instead of surfacing an error.
func TestCommitAlreadyCommittedHeight(t *testing.T) {
	require := require.New(t)
	env := newCommitTestEnv(t, nil)

	// block sync commits a different block at the height the round is working on
	synced, err := env.chain.MintNewBlock(env.ts.Add(time.Second))
	require.NoError(err)
	require.NoError(synced.Finalize(nil, env.ts.Add(time.Second)))
	require.NotEqual(env.pending.HashBlock(), synced.HashBlock())
	require.NoError(env.chain.CommitBlock(synced))
	require.Equal(env.pending.Height(), env.chain.TipHeight())

	// the block store refuses the round's block, which must be reported as the height
	// being done rather than as an error
	done, err := env.reachConsensus(t)
	require.NoError(err)
	require.True(done)
	// the block committed by block sync is still the tip
	require.Equal(synced.HashBlock(), env.chain.TipHash())
}

// TestCommitPausedChain asserts that a paused chain leaves the round unfinished without
// reporting an error, so that the FSM retries rather than failing the round.
func TestCommitPausedChain(t *testing.T) {
	require := require.New(t)
	env := newCommitTestEnv(t, nil)
	env.chain.Pause(true)

	done, err := env.reachConsensus(t)
	require.NoError(err)
	require.False(done)
	require.Less(env.chain.TipHeight(), env.pending.Height())
}

// TestCommitBlockError asserts that any other commit failure is still reported as an
// error and does not finish the round.
func TestCommitBlockError(t *testing.T) {
	require := require.New(t)
	env := newCommitTestEnv(t, func(cm ChainManager) ChainManager {
		return &commitErrChainManager{ChainManager: cm, err: errors.New("commit failed")}
	})

	done, err := env.reachConsensus(t)
	require.ErrorContains(err, "commit failed")
	require.False(done)
}

// commitErrChainManager fails every CommitBlock with a fixed error.
type commitErrChainManager struct {
	ChainManager
	err error
}

func (cm *commitErrChainManager) CommitBlock(*block.Block) error { return cm.err }

func TestNewProposalEndorsementRejectsFutureTimestamp(t *testing.T) {
	require := require.New(t)

	t.Run("unit-validateProposalTimestamp", func(t *testing.T) {
		blk := block.NewBlockDeprecated(1, 1, hash.ZeroHash256, time.Now().Add(time.Hour), identityset.PrivateKey(0).PublicKey(), nil)
		require.ErrorContains(validateProposalTimestamp(blk, time.Now()), "in the future")
		// within the bound: an honest proposal is stamped with its round's
		// start time, never later than the producer's own clock
		require.NoError(validateProposalTimestamp(blk, blk.Timestamp()))
		require.NoError(validateProposalTimestamp(
			block.NewBlockDeprecated(1, 1, hash.ZeroHash256, time.Now(), identityset.PrivateKey(0).PublicKey(), nil),
			time.Now(),
		))
	})

	t.Run("endorsement-refused-for-future-proposal", func(t *testing.T) {
		cfg := DefaultConfig
		g := genesis.TestDefault()
		b, sf, _, rp, _ := makeChain(t)
		rctx, err := NewRollDPoSCtx(
			consensusfsm.NewConsensusConfig(cfg.FSM, consensusfsm.DefaultDardanellesUpgradeConfig, consensusfsm.DefaultWakeUpgradeConfig, g, cfg.Delay),
			db.DefaultConfig,
			true,
			time.Second,
			true,
			NewChainManager(b, sf, &dummyBlockBuildFactory{}),
			block.NewDeserializer(0),
			rp,
			nil,
			dummyCandidatesByHeightFunc,
			dummyCandidatesByHeightFunc,
			nil,
			clock.New(),
			g.BeringBlockHeight,
		)
		require.NoError(err)
		require.NoError(rctx.Start(context.Background()))
		defer func() { require.NoError(rctx.Stop(context.Background())) }()

		tip := b.TipHeight()
		// a proposal stamped an hour ahead is refused before any other check
		futureBlk := block.NewBlockDeprecated(1, tip+1, b.TipHash(), time.Now().Add(time.Hour), identityset.PrivateKey(0).PublicKey(), nil)
		ecm := NewEndorsedConsensusMessage(tip+1, newBlockProposal(futureBlk, nil), nil)
		_, err = rctx.NewProposalEndorsement(ecm)
		require.ErrorContains(err, "in the future")

		// an honestly stamped proposal passes the timestamp check and fails
		// later (bad signature etc.) - the check must not overreach
		blk := block.NewBlockDeprecated(1, tip+1, b.TipHash(), time.Now(), identityset.PrivateKey(0).PublicKey(), nil)
		ecm = NewEndorsedConsensusMessage(tip+1, newBlockProposal(blk, nil), nil)
		_, err = rctx.NewProposalEndorsement(ecm)
		require.Error(err)
		require.NotContains(err.Error(), "in the future")
	})
}

type commitRetryChain struct {
	ChainManager
	commit func(*block.Block) error
}

func (c *commitRetryChain) CommitBlock(blk *block.Block) error {
	return c.commit(blk)
}

func TestCommitRetry(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "paused", err: blockchain.ErrPaused},
		{name: "commit_error", err: errors.New("commit error")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			key := identityset.PrivateKey(0)
			now := time.Unix(1600000000, 0)
			blk, err := block.NewTestingBuilder().SetHeight(1).SetTimeStamp(now).SignAndBuild(key)
			require.NoError(err)
			manager, err := newEndorsementManager(nil, block.NewDeserializer(0))
			require.NoError(err)
			round := &roundCtx{
				height:         1,
				numOfDelegates: 1,
				delegates:      []string{identityset.Address(0).String()},
				roundStartTime: now,
				eManager:       manager,
			}
			require.NoError(round.AddBlock(&blk))
			blkHash := blk.HashBlock()
			vote := NewConsensusVote(blkHash[:], COMMIT)
			ens, err := endorsement.Endorse(vote, now, key)
			require.NoError(err)
			msg := NewEndorsedConsensusMessage(1, vote, ens[0])
			g := genesis.TestDefault()
			cfg := consensusfsm.NewConsensusConfig(DefaultConfig.FSM, consensusfsm.DefaultDardanellesUpgradeConfig, consensusfsm.DefaultWakeUpgradeConfig, g, DefaultConfig.Delay)
			commitTime := now.Add(cfg.AcceptBlockTTL(1) + cfg.AcceptProposalEndorsementTTL(1) + cfg.AcceptLockEndorsementTTL(1))
			attempts := 0
			var committed *block.Block
			chain := &commitRetryChain{commit: func(candidate *block.Block) error {
				attempts++
				require.NotSame(&blk, candidate)
				require.Equal(blkHash, candidate.HashBlock())
				require.Len(candidate.Endorsements(), 1)
				require.Equal(commitTime, candidate.CommitTime())
				if attempts == 1 {
					return tc.err
				}
				committed = candidate
				return nil
			}}
			broadcasts := 0
			ctx := &rollDPoSCtx{
				ConsensusConfig: cfg,
				round:           round,
				chain:           chain,
				broadcastHandler: func(message proto.Message) error {
					broadcasts++
					broadcast, ok := message.(*iotextypes.Block)
					require.True(ok)
					require.True(proto.Equal(committed.ConvertToBlockPb(), broadcast))
					return nil
				},
			}
			done, err := ctx.Commit(msg)
			if tc.err == blockchain.ErrPaused {
				require.NoError(err)
			} else {
				require.ErrorIs(err, tc.err)
			}
			require.False(done)
			require.Empty(blk.Endorsements())
			require.True(blk.CommitTime().IsZero())
			require.Same(&blk, round.Block(blkHash[:]))
			require.Zero(broadcasts)
			done, err = ctx.Commit(msg)
			require.NoError(err)
			require.True(done)
			require.Equal(2, attempts)
			require.Equal(1, broadcasts)
			require.Empty(blk.Endorsements())
		})
	}
}

func TestFutureEventExpires(t *testing.T) {
	clk := clock.NewMock()
	ctx := &rollDPoSCtx{
		clock: clk,
		round: &roundCtx{height: 1},
		ConsensusConfig: consensusfsm.NewConsensusConfig(
			DefaultConfig.FSM, consensusfsm.DefaultDardanellesUpgradeConfig,
			consensusfsm.DefaultWakeUpgradeConfig, genesis.TestDefault(), 0),
	}
	for _, tc := range []struct {
		name   string
		height uint64
		round  uint32
	}{
		{"future height", 2, 0},
		{"future round", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evt := consensusfsm.NewConsensusEvent("receiveBlock", nil, tc.height, tc.round, clk.Now())
			require.False(t, ctx.IsStaleEvent(evt))
			require.True(t, ctx.IsFutureEvent(evt))
			require.False(t, ctx.IsStaleUnmatchedEvent(evt))
			// Retrying the same event must not reset its creation timestamp.
			ttl := ctx.UnmatchedEventTTL(ctx.Height()) + 2*ctx.BlockInterval(ctx.Height())
			require.Positive(t, ttl)
			clk.Add(ttl)
			require.False(t, ctx.IsStaleUnmatchedEvent(evt), "TTL boundary is inclusive")
			clk.Add(time.Nanosecond)
			require.True(t, ctx.IsFutureEvent(evt), "height/round has not advanced")
			require.True(t, ctx.IsStaleUnmatchedEvent(evt), "future events still expire")
		})
	}
}

func TestFutureVoteSurvivesDelayedRoundTransition(t *testing.T) {
	clk := clock.NewMock()
	ctx := &rollDPoSCtx{
		clock: clk,
		round: &roundCtx{height: 1},
		ConsensusConfig: consensusfsm.NewConsensusConfig(DefaultConfig.FSM,
			consensusfsm.DefaultDardanellesUpgradeConfig, consensusfsm.DefaultWakeUpgradeConfig, genesis.TestDefault(), 0),
	}
	vote := NewConsensusVote(hash.ZeroHash256[:], PROPOSAL)
	ens, err := endorsement.Endorse(vote, clk.Now(), identityset.PrivateKey(0))
	require.NoError(t, err)
	msg := NewEndorsedConsensusMessage(1, vote, ens[0])
	require.True(t, endorsement.VerifyEndorsedDocument(msg))
	evt := consensusfsm.NewConsensusEvent("receiveProposalEndorsement", msg, 1, 1, clk.Now())
	clk.Add(ctx.UnmatchedEventTTL(1) + time.Second)
	require.True(t, ctx.IsFutureEvent(evt))
	require.False(t, ctx.IsStaleUnmatchedEvent(evt), "slow Prepare must not expire next-round votes")
	ctx.round.roundNum = 1
	require.False(t, ctx.IsFutureEvent(evt))
	require.False(t, ctx.IsStaleUnmatchedEvent(evt), "target round is still accepting its block proposal")
	require.False(t, ctx.IsStaleEvent(evt))
	ctx.round.roundNum = 2
	require.True(t, ctx.IsStaleEvent(evt))
	far := consensusfsm.NewConsensusEvent("receiveProposalEndorsement", nil, 1, 4, clk.Now())
	require.True(t, ctx.IsStaleUnmatchedEvent(far))
}

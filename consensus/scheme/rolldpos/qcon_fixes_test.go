// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/facebookgo/clock"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/account"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/poll"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rewarding"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/blockdao"
	"github.com/iotexproject/iotex-core/v2/blockchain/filedao"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/consensus/consensusfsm"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/endorsement"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/xmss"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/state/factory"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func restartQConNodeFromDisk(t *testing.T, prev *qconClusterNode, g genesis.Genesis, mat *qconTestMaterial, clk *clock.Mock) *qconClusterNode {
	t.Helper()
	require.NoError(t, prev.ctx.Stop(context.Background()))
	require.NoError(t, prev.chain.Stop(context.Background()))

	cfg := prev.chainCfg
	registry := protocol.NewRegistry()
	factoryCfg := factory.GenerateConfig(cfg, g)
	kv, err := db.CreateKVStore(db.DefaultConfig, cfg.TrieDBPath)
	require.NoError(t, err)
	sf, err := factory.NewStateDB(factoryCfg, kv, factory.RegistryStateDBOption(registry))
	require.NoError(t, err)
	ap, err := actpool.NewActPool(g, sf, actpool.DefaultConfig)
	require.NoError(t, err)
	dbcfg := db.DefaultConfig
	dbcfg.DbPath = cfg.ChainDBPath
	store, err := filedao.NewFileDAO(dbcfg, block.NewDeserializer(cfg.EVMNetworkID))
	require.NoError(t, err)
	dao := blockdao.NewBlockDAOWithIndexersAndCache(store, []blockdao.BlockIndexer{sf}, dbcfg.MaxCacheSize)

	chain := blockchain.NewBlockchain(
		cfg,
		g,
		dao,
		factory.NewMinter(sf, ap),
		blockchain.BlockValidatorOption(block.NewValidator(
			sf,
			protocol.NewGenericValidator(sf, accountutil.AccountState),
		)),
	)
	rp := rolldpos.NewProtocol(g.NumCandidateDelegates, g.NumDelegates, g.NumSubEpochs)
	require.NoError(t, rp.Register(registry))
	require.NoError(t, rewarding.NewProtocol(g.Rewarding).Register(registry))
	require.NoError(t, account.NewProtocol(rewarding.DepositGas).Register(registry))
	pp := poll.NewLifeLongDelegatesProtocol(g.Delegates)
	require.NoError(t, pp.Register(registry))
	require.NoError(t, chain.Start(context.Background()))
	t.Cleanup(func() { _ = chain.Stop(context.Background()) })

	cm := NewChainManager(chain, sf, factory.NewMinter(sf, ap))
	consensusCfg := DefaultConfig
	consensusCfg.ConsensusDBPath = prev.dbPath
	consensusCfg.FSM.AcceptBlockTTL = 8 * time.Second
	consensusCfg.FSM.AcceptProposalEndorsementTTL = 4 * time.Second
	consensusCfg.FSM.AcceptLockEndorsementTTL = 4 * time.Second
	consensusCfg.FSM.CommitTTL = 4 * time.Second

	builderCfg := BuilderConfig{
		Chain:              cfg,
		Consensus:          consensusCfg,
		Scheme:             "ROLLDPOS",
		DardanellesUpgrade: consensusfsm.DefaultDardanellesUpgradeConfig,
		WakeUpgrade:        consensusfsm.DefaultWakeUpgradeConfig,
		DB:                 db.DefaultConfig,
		Genesis:            g,
		SystemActive:       true,
	}
	delegatesFunc := func(uint64, []byte) ([]string, error) {
		return append([]string(nil), mat.delegates...), nil
	}
	committeeProvider := func(height uint64) (*qcon.CommitteeSnapshot, error) {
		ep := rp.GetEpochNum(height)
		members := make([]qcon.CommitteeMember, 24)
		for i := 0; i < 24; i++ {
			members[i] = qcon.CommitteeMember{
				CandidateID:  mat.candIDs[i],
				OperatorAddr: mat.opAddrs[i],
				ECDSAPubKey:  mat.ecKeys[i].PublicKey(),
				Guard:        mat.guards[i],
				SubtreeCerts: []*qcon.SubtreeCert{mat.certs[i]},
			}
		}
		rc := &roundCalculator{
			chain:             cm,
			timeBasedRotation: g.TimeBasedRotation,
			rp:                rp,
			beringHeight:      g.BeringBlockHeight,
		}
		fsmCfg := consensusfsm.NewConsensusConfig(consensusCfg.FSM, builderCfg.DardanellesUpgrade, builderCfg.WakeUpgrade, g, consensusCfg.Delay)
		return &qcon.CommitteeSnapshot{
			Epoch:       ep,
			StartHeight: rp.GetEpochHeight(ep),
			EndHeight:   rp.GetEpochLastBlockHeight(ep),
			Members:     members,
			RoundInfo: func(h, tsNano uint64) (uint32, [20]byte, error) {
				ts := time.Unix(0, int64(tsNano)).UTC()
				r, _, err := rc.RoundInfo(h, fsmCfg.BlockInterval(h), ts)
				if err != nil {
					return 0, [20]byte{}, err
				}
				op, err := rc.calculateProposer(h, r, mat.delegates)
				if err != nil {
					return 0, [20]byte{}, err
				}
				for j, d := range mat.delegates {
					if d == op {
						return r, mat.candIDs[j], nil
					}
				}
				return 0, [20]byte{}, qcon.ErrInvalid
			},
		}, nil
	}

	r, err := NewRollDPoSBuilder().
		SetConfig(builderCfg).
		SetPriKey(mat.ecKeys[prev.idx]).
		SetChainManager(cm).
		SetBlockDeserializer(block.NewDeserializer(cfg.EVMNetworkID)).
		SetClock(clk).
		SetBroadcast(func(proto.Message) error { return nil }).
		SetDelegatesByEpochFunc(delegatesFunc).
		SetProposersByEpochFunc(delegatesFunc).
		RegisterProtocol(rp).
		SetQConConfig(QConConfig{
			QConStageAHeight:        g.QConStageABlockHeight,
			QConDualHeight:          g.QConDualBlockHeight,
			QConPureHeight:          g.QConPureBlockHeight,
			QConDomain:              mat.domain,
			QConAutoSynchronize:     true,
			CommitteeProvider:       committeeProvider,
			EpochCheckpointProvider: prev.ctx.qconConfig.EpochCheckpointProvider,
			LocalSigners: []*QConLocalSigner{{
				CandidateID:  mat.candIDs[prev.idx],
				Certificate:  mat.certs[prev.idx],
				Signer:       mat.xmssTrees[prev.idx],
				ResumeHeight: 0, // Auto-recovered via QConAutoSynchronize + RecoverPendingHeight.
			}},
		}).
		Build()
	require.NoError(t, err)
	require.NoError(t, r.ctx.Start(context.Background()))
	close(r.ready)
	t.Cleanup(func() { _ = r.ctx.Stop(context.Background()) })

	rc := r.ctx.(*rollDPoSCtx)
	if setter, ok := chain.(interface {
		SetQConBlockVerifier(blockchain.QConBlockVerifier)
	}); ok {
		setter.SetQConBlockVerifier(r)
	}
	return &qconClusterNode{
		t:        t,
		idx:      prev.idx,
		chainCfg: cfg,
		fd:       store,
		dao:      dao,
		chain:    chain,
		sf:       sf,
		cm:       cm,
		rp:       rp,
		r:        r,
		ctx:      rc,
		clk:      clk,
		dbPath:   prev.dbPath,
		candID:   mat.candIDs[prev.idx],
	}
}

func TestQConEightValidatorRestartUnfinishedHeight(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 24-node XMSS tree generation in -short mode")
	}
	r := require.New(t)
	baseDelegates := make([]string, 24)
	for i := 0; i < 24; i++ {
		baseDelegates[i] = identityset.Address(i).String()
	}
	g := makeQConGenesis(baseDelegates)
	g.QConStageABlockHeight = 1
	g.QConDualBlockHeight = 2
	g.QConPureBlockHeight = 4
	mat := newQConTestMaterial(t, g, blockchain.DefaultConfig.ID, true, true)

	setClock := func(clk *clock.Mock, target time.Time) {
		clk.Add(target.Sub(clk.Now()))
	}
	clk := clock.NewMock()
	setClock(clk, time.Unix(rlGenesisTS, 0))

	nodes := make([]*qconClusterNode, 24)
	for i := 0; i < 24; i++ {
		nodes[i] = buildQConNode(t, i, g, mat, clk)
	}

	wireRoundtripMsg := func(t *testing.T, src *EndorsedConsensusMessage, dst *qconClusterNode) *EndorsedConsensusMessage {
		t.Helper()
		pb, err := src.Proto()
		r.NoError(err)
		raw, err := proto.Marshal(pb)
		r.NoError(err)
		var decodedPb iotextypes.ConsensusMessage
		r.NoError(proto.Unmarshal(raw, &decodedPb))
		out := &EndorsedConsensusMessage{}
		r.NoError(out.LoadProto(&decodedPb, dst.ctx.BlockDeserializer()))
		return out
	}

	runFullHeight := func(h uint64, ts time.Time) {
		setClock(clk, ts)
		var prop *EndorsedConsensusMessage
		for _, n := range nodes {
			r.NoError(n.ctx.Prepare())
			res, err := n.ctx.Proposal()
			r.NoError(err)
			if res != nil {
				prop = res.(*EndorsedConsensusMessage)
			}
		}
		r.NotNil(prop)
		propVotes := make([]*EndorsedConsensusMessage, 0, 24)
		for _, n := range nodes {
			dv := wireRoundtripMsg(t, prop, n)
			r.NoError(n.ctx.CheckBlockProposerMsg(dv))
			res, err := n.ctx.NewProposalEndorsement(dv)
			r.NoError(err)
			propVotes = append(propVotes, res.([]*EndorsedConsensusMessage)[0])
		}
		lockVotes := make([]*EndorsedConsensusMessage, 0, 24)
		for _, n := range nodes {
			var emitted *EndorsedConsensusMessage
			for _, v := range propVotes {
				dv := wireRoundtripMsg(t, v, n)
				r.NoError(n.ctx.CheckVoteEndorserMsg(dv))
				res, err := n.ctx.NewLockEndorsement(dv)
				r.NoError(err)
				if res != nil && emitted == nil {
					emitted = res.([]*EndorsedConsensusMessage)[0]
				}
			}
			r.NotNil(emitted)
			lockVotes = append(lockVotes, emitted)
		}
		commitVotes := make([]*EndorsedConsensusMessage, 0, 24)
		for _, n := range nodes {
			var emitted *EndorsedConsensusMessage
			for _, v := range lockVotes {
				dv := wireRoundtripMsg(t, v, n)
				r.NoError(n.ctx.CheckVoteEndorserMsg(dv))
				res, err := n.ctx.NewPreCommitEndorsement(dv)
				r.NoError(err)
				if res != nil && emitted == nil {
					emitted = res.([]*EndorsedConsensusMessage)[0]
				}
			}
			r.NotNil(emitted)
			commitVotes = append(commitVotes, emitted)
		}
		for _, n := range nodes {
			committed := false
			for _, v := range commitVotes {
				dv := wireRoundtripMsg(t, v, n)
				r.NoError(n.ctx.CheckVoteEndorserMsg(dv))
				ok, err := n.ctx.Commit(dv)
				r.NoError(err)
				if ok {
					committed = true
					break
				}
			}
			r.True(committed, "node %d failed to commit height %d", n.idx, h)
			r.Equal(h, n.chain.TipHeight())
		}
	}

	// Commit height 1 cleanly so tip = 1.
	runFullHeight(1, time.Unix(rlGenesisTS+20, 0))

	// Height 2 (Stage B), round 0: all 24 sign PROPOSAL votes, first 16 sign LOCK votes,
	// only 8 (< 17 quorum!) sign COMMIT votes -> height 2 remains unfinished at tip=1.
	h2r0TS := clk.Now().Add(20 * time.Second)
	setClock(clk, h2r0TS)
	var h2Prop0 *EndorsedConsensusMessage
	for _, n := range nodes {
		r.NoError(n.ctx.Prepare())
		res, err := n.ctx.Proposal()
		r.NoError(err)
		if res != nil {
			h2Prop0 = res.(*EndorsedConsensusMessage)
		}
	}
	r.NotNil(h2Prop0)
	h2PropVotes0 := make([]*EndorsedConsensusMessage, 0, 24)
	for _, n := range nodes {
		dv := wireRoundtripMsg(t, h2Prop0, n)
		r.NoError(n.ctx.CheckBlockProposerMsg(dv))
		res, err := n.ctx.NewProposalEndorsement(dv)
		r.NoError(err)
		h2PropVotes0 = append(h2PropVotes0, res.([]*EndorsedConsensusMessage)[0])
	}
	h2LockVotes0 := make([]*EndorsedConsensusMessage, 0, 16)
	for i := 0; i < 16; i++ {
		n := nodes[i]
		var emitted *EndorsedConsensusMessage
		for _, v := range h2PropVotes0[:17] {
			dv := wireRoundtripMsg(t, v, n)
			r.NoError(n.ctx.CheckVoteEndorserMsg(dv))
			res, err := n.ctx.NewLockEndorsement(dv)
			r.NoError(err)
			if res != nil && emitted == nil {
				emitted = res.([]*EndorsedConsensusMessage)[0]
			}
		}
		r.NotNil(emitted)
		h2LockVotes0 = append(h2LockVotes0, emitted)
	}
	// First 8 nodes proceed to lock and sign COMMIT at (h=2, r=0); no node reaches 17 commits.
	for i := 0; i < 8; i++ {
		n := nodes[i]
		for _, v := range h2LockVotes0 {
			dv := wireRoundtripMsg(t, v, n)
			r.NoError(n.ctx.CheckVoteEndorserMsg(dv))
			_, err := n.ctx.NewPreCommitEndorsement(dv)
			r.NoError(err)
		}
	}

	// Capture pre-restart journal states of the 8 validators (nodes[0..7]), all at MaxHeight=2, tip=1.
	preRestartNextLeaf := make([]uint32, 8)
	for i := 0; i < 8; i++ {
		js, err := nodes[i].ctx.qconConfig.LocalSigners[0].PreSignGuard.State(nodes[i].candID)
		r.NoError(err)
		r.Equal(uint64(2), js.MaxHeight)
		r.Equal(uint64(1), nodes[i].chain.TipHeight())
		preRestartNextLeaf[i] = js.NextLeaf
	}

	// Restart all 8 validators (0..7) cleanly from disk while chain tip is still 1 (unfinished height 2)!
	for i := 0; i < 8; i++ {
		nodes[i] = restartQConNodeFromDisk(t, nodes[i], g, mat, clk)
		signer0 := nodes[i].ctx.qconConfig.LocalSigners[0]
		r.False(signer0.PreSignGuard.Synchronized())
		r.True(signer0.PreSignGuard.ReadyToSign(), "pending height 2 must recover cleanly at tip=1")
		r.Equal(uint64(2), signer0.ResumeHeight)

		// Anti-equivocation: signing a conflicting doc at (h=2, r=0, PROPOSAL) must still FAIL.
		prop0En := h2PropVotes0[i].PQEndorsement()
		r.NotNil(prop0En)
		_, _, equivErr := nodes[i].ctx.SignQCon(nodes[i].candID, 2, 0, qcon.MsgKindProposalVote, prop0En.TimestampNano, [32]byte{0xde, 0xad})
		r.ErrorIs(equivErr, qcon.ErrReservation)

		// Exact retransmit of existing (h=2, r=0, PROPOSAL) succeeds with identical leaf index.
		retransmitDoc, err := qcon.NormalizeVoteDocumentHash(qcon.MsgKindProposalVote, h2PropVotes0[i].Document().(*ConsensusVote).BlockHash())
		r.NoError(err)
		retEn, retransmit, err := nodes[i].ctx.SignQCon(nodes[i].candID, 2, 0, qcon.MsgKindProposalVote, prop0En.TimestampNano, retransmitDoc)
		r.NoError(err)
		r.True(retransmit)
		r.Equal(prop0En.LeafIndex, retEn.LeafIndex)
	}

	// Advance clock to round 1 (> MaxRound=0) of height 2 -> all 24 nodes (with restarted 8) recover liveness & commit height 2!
	runFullHeight(2, h2r0TS.Add(20*time.Second))

	// Verify all 8 restarted nodes promoted to Synchronized() and never reused any pre-restart XMSS leaf.
	for i := 0; i < 8; i++ {
		signer0 := nodes[i].ctx.qconConfig.LocalSigners[0]
		r.True(signer0.PreSignGuard.Synchronized())
		js, err := signer0.PreSignGuard.State(nodes[i].candID)
		r.NoError(err)
		r.Greater(js.NextLeaf, preRestartNextLeaf[i])
	}

	// Continue through height 3 (Stage B) and height 4 (Stage C).
	runFullHeight(3, clk.Now().Add(20*time.Second))
	runFullHeight(4, clk.Now().Add(20*time.Second))

	// Negative fail-closed guard check: unreadable consensus lock must refuse pending-height recovery.
	corruptDBCfg := db.DefaultConfig
	corruptDBCfg.DbPath = t.TempDir() + "/corrupt_lock.db"
	corruptDB := db.NewBoltDB(corruptDBCfg)
	r.NoError(corruptDB.Start(context.Background()))
	defer func() { _ = corruptDB.Stop(context.Background()) }()
	corruptGuard := qcon.NewPreSignGuard(qcon.NewKVStorePreSignStore(corruptDB, "qcon-presign-v1"), mat.candIDs[0])
	synced, serr := corruptGuard.IsSynchronized(mat.candIDs[0], 4)
	r.NoError(serr)
	r.True(synced)
	r.NoError(corruptDB.Put(_eManagerNS, _lockStateKey, []byte("corrupt-lock-record")))
	_, _, _, err := corruptGuard.PreSignReserveAndSign(mat.xmssTrees[0], mat.certs[0].CertID(), 1, 1, 5, 0, qcon.MsgKindProposalVote, 100, [32]byte{1}, mat.domain)
	r.NoError(err)

	// Fake tip=4 (< MaxHeight=5 by 1 block) with corrupted lock must fail startup closed.
	corruptCtx := &rollDPoSCtx{
		chain:      nodes[0].cm, // tip == 4
		eManagerDB: corruptDB,
		qconConfig: &QConConfig{
			QConStageAHeight:    g.QConStageABlockHeight,
			QConDualHeight:      g.QConDualBlockHeight,
			QConPureHeight:      g.QConPureBlockHeight,
			QConDomain:          mat.domain,
			QConAutoSynchronize: true,
			CommitteeProvider:   nodes[0].ctx.qconConfig.CommitteeProvider,
			LocalSigners: []*QConLocalSigner{{
				CandidateID: mat.candIDs[0],
				Certificate: mat.certs[0],
				Signer:      mat.xmssTrees[0],
			}},
		},
	}
	err = corruptCtx.startQCon()
	r.ErrorContains(err, "unreadable consensus lock")
}

type committeeFixtureSR struct {
	guards map[[20]byte]*staking.CandidateGuardRecord
	certs  map[[20]byte][]*staking.StoredSubtreeCert
}

func (f *committeeFixtureSR) Height() (uint64, error) { return 0, nil }

func (f *committeeFixtureSR) State(s interface{}, opts ...protocol.StateOption) (uint64, error) {
	cfg, err := protocol.CreateStateConfig(opts...)
	if err != nil {
		return 0, err
	}
	if cfg.Namespace == state.StakingNamespace && len(cfg.Key) == 21 && cfg.Key[0] == 14 {
		var cid [20]byte
		copy(cid[:], cfg.Key[1:])
		if rec, ok := f.guards[cid]; ok {
			raw, err := rec.Serialize()
			if err != nil {
				return 0, err
			}
			return 0, state.Deserialize(s, raw)
		}
	}
	return 0, errors.Wrap(state.ErrStateNotExist, "not found")
}

type fixtureCertIter struct {
	recs []*staking.StoredSubtreeCert
	idx  int
}

func (it *fixtureCertIter) Size() int { return len(it.recs) }
func (it *fixtureCertIter) Next(o interface{}) ([]byte, error) {
	rec := it.recs[it.idx]
	it.idx++
	raw, err := rec.Serialize()
	if err != nil {
		return nil, err
	}
	if err := state.Deserialize(o, raw); err != nil {
		return nil, err
	}
	var id [20]byte
	return id[:], nil
}

func (f *committeeFixtureSR) States(opts ...protocol.StateOption) (uint64, state.Iterator, error) {
	cfg, err := protocol.CreateStateConfig(opts...)
	if err != nil {
		return 0, nil, err
	}
	if cfg.Namespace == state.StakingNamespace && len(cfg.Key) == 0 && len(cfg.RangeMin) >= 21 && cfg.RangeMin[0] == _stakingSubtreeCertPrefix {
		var cid [20]byte
		copy(cid[:], cfg.RangeMin[1:21])
		recs := f.certs[cid]
		if len(recs) == 0 {
			return 0, nil, errors.Wrap(state.ErrStateNotExist, "no certs")
		}
		return 0, &fixtureCertIter{recs: recs}, nil
	}
	return 0, nil, errors.Wrap(state.ErrStateNotExist, "not found")
}

func (f *committeeFixtureSR) ReadView(string) (protocol.View, error) {
	return nil, errors.New("unsupported")
}

type fixtureForkChain struct {
	tipH uint64
	sr   protocol.StateReader
	ts   time.Time
}

func (f *fixtureForkChain) BlockProposeTime(uint64) (time.Time, error) { return f.ts, nil }
func (f *fixtureForkChain) BlockCommitTime(uint64) (time.Time, error)  { return f.ts, nil }
func (f *fixtureForkChain) TipHeight() uint64                          { return f.tipH }
func (f *fixtureForkChain) TipHash() hash.Hash256                      { return hash.ZeroHash256 }
func (f *fixtureForkChain) StateReader() (protocol.StateReader, error) { return f.sr, nil }
func (f *fixtureForkChain) MintNewBlock(time.Time, crypto.PrivateKey, hash.Hash256) (*block.Block, error) {
	return nil, nil
}

type fixtureChainMgr struct {
	*fixtureForkChain
}

func (m *fixtureChainMgr) Start(context.Context) error          { return nil }
func (m *fixtureChainMgr) Fork(hash.Hash256) (ForkChain, error) { return m.fixtureForkChain, nil }
func (m *fixtureChainMgr) CommitBlock(*block.Block) error       { return nil }
func (m *fixtureChainMgr) ValidateBlock(*block.Block) error     { return nil }

type fixtureStateReaderFactory struct {
	sr protocol.StateReader
}

func (f *fixtureStateReaderFactory) StateReaderAt(uint64, hash.Hash256) (protocol.StateReader, error) {
	return f.sr, nil
}

type fixturePoll struct {
	delegates state.CandidateList
}

type fixtureBlockchain struct {
	blockchain.Blockchain
	id uint32
}

func (b *fixtureBlockchain) ChainID() uint32 { return b.id }

func (p *fixturePoll) CreateGenesisStates(context.Context, protocol.StateManager) error { return nil }
func (p *fixturePoll) CreatePreStates(context.Context, protocol.StateManager) error     { return nil }
func (p *fixturePoll) CreatePostSystemActions(context.Context, protocol.StateReader) ([]action.Envelope, error) {
	return nil, nil
}
func (p *fixturePoll) Handle(context.Context, action.Envelope, protocol.StateManager) (*action.Receipt, error) {
	return nil, nil
}
func (p *fixturePoll) Validate(context.Context, action.Envelope, protocol.StateReader) error {
	return nil
}
func (p *fixturePoll) CalculateCandidatesByHeight(context.Context, protocol.StateReader, uint64) (state.CandidateList, error) {
	return p.delegates, nil
}
func (p *fixturePoll) Delegates(context.Context, protocol.StateReader) (state.CandidateList, error) {
	return p.delegates, nil
}
func (p *fixturePoll) NextDelegates(context.Context, protocol.StateReader) (state.CandidateList, error) {
	return p.delegates, nil
}
func (p *fixturePoll) Candidates(context.Context, protocol.StateReader) (state.CandidateList, error) {
	return p.delegates, nil
}
func (p *fixturePoll) NextCandidates(context.Context, protocol.StateReader) (state.CandidateList, error) {
	return p.delegates, nil
}
func (p *fixturePoll) CalculateUnproductiveDelegates(context.Context, protocol.StateReader) (map[string]uint64, error) {
	return map[string]uint64{}, nil
}
func (p *fixturePoll) ReadState(context.Context, protocol.StateReader, []byte, ...[]byte) ([]byte, uint64, error) {
	return nil, 0, nil
}
func (p *fixturePoll) Register(r *protocol.Registry) error      { return r.Register("poll", p) }
func (p *fixturePoll) ForceRegister(r *protocol.Registry) error { return r.ForceRegister("poll", p) }
func (p *fixturePoll) Name() string                             { return "poll" }

func TestQConCommitteePartialReadinessCertFilteringAndBoundedCache(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	g.Timestamp = rlGenesisTS
	g.NumDelegates = 24
	g.NumCandidateDelegates = 24
	g.NumSubEpochs = 1 // epoch size = 24 blocks
	g.QConStageABlockHeight = 1
	g.QConDualBlockHeight = 2
	rp := rolldpos.NewProtocol(24, 24, 1)

	var (
		delegates state.CandidateList
		guards    = make(map[[20]byte]*staking.CandidateGuardRecord)
		certs     = make(map[[20]byte][]*staking.StoredSubtreeCert)
		domain    = qcon.QConDomain(blockchain.DefaultConfig.ID, g.Hash())
	)
	for i := 0; i < 24; i++ {
		ec := identityset.PrivateKey(i)
		addr := ec.PublicKey().Address()
		delegates = append(delegates, &state.Candidate{
			Address:       addr.String(),
			Identity:      addr.String(),
			Votes:         big.NewInt(100),
			RewardAddress: addr.String(),
		})
		if i == 23 {
			// Seat 23 intentionally lacks any CandidateGuard record (`ErrStateNotExist`).
			continue
		}
		var cid [20]byte
		copy(cid[:], addr.Bytes())
		rootSK, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{byte(i + 1)}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
		r.NoError(err)
		subSK, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{byte(i + 51)}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
		r.NoError(err)
		guard := candguard.Guard{
			Generation:         2,
			RootAlgID:          pqcrypto.AlgSLHDSA192s,
			RootPubKey:         rootSK.PublicKey().Bytes(),
			SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
			ConsensusSubRootPK: subSK.PublicKey().Bytes(),
			MinSubtreeSeqFloor: 5,
		}
		guards[cid] = &staking.CandidateGuardRecord{Guard: guard}

		// Attach 1 valid cert + 2 stale/expired/floor-rejected certs to seat 0; valid cert to seats 1..22.
		makeStored := func(gen, seq, startEp, endEp uint64, badSig bool) *staking.StoredSubtreeCert {
			var xmPK [52]byte
			binary.BigEndian.PutUint32(xmPK[:4], xmss.OID_XMSS_SHA2_16_192)
			h := sha256.Sum256(binary.BigEndian.AppendUint64(append([]byte{byte(i)}, cid[:]...), seq))
			copy(xmPK[4:], h[:])
			rawCert := qcon.SubtreeCert{
				Version:      1,
				SignerRole:   qcon.SignerRoleSubroot,
				SubtreeAlgID: uint32(pqcrypto.AlgXMSS16_192),
				CandidateID:  cid,
				Generation:   gen,
				SubtreeSeq:   seq,
				StartEpoch:   startEp,
				EndEpoch:     endEp,
				XMSSPubKey:   xmPK,
			}
			iss, err := qcon.IssueSubtreeCert(domain, rawCert, subSK)
			r.NoError(err)
			raw, err := iss.MarshalBinary()
			r.NoError(err)
			if badSig {
				raw[len(raw)-1] ^= 0xff
			}
			return &staking.StoredSubtreeCert{StoredSubtreeCert: candguard.StoredSubtreeCert{Certificate: raw}}
		}

		var seatCerts []*staking.StoredSubtreeCert
		if i == 0 {
			seatCerts = append(seatCerts,
				makeStored(1, 5, 1, 8, false),   // stale generation
				makeStored(2, 4, 1, 8, false),   // below MinSubtreeSeqFloor=5
				makeStored(2, 5, 2, 8, false),   // not valid for epoch 1
				makeStored(2, 6, 1, 8, true),    // invalid SLH-DSA signature
				makeStored(2, 7, 1, 8, false),   // VALID for epochs 1..8
				makeStored(2, 8, 9, 16, false),  // VALID for epochs 9..16
				makeStored(2, 9, 17, 20, false), // VALID for epochs 17..20
			)
		} else {
			seatCerts = append(seatCerts,
				makeStored(2, 5, 1, 8, false),
				makeStored(2, 6, 9, 16, false),
				makeStored(2, 7, 17, 20, false),
			)
		}
		certs[cid] = seatCerts
	}

	sr := &committeeFixtureSR{guards: guards, certs: certs}
	// Fake chain tip at epoch 19 boundary (all certs span epoch 1..20 -> validates unbounded epoch loop cleanly).
	fork := &fixtureForkChain{tipH: 0, sr: sr}
	cm := &fixtureChainMgr{fixtureForkChain: fork}

	provider := NewStateCommitteeProvider(StateCommitteeConfig{
		Chain:              &fixtureBlockchain{id: blockchain.DefaultConfig.ID},
		StateReaderFactory: &fixtureStateReaderFactory{sr: sr},
		ChainMgr:           cm,
		RollDPoSProtocol:   rp,
		PollProtocol:       &fixturePoll{delegates: delegates},
		Genesis:            g,
		BlockIntervalFunc:  func(uint64) time.Duration { return g.BlockInterval },
	})

	// Epoch 1 (height 1): tipH=0 -> freezes epoch 1 cleanly even with seat 23 unguarded!
	snap1, err := provider(1)
	r.NoError(err)
	r.Len(snap1.Members, 24)
	r.NoError(snap1.Validate())
	r.Nil(snap1.Members[23].Guard)
	r.False(snap1.Members[23].HasValidConsensusKey())
	// Seat 0 keeps ONLY cert seq=7 (eligible for gen=2, floor=5, epoch=1, valid sig); stale/expired/bad-sig certs were filtered!
	r.Len(snap1.Members[0].SubtreeCerts, 1)
	r.Equal(uint64(7), snap1.Members[0].SubtreeCerts[0].SubtreeSeq)

	// Calling provider over 20 distinct epochs (>= _maxFrozenEpochCache=16) succeeds without unbounded growth.
	for ep := uint64(1); ep <= 20; ep++ {
		h := (ep-1)*24 + 1
		fork.tipH = h - 1
		s, err := provider(h)
		r.NoError(err)
		r.Equal(ep, s.Epoch)
		r.NoError(s.Validate())
	}

	// Local signer targeting an unguarded committee seat must fail cleanly without nil-Guard panic.
	unguardedSeat := snap1.Members[23].CandidateID
	localGuard := qcon.NewPreSignGuard(qcon.NewMemPreSignStore(), unguardedSeat)
	ok, err := localGuard.IsSynchronized(unguardedSeat, 1)
	r.NoError(err)
	r.True(ok)
	testCtx := &rollDPoSCtx{
		qconConfig: &QConConfig{
			QConStageAHeight:  g.QConStageABlockHeight,
			QConDualHeight:    g.QConDualBlockHeight,
			QConPureHeight:    g.QConPureBlockHeight,
			QConDomain:        domain,
			CommitteeProvider: provider,
			LocalSigners: []*QConLocalSigner{{
				CandidateID:  unguardedSeat,
				PreSignGuard: localGuard,
				ResumeHeight: 2,
			}},
		},
	}
	fork.tipH = 1
	_, _, signErr := testCtx.SignQCon(unguardedSeat, 2, 0, qcon.MsgKindProposalVote, 100, [32]byte{0xab})
	r.ErrorIs(signErr, qcon.ErrInvalid)
}

func TestRoundCalculatorRefreshesOnMidEpochQConDualTransition(t *testing.T) {
	r := require.New(t)
	rp := rolldpos.NewProtocol(24, 24, 1) // epoch 1: [1..24], epoch 2: [25..48]
	blkTime := time.Unix(rlGenesisTS, 0).UTC()
	fork := &fixtureForkChain{tipH: 0, ts: blkTime}

	preDual := make([]string, 24)
	atDualBoundary := make([]string, 24)
	epoch2 := make([]string, 24)
	for i := 0; i < 24; i++ {
		preDual[i] = identityset.Address(i).String()
		atDualBoundary[i] = identityset.Address((i + 7) % 24).String()
		epoch2[i] = identityset.Address((i + 13) % 24).String()
	}

	activeSet := func(epoch uint64) []string {
		if epoch >= 2 {
			return epoch2
		}
		if fork.tipH >= 9 {
			return atDualBoundary
		}
		return preDual
	}
	rc := &roundCalculator{
		chain: fork,
		rp:    rp,
		delegatesByEpochFunc: func(epoch uint64, _ []byte) ([]string, error) {
			return activeSet(epoch), nil
		},
		proposersByEpochFunc: func(epoch uint64, _ []byte) ([]string, error) {
			return activeSet(epoch), nil
		},
		qconEnabled:    true,
		qconDualHeight: 10,
		qconPureHeight: math.MaxUint64,
	}

	now := blkTime.Add(2 * time.Second)
	round, err := rc.NewRound(1, 5*time.Second, now, nil)
	r.NoError(err)
	r.False(round.qconMode)
	r.Equal(preDual, round.Delegates())
	r.Equal(preDual, round.Proposers())

	// Mid-epoch pre-Dual height 9 keeps initial epoch 1 list.
	fork.tipH = 8
	now = blkTime.Add(2 * time.Second)
	round, err = rc.UpdateRound(round, 9, 5*time.Second, now, 0)
	r.NoError(err)
	r.False(round.qconMode)
	r.Equal(preDual, round.Delegates())

	// Crossing into QConDualHeight = 10 at tip 9 refreshes continuous node's delegates/proposers
	// to match restarted nodes and the frozen transition snapshot.
	fork.tipH = 9
	round, err = rc.UpdateRound(round, 10, 5*time.Second, now, 0)
	r.NoError(err)
	r.True(round.qconMode)
	r.Equal(atDualBoundary, round.Delegates())
	r.Equal(atDualBoundary, round.Proposers())
	r.Equal(atDualBoundary[10%24], round.Proposer())

	// Even if a subsequent height in the same epoch advances without further epoch boundary,
	// continuous node preserves the transition list for the remainder of epoch 1.
	fork.tipH = 10
	round, err = rc.UpdateRound(round, 11, 5*time.Second, now, 0)
	r.NoError(err)
	r.True(round.qconMode)
	r.Equal(atDualBoundary, round.Delegates())
	r.Equal(atDualBoundary[11%24], round.Proposer())

	// Crossing epoch 2 boundary (25) updates to epoch 2 delegates cleanly.
	fork.tipH = 24
	round, err = rc.UpdateRound(round, 25, 5*time.Second, now, 0)
	r.NoError(err)
	r.Equal(uint64(2), round.EpochNum())
	r.Equal(epoch2, round.Delegates())
	r.Equal(epoch2[25%24], round.Proposer())
}

type qconHeaderChainMgr struct {
	*fixtureChainMgr
}

func (c *qconHeaderChainMgr) BlockHeaderByHeight(uint64) (*block.Header, error) {
	return &block.Header{}, nil
}

func TestQConDeterministicRoundTimestampBinding(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	g.Timestamp = rlGenesisTS
	g.Blockchain.BlockInterval = 20 * time.Second
	g.TimeBasedRotation = true
	g.NumDelegates = 24
	g.NumCandidateDelegates = 24
	g.NumSubEpochs = 1
	g.QConStageABlockHeight = 1
	g.QConDualBlockHeight = 2
	g.QConPureBlockHeight = 4

	domain := qcon.QConDomain(1, g.Hash())
	xmssSeed := bytes.Repeat([]byte{0x31}, 3*xmss.N)
	xmssTree, err := xmss.GenerateTreeParallel(xmssSeed[:xmss.N], xmssSeed[xmss.N:2*xmss.N], xmssSeed[2*xmss.N:], 16, 0)
	r.NoError(err)
	defer xmssTree.Close()

	rootSeed := bytes.Repeat([]byte{0x71}, signer.SeedSize(pqcrypto.AlgSLHDSA192s))
	rootSK, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, rootSeed)
	r.NoError(err)
	subSeed := bytes.Repeat([]byte{0x11}, signer.SeedSize(pqcrypto.AlgSLHDSA192s))
	subSK, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, subSeed)
	r.NoError(err)

	delegates := make([]string, 24)
	members := make([]qcon.CommitteeMember, 24)
	var cert0, cert1 *qcon.SubtreeCert
	var subSK1 *signer.PrivateKey
	for i := 0; i < 24; i++ {
		ec := identityset.PrivateKey(i)
		delegates[i] = ec.PublicKey().Address().String()
		var op, cid [20]byte
		copy(op[:], ec.PublicKey().Address().Bytes())
		cid = op
		cid[0] ^= 0xff

		rawCert := qcon.SubtreeCert{
			Version:      1,
			SignerRole:   qcon.SignerRoleSubroot,
			SubtreeAlgID: uint32(pqcrypto.AlgXMSS16_192),
			CandidateID:  cid,
			Generation:   1,
			SubtreeSeq:   1,
			StartEpoch:   1,
			EndEpoch:     8,
		}
		var memberSubSK *signer.PrivateKey
		if i == 0 {
			copy(rawCert.XMSSPubKey[:], xmssTree.PublicKeyBytes())
			memberSubSK = subSK
		} else if i == 1 {
			copy(rawCert.XMSSPubKey[:], xmssTree.PublicKeyBytes())
			mSeed := bytes.Repeat([]byte{byte(i + 100)}, signer.SeedSize(pqcrypto.AlgSLHDSA192s))
			subSK1, err = signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, mSeed)
			r.NoError(err)
			memberSubSK = subSK1
		} else {
			binary.BigEndian.PutUint32(rawCert.XMSSPubKey[:4], xmss.OID_XMSS_SHA2_16_192)
			rawCert.XMSSPubKey[4] = byte(i + 1)
			mSeed := bytes.Repeat([]byte{byte(i + 100)}, signer.SeedSize(pqcrypto.AlgSLHDSA192s))
			memberSubSK, err = signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, mSeed)
			r.NoError(err)
		}
		cert, err := qcon.IssueSubtreeCert(domain, rawCert, memberSubSK)
		r.NoError(err)
		if i == 0 {
			cert0 = cert
		} else if i == 1 {
			cert1 = cert
		}
		guard := &candguard.Guard{
			Generation:         1,
			RootAlgID:          pqcrypto.AlgSLHDSA192s,
			RootPubKey:         rootSK.PublicKey().Bytes(),
			SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
			ConsensusSubRootPK: memberSubSK.PublicKey().Bytes(),
			MinSubtreeSeqFloor: 1,
		}
		members[i] = qcon.CommitteeMember{
			CandidateID:  cid,
			OperatorAddr: op,
			ECDSAPubKey:  ec.PublicKey(),
			Guard:        guard,
			SubtreeCerts: []*qcon.SubtreeCert{cert},
		}
	}

	rp := rolldpos.NewProtocol(24, 24, 1)
	genesisTime := time.Unix(rlGenesisTS, 0).UTC()
	fork := &fixtureForkChain{tipH: 1, ts: genesisTime}
	cm := &qconHeaderChainMgr{fixtureChainMgr: &fixtureChainMgr{fixtureForkChain: fork}}

	consensusCfg := DefaultConfig
	consensusCfg.ConsensusDBPath = t.TempDir() + "/q1_consensus.db"
	consensusCfg.FSM.AcceptBlockTTL = 8 * time.Second
	consensusCfg.FSM.AcceptProposalEndorsementTTL = 4 * time.Second
	consensusCfg.FSM.AcceptLockEndorsementTTL = 4 * time.Second
	consensusCfg.FSM.CommitTTL = 4 * time.Second
	fsmCfg := consensusfsm.NewConsensusConfig(consensusCfg.FSM, consensusfsm.DefaultDardanellesUpgradeConfig, consensusfsm.DefaultWakeUpgradeConfig, g, consensusCfg.Delay)

	dbCfg := db.DefaultConfig
	dbCfg.DbPath = t.TempDir() + "/q1_mgr.db"
	kv := db.NewBoltDB(dbCfg)
	r.NoError(kv.Start(context.Background()))
	defer func() { _ = kv.Stop(context.Background()) }()

	rc := &roundCalculator{
		chain:             cm,
		timeBasedRotation: true,
		rp:                rp,
		beringHeight:      g.BeringBlockHeight,
		delegatesByEpochFunc: func(uint64, []byte) ([]string, error) {
			return append([]string(nil), delegates...), nil
		},
		proposersByEpochFunc: func(uint64, []byte) ([]string, error) {
			return append([]string(nil), delegates...), nil
		},
		qconEnabled:    true,
		qconDualHeight: g.QConDualBlockHeight,
		qconPureHeight: g.QConPureBlockHeight,
		stageOffsetFn: func(h uint64, topic ConsensusVoteTopic) (time.Duration, bool) {
			switch topic {
			case PROPOSAL:
				return fsmCfg.AcceptBlockTTL(h), true
			case LOCK:
				return fsmCfg.AcceptBlockTTL(h) + fsmCfg.AcceptProposalEndorsementTTL(h), true
			case COMMIT:
				return fsmCfg.AcceptBlockTTL(h) + fsmCfg.AcceptProposalEndorsementTTL(h) + fsmCfg.AcceptLockEndorsementTTL(h), true
			default:
				return 0, false
			}
		},
	}

	snapFor := func(h uint64) *qcon.CommitteeSnapshot {
		ep := rp.GetEpochNum(h)
		return &qcon.CommitteeSnapshot{
			Epoch:       ep,
			StartHeight: rp.GetEpochHeight(ep),
			EndHeight:   rp.GetEpochLastBlockHeight(ep),
			Members:     members,
			RoundInfo: func(rh, tsNano uint64) (uint32, [20]byte, error) {
				ts := time.Unix(0, int64(tsNano)).UTC()
				rnd, _, err := rc.RoundInfo(rh, fsmCfg.BlockInterval(rh), ts)
				if err != nil {
					return 0, [20]byte{}, err
				}
				op, err := rc.calculateProposer(rh, rnd, delegates)
				if err != nil {
					return 0, [20]byte{}, err
				}
				for j, d := range delegates {
					if d == op {
						return rnd, members[j].CandidateID, nil
					}
				}
				return 0, [20]byte{}, qcon.ErrInvalid
			},
		}
	}

	preSignGuard := qcon.NewPreSignGuard(qcon.NewKVStorePreSignStore(kv, "qcon-presign-v1"), members[0].CandidateID)
	ok, err := preSignGuard.IsSynchronized(members[0].CandidateID, 1)
	r.NoError(err)
	r.True(ok)

	ctx := &rollDPoSCtx{
		ConsensusConfig: fsmCfg,
		roundCalc:       rc,
		chain:           cm,
		eManagerDB:      kv,
	}
	WithQConConfig(QConConfig{
		QConStageAHeight: g.QConStageABlockHeight,
		QConDualHeight:   g.QConDualBlockHeight,
		QConPureHeight:   g.QConPureBlockHeight,
		QConDomain:       domain,
		CommitteeProvider: func(h uint64) (*qcon.CommitteeSnapshot, error) {
			return snapFor(h), nil
		},
		LocalSigners: []*QConLocalSigner{{
			CandidateID:  members[0].CandidateID,
			Certificate:  cert0,
			Signer:       xmssTree,
			PreSignGuard: preSignGuard,
			ResumeHeight: 2,
		}},
	})(ctx)
	r.NoError(ctx.qconConfig.validate())

	signVote := func(h uint64, round uint32, topic ConsensusVoteTopic, ts time.Time, ecKey crypto.PrivateKey) *EndorsedConsensusMessage {
		kind, err := qconTopicToMsgKind(topic)
		r.NoError(err)
		vote := NewConsensusVoteWithRound(nil, topic, round)
		var clEn *endorsement.Endorsement
		if !ctx.qconPure(h) && ecKey != nil {
			ens, err := endorsement.Endorse(vote, ts, ecKey)
			r.NoError(err)
			clEn = ens[0]
		}
		pqEn, _, err := ctx.SignQCon(members[0].CandidateID, h, round, kind, uint64(ts.UnixNano()), qcon.NilDocumentHash)
		r.NoError(err)
		return NewEndorsedConsensusMessageWithQCon(h, round, vote, clEn, &pqEn)
	}
	// forgeRemoteVote signs directly as remote member 1 (bypassing PreSignGuard dedup)
	// so verification rejects tampered (round, timestampNano) equivocation attempts.
	forgeRemoteVote := func(h uint64, round uint32, topic ConsensusVoteTopic, ts time.Time, ecKey crypto.PrivateKey) *EndorsedConsensusMessage {
		kind, err := qconTopicToMsgKind(topic)
		r.NoError(err)
		vote := NewConsensusVoteWithRound(nil, topic, round)
		var clEn *endorsement.Endorsement
		if !ctx.qconPure(h) && ecKey != nil {
			ens, err := endorsement.Endorse(vote, ts, ecKey)
			r.NoError(err)
			clEn = ens[0]
		}
		tsNano := uint64(ts.UnixNano())
		msg, err := qcon.VoteMsgTranscript(domain, cert1.CertID(), h, round, kind, tsNano, qcon.NilDocumentHash)
		r.NoError(err)
		leaf, sig, err := xmssTree.SignNext(msg)
		r.NoError(err)
		pqEn := qcon.EndorsementV2{
			CandidateID: members[1].CandidateID,
			HeaderSigV2: qcon.HeaderSigV2{
				CertID:        cert1.CertID(),
				SubtreeSeq:    1,
				LeafIndex:     leaf,
				TimestampNano: tsNano,
			},
		}
		copy(pqEn.XMSSSignature[:], sig)
		return NewEndorsedConsensusMessageWithQCon(h, round, vote, clEn, &pqEn)
	}

	// Height 2 (Stage B), round 0 starts at genesisTime + 20s.
	roundStart := genesisTime.Add(20 * time.Second)
	propTS := roundStart.Add(8 * time.Second)
	lockTS := roundStart.Add(12 * time.Second)

	ec0 := identityset.PrivateKey(0)
	ec1 := identityset.PrivateKey(1)
	roundCtx2, err := rc.NewRound(2, 20*time.Second, roundStart, nil)
	r.NoError(err)
	ctx.round = roundCtx2

	// Valid deterministic Stage B PROPOSAL vote passes CheckVoteEndorserMsg and AddVoteEndorsementQCon.
	validStageB := signVote(2, 0, PROPOSAL, propTS, ec0)
	r.NoError(ctx.CheckVoteEndorserMsg(validStageB))
	r.NoError(roundCtx2.AddVoteEndorsementQCon(validStageB.Document().(*ConsensusVote), validStageB.Endorsement(), validStageB.PQEndorsement(), false))

	// Shift timestamp by +1ns: passes coarse RoundInfo bucket, but MUST fail deterministic stage-offset check.
	shifted1ns := forgeRemoteVote(2, 0, PROPOSAL, propTS.Add(time.Nanosecond), ec1)
	r.Error(ctx.CheckVoteEndorserMsg(shifted1ns))
	r.Error(roundCtx2.AddVoteEndorsementQCon(shifted1ns.Document().(*ConsensusVote), shifted1ns.Endorsement(), shifted1ns.PQEndorsement(), false))

	// Cross-stage timestamp (LOCK offset on PROPOSAL vote) MUST fail.
	crossStage := forgeRemoteVote(2, 0, PROPOSAL, lockTS, ec1)
	r.Error(ctx.CheckVoteEndorserMsg(crossStage))
	r.Error(roundCtx2.AddVoteEndorsementQCon(crossStage.Document().(*ConsensusVote), crossStage.Endorsement(), crossStage.PQEndorsement(), false))

	// Wrong round (round=1 signed with round=0 timestamp) MUST fail.
	wrongRound := forgeRemoteVote(2, 1, PROPOSAL, propTS, ec1)
	r.Error(ctx.CheckVoteEndorserMsg(wrongRound))
	r.Error(roundCtx2.AddVoteEndorsementQCon(wrongRound.Document().(*ConsensusVote), wrongRound.Endorsement(), wrongRound.PQEndorsement(), false))

	// Huge round delta overflow check in AddVoteEndorsementQCon MUST fail cleanly.
	overflowVote := NewConsensusVoteWithRound(nil, PROPOSAL, math.MaxUint32)
	r.Error(roundCtx2.AddVoteEndorsementQCon(overflowVote, validStageB.Endorsement(), validStageB.PQEndorsement(), false))

	// Height 4 (Stage C): valid deterministic timestamp passes; +1ns shift fails.
	fork.tipH = 3
	roundCtx4, err := rc.NewRound(4, 20*time.Second, roundStart, nil)
	r.NoError(err)
	ctx.round = roundCtx4
	validStageC := signVote(4, 0, PROPOSAL, propTS, nil)
	r.NoError(ctx.CheckVoteEndorserMsg(validStageC))
	r.NoError(roundCtx4.AddVoteEndorsementQCon(validStageC.Document().(*ConsensusVote), nil, validStageC.PQEndorsement(), true))

	shiftedStageC := forgeRemoteVote(4, 0, PROPOSAL, propTS.Add(time.Nanosecond), nil)
	r.Error(ctx.CheckVoteEndorserMsg(shiftedStageC))
	r.Error(roundCtx4.AddVoteEndorsementQCon(shiftedStageC.Document().(*ConsensusVote), nil, shiftedStageC.PQEndorsement(), true))
}

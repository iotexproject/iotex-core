// Copyright (c) 2026 IoTeX Foundation
// Licensed under the Apache License, Version 2.0.

package rolldpos

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/facebookgo/clock"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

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
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/state/factory"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

type qconTestMaterial struct {
	ecKeys    []crypto.PrivateKey
	slhKeys   []*signer.PrivateKey
	xmssTrees []*xmss.RAMTreeSigner
	certs     []*qcon.SubtreeCert
	guards    []*candguard.Guard
	candIDs   [][20]byte
	opAddrs   [][20]byte
	delegates []string
	domain    [32]byte
}

func newQConTestMaterial(t *testing.T, g genesis.Genesis, chainID uint32, withXMSS, distinctCandID bool) *qconTestMaterial {
	t.Helper()
	domain := qcon.QConDomain(chainID, g.Hash())
	m := &qconTestMaterial{
		ecKeys:    make([]crypto.PrivateKey, 24),
		slhKeys:   make([]*signer.PrivateKey, 24),
		xmssTrees: make([]*xmss.RAMTreeSigner, 24),
		certs:     make([]*qcon.SubtreeCert, 24),
		guards:    make([]*candguard.Guard, 24),
		candIDs:   make([][20]byte, 24),
		opAddrs:   make([][20]byte, 24),
		delegates: make([]string, 24),
		domain:    domain,
	}
	for idx := 0; idx < 24; idx++ {
		ec := identityset.PrivateKey(idx)
		m.ecKeys[idx] = ec
		m.delegates[idx] = ec.PublicKey().Address().String()
		copy(m.opAddrs[idx][:], ec.PublicKey().Address().Bytes())
		m.candIDs[idx] = m.opAddrs[idx]
		if distinctCandID {
			m.candIDs[idx][0] ^= 0xff // Distinct CandidateID != OperatorAddr across all validators.
		}

		rootSeed := bytes.Repeat([]byte{byte(idx + 0x81)}, signer.SeedSize(pqcrypto.AlgSLHDSA192s))
		rootSK, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, rootSeed)
		require.NoError(t, err, "validator %d slh root key", idx)
		seed := bytes.Repeat([]byte{byte(idx + 1)}, signer.SeedSize(pqcrypto.AlgSLHDSA192s))
		sk, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, seed)
		require.NoError(t, err, "validator %d slh subroot key", idx)
		m.slhKeys[idx] = sk

		rawCert := qcon.SubtreeCert{
			Version:      1,
			SignerRole:   qcon.SignerRoleSubroot,
			SubtreeAlgID: uint32(pqcrypto.AlgXMSS16_192),
			CandidateID:  m.candIDs[idx],
			Generation:   1,
			SubtreeSeq:   1,
			StartEpoch:   1,
			EndEpoch:     8,
		}
		if withXMSS {
			xmssSeed := bytes.Repeat([]byte{byte(idx + 0x20)}, 3*xmss.N)
			tree, err := xmss.GenerateTreeParallel(xmssSeed[:xmss.N], xmssSeed[xmss.N:2*xmss.N], xmssSeed[2*xmss.N:], 16, 0)
			require.NoError(t, err, "validator %d xmss tree", idx)
			m.xmssTrees[idx] = tree
			copy(rawCert.XMSSPubKey[:], tree.PublicKeyBytes())
		} else {
			binary.BigEndian.PutUint32(rawCert.XMSSPubKey[:4], xmss.OID_XMSS_SHA2_16_192)
			rawCert.XMSSPubKey[4] = byte(idx + 1)
		}

		m.guards[idx] = &candguard.Guard{
			Generation:         1,
			RootAlgID:          pqcrypto.AlgSLHDSA192s,
			RootPubKey:         rootSK.PublicKey().Bytes(),
			SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
			ConsensusSubRootPK: sk.PublicKey().Bytes(),
			MinSubtreeSeqFloor: 1,
		}
		cert, err := qcon.IssueSubtreeCert(domain, rawCert, sk)
		require.NoError(t, err, "validator %d cert", idx)
		m.certs[idx] = cert
	}
	t.Cleanup(func() {
		for _, tr := range m.xmssTrees {
			if tr != nil {
				tr.Close()
			}
		}
	})
	return m
}

type qconClusterNode struct {
	t        *testing.T
	idx      int
	chainCfg blockchain.Config
	fd       filedao.FileDAO
	dao      blockdao.BlockDAO
	chain    blockchain.Blockchain
	sf       factory.Factory
	cm       ChainManager
	rp       *rolldpos.Protocol
	r        *RollDPoS
	ctx      *rollDPoSCtx
	clk      *clock.Mock
	dbPath   string
	candID   [20]byte
}

func makeQConGenesis(delegates []string) genesis.Genesis {
	g := genesis.TestDefault()
	g.Timestamp = rlGenesisTS
	g.Blockchain.BlockInterval = 20 * time.Second
	g.TimeBasedRotation = true
	g.NumDelegates = 24
	g.NumCandidateDelegates = 24
	g.NumSubEpochs = 1
	g.Delegates = nil
	g.QConStageABlockHeight = 2
	g.QConDualBlockHeight = 4
	g.QConPureBlockHeight = 6
	value := unit.ConvertIotxToRau(100000000).String()
	for i := 0; i < 24; i++ {
		g.InitBalanceMap[delegates[i]] = value
		g.Delegates = append(g.Delegates, genesis.Delegate{
			OperatorAddrStr: delegates[i],
			RewardAddrStr:   delegates[i],
			VotesStr:        value,
		})
	}
	return g
}

func buildQConNode(t *testing.T, idx int, g genesis.Genesis, mat *qconTestMaterial, clk *clock.Mock) *qconClusterNode {
	t.Helper()
	cfg := blockchain.DefaultConfig
	testTriePath, err := testutil.PathOfTempFile("qcon_trie")
	require.NoError(t, err)
	testDBPath, err := testutil.PathOfTempFile("qcon_chain")
	require.NoError(t, err)
	eMgrPath := filepath.Join(t.TempDir(), "consensus.db")
	t.Cleanup(func() {
		testutil.CleanupPath(testTriePath)
		testutil.CleanupPath(testDBPath)
	})
	cfg.TrieDBPath = testTriePath
	cfg.ChainDBPath = testDBPath
	cfg.ProducerPrivKey = mat.ecKeys[idx].HexString()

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
	consensusCfg.ConsensusDBPath = eMgrPath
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
	epochCheckpointProvider := func(height uint64, blkHash [32]byte, committee *qcon.CommitteeSnapshot) (*qcon.EpochFinalityCheckpoint, error) {
		nextRoot, err := qcon.NextEpochCommitteeRoot(committee.Members)
		if err != nil {
			return nil, err
		}
		cp := &qcon.EpochFinalityCheckpoint{
			EpochNum:               committee.Epoch,
			TerminalHeight:         committee.EndHeight,
			TerminalBlockHash:      blkHash,
			EpochStateCommitment:   [32]byte{0x42},
			NextEpochCommitteeRoot: nextRoot,
		}
		for i := 0; i < 17; i++ {
			sig, err := qcon.SignEpochFinal(mat.domain, cp, mat.candIDs[i], 1, mat.slhKeys[i])
			if err != nil {
				return nil, err
			}
			cp.Signers = append(cp.Signers, sig)
		}
		sort.Slice(cp.Signers, func(i, j int) bool {
			return bytes.Compare(cp.Signers[i].CandidateID[:], cp.Signers[j].CandidateID[:]) < 0
		})
		return cp, nil
	}

	r, err := NewRollDPoSBuilder().
		SetConfig(builderCfg).
		SetPriKey(mat.ecKeys[idx]).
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
			EpochCheckpointProvider: epochCheckpointProvider,
			LocalSigners: []*QConLocalSigner{{
				CandidateID:  mat.candIDs[idx],
				Certificate:  mat.certs[idx],
				Signer:       mat.xmssTrees[idx],
				ResumeHeight: 1,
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
		idx:      idx,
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
		dbPath:   eMgrPath,
		candID:   mat.candIDs[idx],
	}
}

func TestQConWireE2E24ValidatorsStagesABC(t *testing.T) {
	// Derive deterministic 24-validator keys and XMSS trees.
	baseDelegates := make([]string, 24)
	for i := 0; i < 24; i++ {
		baseDelegates[i] = identityset.Address(i).String()
	}
	g := makeQConGenesis(baseDelegates)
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
		require.NoError(t, err)
		raw, err := proto.Marshal(pb)
		require.NoError(t, err)
		var decodedPb iotextypes.ConsensusMessage
		require.NoError(t, proto.Unmarshal(raw, &decodedPb))
		out := &EndorsedConsensusMessage{}
		require.NoError(t, out.LoadProto(&decodedPb, dst.ctx.BlockDeserializer()))
		return out
	}

	runConsensusHeight := func(t *testing.T, h uint64, ts time.Time) *block.Block {
		t.Helper()
		setClock(clk, ts)
		for _, n := range nodes {
			require.NoError(t, n.ctx.Prepare())
			require.Equal(t, h, n.ctx.Height())
		}

		// Find designated proposer for round 0.
		var (
			propMsg      *EndorsedConsensusMessage
			proposerNode *qconClusterNode
		)
		for _, n := range nodes {
			res, err := n.ctx.Proposal()
			require.NoError(t, err)
			if res != nil {
				require.Nil(t, propMsg, "only one proposer may emit proposal")
				propMsg = res.(*EndorsedConsensusMessage)
				proposerNode = n
			}
		}
		require.NotNil(t, propMsg)
		propBlk := propMsg.Document().(*blockProposal).block
		_, srErr := proposerNode.sf.StateReaderAt(h, propBlk.HashBlock())
		require.NoError(t, srErr, "minted block's speculative StateReaderAt must be keyed by its finalized hash")

		// Deliver proposal via protobuf wire to all 24 nodes and collect PROPOSAL votes.
		propVotes := make([]*EndorsedConsensusMessage, 0, 24)
		for _, n := range nodes {
			delivered := wireRoundtripMsg(t, propMsg, n)
			if n.ctx.qconActive(h) {
				if n.ctx.qconPure(h) {
					require.Nil(t, delivered.Endorsement())
				} else {
					require.NotNil(t, delivered.Endorsement())
				}
				require.NotNil(t, delivered.PQEndorsement())
			} else {
				require.NotNil(t, delivered.Endorsement())
				require.Nil(t, delivered.PQEndorsement())
			}
			require.NoError(t, n.ctx.CheckBlockProposerMsg(delivered))
			res, err := n.ctx.NewProposalEndorsement(delivered)
			require.NoError(t, err)
			msgs := res.([]*EndorsedConsensusMessage)
			require.Len(t, msgs, 1)
			propVotes = append(propVotes, msgs[0])
		}

		// Deliver PROPOSAL votes and collect LOCK votes.
		lockVotes := make([]*EndorsedConsensusMessage, 0, 24)
		for _, n := range nodes {
			var emitted *EndorsedConsensusMessage
			for _, v := range propVotes {
				dv := wireRoundtripMsg(t, v, n)
				require.NoError(t, n.ctx.CheckVoteEndorserMsg(dv))
				res, err := n.ctx.NewLockEndorsement(dv)
				require.NoError(t, err)
				if res != nil && emitted == nil {
					emitted = res.([]*EndorsedConsensusMessage)[0]
				}
			}
			require.NotNil(t, emitted)
			lockVotes = append(lockVotes, emitted)
		}

		// Deliver LOCK votes and collect COMMIT votes.
		commitVotes := make([]*EndorsedConsensusMessage, 0, 24)
		for _, n := range nodes {
			var emitted *EndorsedConsensusMessage
			for _, v := range lockVotes {
				dv := wireRoundtripMsg(t, v, n)
				require.NoError(t, n.ctx.CheckVoteEndorserMsg(dv))
				res, err := n.ctx.NewPreCommitEndorsement(dv)
				require.NoError(t, err)
				if res != nil && emitted == nil {
					emitted = res.([]*EndorsedConsensusMessage)[0]
				}
			}
			require.NotNil(t, emitted)
			commitVotes = append(commitVotes, emitted)
		}

		// Deliver COMMIT votes to all 24 nodes and commit block.
		for _, n := range nodes {
			committed := false
			for _, v := range commitVotes {
				dv := wireRoundtripMsg(t, v, n)
				require.NoError(t, n.ctx.CheckVoteEndorserMsg(dv))
				ok, err := n.ctx.Commit(dv)
				require.NoError(t, err)
				if ok {
					committed = true
					break
				}
			}
			require.True(t, committed, "node %d failed to commit height %d", n.idx, h)
			require.Equal(t, h, n.chain.TipHeight())
		}
		_, err := nodes[0].chain.BlockHeaderByHeight(h)
		require.NoError(t, err)
		_, err = nodes[0].chain.BlockFooterByHeight(h)
		require.NoError(t, err)

		// Re-fetch full finalized block from node 0 via protobuf roundtrip and verify footer/header.
		tipHash := nodes[0].chain.TipHash()
		rawBlock := nodes[0].ctx.round.Block(tipHash[:])
		require.NotNil(t, rawBlock)
		pbBlk := rawBlock.ConvertToBlockPb()
		rawBytes, err := proto.Marshal(pbBlk)
		require.NoError(t, err)
		var wireBlkPb iotextypes.Block
		require.NoError(t, proto.Unmarshal(rawBytes, &wireBlkPb))
		decodedBlk, err := block.NewDeserializer(blockchain.DefaultConfig.EVMNetworkID).FromBlockProto(&wireBlkPb)
		require.NoError(t, err)
		require.NoError(t, nodes[1].r.ValidateBlockFooter(decodedBlk))
		return decodedBlk
	}

	// Height 1 (Pre-fork) & Height 2, 3 (Stage A): classical wire only.
	for h := uint64(1); h <= 3; h++ {
		blk := runConsensusHeight(t, h, time.Unix(rlGenesisTS+int64(h)*20, 0))
		require.True(t, blk.Header.HasClassicalPubKey())
		require.False(t, blk.Header.HasPQSignature())
		require.NotEmpty(t, blk.Footer.Endorsements())
		require.Empty(t, blk.Footer.PQEndorsements())
	}

	// Height 4 (Stage B + PolModeUnlockQuorum recovery): round 0 nil votes unlock -> round 1 commits.
	{
		h := uint64(4)
		r0TS := clk.Now().Add(20 * time.Second)
		r1TS := r0TS.Add(20 * time.Second)
		setClock(clk, r0TS)
		for _, n := range nodes {
			require.NoError(t, n.ctx.Prepare())
		}
		nilVotes := make([]*EndorsedConsensusMessage, 0, 24)
		for _, n := range nodes {
			res, err := n.ctx.NewProposalEndorsement(nil)
			require.NoError(t, err)
			nilVotes = append(nilVotes, res.([]*EndorsedConsensusMessage)[0])
		}
		for _, n := range nodes {
			for _, nv := range nilVotes[:17] {
				dv := wireRoundtripMsg(t, nv, n)
				require.NoError(t, n.ctx.CheckVoteEndorserMsg(dv))
				_, err := n.ctx.NewLockEndorsement(dv)
				require.NoError(t, err)
			}
			require.True(t, n.ctx.round.IsUnlocked())
			require.Len(t, n.ctx.round.ProofOfLock(), 17)
			require.Len(t, n.ctx.round.PQProofOfLock(), 17)
		}

		setClock(clk, r1TS)
		var r1Prop *EndorsedConsensusMessage
		for _, n := range nodes {
			require.NoError(t, n.ctx.Prepare())
			res, err := n.ctx.Proposal()
			require.NoError(t, err)
			if res != nil {
				r1Prop = res.(*EndorsedConsensusMessage)
			}
		}
		require.NotNil(t, r1Prop)
		bp1 := r1Prop.Document().(*blockProposal)
		require.True(t, bp1.hasPol)
		require.Equal(t, uint32(1), bp1.round)
		require.Equal(t, uint32(0), bp1.polRound)
		require.Len(t, bp1.proofOfLock, 17)
		require.Len(t, bp1.pqProofOfLock, 17)

		// Stage B forged POL with valid classical sig from non-PQ member 20 (same count 17, mismatched signers) must fail!
		mismatchedCLPol := append([]*endorsement.Endorsement(nil), bp1.proofOfLock...)
		mismatchedCLPol[0] = nilVotes[20].Endorsement()
		mismatchedStageBProp := NewEndorsedConsensusMessageWithQCon(
			h,
			1,
			newBlockProposalWithQCon(bp1.block, mismatchedCLPol, bp1.pqProofOfLock, bp1.round, bp1.polRound, true),
			r1Prop.Endorsement(),
			r1Prop.PQEndorsement(),
		)
		require.Error(t, nodes[0].ctx.CheckBlockProposerMsg(wireRoundtripMsg(t, mismatchedStageBProp, nodes[0])))

		r1PropVotes := make([]*EndorsedConsensusMessage, 0, 24)
		for _, n := range nodes {
			delivered := wireRoundtripMsg(t, r1Prop, n)
			require.NoError(t, n.ctx.CheckBlockProposerMsg(delivered))
			res, err := n.ctx.NewProposalEndorsement(delivered)
			require.NoError(t, err)
			r1PropVotes = append(r1PropVotes, res.([]*EndorsedConsensusMessage)[0])
		}
		r1LockVotes := make([]*EndorsedConsensusMessage, 0, 24)
		for _, n := range nodes {
			var emitted *EndorsedConsensusMessage
			for _, v := range r1PropVotes {
				dv := wireRoundtripMsg(t, v, n)
				require.NoError(t, n.ctx.CheckVoteEndorserMsg(dv))
				res, err := n.ctx.NewLockEndorsement(dv)
				require.NoError(t, err)
				if res != nil && emitted == nil {
					emitted = res.([]*EndorsedConsensusMessage)[0]
				}
			}
			require.NotNil(t, emitted)
			r1LockVotes = append(r1LockVotes, emitted)
		}
		r1CommitVotes := make([]*EndorsedConsensusMessage, 0, 24)
		for _, n := range nodes {
			var emitted *EndorsedConsensusMessage
			for _, v := range r1LockVotes {
				dv := wireRoundtripMsg(t, v, n)
				require.NoError(t, n.ctx.CheckVoteEndorserMsg(dv))
				res, err := n.ctx.NewPreCommitEndorsement(dv)
				require.NoError(t, err)
				if res != nil && emitted == nil {
					emitted = res.([]*EndorsedConsensusMessage)[0]
				}
			}
			require.NotNil(t, emitted)
			r1CommitVotes = append(r1CommitVotes, emitted)
		}

		// Verify Stage B cross-round COMMIT retransmission via PreCommitEndorsement preserves round + PQ + classical endorsement.
		dvOwn := wireRoundtripMsg(t, r1CommitVotes[0], nodes[0])
		require.NoError(t, nodes[0].ctx.CheckVoteEndorserMsg(dvOwn))
		okPre, err := nodes[0].ctx.Commit(dvOwn)
		require.NoError(t, err)
		require.False(t, okPre)
		r2TS := r1TS.Add(20 * time.Second)
		setClock(clk, r2TS)
		for _, n := range nodes {
			require.NoError(t, n.ctx.Prepare())
		}
		retStageB := nodes[0].ctx.PreCommitEndorsement()
		require.NotNil(t, retStageB)
		retMsgsB := retStageB.([]*EndorsedConsensusMessage)
		require.Len(t, retMsgsB, 1)
		require.Equal(t, uint32(1), retMsgsB[0].Round())
		require.Equal(t, uint32(1), retMsgsB[0].Document().(*ConsensusVote).Round())
		require.NotNil(t, retMsgsB[0].Endorsement())
		require.NotNil(t, retMsgsB[0].PQEndorsement())
		deliveredRetB := wireRoundtripMsg(t, retMsgsB[0], nodes[1])
		require.NoError(t, nodes[1].ctx.CheckVoteEndorserMsg(deliveredRetB))
		retEvtsB := nodes[1].ctx.NewConsensusEvent("E_BROADCAST_PRECOMMIT_ENDORSEMENT", retMsgsB)
		require.Len(t, retEvtsB, 1)
		require.Equal(t, uint32(1), retEvtsB[0].Round())
		require.False(t, nodes[1].ctx.IsStaleEvent(retEvtsB[0]))

		for _, n := range nodes {
			committed := false
			for _, v := range r1CommitVotes {
				dv := wireRoundtripMsg(t, v, n)
				require.NoError(t, n.ctx.CheckVoteEndorserMsg(dv))
				ok, err := n.ctx.Commit(dv)
				require.NoError(t, err)
				if ok {
					committed = true
					break
				}
			}
			require.True(t, committed)
			require.Equal(t, h, n.chain.TipHeight())
		}
		tipHash := nodes[0].chain.TipHash()
		rawBlock := nodes[0].ctx.round.Block(tipHash[:])
		require.NotNil(t, rawBlock)
		require.True(t, rawBlock.Header.HasClassicalPubKey())
		require.True(t, rawBlock.Header.HasPQSignature())
		require.GreaterOrEqual(t, len(rawBlock.Footer.Endorsements()), 17)
		require.GreaterOrEqual(t, len(rawBlock.Footer.PQEndorsements()), 17)

		// Forged Stage B block missing classical signature or PQ signature must fail footer validation.
		badNoCl := *rawBlock
		badNoCl.Header.ClearClassicalSignature()
		require.Error(t, nodes[1].r.ValidateBlockFooter(&badNoCl))

		badNoPQPb := rawBlock.ConvertToBlockPb()
		badNoPQPb.Header.PqSignature = nil
		badNoPQPb.Header.ProducerCandidateID = nil
		badNoPQBlk, err := block.NewDeserializer(blockchain.DefaultConfig.EVMNetworkID).FromBlockProto(badNoPQPb)
		require.NoError(t, err)
		require.Error(t, nodes[1].r.ValidateBlockFooter(badNoPQBlk))
	}

	// Height 5 (Stage B + PolModeLockQuorum recovery): round 0 locks -> round 1 re-proposes with POL and commits.
	{
		h := uint64(5)
		r0TS := clk.Now().Add(20 * time.Second)
		r1TS := r0TS.Add(20 * time.Second)

		setClock(clk, r0TS)
		var r0Prop *EndorsedConsensusMessage
		for _, n := range nodes {
			require.NoError(t, n.ctx.Prepare())
			res, err := n.ctx.Proposal()
			require.NoError(t, err)
			if res != nil {
				r0Prop = res.(*EndorsedConsensusMessage)
			}
		}
		require.NotNil(t, r0Prop)
		propVotes := make([]*EndorsedConsensusMessage, 0, 24)
		for _, n := range nodes {
			delivered := wireRoundtripMsg(t, r0Prop, n)
			require.NoError(t, n.ctx.CheckBlockProposerMsg(delivered))
			res, err := n.ctx.NewProposalEndorsement(delivered)
			require.NoError(t, err)
			propVotes = append(propVotes, res.([]*EndorsedConsensusMessage)[0])
		}
		for _, n := range nodes {
			for _, v := range propVotes[:17] {
				dv := wireRoundtripMsg(t, v, n)
				require.NoError(t, n.ctx.CheckVoteEndorserMsg(dv))
				_, err := n.ctx.NewLockEndorsement(dv)
				require.NoError(t, err)
			}
			require.True(t, n.ctx.round.IsLocked())
			require.Len(t, n.ctx.round.ProofOfLock(), 17)
			require.Len(t, n.ctx.round.PQProofOfLock(), 17)
		}

		// Round 1: proposer emits Stage B PolModeLockQuorum; all 24 validators accept and commit it.
		setClock(clk, r1TS)
		var r1Prop *EndorsedConsensusMessage
		for _, n := range nodes {
			require.NoError(t, n.ctx.Prepare())
			res, err := n.ctx.Proposal()
			require.NoError(t, err)
			if res != nil {
				r1Prop = res.(*EndorsedConsensusMessage)
			}
		}
		require.NotNil(t, r1Prop)
		bp1 := r1Prop.Document().(*blockProposal)
		require.True(t, bp1.hasPol)
		require.Equal(t, uint32(1), bp1.round)
		require.Equal(t, uint32(0), bp1.polRound)
		require.Len(t, bp1.proofOfLock, 17)
		require.Len(t, bp1.pqProofOfLock, 17)

		// Stage B forged POL with valid classical sig from non-PQ member 20 (same count 17, mismatched signers) must fail!
		mismatchedCLPol := append([]*endorsement.Endorsement(nil), bp1.proofOfLock...)
		mismatchedCLPol[0] = propVotes[20].Endorsement()
		mismatchedStageBProp := NewEndorsedConsensusMessageWithQCon(
			h,
			1,
			newBlockProposalWithQCon(bp1.block, mismatchedCLPol, bp1.pqProofOfLock, bp1.round, bp1.polRound, true),
			r1Prop.Endorsement(),
			r1Prop.PQEndorsement(),
		)
		require.Error(t, nodes[0].ctx.CheckBlockProposerMsg(wireRoundtripMsg(t, mismatchedStageBProp, nodes[0])))

		r1PropVotes := make([]*EndorsedConsensusMessage, 0, 24)
		for _, n := range nodes {
			delivered := wireRoundtripMsg(t, r1Prop, n)
			require.NoError(t, n.ctx.CheckBlockProposerMsg(delivered))
			res, err := n.ctx.NewProposalEndorsement(delivered)
			require.NoError(t, err)
			r1PropVotes = append(r1PropVotes, res.([]*EndorsedConsensusMessage)[0])
		}
		r1LockVotes := make([]*EndorsedConsensusMessage, 0, 24)
		for _, n := range nodes {
			var emitted *EndorsedConsensusMessage
			for _, v := range r1PropVotes {
				dv := wireRoundtripMsg(t, v, n)
				require.NoError(t, n.ctx.CheckVoteEndorserMsg(dv))
				res, err := n.ctx.NewLockEndorsement(dv)
				require.NoError(t, err)
				if res != nil && emitted == nil {
					emitted = res.([]*EndorsedConsensusMessage)[0]
				}
			}
			require.NotNil(t, emitted)
			r1LockVotes = append(r1LockVotes, emitted)
		}
		r1CommitVotes := make([]*EndorsedConsensusMessage, 0, 24)
		for _, n := range nodes {
			var emitted *EndorsedConsensusMessage
			for _, v := range r1LockVotes {
				dv := wireRoundtripMsg(t, v, n)
				require.NoError(t, n.ctx.CheckVoteEndorserMsg(dv))
				res, err := n.ctx.NewPreCommitEndorsement(dv)
				require.NoError(t, err)
				if res != nil && emitted == nil {
					emitted = res.([]*EndorsedConsensusMessage)[0]
				}
			}
			require.NotNil(t, emitted)
			r1CommitVotes = append(r1CommitVotes, emitted)
		}

		// Verify Stage B cross-round COMMIT retransmission via PreCommitEndorsement preserves round + PQ + classical endorsement.
		dvOwn := wireRoundtripMsg(t, r1CommitVotes[0], nodes[0])
		require.NoError(t, nodes[0].ctx.CheckVoteEndorserMsg(dvOwn))
		okPre, err := nodes[0].ctx.Commit(dvOwn)
		require.NoError(t, err)
		require.False(t, okPre)
		r2TS := r1TS.Add(20 * time.Second)
		setClock(clk, r2TS)
		for _, n := range nodes {
			require.NoError(t, n.ctx.Prepare())
		}
		retStageB := nodes[0].ctx.PreCommitEndorsement()
		require.NotNil(t, retStageB)
		retMsgsB := retStageB.([]*EndorsedConsensusMessage)
		require.Len(t, retMsgsB, 1)
		require.Equal(t, uint32(1), retMsgsB[0].Round())
		require.Equal(t, uint32(1), retMsgsB[0].Document().(*ConsensusVote).Round())
		require.NotNil(t, retMsgsB[0].Endorsement())
		require.NotNil(t, retMsgsB[0].PQEndorsement())
		deliveredRetB := wireRoundtripMsg(t, retMsgsB[0], nodes[1])
		require.NoError(t, nodes[1].ctx.CheckVoteEndorserMsg(deliveredRetB))
		retEvtsB := nodes[1].ctx.NewConsensusEvent("E_BROADCAST_PRECOMMIT_ENDORSEMENT", retMsgsB)
		require.Len(t, retEvtsB, 1)
		require.Equal(t, uint32(1), retEvtsB[0].Round())
		require.False(t, nodes[1].ctx.IsStaleEvent(retEvtsB[0]))

		for _, n := range nodes {
			committed := false
			for _, v := range r1CommitVotes {
				dv := wireRoundtripMsg(t, v, n)
				require.NoError(t, n.ctx.CheckVoteEndorserMsg(dv))
				ok, err := n.ctx.Commit(dv)
				require.NoError(t, err)
				if ok {
					committed = true
					break
				}
			}
			require.True(t, committed)
			require.Equal(t, h, n.chain.TipHeight())
			pool := n.cm.(*chainManager).pool
			require.Eventually(t, func() bool {
				pool.mu.Lock()
				defer pool.mu.Unlock()
				return len(pool.nodes) == 0 && len(pool.leaves) == 0
			}, 5*time.Second, 10*time.Millisecond, "node %d leaked proposalPool entries at height %d", n.idx, h)
		}
	}

	// Height 6, 7, 8 (Stage C): pure XMSS, zero classical pubkey/sig/endorsements!
	stageCOpAddrs := make(map[uint64]string, 3)
	stageCCandAddrs := make(map[uint64]string, 3)
	for h := uint64(6); h <= 8; h++ {
		blk := runConsensusHeight(t, h, clk.Now().Add(20*time.Second))
		for _, n := range nodes {
			pool := n.cm.(*chainManager).pool
			require.Eventually(t, func() bool {
				pool.mu.Lock()
				defer pool.mu.Unlock()
				return len(pool.nodes) == 0 && len(pool.leaves) == 0
			}, 5*time.Second, 10*time.Millisecond, "node %d leaked proposalPool entries at Stage C height %d", n.idx, h)
		}
		require.Nil(t, blk.Header.ClassicalPublicKey())
		require.False(t, blk.Header.HasClassicalSignature())
		require.True(t, blk.Header.HasPQSignature())
		require.Empty(t, blk.Footer.Endorsements())
		require.GreaterOrEqual(t, len(blk.Footer.PQEndorsements()), 17)

		candID, ok := blk.Header.ProducerCandidateID()
		require.True(t, ok)
		candAddr, err := address.FromBytes(candID[:])
		require.NoError(t, err)
		hdr, err := nodes[0].chain.BlockHeaderByHeight(h)
		require.NoError(t, err)
		require.NotEmpty(t, hdr.ProducerAddress())
		require.NotEqual(t, candAddr.String(), hdr.ProducerAddress())
		stageCOpAddrs[h] = hdr.ProducerAddress()
		stageCCandAddrs[h] = candAddr.String()

		// Verify wire protobuf genuinely omitted classical fields.
		pb := blk.ConvertToBlockPb()
		require.Empty(t, pb.GetHeader().GetProducerPubkey())
		require.Empty(t, pb.GetHeader().GetSignature())
		require.Empty(t, pb.GetFooter().GetEndorsements())

		// Reject classical-only vote and Stage-B dual vote at Stage C height.
		blkHash := blk.HashBlock()
		clVoteDoc := NewConsensusVoteWithRound(blkHash[:], PROPOSAL, 0)
		clEns, err := endorsement.Endorse(clVoteDoc, blk.Timestamp(), mat.ecKeys[0])
		require.NoError(t, err)
		clOnlyVote := NewEndorsedConsensusMessage(h, clVoteDoc, clEns[0])
		pbClVote, err := clOnlyVote.Proto()
		require.NoError(t, err)
		require.Error(t, nodes[0].r.HandleConsensusMsg(pbClVote))

		validPQ := blk.Footer.PQEndorsements()[0]
		stageBStyleVote := NewEndorsedConsensusMessageWithQCon(
			h, 0,
			clVoteDoc,
			clEns[0], &validPQ,
		)
		pbStageBVote, err := stageBStyleVote.Proto()
		require.NoError(t, err)
		require.Error(t, nodes[0].r.HandleConsensusMsg(pbStageBVote))
	}

	// Test nil vote + PolModeUnlockQuorum at Stage C height 9!
	h := uint64(9)
	r0TS := clk.Now().Add(20 * time.Second)
	r1TS := r0TS.Add(20 * time.Second)
	setClock(clk, r0TS)
	for _, n := range nodes {
		require.NoError(t, n.ctx.Prepare())
	}
	// All 24 nodes time out waiting for proposal in round 0 and emit nil PROPOSAL votes.
	nilVotes := make([]*EndorsedConsensusMessage, 0, 24)
	for _, n := range nodes {
		res, err := n.ctx.NewProposalEndorsement(nil)
		require.NoError(t, err)
		nilVotes = append(nilVotes, res.([]*EndorsedConsensusMessage)[0])
	}
	// Feed 17+ nil votes into node 0..23 so they unlock (PolModeUnlockQuorum).
	for _, n := range nodes {
		for _, nv := range nilVotes[:17] {
			dv := wireRoundtripMsg(t, nv, n)
			require.NoError(t, n.ctx.CheckVoteEndorserMsg(dv))
			_, err := n.ctx.NewLockEndorsement(dv)
			require.NoError(t, err)
		}
		require.True(t, n.ctx.round.IsUnlocked())
		require.Len(t, n.ctx.round.PQProofOfLock(), 17)
	}
	// Advance to round 1: proposer includes PolModeUnlockQuorum (17 nil votes) and succeeds!
	setClock(clk, r1TS)
	var r1Prop *EndorsedConsensusMessage
	for _, n := range nodes {
		require.NoError(t, n.ctx.Prepare())
		res, err := n.ctx.Proposal()
		require.NoError(t, err)
		if res != nil {
			r1Prop = res.(*EndorsedConsensusMessage)
		}
	}
	require.NotNil(t, r1Prop)
	bp := r1Prop.Document().(*blockProposal)
	require.Equal(t, h, bp.block.Height())
	require.True(t, bp.hasPol)
	require.Equal(t, uint32(1), bp.round)
	require.Equal(t, uint32(0), bp.polRound)
	require.Len(t, bp.pqProofOfLock, 17)
	require.Empty(t, bp.proofOfLock)
	h9PropVotes := make([]*EndorsedConsensusMessage, 0, 24)
	for _, n := range nodes {
		delivered := wireRoundtripMsg(t, r1Prop, n)
		require.NoError(t, n.ctx.CheckBlockProposerMsg(delivered))
		res, err := n.ctx.NewProposalEndorsement(delivered)
		require.NoError(t, err)
		h9PropVotes = append(h9PropVotes, res.([]*EndorsedConsensusMessage)[0])
	}
	h9LockVotes := make([]*EndorsedConsensusMessage, 0, 24)
	for _, n := range nodes {
		var emitted *EndorsedConsensusMessage
		for _, v := range h9PropVotes[:17] {
			dv := wireRoundtripMsg(t, v, n)
			require.NoError(t, n.ctx.CheckVoteEndorserMsg(dv))
			res, err := n.ctx.NewLockEndorsement(dv)
			require.NoError(t, err)
			if res != nil && emitted == nil {
				emitted = res.([]*EndorsedConsensusMessage)[0]
			}
		}
		require.NotNil(t, emitted)
		h9LockVotes = append(h9LockVotes, emitted)
	}
	h9CommitVotes := make([]*EndorsedConsensusMessage, 0, 24)
	for _, n := range nodes {
		var emitted *EndorsedConsensusMessage
		for _, v := range h9LockVotes[:17] {
			dv := wireRoundtripMsg(t, v, n)
			require.NoError(t, n.ctx.CheckVoteEndorserMsg(dv))
			res, err := n.ctx.NewPreCommitEndorsement(dv)
			require.NoError(t, err)
			if res != nil && emitted == nil {
				emitted = res.([]*EndorsedConsensusMessage)[0]
			}
		}
		require.NotNil(t, emitted)
		h9CommitVotes = append(h9CommitVotes, emitted)
	}

	// Stage C cross-round COMMIT retransmission via PreCommitEndorsement preserves round and omits classical endorsement.
	dvOwnC := wireRoundtripMsg(t, h9CommitVotes[0], nodes[0])
	require.NoError(t, nodes[0].ctx.CheckVoteEndorserMsg(dvOwnC))
	okPreC, err := nodes[0].ctx.Commit(dvOwnC)
	require.NoError(t, err)
	require.False(t, okPreC)

	r2TS := r1TS.Add(20 * time.Second)
	setClock(clk, r2TS)
	for _, n := range nodes {
		require.NoError(t, n.ctx.Prepare())
	}
	retStageC := nodes[0].ctx.PreCommitEndorsement()
	require.NotNil(t, retStageC)
	retMsgsC := retStageC.([]*EndorsedConsensusMessage)
	require.Len(t, retMsgsC, 1)
	require.Equal(t, uint32(1), retMsgsC[0].Round())
	require.Equal(t, uint32(1), retMsgsC[0].Document().(*ConsensusVote).Round())
	require.Nil(t, retMsgsC[0].Endorsement())
	require.NotNil(t, retMsgsC[0].PQEndorsement())
	deliveredRetC := wireRoundtripMsg(t, retMsgsC[0], nodes[1])
	require.NoError(t, nodes[1].ctx.CheckVoteEndorserMsg(deliveredRetC))
	retEvtsC := nodes[1].ctx.NewConsensusEvent("E_BROADCAST_PRECOMMIT_ENDORSEMENT", retMsgsC)
	require.Len(t, retEvtsC, 1)
	require.Equal(t, uint32(1), retEvtsC[0].Round())
	require.False(t, nodes[1].ctx.IsStaleEvent(retEvtsC[0]))

	// Stage C all-COMMIT relock at round 3 over a round-1 COMMIT quorum must set LockRound=3 and preserve PolRound=1.
	relockIdx := 17
	blkB := bp.block
	blkBHash := blkB.HashBlock()
	blkA, err := nodes[relockIdx].ctx.chain.MintNewBlock(r2TS, mat.ecKeys[relockIdx], nodes[relockIdx].ctx.round.PrevHash())
	require.NoError(t, err)
	if blkA.HashBlock() == blkBHash {
		blkA, err = nodes[relockIdx].ctx.chain.MintNewBlock(r2TS.Add(time.Second), mat.ecKeys[relockIdx], nodes[relockIdx].ctx.round.PrevHash())
		require.NoError(t, err)
	}
	blkAHash := blkA.HashBlock()
	require.NotEqual(t, blkBHash, blkAHash)
	require.NoError(t, nodes[relockIdx].ctx.round.AddBlock(blkA))
	require.NoError(t, nodes[relockIdx].ctx.round.lockOnQCon(blkAHash[:], 2, 2, nil, nil))
	require.Equal(t, uint32(2), nodes[relockIdx].ctx.round.LockRound())

	r1CommitPQs := make([]qcon.EndorsementV2, 17)
	for i := 0; i < 17; i++ {
		r1CommitPQs[i] = *h9CommitVotes[i].PQEndorsement()
	}
	r3TS := r2TS.Add(20 * time.Second)
	setClock(clk, r3TS)
	for _, n := range nodes {
		require.NoError(t, n.ctx.Prepare())
	}
	committeeH9, err := nodes[0].ctx.qconConfig.CommitteeProvider(h)
	require.NoError(t, err)
	_, r3ProposerCand, err := committeeH9.RoundInfo(h, uint64(r3TS.UnixNano()))
	require.NoError(t, err)
	var r3ProposerNode *qconClusterNode
	for _, n := range nodes {
		if n.candID == r3ProposerCand {
			r3ProposerNode = n
			break
		}
	}
	require.NotNil(t, r3ProposerNode)
	r3ProposerNode.ctx.mutex.Lock()
	r3PropMsg, err := r3ProposerNode.ctx.endorseBlockProposal(
		newBlockProposalWithQCon(blkB, nil, r1CommitPQs, 3, 1, true),
		nil,
	)
	r3ProposerNode.ctx.mutex.Unlock()
	require.NoError(t, err)

	deliveredR3Prop := wireRoundtripMsg(t, r3PropMsg, nodes[relockIdx])
	require.NoError(t, nodes[relockIdx].ctx.CheckBlockProposerMsg(deliveredR3Prop))
	_, err = nodes[relockIdx].ctx.NewProposalEndorsement(deliveredR3Prop)
	require.NoError(t, err)
	require.True(t, nodes[relockIdx].ctx.round.IsLocked())
	require.Equal(t, blkBHash[:], nodes[relockIdx].ctx.round.HashOfBlockInLock())
	require.Equal(t, uint32(3), nodes[relockIdx].ctx.round.LockRound())
	require.Equal(t, uint32(1), nodes[relockIdx].ctx.round.PolRound())

	// Advance until nodes[relockIdx] becomes proposer and re-proposes blkB; peers must accept PolRound=1.
	var rePropMsg *EndorsedConsensusMessage
	for step := 1; step <= 24; step++ {
		ts := clk.Now().Add(20 * time.Second)
		setClock(clk, ts)
		require.NoError(t, nodes[relockIdx].ctx.Prepare())
		require.NoError(t, nodes[0].ctx.Prepare())
		res, err := nodes[relockIdx].ctx.Proposal()
		require.NoError(t, err)
		if res != nil {
			rePropMsg = res.(*EndorsedConsensusMessage)
			break
		}
	}
	require.NotNil(t, rePropMsg)
	reBP := rePropMsg.Document().(*blockProposal)
	require.True(t, reBP.hasPol)
	require.Equal(t, uint32(1), reBP.polRound)
	require.Equal(t, nodes[relockIdx].ctx.round.Number(), reBP.round)
	deliveredReProp := wireRoundtripMsg(t, rePropMsg, nodes[0])
	require.NoError(t, nodes[0].ctx.CheckBlockProposerMsg(deliveredReProp))

	// Verify restart horizon protection on node 0: reopen eManagerDB at lower height -> blocked; at tip -> safe!
	guardStore := qcon.NewKVStorePreSignStore(nodes[0].ctx.eManagerDB, "qcon-presign-v1")
	restartedGuard := qcon.NewPreSignGuard(guardStore, nodes[0].candID)
	ok, err := restartedGuard.IsSynchronized(nodes[0].candID, 3)
	require.NoError(t, err)
	require.False(t, ok, "below watermark must fail closed")
	ok, err = restartedGuard.IsSynchronized(nodes[0].candID, 9)
	require.NoError(t, err)
	require.True(t, ok, "at/above watermark must synchronize cleanly")

	// Verify startup recovery authentication using height-6 proposer (guaranteed committed in blocks 4..8):
	hdr6ForRecovery, err := nodes[1].chain.BlockHeaderByHeight(6)
	require.NoError(t, err)
	cand6ForRecovery, ok := hdr6ForRecovery.ProducerCandidateID()
	require.True(t, ok)
	usedIdx := -1
	for i := range nodes {
		if nodes[i].candID == cand6ForRecovery {
			usedIdx = i
			break
		}
	}
	require.GreaterOrEqual(t, usedIdx, 0)

	// 1. Wiped consensus DB (empty journal) with QConAutoSynchronize must FAIL CLOSED.
	wipedDBPath := filepath.Join(t.TempDir(), "wiped_eman.db")
	wipedCfg := db.DefaultConfig
	wipedCfg.DbPath = wipedDBPath
	wipedDB := db.NewBoltDB(wipedCfg)
	require.NoError(t, wipedDB.Start(context.Background()))
	defer func() { _ = wipedDB.Stop(context.Background()) }()
	wipedCtx := &rollDPoSCtx{
		chain:      nodes[usedIdx].cm,
		eManagerDB: wipedDB,
		qconConfig: &QConConfig{
			QConStageAHeight:    g.QConStageABlockHeight,
			QConDualHeight:      g.QConDualBlockHeight,
			QConPureHeight:      g.QConPureBlockHeight,
			QConDomain:          mat.domain,
			QConAutoSynchronize: true,
			CommitteeProvider:   nodes[usedIdx].ctx.qconConfig.CommitteeProvider,
			LocalSigners: []*QConLocalSigner{{
				CandidateID:  mat.candIDs[usedIdx],
				Certificate:  mat.certs[usedIdx],
				Signer:       mat.xmssTrees[usedIdx],
				ResumeHeight: 0,
			}},
		},
	}
	// 1a. Wiped consensus DB (empty journal) against durable persisted cursor must FAIL CLOSED with ErrWatermark.
	err = wipedCtx.startQCon()
	require.ErrorIs(t, err, qcon.ErrWatermark, "wiped journal behind persisted consensus cursor must fail closed")

	// 1b. Wiped consensus DB on live QCon chain even without durable cursor must FAIL CLOSED with QConAutoSynchronize.
	emptyCursorCtx := &rollDPoSCtx{
		chain:      nodes[usedIdx].cm,
		eManagerDB: wipedDB,
		qconConfig: &QConConfig{
			QConStageAHeight:    g.QConStageABlockHeight,
			QConDualHeight:      g.QConDualBlockHeight,
			QConPureHeight:      g.QConPureBlockHeight,
			QConDomain:          mat.domain,
			QConAutoSynchronize: true,
			CommitteeProvider:   nodes[usedIdx].ctx.qconConfig.CommitteeProvider,
			CursorStore:         nopEmptyCursorStore{},
			LocalSigners:        wipedCtx.qconConfig.LocalSigners,
		},
	}
	err = emptyCursorCtx.startQCon()
	require.ErrorContains(t, err, "empty signing journal", "empty journal on live QCon chain must fail closed even with QConAutoSynchronize")

	// 2. Explicit recovery horizon with already-used SubtreeSeq=1 seen in chain history must FAIL CLOSED.
	wipedCtx.qconConfig.QConAutoSynchronize = false
	wipedCtx.qconConfig.LocalSigners[0].ResumeHeight = nodes[usedIdx].chain.TipHeight() + 1
	err = wipedCtx.startQCon()
	require.ErrorIs(t, err, qcon.ErrWatermark, "reusing committed SubtreeSeq with empty journal must fail closed")

	// 3. Stale backup journal (NextLeaf=0 at Sequence=1) must FAIL CLOSED against committed chain history.
	staleDBPath := filepath.Join(t.TempDir(), "stale_eman.db")
	staleCfg := db.DefaultConfig
	staleCfg.DbPath = staleDBPath
	staleDB := db.NewBoltDB(staleCfg)
	require.NoError(t, staleDB.Start(context.Background()))
	defer func() { _ = staleDB.Stop(context.Background()) }()
	staleStore := qcon.NewKVStorePreSignStore(staleDB, "qcon-presign-v1")
	certIDUsed := mat.certs[usedIdx].CertID()
	certIDJSON := make([]int, 32)
	for i, b := range certIDUsed {
		certIDJSON[i] = int(b)
	}
	require.NoError(t, staleStore.Put(mat.candIDs[usedIdx][:], []byte(fmt.Sprintf(
		`{"Version":1,"MaxHeight":4,"Sequence":1,"Generation":1,"CertID":%s,"NextLeaf":0}`,
		strings.ReplaceAll(fmt.Sprint(certIDJSON), " ", ","),
	))))
	staleCtx := &rollDPoSCtx{
		chain:      nodes[usedIdx].cm,
		eManagerDB: staleDB,
		qconConfig: &QConConfig{
			QConStageAHeight:    g.QConStageABlockHeight,
			QConDualHeight:      g.QConDualBlockHeight,
			QConPureHeight:      g.QConPureBlockHeight,
			QConDomain:          mat.domain,
			QConAutoSynchronize: true,
			CommitteeProvider:   nodes[usedIdx].ctx.qconConfig.CommitteeProvider,
			LocalSigners: []*QConLocalSigner{{
				CandidateID: mat.candIDs[usedIdx],
				Certificate: mat.certs[usedIdx],
				Signer:      mat.xmssTrees[usedIdx],
			}},
		},
	}
	err = staleCtx.startQCon()
	require.ErrorIs(t, err, qcon.ErrWatermark, "rolled-back journal behind committed leaves must fail closed")

	// 4. Intact journal on usedIdx with QConAutoSynchronize resumes cleanly without resetting NextLeaf.
	intactSigner := &QConLocalSigner{
		CandidateID: mat.candIDs[usedIdx],
		Certificate: mat.certs[usedIdx],
		Signer:      mat.xmssTrees[usedIdx],
	}
	intactCtx := &rollDPoSCtx{
		chain:      nodes[usedIdx].cm,
		eManagerDB: nodes[usedIdx].ctx.eManagerDB,
		qconConfig: &QConConfig{
			QConStageAHeight:    g.QConStageABlockHeight,
			QConDualHeight:      g.QConDualBlockHeight,
			QConPureHeight:      g.QConPureBlockHeight,
			QConDomain:          mat.domain,
			QConAutoSynchronize: true,
			CommitteeProvider:   nodes[usedIdx].ctx.qconConfig.CommitteeProvider,
			LocalSigners:        []*QConLocalSigner{intactSigner},
		},
	}
	require.NoError(t, intactCtx.startQCon())
	require.GreaterOrEqual(t, intactSigner.ResumeHeight, nodes[usedIdx].chain.TipHeight()+1)

	// Verify *RollDPoS itself satisfies QConProducerResolver so blockchain fallback resolution works in production.
	var qconResolver blockchain.QConProducerResolver = nodes[1].r
	hdr6, err := nodes[1].chain.BlockHeaderByHeight(6)
	require.NoError(t, err)
	cand6, ok := hdr6.ProducerCandidateID()
	require.True(t, ok)
	resolved6, err := qconResolver.ResolveQConProducer(6, cand6)
	require.NoError(t, err)
	require.Equal(t, stageCOpAddrs[6], resolved6.String())

	// Verify persisted Stage C producer resolution after closing node 0 and reopening chain DB
	// without any qconVerifier (tests cold restart & Productivity accounting when CandID != OpAddr).
	prodBefore, err := blockchain.Productivity(nodes[0].chain, 6, 8)
	require.NoError(t, err)
	for h := uint64(6); h <= 8; h++ {
		require.Equal(t, uint64(1), prodBefore[stageCOpAddrs[h]])
		require.Zero(t, prodBefore[stageCCandAddrs[h]])
	}
	require.NoError(t, nodes[0].ctx.Stop(context.Background()))
	require.NoError(t, nodes[0].chain.Stop(context.Background()))

	reopenDBCfg := db.DefaultConfig
	reopenDBCfg.DbPath = nodes[0].chainCfg.ChainDBPath
	reopenStore, err := filedao.NewFileDAO(reopenDBCfg, block.NewDeserializer(nodes[0].chainCfg.EVMNetworkID))
	require.NoError(t, err)
	reopenDAO := blockdao.NewBlockDAOWithIndexersAndCache(reopenStore, nil, reopenDBCfg.MaxCacheSize)
	reopenChain := blockchain.NewBlockchain(nodes[0].chainCfg, g, reopenDAO, nil)
	require.NoError(t, reopenChain.Start(context.Background()))
	defer func() { _ = reopenChain.Stop(context.Background()) }()

	prodAfter, err := blockchain.Productivity(reopenChain, 6, 8)
	require.NoError(t, err)
	require.Equal(t, prodBefore, prodAfter)

	// Verify durable consensus cursor was persisted on commit and survives cold DB reopen.
	reopenCursorRaw, err := reopenChain.(ConsensusCursorStore).QConConsensusCursor(mat.candIDs[usedIdx])
	require.NoError(t, err)
	var reopenCursor candguard.ConsensusCursor
	require.NoError(t, reopenCursor.Deserialize(reopenCursorRaw))
	require.Equal(t, uint64(1), reopenCursor.HighestSubtreeSeq)
	require.Equal(t, certIDUsed, reopenCursor.CertID)
	require.True(t, reopenCursor.HasFinalizedLeaf)

	// Verify block-sync commits (blockchain.ValidateBlock + blockchain.CommitBlock without consensus mint/commit)
	// also advance and persist QConConsensusCursor through the shared canonical commit hook.
	syncNode := buildQConNode(t, 0, g, mat, clk)
	syncDeser := block.NewDeserializer(syncNode.chainCfg.EVMNetworkID)
	tipH := nodes[1].chain.TipHeight()
	for h := uint64(1); h <= tipH; h++ {
		blkH, err := nodes[1].dao.GetBlockByHeight(h)
		require.NoError(t, err)
		rawBlk, err := blkH.Serialize()
		require.NoError(t, err)
		wireBlk, err := syncDeser.DeserializeBlock(rawBlk)
		require.NoError(t, err)
		require.NoError(t, syncNode.chain.ValidateBlock(wireBlk))
		require.NoError(t, syncNode.chain.CommitBlock(wireBlk))
	}
	syncCursorRaw, err := syncNode.chain.(ConsensusCursorStore).QConConsensusCursor(mat.candIDs[usedIdx])
	require.NoError(t, err)
	var syncCursor candguard.ConsensusCursor
	require.NoError(t, syncCursor.Deserialize(syncCursorRaw))
	require.Equal(t, reopenCursor, syncCursor)

	// Verify incoming uncommitted block reusing an already-finalized XMSS leaf is rejected
	// pre-commit in ValidateBlockFooter / VerifyQConBlock (before CommitBlock).
	h9TS := clk.Now().Add(20 * time.Second)
	setClock(clk, h9TS)
	committee9, err := syncNode.ctx.qconConfig.CommitteeProvider(tipH + 1)
	require.NoError(t, err)
	r9, propCand9, err := committee9.RoundInfo(tipH+1, uint64(h9TS.UnixNano()))
	require.NoError(t, err)
	propIdx9 := -1
	for i := range mat.candIDs {
		if mat.candIDs[i] == propCand9 {
			propIdx9 = i
			break
		}
	}
	require.GreaterOrEqual(t, propIdx9, 0)
	regressedBlk, err := syncNode.chain.MintNewBlock(h9TS, blockchain.WithProducerPrivateKey(mat.ecKeys[propIdx9]))
	require.NoError(t, err)
	regressedBlk.Header.ClearClassicalSignature()
	regressedBlk.Header.SetProducerAddress(mat.ecKeys[propIdx9].PublicKey().Address())
	regressedHdrLeaf := uint32(2500)
	hdrTranscript, err := qcon.VoteMsgTranscript(mat.domain, mat.certs[propIdx9].CertID(), tipH+1, r9, qcon.MsgKindHeaderMint, uint64(h9TS.UnixNano()), regressedBlk.Header.HashHeaderCore())
	require.NoError(t, err)
	hdrSigBytes, err := mat.xmssTrees[propIdx9].SignAt(regressedHdrLeaf, hdrTranscript)
	require.NoError(t, err)
	hdrSig9 := qcon.HeaderSigV2{
		CertID:        mat.certs[propIdx9].CertID(),
		SubtreeSeq:    mat.certs[propIdx9].SubtreeSeq,
		LeafIndex:     regressedHdrLeaf,
		TimestampNano: uint64(h9TS.UnixNano()),
	}
	copy(hdrSig9.XMSSSignature[:], hdrSigBytes)
	regressedBlk.Header.SetPQSignature(mat.candIDs[propIdx9], hdrSig9)
	regressedHash := regressedBlk.HashBlock()
	regressedPQs := make([]qcon.EndorsementV2, 0, 17)
	signIdx := make([]int, 0, 17)
	signIdx = append(signIdx, usedIdx)
	for i := 0; i < 24 && len(signIdx) < 17; i++ {
		if i != usedIdx {
			signIdx = append(signIdx, i)
		}
	}
	usedSeed := bytes.Repeat([]byte{byte(usedIdx + 0x20)}, 3*xmss.N)
	usedReplayTree, err := xmss.GenerateTreeParallel(usedSeed[:xmss.N], usedSeed[xmss.N:2*xmss.N], usedSeed[2*xmss.N:], 16, 0)
	require.NoError(t, err)
	defer usedReplayTree.Close()

	commitTS9 := h9TS.Add(syncNode.ctx.AcceptBlockTTL(tipH+1) + syncNode.ctx.AcceptProposalEndorsementTTL(tipH+1) + syncNode.ctx.AcceptLockEndorsementTTL(tipH+1))
	for _, i := range signIdx {
		leaf := uint32(2600 + i)
		signerTree := mat.xmssTrees[i]
		if i == usedIdx {
			// Reuse the canonical agreed header leaf committed by usedIdx at height 6; valid signature, regressed canonical cursor.
			leaf = hdr6ForRecovery.PQSignature().LeafIndex
			signerTree = usedReplayTree
		}
		tr, err := qcon.VoteMsgTranscript(mat.domain, mat.certs[i].CertID(), tipH+1, r9, qcon.MsgKindCommitVote, uint64(commitTS9.UnixNano()), regressedHash)
		require.NoError(t, err)
		sigBytes, err := signerTree.SignAt(leaf, tr)
		require.NoError(t, err)
		en := qcon.EndorsementV2{
			CandidateID: mat.candIDs[i],
			HeaderSigV2: qcon.HeaderSigV2{
				CertID:        mat.certs[i].CertID(),
				SubtreeSeq:    mat.certs[i].SubtreeSeq,
				LeafIndex:     leaf,
				TimestampNano: uint64(commitTS9.UnixNano()),
			},
		}
		copy(en.XMSSSignature[:], sigBytes)
		regressedPQs = append(regressedPQs, en)
	}
	require.NoError(t, regressedBlk.FinalizeQCon(nil, regressedPQs, nil, commitTS9))
	// Verify Vote check rejects regressed leaf BEFORE it can enter a quorum.
	err = syncNode.ctx.VerifyQConVote(qcon.Vote{
		Height:       tipH + 1,
		Round:        r9,
		Kind:         qcon.MsgKindCommitVote,
		DocumentHash: regressedHash,
		Endorsement:  regressedPQs[0],
	}, nil, nil, nil)
	require.ErrorIs(t, err, candguard.ErrGuardMismatch, "regressed canonical leaf in vote must fail before quorum")
	// Verify Footer check also rejects regressed leaf pre-commit.
	err = syncNode.r.ValidateBlockFooter(regressedBlk)
	require.ErrorIs(t, err, candguard.ErrGuardMismatch, "regressed cursor transition must fail pre-commit validation")

	// Verify startup crash recovery replays incomplete cursor updates when canonical/local markers lag tip.
	canonStore := syncNode.chain.(qconCanonicalStateStore)
	zeroCanonRaw, err := marshalQConCanonicalState(&qconCanonicalState{
		Cursors: make(map[[20]byte]candguard.ConsensusCursor),
	})
	require.NoError(t, err)
	require.NoError(t, canonStore.PutQConCanonicalState(zeroCanonRaw))
	hStore := syncNode.chain.(qconCursorHeightStore)
	require.NoError(t, hStore.PutQConCursorHeight(false, 5))
	recoverCfg := *syncNode.ctx.qconConfig
	recoverCfg.LocalSigners = nil
	recoverCtx := &rollDPoSCtx{
		chain:      syncNode.cm,
		eManagerDB: syncNode.ctx.eManagerDB,
		qconConfig: &recoverCfg,
	}
	require.NoError(t, recoverCtx.startQCon())
	gotCanonRaw, err := canonStore.QConCanonicalState()
	require.NoError(t, err)
	gotCanonState, err := unmarshalQConCanonicalState(gotCanonRaw)
	require.NoError(t, err)
	require.Equal(t, tipH, gotCanonState.Height)
	gotLocalH, err := hStore.QConCursorHeight(false)
	require.NoError(t, err)
	require.Equal(t, tipH, gotLocalH)

	// Verify startup history verification fails closed when committed headers or footers cannot be read.
	errHeaderChain := &failingHistoryChainManager{
		ChainManager: nodes[usedIdx].cm,
		failHeaderAt: 6,
	}
	errHeaderCtx := &rollDPoSCtx{
		chain:      errHeaderChain,
		eManagerDB: staleDB,
		qconConfig: staleCtx.qconConfig,
	}
	err = errHeaderCtx.verifySignerAgainstChainHistory(staleCtx.qconConfig.LocalSigners[0], qcon.JournalState{Sequence: 1, CertID: certIDUsed, NextLeaf: 100, MaxHeight: 6}, tipH)
	require.ErrorContains(t, err, "simulated header read failure")

	nilFooterChain := &failingHistoryChainManager{
		ChainManager: nodes[usedIdx].cm,
		nilFooterAt:  6,
	}
	nilFooterCtx := &rollDPoSCtx{
		chain:      nilFooterChain,
		eManagerDB: staleDB,
		qconConfig: staleCtx.qconConfig,
	}
	err = nilFooterCtx.verifySignerAgainstChainHistory(staleCtx.qconConfig.LocalSigners[0], qcon.JournalState{Sequence: 1, CertID: certIDUsed, NextLeaf: 100, MaxHeight: 6}, tipH)
	require.ErrorContains(t, err, "missing block footer")

	// Verify transient canonical cursor persistence failure neither advances the watermark nor silently bypasses validation.
	tipBlk, err := syncNode.dao.GetBlockByHeight(tipH)
	require.NoError(t, err)
	failStore := &failingCanonicalCursorStore{
		ConsensusCursorStore: syncNode.chain.(ConsensusCursorStore),
		failPutCanonical:     true,
	}
	failCfg := recoverCfg
	failCfg.CursorStore = failStore
	failCtx := &rollDPoSCtx{
		chain:      syncNode.cm,
		eManagerDB: syncNode.ctx.eManagerDB,
		qconConfig: &failCfg,
	}
	failCtx.OnQConBlockCommitted(tipBlk)
	_, err = failStore.QConCanonicalState()
	require.ErrorIs(t, err, db.ErrNotExist, "failed canonical persistence must not advance canonical cursor watermark")
	err = failCtx.VerifyQConBlock(regressedBlk)
	require.ErrorContains(t, err, "simulated canonical state persistence failure", "validation must fail closed when canonical cursor sync cannot persist")
	failStore.failPutCanonical = false
	failCtx.OnQConBlockCommitted(tipBlk)
	healedRaw, err := failStore.QConCanonicalState()
	require.NoError(t, err)
	healedState, err := unmarshalQConCanonicalState(healedRaw)
	require.NoError(t, err)
	require.Equal(t, tipH, healedState.Height)
	require.Equal(t, tipBlk.HashBlock(), healedState.TipHash)

	// Verify chain rollback via DeleteTipBlock() rebuilds canonical cursors cleanly while preserving local anti-reuse watermarks.
	tipCand, hasTipCand := tipBlk.Header.ProducerCandidateID()
	require.True(t, hasTipCand)
	tipSig := tipBlk.Header.PQSignature()
	require.NotNil(t, tipSig)
	preRollbackRaw, err := canonStore.QConCanonicalState()
	require.NoError(t, err)
	preRollbackState, err := unmarshalQConCanonicalState(preRollbackRaw)
	require.NoError(t, err)
	require.Equal(t, tipH, preRollbackState.Height)
	require.NoError(t, syncNode.fd.DeleteTipBlock())
	require.Equal(t, tipH-1, syncNode.chain.TipHeight())

	// 1) Startup recovery detects state.Height > tip and rebuilds canonical cursors from surviving blocks [startH..tipH-1].
	rollbackRecoverCtx := &rollDPoSCtx{
		chain:      syncNode.cm,
		eManagerDB: syncNode.ctx.eManagerDB,
		qconConfig: &recoverCfg,
	}
	require.NoError(t, rollbackRecoverCtx.startQCon())
	rebuiltRaw, err := canonStore.QConCanonicalState()
	require.NoError(t, err)
	rebuiltState, err := unmarshalQConCanonicalState(rebuiltRaw)
	require.NoError(t, err)
	require.Equal(t, tipH-1, rebuiltState.Height)
	require.NoError(t, rollbackRecoverCtx.VerifyQConBlock(tipBlk), "re-verifying rolled-back block after restart recovery must succeed")

	// 2) Live in-process verification without restart also detects rollback and rebuilds canonical cursors.
	require.NoError(t, canonStore.PutQConCanonicalState(preRollbackRaw))
	liveRollbackCtx := &rollDPoSCtx{
		chain:              syncNode.cm,
		eManagerDB:         syncNode.ctx.eManagerDB,
		qconConfig:         &recoverCfg,
		canonicalQConState: cloneCanonicalState(preRollbackState),
	}
	require.NoError(t, liveRollbackCtx.VerifyQConBlock(tipBlk), "live verification after DeleteTipBlock() must rebuild canonical cursors and succeed")

	// 3) Local audit cursor and producer PreSignGuard journal keep their anti-reuse watermarks intact across canonical rollback.
	localAuditRaw, err := syncNode.chain.(ConsensusCursorStore).QConConsensusCursor(tipCand)
	require.NoError(t, err)
	var localAuditCursor candguard.ConsensusCursor
	require.NoError(t, localAuditCursor.Deserialize(localAuditRaw))
	require.True(t, localAuditCursor.HasFinalizedLeaf)
	require.GreaterOrEqual(t, localAuditCursor.LastFinalizedLeafIndex, tipSig.LeafIndex)
	for i := range nodes {
		if nodes[i].candID == tipCand {
			js, err := nodes[i].ctx.qconConfig.LocalSigners[0].PreSignGuard.State(tipCand)
			require.NoError(t, err)
			require.Greater(t, js.NextLeaf, tipSig.LeafIndex)
			break
		}
	}
}

type failingCanonicalCursorStore struct {
	ConsensusCursorStore
	failPutCanonical bool
	canonRaw         []byte
}

func (f *failingCanonicalCursorStore) PutQConCanonicalState(data []byte) error {
	if f.failPutCanonical {
		return errors.New("simulated canonical state persistence failure")
	}
	f.canonRaw = append([]byte(nil), data...)
	return nil
}

func (f *failingCanonicalCursorStore) QConCanonicalState() ([]byte, error) {
	if len(f.canonRaw) == 0 {
		return nil, db.ErrNotExist
	}
	return append([]byte(nil), f.canonRaw...), nil
}

func (f *failingCanonicalCursorStore) PutQConCursorHeight(canonical bool, height uint64) error {
	if store, ok := f.ConsensusCursorStore.(qconCursorHeightStore); ok {
		return store.PutQConCursorHeight(canonical, height)
	}
	return nil
}

func (f *failingCanonicalCursorStore) QConCursorHeight(canonical bool) (uint64, error) {
	if store, ok := f.ConsensusCursorStore.(qconCursorHeightStore); ok {
		return store.QConCursorHeight(canonical)
	}
	return 0, db.ErrNotExist
}

type nopEmptyCursorStore struct{}

func (nopEmptyCursorStore) PutQConConsensusCursor([20]byte, []byte) error { return nil }
func (nopEmptyCursorStore) QConConsensusCursor([20]byte) ([]byte, error)  { return nil, db.ErrNotExist }

type failingHistoryChainManager struct {
	ChainManager
	failHeaderAt uint64
	nilFooterAt  uint64
}

func (f *failingHistoryChainManager) BlockHeaderByHeight(h uint64) (*block.Header, error) {
	if f.failHeaderAt != 0 && h == f.failHeaderAt {
		return nil, errors.New("simulated header read failure")
	}
	return f.ChainManager.(interface {
		BlockHeaderByHeight(uint64) (*block.Header, error)
	}).BlockHeaderByHeight(h)
}

func (f *failingHistoryChainManager) BlockFooterByHeight(h uint64) (*block.Footer, error) {
	if f.nilFooterAt != 0 && h == f.nilFooterAt {
		return nil, nil
	}
	return f.ChainManager.(interface {
		BlockFooterByHeight(uint64) (*block.Footer, error)
	}).BlockFooterByHeight(h)
}

func TestStateCommitteeProviderReadsOnChainGuardsAndCerts(t *testing.T) {
	baseDelegates := make([]string, 24)
	for i := 0; i < 24; i++ {
		baseDelegates[i] = identityset.Address(i).String()
	}
	g := makeQConGenesis(baseDelegates)
	g.NewfoundlandBlockHeight = 1
	g.QConStageABlockHeight = 1
	g.QConDualBlockHeight = 1
	mat := newQConTestMaterial(t, g, blockchain.DefaultConfig.ID, false, false)

	cfg := blockchain.DefaultConfig
	testTriePath, err := testutil.PathOfTempFile("qcon_sc_trie")
	require.NoError(t, err)
	testDBPath, err := testutil.PathOfTempFile("qcon_sc_chain")
	require.NoError(t, err)
	t.Cleanup(func() {
		testutil.CleanupPath(testTriePath)
		testutil.CleanupPath(testDBPath)
	})
	cfg.TrieDBPath = testTriePath
	cfg.ChainDBPath = testDBPath
	cfg.ProducerPrivKey = mat.ecKeys[0].HexString()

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

	chain := blockchain.NewBlockchain(cfg, g, dao, factory.NewMinter(sf, ap))
	rp := rolldpos.NewProtocol(g.NumCandidateDelegates, g.NumDelegates, g.NumSubEpochs)
	require.NoError(t, rp.Register(registry))
	require.NoError(t, rewarding.NewProtocol(g.Rewarding).Register(registry))
	require.NoError(t, account.NewProtocol(rewarding.DepositGas).Register(registry))
	pp := poll.NewLifeLongDelegatesProtocol(g.Delegates)
	require.NoError(t, pp.Register(registry))
	stk, err := staking.NewProtocol(
		staking.HelperCtx{
			DepositGas:    rewarding.DepositGas,
			BlockInterval: func(uint64) time.Duration { return g.BlockInterval },
		},
		&staking.BuilderConfig{Staking: g.Staking},
		func(s, e, _ uint64) time.Duration { return time.Duration(e-s) * g.BlockInterval },
		nil, nil, nil,
	)
	require.NoError(t, err)
	require.NoError(t, stk.Register(registry))
	require.NoError(t, chain.Start(context.Background()))
	defer chain.Stop(context.Background())

	// Seed CandidateGuard + StoredSubtreeCert records directly into state via a working set.
	ctx, err := chain.Context(context.Background())
	require.NoError(t, err)
	ctx = protocol.WithRegistry(ctx, registry)
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
		BlockHeight:    1,
		BlockTimeStamp: time.Unix(rlGenesisTS+20, 0),
		Producer:       mat.ecKeys[0].PublicKey().Address(),
		GasLimit:       g.BlockGasLimitByHeight(1),
	})
	ctx = protocol.WithFeatureCtx(ctx)
	ws, err := sf.WorkingSet(ctx)
	require.NoError(t, err)
	for i := 0; i < 24; i++ {
		require.NoError(t, staking.PutCandidateGuard(ws, mat.candIDs[i], &staking.CandidateGuardRecord{Guard: *mat.guards[i]}))
		rawCert, err := mat.certs[i].MarshalBinary()
		require.NoError(t, err)
		require.NoError(t, staking.PutSubtreeCert(ws, mat.candIDs[i], mat.certs[i].CertID(), &staking.StoredSubtreeCert{
			StoredSubtreeCert: candguard.StoredSubtreeCert{Certificate: rawCert},
		}))
	}
	// Test via readCandidateSubtreeCerts + ReadCandidateGuard against the populated StateManager/Reader.
	for i := 0; i < 24; i++ {
		guardRec, err := staking.ReadCandidateGuard(ws, mat.candIDs[i])
		require.NoError(t, err)
		require.Equal(t, mat.guards[i].ConsensusSubRootPK, guardRec.ConsensusSubRootPK)
		certs, err := readCandidateSubtreeCerts(ws, mat.candIDs[i])
		require.NoError(t, err)
		require.Len(t, certs, 1)
		require.Equal(t, mat.certs[i].CertID(), certs[0].CertID())
	}

	// Verify NewStateCommitteeProvider end-to-end against real poll + rolldpos + working set state.
	cm := NewChainManager(chain, sf, factory.NewMinter(sf, ap))
	srCM := &testStateReaderChainMgr{ChainManager: cm, sr: ws}

	// Populate explicit RewardAddressUpdated=true for candidate 0 before snapshot freeze and verify it propagates.
	explicitRew := identityset.Address(10)
	_, err = ws.PutState(
		&staking.Candidate{
			Owner:                identityset.Address(0),
			Operator:             identityset.Address(0),
			Reward:               explicitRew,
			Name:                 "cand0",
			Votes:                big.NewInt(1),
			SelfStake:            big.NewInt(1),
			RewardAddressUpdated: true,
		},
		protocol.NamespaceOption(state.CandidateNamespace),
		protocol.KeyOption(identityset.Address(0).Bytes()),
	)
	require.NoError(t, err)

	// Persistence errors must propagate instead of silently caching an unpersisted snapshot.
	failStore := &testFailingSnapshotStore{inner: chain.(EpochSnapshotStore), failPut: true}
	failProvider := NewStateCommitteeProvider(StateCommitteeConfig{
		Chain:             chain,
		SnapshotStore:     failStore,
		ChainMgr:          srCM,
		RollDPoSProtocol:  rp,
		PollProtocol:      pp,
		Genesis:           g,
		BlockIntervalFunc: func(uint64) time.Duration { return g.BlockInterval },
		BeringHeight:      g.BeringBlockHeight,
	})
	_, err = failProvider(1)
	require.Error(t, err)
	failStore.failPut = false
	retrySnap, err := failProvider(1)
	require.NoError(t, err)
	require.NotNil(t, retrySnap)

	// Zero QConDual/QConPure activation height must enable Stage B/C consistently when QCon is configured,
	// while zero-value pre-fork roundCalculator remains inactive.
	var unconfiguredRC roundCalculator
	require.False(t, unconfiguredRC.isQConActive(1))
	require.False(t, unconfiguredRC.isQConPure(1))
	zeroConfiguredRC := roundCalculator{qconEnabled: true, qconDualHeight: 0, qconPureHeight: 0}
	require.True(t, zeroConfiguredRC.isQConActive(1))
	require.True(t, zeroConfiguredRC.isQConPure(1))

	// A blockchain with QConDual active at height >= 1 must fail closed when QConBlockVerifier is absent.
	unverifiedBlk, err := chain.MintNewBlock(time.Unix(rlGenesisTS+20, 0))
	require.NoError(t, err)
	unverifiedBlk.Header.SetPQSignature(mat.candIDs[0], qcon.HeaderSigV2{CertID: mat.certs[0].CertID(), SubtreeSeq: 1, LeafIndex: 0, TimestampNano: uint64(time.Unix(rlGenesisTS+20, 0).UnixNano())})
	err = chain.ValidateBlock(unverifiedBlk)
	require.ErrorContains(t, err, "verifier is unavailable")

	provider := NewStateCommitteeProvider(StateCommitteeConfig{
		Chain:             chain,
		SnapshotStore:     chain.(EpochSnapshotStore),
		ChainMgr:          srCM,
		RollDPoSProtocol:  rp,
		PollProtocol:      pp,
		Genesis:           g,
		BlockIntervalFunc: func(uint64) time.Duration { return g.BlockInterval },
		BeringHeight:      g.BeringBlockHeight,
	})
	snap, err := provider(1)
	require.NoError(t, err)
	require.Equal(t, uint64(1), snap.Epoch)
	require.Len(t, snap.Members, 24)
	require.True(t, snap.Member(mat.candIDs[0]).RewardAddressUpdated)
	require.Equal(t, [20]byte(explicitRew.Bytes()), snap.Member(mat.candIDs[0]).RewardAddr)
	r, cid, err := snap.RoundInfo(1, uint64(time.Unix(rlGenesisTS+20, 0).UnixNano()))
	require.NoError(t, err)
	require.Zero(t, r)
	require.NotNil(t, snap.Member(cid))

	// Mutate live state as OpRotateRoot does mid-epoch (clearing ConsensusSubRootPK);
	// epoch 1 must remain frozen at its boundary snapshot and continue validating cleanly.
	rotated := *mat.guards[0]
	rotated.SubRootAlgID = 0
	rotated.ConsensusSubRootPK = nil
	require.NoError(t, staking.PutCandidateGuard(ws, mat.candIDs[0], &staking.CandidateGuardRecord{Guard: rotated}))
	srCM.tipHeightOverride = 1

	snapMidEpoch, err := provider(2)
	require.NoError(t, err)
	require.NoError(t, snapMidEpoch.Validate())
	require.Equal(t, mat.guards[0].ConsensusSubRootPK, snapMidEpoch.Member(mat.candIDs[0]).Guard.ConsensusSubRootPK)

	// Simulate restarting a non-archive node mid-epoch (cold memory cache, tipHeight > boundaryHeight,
	// missing StateReaderFactory): SnapshotStore must reload the persisted boundary snapshot cleanly,
	// while a provider without SnapshotStore must fail closed instead of substituting live tip state.
	restartedProvider := NewStateCommitteeProvider(StateCommitteeConfig{
		Chain:             chain,
		SnapshotStore:     chain.(EpochSnapshotStore),
		ChainMgr:          srCM,
		RollDPoSProtocol:  rp,
		PollProtocol:      pp,
		Genesis:           g,
		BlockIntervalFunc: func(uint64) time.Duration { return g.BlockInterval },
		BeringHeight:      g.BeringBlockHeight,
	})
	snapRestarted, err := restartedProvider(2)
	require.NoError(t, err)
	require.NoError(t, snapRestarted.Validate())
	require.Equal(t, mat.guards[0].ConsensusSubRootPK, snapRestarted.Member(mat.candIDs[0]).Guard.ConsensusSubRootPK)

	unpersistedRestartProvider := NewStateCommitteeProvider(StateCommitteeConfig{
		Chain:             chain,
		ChainMgr:          srCM,
		RollDPoSProtocol:  rp,
		PollProtocol:      pp,
		Genesis:           g,
		BlockIntervalFunc: func(uint64) time.Duration { return g.BlockInterval },
		BeringHeight:      g.BeringBlockHeight,
	})
	_, err = unpersistedRestartProvider(2)
	require.Error(t, err)

	// Simulate DeleteTipBlock() + replacement boundary block: persist an epoch-1 snapshot bound
	// to a stale boundaryHash and ensure both in-memory cache and SnapshotStore reject it and
	// recompute from the current boundary state instead of reusing the rolled-back committee.
	staleBoundSnap := *snap
	staleMembers := append([]qcon.CommitteeMember(nil), snap.Members...)
	staleGuard := *mat.guards[0]
	staleGuard.MinSubtreeSeqFloor = 99
	for i := range staleMembers {
		if staleMembers[i].CandidateID == mat.candIDs[0] {
			staleMembers[i].Guard = &staleGuard
			break
		}
	}
	staleBoundSnap.Members = staleMembers
	staleBoundRaw, err := marshalBoundEpochSnapshot(0, hash.Hash256{0x99}, &staleBoundSnap)
	require.NoError(t, err)
	require.NoError(t, chain.(EpochSnapshotStore).PutQConEpochSnapshot(1, staleBoundRaw))

	// Archive-capable restarted provider (with StateReaderFactory + srCM at tip=0) must ignore the
	// mismatched-boundary-hash snapshot and recompute the valid current boundary committee.
	srCM.tipHeightOverride = 0
	rollbackProvider := NewStateCommitteeProvider(StateCommitteeConfig{
		Chain:             chain,
		SnapshotStore:     chain.(EpochSnapshotStore),
		ChainMgr:          srCM,
		RollDPoSProtocol:  rp,
		PollProtocol:      pp,
		Genesis:           g,
		BlockIntervalFunc: func(uint64) time.Duration { return g.BlockInterval },
		BeringHeight:      g.BeringBlockHeight,
	})
	// Restore guard on boundary state at height 0 before rollbackProvider reads srCM at height 0.
	require.NoError(t, staking.PutCandidateGuard(ws, mat.candIDs[0], &staking.CandidateGuardRecord{Guard: *mat.guards[0]}))
	snapRecovered, err := rollbackProvider(2)
	require.NoError(t, err)
	require.Equal(t, mat.guards[0].MinSubtreeSeqFloor, snapRecovered.Member(mat.candIDs[0]).Guard.MinSubtreeSeqFloor)

	ws.Close()
}

type testStateReaderChainMgr struct {
	ChainManager
	sr                protocol.StateReader
	tipHeightOverride uint64
}

func (m *testStateReaderChainMgr) TipHeight() uint64 {
	if m.tipHeightOverride > 0 {
		return m.tipHeightOverride
	}
	return m.ChainManager.TipHeight()
}

func (m *testStateReaderChainMgr) Fork(h hash.Hash256) (ForkChain, error) {
	fc, err := m.ChainManager.Fork(h)
	if err != nil {
		return nil, err
	}
	return &testStateReaderFork{ForkChain: fc, sr: m.sr}, nil
}

type testStateReaderFork struct {
	ForkChain
	sr protocol.StateReader
}

func (f *testStateReaderFork) StateReader() (protocol.StateReader, error) {
	return f.sr, nil
}

type testFailingSnapshotStore struct {
	inner   EpochSnapshotStore
	failPut bool
}

func (s *testFailingSnapshotStore) PutQConEpochSnapshot(epoch uint64, data []byte) error {
	if s.failPut {
		return errors.New("injected snapshot persistence error")
	}
	return s.inner.PutQConEpochSnapshot(epoch, data)
}

func (s *testFailingSnapshotStore) QConEpochSnapshot(epoch uint64) ([]byte, error) {
	return s.inner.QConEpochSnapshot(epoch)
}

// Copyright (c) 2022 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package chainservice

import (
	"context"
	"math"
	"math/big"
	"net/url"
	"time"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-election/committee"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/account"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/action/protocol/poll"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rewarding"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rewarding/autodeposit"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/action/protocol/vote/candidatesutil"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/actsync"
	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/blockdao"
	"github.com/iotexproject/iotex-core/v2/blockchain/filedao"
	"github.com/iotexproject/iotex-core/v2/blockindex"
	"github.com/iotexproject/iotex-core/v2/blockindex/contractstaking"
	"github.com/iotexproject/iotex-core/v2/blocksync"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/consensus"
	"github.com/iotexproject/iotex-core/v2/consensus/consensusfsm"
	rp "github.com/iotexproject/iotex-core/v2/consensus/scheme/rolldpos"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/nodeinfo"
	"github.com/iotexproject/iotex-core/v2/p2p"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/server/itx/nodestats"
	"github.com/iotexproject/iotex-core/v2/state/factory"
	"github.com/iotexproject/iotex-core/v2/systemcontractindex/stakingindex"
)

// Builder is a builder to build chainservice
type Builder struct {
	cfg           config.Config
	cs            *ChainService
	rewardingOpts []rewarding.Option
	stakingOpts   []staking.Option
	factoryOpts   []factory.StateDBOption
}

// BuildOption customizes a Builder before it registers protocols. It exists so
// callers that only have a config.Config — itx.NewServer and everything above
// it — can still reach the protocol-level functional options, without any of
// those options having to travel through a package-level variable.
type BuildOption func(*Builder)

// WithRewardingOptions supplies extra options to rewarding.NewProtocol.
func WithRewardingOptions(opts ...rewarding.Option) BuildOption {
	return func(builder *Builder) {
		builder.rewardingOpts = append(builder.rewardingOpts, opts...)
	}
}

// WithStakingOptions supplies extra options to staking.NewProtocol.
func WithStakingOptions(opts ...staking.Option) BuildOption {
	return func(builder *Builder) {
		builder.stakingOpts = append(builder.stakingOpts, opts...)
	}
}

// WithFactoryOptions supplies extra options to factory.NewStateDB.
func WithFactoryOptions(opts ...factory.StateDBOption) BuildOption {
	return func(builder *Builder) {
		builder.factoryOpts = append(builder.factoryOpts, opts...)
	}
}

// NewBuilder creates a new chainservice builder
func NewBuilder(cfg config.Config, opts ...BuildOption) *Builder {
	builder := &Builder{cfg: cfg}
	builder.createInstance()
	for _, opt := range opts {
		opt(builder)
	}

	return builder
}

// SetRewardingOptions appends options passed to rewarding.NewProtocol.
func (builder *Builder) SetRewardingOptions(opts ...rewarding.Option) *Builder {
	builder.createInstance()
	builder.rewardingOpts = append(builder.rewardingOpts, opts...)
	return builder
}

// SetStakingOptions appends options passed to staking.NewProtocol.
func (builder *Builder) SetStakingOptions(opts ...staking.Option) *Builder {
	builder.createInstance()
	builder.stakingOpts = append(builder.stakingOpts, opts...)
	return builder
}

// SetActionPool sets the action pool instance
func (builder *Builder) SetActionPool(ap actpool.ActPool) *Builder {
	builder.createInstance()
	builder.cs.actpool = ap
	return builder
}

// SetBlockchain sets the blockchain instance
func (builder *Builder) SetBlockchain(bc blockchain.Blockchain) *Builder {
	builder.createInstance()
	builder.cs.chain = bc
	return builder
}

// SetFactory sets the factory instance
func (builder *Builder) SetFactory(f factory.Factory) *Builder {
	builder.createInstance()
	builder.cs.factory = f
	return builder
}

// SetBlockDAO sets the blockdao instance
func (builder *Builder) SetBlockDAO(bd blockdao.BlockDAO) *Builder {
	builder.createInstance()
	builder.cs.blockdao = bd
	return builder
}

// SetP2PAgent sets the P2PAgent instance
func (builder *Builder) SetP2PAgent(agent p2p.Agent) *Builder {
	builder.createInstance()
	builder.cs.p2pAgent = agent
	return builder
}

// SetRPCStats sets the RPCStats instance
func (builder *Builder) SetRPCStats(stats *nodestats.APILocalStats) *Builder {
	builder.createInstance()
	builder.cs.apiStats = stats
	return builder
}

// SetElectionCommittee sets the election committee instance
func (builder *Builder) SetElectionCommittee(c committee.Committee) *Builder {
	builder.createInstance()
	builder.cs.electionCommittee = c
	return builder
}

// SetBlockSync sets the block sync instance
func (builder *Builder) SetBlockSync(bs blocksync.BlockSync) *Builder {
	builder.createInstance()
	builder.cs.blocksync = bs
	return builder
}

// BuildForTest builds a chainservice for test purpose
func (builder *Builder) BuildForTest() (*ChainService, error) {
	builder.createInstance()
	return builder.build(false, true)
}

// BuildForSubChain builds a chainservice for subchain
func (builder *Builder) BuildForSubChain() (*ChainService, error) {
	builder.createInstance()
	return builder.build(true, false)
}

// Build builds a chainservice
func (builder *Builder) Build() (*ChainService, error) {
	builder.createInstance()
	return builder.build(false, false)
}

func (builder *Builder) createInstance() {
	if builder.cs == nil {
		builder.cs = &ChainService{}
	}
}

func (builder *Builder) buildFactory(forTest bool) error {
	factory, err := builder.createFactory(forTest)
	if err != nil {
		return errors.Wrapf(err, "failed to create state factory")
	}
	builder.cs.factory = factory
	return nil
}

// consensusBlockInterval is the single source of the height-dependent
// consensus block interval for FrameTx admission and block building.
func (builder *Builder) consensusBlockInterval() func(uint64) time.Duration {
	return consensusfsm.NewConsensusConfig(
		builder.cfg.Consensus.RollDPoS.FSM,
		builder.cfg.DardanellesUpgrade,
		builder.cfg.WakeUpgrade,
		builder.cfg.Genesis,
		builder.cfg.Consensus.RollDPoS.Delay,
	).BlockInterval
}

func (builder *Builder) createFactory(forTest bool) (factory.Factory, error) {
	var dao db.KVStore
	var err error
	if builder.cs.factory != nil {
		return builder.cs.factory, nil
	}
	frameTxMode, err := builder.cfg.ActPool.ParseFrameTxAdmissionMode()
	if err != nil {
		return nil, err
	}
	factoryCfg := factory.GenerateConfig(builder.cfg.Chain, builder.cfg.Genesis)
	factoryDBCfg := builder.cfg.DB
	factoryDBCfg.DBType = builder.cfg.Chain.FactoryDBType
	if forTest {
		return factory.NewStateDB(factoryCfg, db.NewMemKVStore(), append([]factory.StateDBOption{
			factory.RegistryStateDBOption(builder.cs.registry),
			factory.BlockIntervalStateDBOption(builder.consensusBlockInterval()),
			factory.FrameTxAdmissionModeStateDBOption(frameTxMode),
		}, builder.factoryOpts...)...)
	}
	opts := []factory.StateDBOption{
		factory.RegistryStateDBOption(builder.cs.registry),
		factory.DefaultPatchOption(),
		factory.BlockIntervalStateDBOption(builder.consensusBlockInterval()),
		factory.FrameTxAdmissionModeStateDBOption(frameTxMode),
	}
	opts = append(opts, builder.factoryOpts...)
	if builder.cfg.Chain.EnableStateDBCaching {
		dao, err = db.CreateKVStoreWithCache(factoryDBCfg, builder.cfg.Chain.TrieDBPath, builder.cfg.Chain.StateDBCacheSize)
	} else {
		dao, err = db.CreateKVStore(factoryDBCfg, builder.cfg.Chain.TrieDBPath)
	}
	if err != nil {
		return nil, err
	}
	return factory.NewStateDB(factoryCfg, dao, opts...)
}

func (builder *Builder) buildElectionCommittee() error {
	ec, err := builder.createElectionCommittee()
	if err != nil {
		return errors.Wrapf(err, "failed to create election committee")
	}
	if ec != nil {
		builder.cs.electionCommittee = ec
		builder.cs.lifecycle.Add(ec)
	}
	return nil
}

func (builder *Builder) createElectionCommittee() (committee.Committee, error) {
	if builder.cs.electionCommittee != nil {
		return builder.cs.electionCommittee, nil
	}
	if !builder.cfg.Genesis.EnableGravityChainVoting {
		return nil, nil
	}
	cfg := builder.cfg

	committeeConfig := builder.cfg.Chain.Committee
	committeeConfig.GravityChainStartHeight = builder.cfg.Genesis.GravityChainStartHeight
	if committeeConfig.GravityChainStartHeight == 0 {
		return nil, nil
	}
	committeeConfig.GravityChainCeilingHeight = cfg.Genesis.GravityChainCeilingHeight
	committeeConfig.GravityChainHeightInterval = cfg.Genesis.GravityChainHeightInterval
	committeeConfig.RegisterContractAddress = cfg.Genesis.RegisterContractAddress
	committeeConfig.StakingContractAddress = cfg.Genesis.StakingContractAddress
	committeeConfig.VoteThreshold = cfg.Genesis.VoteThreshold
	committeeConfig.ScoreThreshold = "0"
	committeeConfig.StakingContractAddress = cfg.Genesis.StakingContractAddress
	committeeConfig.SelfStakingThreshold = cfg.Genesis.SelfStakingThreshold

	arch, err := committee.NewArchive(
		cfg.Chain.GravityChainDB.DbPath,
		cfg.Chain.GravityChainDB.NumRetries,
		committeeConfig.GravityChainStartHeight,
		committeeConfig.GravityChainHeightInterval,
	)
	if err != nil {
		return nil, err
	}
	return committee.NewCommittee(arch, committeeConfig)
}

func (builder *Builder) buildActionPool() error {
	frameTxMode, err := builder.cfg.ActPool.ParseFrameTxAdmissionMode()
	if err != nil {
		return errors.Wrap(err, "invalid actpool config")
	}
	builder.cs.frameTxAdmissionMode = frameTxMode
	if builder.cs.actpool == nil {
		options := []actpool.Option{}
		if builder.cfg.ActPool.Store != nil {
			d := &action.Deserializer{}
			d.SetEvmNetworkID(builder.cfg.Chain.EVMNetworkID)
			options = append(options, actpool.WithStore(
				*builder.cfg.ActPool.Store,
				func(selp *action.SealedEnvelope) ([]byte, error) {
					return proto.Marshal(selp.Proto())
				},
				func(blob []byte) (*action.SealedEnvelope, error) {
					a := &iotextypes.Action{}
					if err := proto.Unmarshal(blob, a); err != nil {
						return nil, err
					}
					se, err := d.ActionToSealedEnvelope(a)
					if err != nil {
						return nil, err
					}
					return se, nil
				}))
		}
		if builder.cfg.ActPool.EnableBundlePool {
			bp := actpool.NewBundlePool(builder.cfg.Genesis)
			options = append(options, actpool.WithBundlePool(bp))
		}
		// Refuse actions that name a special address constant in an address
		// field: they cannot execute. Ahead of the protocol validator, whose
		// checks can compare these addresses. On Add and bundle ingress only,
		// not block validation -- see actpool.NewSpecialAddressRejectValidator.
		options = append(options, actpool.WithAdmissionValidator(
			actpool.NewSpecialAddressRejectValidator(),
		))
		// Refuse actions the protocols themselves will certainly reject, so a
		// feature-gated action no proposer can include is turned away at
		// submission instead of taking a nonce and stalling the account until
		// it expires.
		//
		// The registry is passed by pointer and read at validation time: the
		// protocols are registered after this pool is built, so the slice is
		// still empty right now. Registered as a private validator on purpose --
		// see WithPrivateValidator.
		options = append(options, actpool.WithPrivateValidator(
			actpool.NewProtocolValidator(builder.cs.registry, builder.cs.factory),
		))
		if builder.cfg.Chain.RejectSetCodeTx {
			// Admission-only EIP-7702 filter: refuse type-4 SetCode txs as they
			// enter the mempool. Private (Add-only) on purpose -- block validation
			// must keep accepting committed type-4 blocks. See
			// actpool.NewSetCodeRejectValidator.
			options = append(options, actpool.WithPrivateValidator(
				actpool.NewSetCodeRejectValidator(),
			))
		}
		// The mint holds back, and keeps in the pool, every action whose sender
		// has code (an EIP-7702 delegation). Refuse them at admission wherever
		// the mint does that. Private (Add-only) on purpose -- blocks that
		// include such actions are valid. See
		// actpool.NewDelegatedSenderRejectValidator.
		if f, ok := builder.cs.factory.(interface{ MintGasDebitRiskCheckEnabled() bool }); ok && f.MintGasDebitRiskCheckEnabled() {
			options = append(options, actpool.WithPrivateValidator(
				actpool.NewDelegatedSenderRejectValidator(builder.cs.factory),
			))
		}
		// Admission-only EIP-8141 FrameTx PROOF/VERIFY validator: ensures
		// unauthenticated FrameTx envelopes cannot enter queues or replace
		// legitimate pending transactions.
		cs := builder.cs
		frameTxValidator := evm.NewFrameTxAdmissionValidator(
			builder.cs.factory,
			builder.cfg.Chain.EVMNetworkID,
			evm.WithAdmissionMode(frameTxMode),
			evm.WithAdmissionParent(cs.frameTxParent),
			evm.WithAdmissionBlockInfo(
				nil,
				func(h uint64) (hash.Hash256, error) {
					if cs.chain == nil {
						return hash.ZeroHash256, nil
					}
					hdr, err := cs.chain.BlockHeaderByHeight(h)
					if err != nil || hdr == nil {
						return hash.ZeroHash256, err
					}
					return hdr.HashBlock(), nil
				},
			),
			evm.WithAdmissionBlockInterval(builder.consensusBlockInterval()),
		)
		builder.cs.frameTxAdmission = frameTxValidator
		options = append(options,
			actpool.WithPrivateValidator(frameTxValidator),
			actpool.WithBaseFeeFunc(cs.nextBlockBaseFee),
			actpool.WithFrameTxParent(cs.frameTxParent),
		)
		ac, err := actpool.NewActPool(builder.cfg.Genesis, builder.cs.factory, builder.cfg.ActPool, options...)
		if err != nil {
			return errors.Wrap(err, "failed to create actpool")
		}
		builder.cs.actpool = ac
	}
	// Add action validators
	builder.cs.actpool.AddActionEnvelopeValidators(
		protocol.NewGenericValidator(builder.cs.factory, accountutil.AccountState),
	)

	return nil
}

func (builder *Builder) buildBlockDAO(forTest bool) error {
	if builder.cs.blockdao != nil {
		return nil
	}

	indexers := []blockdao.BlockIndexer{builder.cs.factory}
	if !builder.cfg.Chain.EnableAsyncIndexWrite && builder.cs.indexer != nil {
		indexers = append(indexers, builder.cs.indexer)
	}
	if builder.cs.bfIndexer != nil {
		indexers = append(indexers, builder.cs.bfIndexer)
	}
	var (
		cfg       = builder.cfg
		err       error
		store     blockdao.BlockStore
		blobStore blockdao.BlobStore
		opts      []blockdao.Option
	)
	if forTest {
		store, err = filedao.NewFileDAOInMemForTest()
	} else {
		path := builder.cfg.Chain.ChainDBPath
		// NOTE: assign to the err declared above rather than declaring a new one.
		// A ":=" here shadows it for the whole block, and the store-construction
		// error below would then never reach the "if err != nil" after the block.
		var uri *url.URL
		uri, err = url.Parse(path)
		if err != nil {
			return errors.Wrapf(err, "failed to parse chain db path %s", path)
		}
		serializer := block.NewDeserializer(builder.cfg.Chain.EVMNetworkID)
		switch uri.Scheme {
		case "grpc":
			cacheSize := uint64(256)
			if cfg.Chain.HistoryBlockRetention > 0 {
				cacheSize = cfg.Chain.HistoryBlockRetention
			}
			store = blockdao.NewGrpcBlockDAO(
				uri.Host,
				uri.Query().Get("insecure") == "true",
				serializer,
				cacheSize,
			)
		case "file", "":
			dbConfig := cfg.DB
			dbConfig.DbPath = uri.Path
			store, err = filedao.NewFileDAO(dbConfig, serializer)
		default:
			return errors.Errorf("unsupported blockdao scheme %s", uri.Scheme)
		}
		dbConfig := cfg.DB
		if bsPath := cfg.Chain.BlobStoreDBPath; len(bsPath) > 0 {
			blocksPerHour := time.Hour / cfg.WakeUpgrade.BlockInterval
			dbConfig.DbPath = bsPath
			blobStore = blockdao.NewBlobStore(
				db.NewBoltDB(dbConfig),
				uint64(blocksPerHour)*uint64(cfg.Chain.BlobStoreRetentionDays)*24,
			)
			opts = append(opts, blockdao.WithBlobStore(blobStore))
		}
		if path := cfg.Chain.PatchReceiptIndexPath; len(path) > 0 {
			dbConfig.DbPath = path
			dbConfig.ReadOnly = true
			opts = append(opts, blockdao.WithReceiptIndexer(blockdao.NewReceiptIndexer(db.NewBoltDB(dbConfig), cfg.Chain.PatchReceiptIndexEndHeight)))
		}
		if path := cfg.Chain.PatchTransactionLogPath; len(path) > 0 {
			dbConfig.DbPath = path
			dbConfig.ReadOnly = true
			opts = append(opts, blockdao.WithTransactionLogIndexer(
				blockdao.NewTransactionLogIndexer(db.NewBoltDB(dbConfig), blockdao.WithPreloadHeights())))
		}
	}
	if err != nil {
		return err
	}
	if cfg.Chain.StopAtHeight > 0 {
		opts = append(opts, blockdao.WithStopAtHeight(cfg.Chain.StopAtHeight))
	}
	builder.cs.blockdao = blockdao.NewBlockDAOWithIndexersAndCache(
		store, indexers, cfg.DB.MaxCacheSize, opts...)

	return nil
}

func (builder *Builder) blocksToDurationFn(start uint64, end uint64, viewAt uint64) time.Duration {
	if viewAt < builder.cfg.Genesis.WakeBlockHeight {
		return time.Duration(end-start) * builder.cfg.DardanellesUpgrade.BlockInterval
	}
	return time.Duration(end-start) * builder.cfg.WakeUpgrade.BlockInterval
}

func (builder *Builder) buildContractStakingIndexer(forTest bool) error {
	if !builder.cfg.Chain.EnableStakingProtocol {
		return nil
	}
	if forTest {
		builder.cs.contractStakingIndexer = nil
		builder.cs.contractStakingIndexerV2 = nil
		builder.cs.contractStakingIndexerV3 = nil
		return nil
	}
	dbConfig := builder.cfg.DB
	dbConfig.DbPath = builder.cfg.Chain.ContractStakingIndexDBPath
	kvstore := db.NewBoltDB(dbConfig)
	voteCalcConsts := builder.cfg.Genesis.VoteWeightCalConsts
	calculateVotesWeight := func(v *staking.VoteBucket) *big.Int {
		return staking.CalculateVoteWeight(voteCalcConsts, v, false)
	}
	// build contract staking indexer
	if builder.cs.contractStakingIndexer == nil && len(builder.cfg.Genesis.SystemStakingContractAddress) > 0 {
		indexer, err := contractstaking.NewContractStakingIndexer(
			kvstore,
			contractstaking.Config{
				ContractAddress:      builder.cfg.Genesis.SystemStakingContractAddress,
				ContractDeployHeight: builder.cfg.Genesis.SystemStakingContractHeight,
				CalculateVoteWeight:  calculateVotesWeight,
				BlocksToDuration:     builder.blocksToDurationFn,
			})
		if err != nil {
			return err
		}
		builder.cs.contractStakingIndexer = indexer
		builder.cs.factory.AddDependency(indexer)
	}
	// build contract staking indexer v2
	if builder.cs.contractStakingIndexerV2 == nil && len(builder.cfg.Genesis.SystemStakingContractV2Address) > 0 {
		contractAddr, err := address.FromString(builder.cfg.Genesis.SystemStakingContractV2Address)
		if err != nil {
			return errors.Wrapf(err, "failed to parse contract address %s", builder.cfg.Genesis.SystemStakingContractV2Address)
		}
		indexer, err := stakingindex.NewIndexer(
			kvstore,
			contractAddr,
			builder.cfg.Genesis.SystemStakingContractV2Height,
			builder.blocksToDurationFn,
			stakingindex.WithMuteHeight(builder.cfg.Genesis.WakeBlockHeight),
			stakingindex.WithCalculateUnmutedVoteWeightFn(calculateVotesWeight),
		)
		if err != nil {
			return err
		}
		builder.cs.contractStakingIndexerV2 = indexer
		builder.cs.factory.AddDependency(indexer)
	}
	// build contract staking indexer v3
	if builder.cs.contractStakingIndexerV3 == nil && len(builder.cfg.Genesis.SystemStakingContractV3Address) > 0 {
		contractAddr, err := address.FromString(builder.cfg.Genesis.SystemStakingContractV3Address)
		if err != nil {
			return errors.Wrapf(err, "failed to parse contract address %s", builder.cfg.Genesis.SystemStakingContractV3Address)
		}
		indexer, err := stakingindex.NewIndexer(
			kvstore,
			contractAddr,
			builder.cfg.Genesis.SystemStakingContractV3Height,
			builder.blocksToDurationFn,
			stakingindex.EnableTimestamped(),
			stakingindex.WithCalculateUnmutedVoteWeightFn(calculateVotesWeight),
		)
		if err != nil {
			return err
		}
		builder.cs.contractStakingIndexerV3 = indexer
		builder.cs.factory.AddDependency(indexer)
	}
	return nil
}

func (builder *Builder) buildGatewayComponents(forTest bool) error {
	indexer, bfIndexer, candidateIndexer, candBucketsIndexer, err := builder.createGateWayComponents(forTest)
	if err != nil {
		return errors.Wrapf(err, "failed to create gateway components")
	}
	builder.cs.candidateIndexer = candidateIndexer
	if builder.cs.candidateIndexer != nil {
		builder.cs.lifecycle.Add(builder.cs.candidateIndexer)
	}
	builder.cs.candBucketsIndexer = candBucketsIndexer
	if builder.cs.candBucketsIndexer != nil {
		builder.cs.lifecycle.Add(builder.cs.candBucketsIndexer)
	}
	builder.cs.bfIndexer = bfIndexer
	builder.cs.indexer = indexer

	return nil
}

func (builder *Builder) createGateWayComponents(forTest bool) (
	indexer blockindex.Indexer,
	bfIndexer blockindex.BloomFilterIndexer,
	candidateIndexer *poll.CandidateIndexer,
	candBucketsIndexer *staking.CandidatesBucketsIndexer,
	err error,
) {
	_, gateway := builder.cfg.Plugins[config.GatewayPlugin]
	if !gateway {
		return
	}

	if forTest {
		indexer, err = blockindex.NewIndexer(db.NewMemKVStore(), builder.cfg.Genesis.Hash())
		if err != nil {
			return
		}
		bfIndexer, err = blockindex.NewBloomfilterIndexer(db.NewMemKVStore(), builder.cfg.Indexer)
		if err != nil {
			return
		}
		candidateIndexer, err = poll.NewCandidateIndexer(db.NewMemKVStore())
		if err != nil {
			return
		}
		if builder.cfg.Chain.EnableStakingIndexer {
			candBucketsIndexer, err = staking.NewStakingCandidatesBucketsIndexer(db.NewMemKVStore())
		}
		return
	}
	dbConfig := builder.cfg.DB
	dbConfig.DbPath = builder.cfg.Chain.IndexDBPath
	indexer, err = blockindex.NewIndexer(db.NewBoltDB(dbConfig), builder.cfg.Genesis.Hash())
	if err != nil {
		return
	}

	// create bloomfilter indexer
	dbConfig.DbPath = builder.cfg.Chain.BloomfilterIndexDBPath
	bfIndexer, err = blockindex.NewBloomfilterIndexer(db.NewBoltDB(dbConfig), builder.cfg.Indexer)
	if err != nil {
		return
	}

	// create candidate indexer
	dbConfig.DbPath = builder.cfg.Chain.CandidateIndexDBPath
	candidateIndexer, err = poll.NewCandidateIndexer(db.NewBoltDB(dbConfig))
	if err != nil {
		return
	}

	// create staking indexer
	if builder.cfg.Chain.EnableStakingIndexer {
		dbConfig.DbPath = builder.cfg.Chain.StakingIndexDBPath
		candBucketsIndexer, err = staking.NewStakingCandidatesBucketsIndexer(db.NewBoltDB(dbConfig))
	}
	return
}

func (builder *Builder) buildBlockchain(forSubChain, forTest bool) error {
	builder.cs.chain = builder.createBlockchain(forSubChain, forTest)
	builder.cs.lifecycle.Add(builder.cs.chain)
	builder.cs.lifecycle.Add(builder.cs.actpool)
	if err := builder.cs.chain.AddSubscriber(builder.cs.actpool); err != nil {
		return errors.Wrap(err, "failed to add actpool as subscriber")
	}
	if sub, ok := builder.cs.p2pAgent.(blockchain.BlockCreationSubscriber); ok {
		if err := builder.cs.chain.AddSubscriber(sub); err != nil {
			return errors.Wrap(err, "failed to add p2p agent as subscriber")
		}
	} else {
		log.L().Info("p2p agent does not implement BlockCreationSubscriber, skip adding it as subscriber")
	}

	if builder.cs.indexer != nil && builder.cfg.Chain.EnableAsyncIndexWrite {
		// config asks for a standalone indexer
		indexBuilder, err := blockindex.NewIndexBuilder(builder.cs.chain.ChainID(), builder.cfg.Genesis, builder.cs.blockdao, builder.cs.indexer)
		if err != nil {
			return errors.Wrap(err, "failed to create index builder")
		}
		builder.cs.lifecycle.Add(indexBuilder)
		if err := builder.cs.chain.AddSubscriber(indexBuilder); err != nil {
			return errors.Wrap(err, "failed to add index builder as subscriber")
		}
	}
	return nil
}

func (builder *Builder) createBlockchain(forSubChain, forTest bool) blockchain.Blockchain {
	if builder.cs.chain != nil {
		return builder.cs.chain
	}
	var chainOpts []blockchain.Option
	if !forSubChain {
		chainOpts = append(chainOpts, blockchain.BlockValidatorOption(block.NewValidator(builder.cs.factory, builder.cs.actpool)))
	} else {
		chainOpts = append(chainOpts, blockchain.BlockValidatorOption(builder.cs.factory))
	}
	var mintOpts []factory.MintOption
	if builder.cfg.Consensus.Scheme == config.RollDPoSScheme {
		mintOpts = append(mintOpts, factory.WithTimeoutOption(builder.cfg.Chain.MintTimeout))
		consensusCfg := consensusfsm.NewConsensusConfig(
			builder.cfg.Consensus.RollDPoS.FSM,
			builder.cfg.DardanellesUpgrade,
			builder.cfg.WakeUpgrade,
			builder.cfg.Genesis,
			builder.cfg.Consensus.RollDPoS.Delay,
		)
		mintOpts = append(mintOpts, factory.WithTimeoutFuncOption(func(height uint64) time.Duration {
			// Cap minting at 55% of AcceptBlockTTL so proposal serialization,
			// global P2P propagation, and validator execution fit inside the
			// block acceptance window across both 2.5s and sub-second intervals.
			ttl := consensusCfg.AcceptBlockTTL(height)
			if ttl <= 0 {
				return 0
			}
			const minMintTimeout = 50 * time.Millisecond
			return max(ttl*55/100, minMintTimeout)
		}))
	}
	builder.cs.minter = factory.NewMinter(builder.cs.factory, builder.cs.actpool, mintOpts...)
	return blockchain.NewBlockchain(builder.cfg.Chain, builder.cfg.Genesis, builder.cs.blockdao, builder.cs.minter, chainOpts...)
}

func (builder *Builder) buildNodeInfoManager() error {
	cs := builder.cs
	stk := staking.FindProtocol(cs.Registry())
	if stk == nil {
		return errors.New("cannot find staking protocol")
	}
	var dm *nodeinfo.InfoManager
	if builder.cfg.System.Active {
		dm = nodeinfo.NewInfoManager(&builder.cfg.NodeInfo, cs.p2pAgent, cs.chain, builder.cfg.WakeUpgrade.BlockInterval, builder.cfg.Chain.ProducerPrivateKeys()...)
	} else {
		dm = nodeinfo.NewInfoManager(&builder.cfg.NodeInfo, cs.p2pAgent, cs.chain, builder.cfg.WakeUpgrade.BlockInterval)
	}
	builder.cs.nodeInfoManager = dm
	builder.cs.lifecycle.Add(dm)
	return nil
}

// commitSyncedBlock validates and commits a block received from block sync, retrying
// the failures that are expected to clear on their own. committed reports whether the
// block was actually appended: it is false, with a nil error, when the block store has
// already moved past the block's height, so there is nothing left to do for it.
func commitSyncedBlock(
	chain blockchain.Blockchain,
	blk *block.Block,
	retries int,
	opts ...blockchain.BlockValidationOption,
) (committed bool, err error) {
	for i := 0; i < retries; i++ {
		if err = chain.ValidateBlock(blk, opts...); err == nil {
			if err = chain.CommitBlock(blk); err == nil {
				return true, nil
			}
		}
		switch errors.Cause(err) {
		case blockchain.ErrInvalidTipHeight:
			log.L().Debug("Skip block.", zap.Error(err), zap.Uint64("height", blk.Height()))
			return false, nil
		case block.ErrDeltaStateMismatch:
			log.L().Debug("Delta state mismatched.", zap.Uint64("height", blk.Height()))
		case blockdao.ErrRemoteHeightTooLow:
			if retries == 1 {
				retries = 4
			}
			log.L().Debug("Remote height too low.", zap.Uint64("height", blk.Height()))
			time.Sleep(100 * time.Millisecond)
		default:
			log.L().Debug("Failed to commit the block.", zap.Error(err), zap.Uint64("height", blk.Height()))
			return false, err
		}
	}
	return false, err
}

func (builder *Builder) buildBlockSyncer() error {
	builder.cs.syncBufferSize = builder.cfg.BlockSync.BufferSize
	if builder.cs.blocksync != nil {
		return nil
	}
	if builder.cfg.Consensus.Scheme == config.StandaloneScheme {
		builder.cs.blocksync = blocksync.NewDummyBlockSyncer()
		return nil
	}

	p2pAgent := builder.cs.p2pAgent
	chain := builder.cs.chain
	consens := builder.cs.consensus
	dao := builder.cs.blockdao
	cfg := builder.cfg

	blocksync, err := blocksync.NewBlockSyncer(
		builder.cfg.BlockSync,
		chain.TipHeight,
		func(height uint64) (*block.Block, error) {
			blk, err := dao.GetBlockByHeight(height)
			if err != nil {
				return blk, err
			}
			if blk.HasBlob() {
				// block already has blob sidecar attached
				return blk, nil
			}
			sidecars, hashes, err := dao.GetBlobsByHeight(height)
			if errors.Cause(err) == db.ErrNotExist {
				// the block does not have blob or blob has expired
				return blk, nil
			}
			if err != nil {
				return nil, err
			}
			deser := (&action.Deserializer{}).SetEvmNetworkID(builder.cfg.Chain.EVMNetworkID)
			return blk.WithBlobSidecars(sidecars, hashes, deser)
		},
		func(blk *block.Block) error {
			if err := consens.ValidateBlockFooter(blk); err != nil {
				log.L().Debug("Failed to validate block footer.", zap.Error(err), zap.Uint64("height", blk.Height()))
				return err
			}
			retries := 1
			if !builder.cfg.Genesis.IsHawaii(blk.Height()) {
				retries = 4
			}
			opts := []blockchain.BlockValidationOption{}
			if now := time.Now(); now.After(blk.Timestamp()) &&
				blk.Height()+cfg.Genesis.MinBlocksForBlobRetention <= estimateTipHeight(&cfg, blk, now.Sub(blk.Timestamp())) {
				opts = append(opts, blockchain.SkipSidecarValidationOption())
			}
			committed, err := commitSyncedBlock(chain, blk, retries, opts...)
			if err != nil {
				log.L().Debug("Failed to commit block.", zap.Error(err), zap.Uint64("height", blk.Height()))
				return err
			}
			if !committed {
				return nil
			}
			log.L().Info("Successfully committed block.", zap.Uint64("height", blk.Height()))
			consens.Calibrate(blk.Height())
			return nil
		},
		p2pAgent.ConnectedPeers,
		p2pAgent.UnicastOutbound,
		p2pAgent.BlockPeer,
		builder.cs.nodeInfoManager,
	)
	if err != nil {
		return errors.Wrap(err, "failed to create block syncer")
	}
	builder.cs.blocksync = blocksync
	builder.cs.lifecycle.Add(blocksync)

	return nil
}

func (builder *Builder) buildActionSyncer() error {
	if builder.cs.actionsync != nil {
		return nil
	}
	p2pAgent := builder.cs.p2pAgent
	actionsync := actsync.NewActionSync(builder.cfg.ActionSync, &actsync.Helper{
		P2PNeighbor:     p2pAgent.ConnectedPeers,
		UnicastOutbound: p2pAgent.UnicastOutbound,
	})
	builder.cs.actionsync = actionsync
	builder.cs.lifecycle.Add(actionsync)
	return nil
}

// warnDeprecatedStakingPatchHeight logs the deprecated chain-level staking patch height that is
// still present in a node's config. The genesis value is the one in effect.
func warnDeprecatedStakingPatchHeight(key string, chain, genesis uint64) {
	if chain == 0 {
		return
	}
	log.L().Warn("deprecated config key is ignored, the height comes from genesis",
		zap.String("key", key),
		zap.Uint64("ignoredValue", chain),
		zap.Uint64("genesisValue", genesis))
}

func (builder *Builder) registerStakingProtocol() error {
	if !builder.cfg.Chain.EnableStakingProtocol {
		return nil
	}
	warnDeprecatedStakingPatchHeight("chain.persistStakingPatchBlock",
		builder.cfg.Chain.PersistStakingPatchBlock, builder.cfg.Genesis.PersistStakingPatchBlock)
	warnDeprecatedStakingPatchHeight("chain.fixAliasForNonStopHeight",
		builder.cfg.Chain.FixAliasForNonStopHeight, builder.cfg.Genesis.FixAliasForNonStopHeight)
	consensusCfg := consensusfsm.NewConsensusConfig(builder.cfg.Consensus.RollDPoS.FSM, builder.cfg.DardanellesUpgrade, builder.cfg.WakeUpgrade, builder.cfg.Genesis, builder.cfg.Consensus.RollDPoS.Delay)
	opts := []staking.Option{}
	if builder.cs.contractStakingIndexerV3 != nil {
		opts = append(opts, staking.WithContractStakingIndexerV3(builder.cs.contractStakingIndexerV3))
	}
	opts = append(opts, staking.WithBlockStore(builder.cs.blockdao))
	// The Hermes opt-in migration consults DelegateProfile before opting a
	// candidate in. The reader runs a simulated view call, which staking cannot
	// build itself without importing evm or poll; this is the seam.
	opts = append(opts, staking.WithDelegateProfileReader(poll.NewDelegateProfileContractReader))
	opts = append(opts, staking.WithCandidateTransferGuardHeight(builder.cfg.Chain.CandidateTransferGuardHeight))
	opts = append(opts, builder.stakingOpts...)
	stakingProtocol, err := staking.NewProtocol(
		staking.HelperCtx{
			DepositGas:    rewarding.DepositGas,
			BlockInterval: consensusCfg.BlockInterval,
		},
		&staking.BuilderConfig{
			Staking:                       builder.cfg.Genesis.Staking,
			PersistStakingPatchBlock:      builder.cfg.Genesis.PersistStakingPatchBlock,
			FixAliasForNonStopHeight:      builder.cfg.Genesis.FixAliasForNonStopHeight,
			SkipContractStakingViewHeight: builder.cfg.Genesis.XinguBlockHeight,
			StakingPatchDir:               builder.cfg.Chain.StakingPatchDir,
			Revise: staking.ReviseConfig{
				VoteWeight:                  builder.cfg.Genesis.VoteWeightCalConsts,
				ReviseHeights:               []uint64{builder.cfg.Genesis.GreenlandBlockHeight, builder.cfg.Genesis.HawaiiBlockHeight},
				CorrectCandsHeight:          builder.cfg.Genesis.OkhotskBlockHeight,
				SelfStakeBucketReviseHeight: builder.cfg.Genesis.UpernavikBlockHeight,
				CorrectCandSelfStakeHeight:  builder.cfg.Genesis.VanuatuBlockHeight,
			},
		},
		builder.blocksToDurationFn,
		builder.cs.candBucketsIndexer,
		builder.cs.contractStakingIndexer,
		builder.cs.contractStakingIndexerV2,
		opts...,
	)
	if err != nil {
		return err
	}
	// The guard height is a soft-fork parameter that only local config sets.
	// Log the value the protocol ended up with, after all options, so an
	// operator can check it against the agreed network-wide height.
	if h := stakingProtocol.CandidateTransferGuardHeight(); h == 0 {
		log.L().Info("Candidate transfer guard is off.")
	} else {
		log.L().Info("Candidate transfer guard is on.", zap.Uint64("height", h))
	}

	return stakingProtocol.Register(builder.cs.registry)
}

func (builder *Builder) registerRewardingProtocol() error {
	// TODO: rewarding protocol for standalone mode is weird, rDPoSProtocol could be passed via context
	opts := []rewarding.Option{}
	if contract := builder.cfg.Genesis.Blockchain.AutoDepositContractAddress; contract != "" {
		bridge, err := autodeposit.New(contract)
		if err != nil {
			return errors.Wrap(err, "failed to construct autodeposit bridge")
		}
		opts = append(opts, rewarding.WithAutoDepositBridge(bridge))
	}
	opts = append(opts, builder.rewardingOpts...)
	return rewarding.NewProtocol(builder.cfg.Genesis.Rewarding, opts...).Register(builder.cs.registry)
}

func (builder *Builder) registerAccountProtocol() error {
	return account.NewProtocol(rewarding.DepositGas).Register(builder.cs.registry)
}

func (builder *Builder) registerExecutionProtocol() error {
	// The EIP-7702 authority check runs in block execution, so it reads the
	// blacklist from genesis; the actpool config only governs admission.
	blackList, activeHeight, removal := builder.cfg.Genesis.SetCodeAuthorityBlackListParams()
	isBlackListed := actpool.IsBlackListedFunc(blackList, activeHeight, removal, builder.cfg.Genesis.ZanzibarBlockHeight)
	// Per IIP-64 Rev 16, Atlantic does NOT enforce a consensus-layer staking/
	// candidate/reward lock guard (which allowed third-party griefing via 100 IOTX
	// candidate operator assignment and caused O(candidates) scan DoS). Core O(1)
	// target checks (non-zero, non-self, non-precompile, non-0x81a1, deployed code)
	// run in-protocol inside go-ethereum; staking/candidate/reward warnings belong
	// in wallets.
	return execution.NewProtocol(nil, rewarding.DepositGas, nil, isBlackListed).
		Register(builder.cs.registry)
}

func (builder *Builder) registerRollDPoSProtocol() error {
	if builder.cfg.Consensus.Scheme != config.RollDPoSScheme {
		return nil
	}
	if err := rolldpos.NewProtocol(
		builder.cfg.Genesis.NumCandidateDelegates,
		builder.cfg.Genesis.NumDelegates,
		builder.cfg.Genesis.NumSubEpochs,
		rolldpos.EnableDardanellesSubEpoch(builder.cfg.Genesis.DardanellesBlockHeight, builder.cfg.Genesis.DardanellesNumSubEpochs),
		rolldpos.EnableWakeSubEpoch(builder.cfg.Genesis.WakeBlockHeight, builder.cfg.Genesis.WakeNumSubEpochs),
	).Register(builder.cs.registry); err != nil {
		return err
	}
	factory := builder.cs.factory
	chain := builder.cs.chain
	pollProtocol, err := poll.NewProtocol(
		builder.cfg.Consensus.Scheme,
		builder.cfg.Chain,
		builder.cfg.Genesis,
		builder.cs.candidateIndexer,
		func(ctx context.Context, contract string, params []byte, correctGas bool) ([]byte, error) {
			gasLimit := uint64(1000000)
			if correctGas {
				gasLimit *= 10
			}
			elp := (&action.EnvelopeBuilder{}).SetNonce(1).SetGasLimit(gasLimit).
				SetAction(action.NewExecution(contract, big.NewInt(0), params)).Build()

			addr, err := address.FromString(address.ZeroAddress)
			if err != nil {
				return nil, err
			}
			bcCtx := protocol.MustGetBlockchainCtx(ctx)
			ctx = evm.WithHelperCtx(ctx, evm.HelperContext{
				GetBlockHash:   bcCtx.GetBlockHash,
				GetBlockTime:   bcCtx.GetBlockTime,
				DepositGasFunc: rewarding.DepositGas,
			})
			ws, err := factory.WorkingSet(ctx)
			if err != nil {
				return nil, err
			}
			// on an erigon archive node the working set holds a read-only DB transaction
			defer ws.Close()
			data, _, err := evm.SimulateExecution(ctx, ws, addr, elp)
			return data, err
		},
		candidatesutil.CandidatesFromDB,
		candidatesutil.ProbationListFromDB,
		candidatesutil.UnproductiveDelegateFromDB,
		builder.cs.electionCommittee,
		staking.FindProtocol(builder.cs.registry),
		nil,
		func(start, end uint64) (map[string]uint64, error) {
			return blockchain.Productivity(chain, start, end)
		},
		nil,
		nil,
	)
	if err != nil {
		return errors.Wrap(err, "failed to generate poll protocol")
	}
	return pollProtocol.Register(builder.cs.registry)
}

func (builder *Builder) buildConsensusComponent() error {
	p2pAgent := builder.cs.p2pAgent
	copts := []consensus.Option{
		consensus.WithBroadcast(func(msg proto.Message) error {
			return p2pAgent.BroadcastOutbound(context.Background(), msg)
		}),
	}
	if rDPoSProtocol := rolldpos.FindProtocol(builder.cs.registry); rDPoSProtocol != nil {
		copts = append(copts, consensus.WithRollDPoSProtocol(rDPoSProtocol))
		copts = append(copts, consensus.WithBlockBuilderFactory(builder.cs.minter))
	}
	if pollProtocol := poll.FindProtocol(builder.cs.registry); pollProtocol != nil {
		copts = append(copts, consensus.WithPollProtocol(pollProtocol))
	}

	builderCfg := rp.BuilderConfig{
		Chain:              builder.cfg.Chain,
		Consensus:          builder.cfg.Consensus.RollDPoS,
		Scheme:             builder.cfg.Consensus.Scheme,
		DardanellesUpgrade: builder.cfg.DardanellesUpgrade,
		WakeUpgrade:        builder.cfg.WakeUpgrade,
		DB:                 builder.cfg.DB,
		Genesis:            builder.cfg.Genesis,
		SystemActive:       builder.cfg.System.Active,
	}
	component, err := consensus.NewConsensus(builderCfg, builder.cs.chain, builder.cs.factory, copts...)
	if err != nil {
		return errors.Wrap(err, "failed to create consensus component")
	}
	builder.cs.consensus = component
	builder.cs.lifecycle.Add(component)

	return nil
}

const (
	_mainnetChainID      uint32 = 1
	_mainnetEVMNetworkID uint32 = 4689
)

// checkTestnetGrants is the second gate on genesis.TestnetGrants, after the
// mainnet genesis hash check in ValidateTestnetGrants. It catches what that one
// misses: a config derived from mainnet's with a hashed field edited, so the
// hash no longer matches but the node still points at mainnet.
//
// It also re-runs ValidateTestnetGrants, because a Genesis built as a literal
// never reaches genesis.New() -- server/main.go assigns cfg.Genesis after
// config.New has run its validators.
func (builder *Builder) checkTestnetGrants() error {
	g := builder.cfg.Genesis
	if len(g.TestnetGrants) == 0 {
		return nil
	}
	if err := g.ValidateTestnetGrants(); err != nil {
		return err
	}
	if builder.cfg.Chain.ID == _mainnetChainID || builder.cfg.Chain.EVMNetworkID == _mainnetEVMNetworkID {
		return errors.Errorf(
			"genesis testnetGrants must not be used on mainnet (chain ID %d, EVM network ID %d)",
			builder.cfg.Chain.ID, builder.cfg.Chain.EVMNetworkID,
		)
	}
	for _, grant := range g.TestnetGrants {
		log.L().Warn("testnet balance grant is scheduled",
			zap.Uint64("height", grant.Height),
			zap.Int("recipients", len(grant.Recipients)),
		)
	}
	return nil
}

func (builder *Builder) build(forSubChain, forTest bool) (*ChainService, error) {
	if err := builder.checkTestnetGrants(); err != nil {
		return nil, err
	}
	builder.cs.registry = protocol.NewRegistry()
	if builder.cs.p2pAgent == nil {
		builder.cs.p2pAgent = p2p.NewDummyAgent()
	}
	if err := builder.buildFactory(forTest); err != nil {
		return nil, err
	}
	if err := builder.buildElectionCommittee(); err != nil {
		return nil, err
	}
	if err := builder.buildActionPool(); err != nil {
		return nil, err
	}
	if err := builder.buildGatewayComponents(forTest); err != nil {
		return nil, err
	}
	if err := builder.buildContractStakingIndexer(forTest); err != nil {
		return nil, err
	}
	if err := builder.buildBlockDAO(forTest); err != nil {
		return nil, err
	}
	if err := builder.buildBlockchain(forSubChain, forTest); err != nil {
		return nil, err
	}
	// staking protocol need to be put in registry before poll protocol when enabling
	if err := builder.registerStakingProtocol(); err != nil {
		return nil, errors.Wrap(err, "failed to register staking protocol")
	}
	if err := builder.registerAccountProtocol(); err != nil {
		return nil, errors.Wrap(err, "failed to register rewarding protocol")
	}
	if err := builder.registerRollDPoSProtocol(); err != nil {
		return nil, errors.Wrap(err, "failed to register roll dpos related protocols")
	}
	// Needs the epoch arithmetic rolldpos was just registered with, which is
	// why this is not in Genesis.validate().
	if err := checkIIP59EraMargin(builder.cfg.Genesis, builder.cs.registry); err != nil {
		return nil, err
	}
	if err := builder.registerExecutionProtocol(); err != nil {
		return nil, errors.Wrap(err, "failed to register execution protocol")
	}
	if err := builder.registerRewardingProtocol(); err != nil {
		return nil, errors.Wrap(err, "failed to register rewarding protocol")
	}
	if err := builder.buildConsensusComponent(); err != nil {
		return nil, err
	}
	if err := builder.buildNodeInfoManager(); err != nil {
		return nil, err
	}
	if err := builder.buildBlockSyncer(); err != nil {
		return nil, err
	}
	if err := builder.buildActionSyncer(); err != nil {
		return nil, err
	}
	builder.buildDBFileSizeCollector()
	cs := builder.cs
	builder.cs = nil

	return cs, nil
}

// buildDBFileSizeCollector registers a background task that periodically exports the on-disk
// size of each configured DB file as a Prometheus gauge. It is observability-only and has no
// consensus/state impact. Skipped when no DB files are configured (e.g. some test builds).
func (builder *Builder) buildDBFileSizeCollector() {
	if collector := newDBFileSizeCollector(builder.cfg); collector != nil {
		builder.cs.lifecycle.Add(collector)
	}
}

// estimateTipHeight estimates the height of the block at the given time
// it ignores the influence of the block missing in the blockchain
// with positive block intervals it must >= the real head height of the block;
// without them it returns the block's own height
func estimateTipHeight(cfg *config.Config, blk *block.Block, duration time.Duration) uint64 {
	heights, intervals := []uint64{0, cfg.Genesis.DardanellesBlockHeight, cfg.Genesis.WakeBlockHeight}, []time.Duration{cfg.Genesis.BlockInterval, cfg.DardanellesUpgrade.BlockInterval, cfg.WakeUpgrade.BlockInterval}
	tip := blk.Height()
	// Without a positive block interval no blocks can be projected forward.
	for _, interval := range intervals {
		if interval <= 0 {
			return tip
		}
	}
	interval := intervals[0]
	for i := 1; i < len(heights); i++ {
		h := heights[i]
		if tip >= h {
			continue
		}
		interval = intervals[i-1]
		blocksToFork := h - 1 - tip
		// A fork too far ahead for a Duration (e.g. one left at MaxUint64 on
		// a chain that never schedules it) comes after any duration.
		if blocksToFork > uint64(math.MaxInt64/int64(interval)) {
			return tip + uint64(duration/interval)
		}
		durationToFork := time.Duration(blocksToFork) * interval
		if duration <= durationToFork {
			return tip + uint64(duration/interval)
		}
		tip = h - 1
		duration -= durationToFork
	}
	return tip + uint64(duration/intervals[len(intervals)-1])
}

// blockDistance calculates the time duration between two blocks
func blockDistance(cfg *config.Config, start, end, viewAt uint64) time.Duration {
	origHeights := []uint64{0, cfg.Genesis.DardanellesBlockHeight, cfg.Genesis.WakeBlockHeight}
	origIntervals := []time.Duration{
		cfg.Genesis.BlockInterval,
		cfg.DardanellesUpgrade.BlockInterval,
		cfg.WakeUpgrade.BlockInterval,
	}

	viewHeights := []uint64{origHeights[0]}
	viewIntervals := []time.Duration{origIntervals[0]}
	for i := 1; i < len(origHeights); i++ {
		if origHeights[i] <= viewAt {
			viewHeights = append(viewHeights, origHeights[i])
			viewIntervals = append(viewIntervals, origIntervals[i])
		} else {
			break
		}
	}

	return blockDistanceAt(start, end, viewHeights, viewIntervals)
}

func blockDistanceAt(start, end uint64, heights []uint64, intervals []time.Duration) time.Duration {
	if start == end {
		return 0
	} else if start > end {
		start, end = end, start
	}

	distance := time.Duration(0)
	for i := 1; i < len(heights); i++ {
		h := heights[i]
		if start >= h {
			continue
		}
		if end < h {
			distance += time.Duration(end-start) * intervals[i-1]
			start = end
			break
		}
		distance += time.Duration(h-1-start)*intervals[i-1] + intervals[i]
		start = h
	}
	distance += time.Duration(end-start) * intervals[len(intervals)-1]
	return distance
}

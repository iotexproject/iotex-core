// Copyright (c) 2020 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"context"
	"encoding/hex"
	"math"
	"math/big"
	"sort"
	"sync"
	"time"

	"github.com/pkg/errors"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rewarding/delegateprofile"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/contractstaking"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/stakingpb"
	"github.com/iotexproject/iotex-core/v2/blockchain/blockdao"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/state"
)

const (
	// _protocolID is the protocol ID
	_protocolID = "staking"

	// _stakingNameSpace is the bucket name for staking state
	_stakingNameSpace = state.StakingNamespace

	// _candidateNameSpace is the bucket name for candidate state
	_candidateNameSpace = state.CandidateNamespace

	// CandsMapNS is the bucket name to store candidate map
	CandsMapNS = state.CandsMapNamespace

	// MaxDurationNumber is the maximum duration number
	MaxDurationNumber = math.MaxUint64
)

const (
	// keys in the namespace StakingNameSpace are prefixed with 1-byte tag, which serves 2 purposes:
	// 1. to be able to store multiple objects under the same key (like bucket index for voter and candidate)
	// 2. can call underlying KVStore's Filter() to retrieve a certain type of objects
	_const = byte(iota)
	_bucket
	_voterIndex
	_candIndex
	_endorsement
	// _candidateRewardSnapshot is the tag for a CandidateRewardSnapshot blob keyed
	// by a candidate's identity address (see poll_snapshot.go). Written at
	// PutPollResult, read once per epoch by the rewarding protocol under
	// IIP-59. Full key: {_candidateRewardSnapshot} || candID.Bytes().
	_candidateRewardSnapshot
)

// _bucketGuard is the tag for the quantum-safe guard record of a native
// bucket (bucket_guard.go). Full key: {_bucketGuard} || uint64_be(index).
// It is not the next iota value: 6 is contractstaking.LSDVoterIndexPrefix and
// 7-8 are eracow.ControlPrefix/EntryPrefix, all in the same namespace, and
// each tag holds one record type.
const _bucketGuard = byte(9)

// Draft 5 records are isolated from deployed vote buckets and Draft 4 guards.
const (
	_vaultBucket    byte = 10
	_vaultGuard     byte = 11
	_vaultMeta      byte = 12
	_stakingGuardV2 byte = 13
	// IIP-66 staking namespace allocation.
	_candGuard               byte = 14
	_subtreeCert             byte = 15
	_consensusCursor         byte = 16
	_epochCheckpoint         byte = 17
	_epochCommittee          byte = 18
	_usedXMSSKey             byte = 19
	_protectedBucket         byte = 20
	_protectedBucketMeta     byte = 21
	_emergencyElectionFreeze byte = 22
)

// Errors
var (
	ErrWithdrawnBucket      = errors.New("the bucket is already withdrawn")
	ErrEndorsementNotExist  = errors.New("the endorsement does not exist")
	ErrNoSelfStakeBucket    = errors.New("no self-stake bucket")
	ErrCandidateNotExist    = errors.New("the candidate does not exist")
	ErrCandidateDeleted     = errors.New("candidate has been deleted")
	ErrExitNotRequested     = errors.New("exit not requested")
	ErrExitNotScheduled     = errors.New("exit not scheduled")
	ErrExitNotReady         = errors.New("exit not ready")
	ErrExitAlreadyRequested = errors.New("already request exit")
)

var (
	TotalBucketKey = append([]byte{_const}, []byte("totalBucket")...)
)

var (
	_nameKey     = []byte("name")
	_operatorKey = []byte("operator")
	_ownerKey    = []byte("owner")

	_lastExitEpoch = []byte("last_exit_epoch")
)

type (
	// ReceiptError indicates a non-critical error with corresponding receipt status
	ReceiptError interface {
		Error() string
		ReceiptStatus() uint64
	}

	lastExitEpoch struct {
		epoch uint64
	}

	ContractStakeViewBuilder interface {
		Build(ctx context.Context, target uint64) (ContractStakeView, error)
	}

	// Protocol defines the protocol of handling staking
	Protocol struct {
		addr                     address.Address
		config                   Configuration
		candBucketsIndexer       *CandidatesBucketsIndexer
		contractStakingIndexer   ContractStakingIndexerWithBucketType
		contractStakingIndexerV2 ContractStakingIndexer
		contractStakingIndexerV3 ContractStakingIndexer
		voteReviser              *VoteReviser
		patch                    *PatchStore
		helperCtx                HelperCtx
		blockStore               BlockStore
		blocksToDurationFn       func(startHeight, endHeight, currentHeight uint64) time.Duration
		genesisStateSeeder       GenesisStateSeeder
		delegateProfileReader    func(protocol.StateManager) delegateprofile.ContractReader
	}

	// GenesisStateSeeder plants additional genesis state inside the same
	// candidate-state transaction that CreateGenesisStates uses for
	// BootstrapCandidates. See WithGenesisStateSeeder.
	GenesisStateSeeder func(ctx context.Context, csm CandidateStateManager) error

	// Configuration is the staking protocol configuration.
	Configuration struct {
		VoteWeightCalConsts               genesis.VoteWeightCalConsts
		RegistrationConsts                RegistrationConsts
		WithdrawWaitingPeriod             time.Duration
		MinStakeAmount                    *big.Int
		BootstrapCandidates               []genesis.BootstrapCandidate
		PersistStakingPatchBlock          uint64
		FixAliasForNonStopHeight          uint64
		SkipContractStakingViewHeight     uint64
		EndorsementWithdrawWaitingBlocks  uint64
		MigrateContractAddress            string
		TimestampedMigrateContractAddress string
		MinSelfStakeToBeActive            *big.Int
	}
	// HelperCtx is the helper context for staking protocol
	HelperCtx struct {
		BlockInterval func(uint64) time.Duration
		DepositGas    protocol.DepositGas
	}
	// Option is the option to create a protocol
	Option func(*Protocol)
)

// Serialize serializes last exit epoch into bytes
func (le *lastExitEpoch) Serialize() ([]byte, error) {
	return proto.Marshal(&stakingpb.ExitQueue{
		Epoch: le.epoch,
	})
}

// Deserialize deserializes bytes into last exit epoch
func (le *lastExitEpoch) Deserialize(data []byte) error {
	var pb stakingpb.ExitQueue
	if err := proto.Unmarshal(data, &pb); err != nil {
		return err
	}
	le.epoch = pb.Epoch
	return nil
}

// WithContractStakingIndexerV3 sets the contract staking indexer v3
func WithContractStakingIndexerV3(indexer ContractStakingIndexer) Option {
	return func(p *Protocol) {
		p.contractStakingIndexerV3 = indexer
		p.config.TimestampedMigrateContractAddress = indexer.ContractAddress().String()
		return
	}
}

// WithBlockStore sets the block store
func WithBlockStore(bs BlockStore) Option {
	return func(p *Protocol) {
		p.blockStore = bs
	}
}

// WithGenesisStateSeeder sets a seeder invoked from CreateGenesisStates AFTER
// the BootstrapCandidates loop and BEFORE the final Commit. It lets a test
// harness plant candidates + voter buckets directly in the same genesis
// transaction, avoiding the action-pool bottleneck at mainnet-scale voter
// counts. Nothing in production wires this — a node built from config alone
// never reaches it, which is the point of it being an option rather than a
// package-level hook.
func WithGenesisStateSeeder(seeder GenesisStateSeeder) Option {
	return func(p *Protocol) {
		p.genesisStateSeeder = seeder
	}
}

// WithDelegateProfileReader injects the reader used to consult the
// DelegateProfile contract during the Hermes opt-in migration.
//
// It is injected rather than constructed here because the reader runs a
// simulated view call, which lives in the evm package. staking cannot reach the
// existing one in poll (poll imports staking), and importing evm directly would
// add a dependency edge to a package that otherwise only touches state.
// chainservice imports both and wires the two together.
//
// Left unset, the migration falls back to its pre-ZanzibarBeta behaviour of
// migrating on reward address alone.
func WithDelegateProfileReader(fn func(protocol.StateManager) delegateprofile.ContractReader) Option {
	return func(p *Protocol) {
		p.delegateProfileReader = fn
	}
}

// FindProtocol return a registered protocol from registry
func FindProtocol(registry *protocol.Registry) *Protocol {
	if registry == nil {
		return nil
	}
	p, ok := registry.Find(_protocolID)
	if !ok {
		return nil
	}
	rp, ok := p.(*Protocol)
	if !ok {
		log.S().Panic("fail to cast rolldpos protocol")
	}
	return rp
}

// NewProtocol instantiates the protocol of staking
func NewProtocol(
	helperCtx HelperCtx,
	cfg *BuilderConfig,
	blocksToDurationFn func(startHeight, endHeight, currentHeight uint64) time.Duration,
	candBucketsIndexer *CandidatesBucketsIndexer,
	contractStakingIndexer ContractStakingIndexerWithBucketType,
	contractStakingIndexerV2 ContractStakingIndexer,
	opts ...Option,
) (*Protocol, error) {
	h := hash.Hash160b([]byte(_protocolID))
	addr, err := address.FromBytes(h[:])
	if err != nil {
		return nil, err
	}

	minStakeAmount, ok := new(big.Int).SetString(cfg.Staking.MinStakeAmount, 10)
	if !ok {
		return nil, action.ErrInvalidAmount
	}

	minSelfStakeToBeActive, ok := new(big.Int).SetString(cfg.Staking.MinSelfStakeToBeActive, 10)
	if !ok {
		return nil, errors.Wrapf(action.ErrInvalidAmount, "invalid min self stake to be active: %s", cfg.Staking.MinSelfStakeToBeActive)
	}

	regFee, ok := new(big.Int).SetString(cfg.Staking.RegistrationConsts.Fee, 10)
	if !ok {
		return nil, action.ErrInvalidAmount
	}

	minSelfStake, ok := new(big.Int).SetString(cfg.Staking.RegistrationConsts.MinSelfStake, 10)
	if !ok {
		return nil, action.ErrInvalidAmount
	}

	// new vote reviser, revise at greenland
	voteReviser := NewVoteReviser(cfg.Revise)
	migrateContractAddress := ""
	if contractStakingIndexerV2 != nil {
		migrateContractAddress = contractStakingIndexerV2.ContractAddress().String()
	}
	p := &Protocol{
		addr: addr,
		config: Configuration{
			VoteWeightCalConsts: cfg.Staking.VoteWeightCalConsts,
			RegistrationConsts: RegistrationConsts{
				Fee:          regFee,
				MinSelfStake: minSelfStake,
			},
			WithdrawWaitingPeriod:            cfg.Staking.WithdrawWaitingPeriod,
			MinStakeAmount:                   minStakeAmount,
			MinSelfStakeToBeActive:           minSelfStakeToBeActive,
			BootstrapCandidates:              cfg.Staking.BootstrapCandidates,
			PersistStakingPatchBlock:         cfg.PersistStakingPatchBlock,
			FixAliasForNonStopHeight:         cfg.FixAliasForNonStopHeight,
			SkipContractStakingViewHeight:    cfg.SkipContractStakingViewHeight,
			EndorsementWithdrawWaitingBlocks: cfg.Staking.EndorsementWithdrawWaitingBlocks,
			MigrateContractAddress:           migrateContractAddress,
		},
		blocksToDurationFn:       blocksToDurationFn,
		candBucketsIndexer:       candBucketsIndexer,
		voteReviser:              voteReviser,
		patch:                    NewPatchStore(cfg.StakingPatchDir),
		contractStakingIndexer:   contractStakingIndexer,
		helperCtx:                helperCtx,
		contractStakingIndexerV2: contractStakingIndexerV2,
	}
	for _, opt := range opts {
		opt(p)
	}
	return p, nil
}

// ProtocolAddr returns the address generated from protocol id
func ProtocolAddr() address.Address {
	return protocol.HashStringToAddress(_protocolID)
}

// Start starts the protocol
func (p *Protocol) Start(ctx context.Context, sr protocol.StateReader) (protocol.View, error) {
	featureCtx := protocol.MustGetFeatureWithHeightCtx(ctx)
	height, err := sr.Height()
	if err != nil {
		return nil, err
	}

	// load view from SR
	c, _, err := CreateBaseView(protocol.MustGetFeatureCtx(ctx), sr, featureCtx.ReadStateFromDB(height))
	if err != nil {
		return nil, errors.Wrap(err, "failed to start staking protocol")
	}

	if p.needToReadCandsMap(ctx, height) {
		name, operator, owners, err := readCandCenterStateFromStateDB(sr)
		if err != nil {
			// stateDB does not have name/operator map yet
			if name, operator, owners, err = p.patch.Read(height); err != nil {
				return nil, errors.Wrap(err, "failed to read name/operator map")
			}
		}
		if err = c.candCenter.base.loadNameOperatorMapOwnerList(name, operator, owners); err != nil {
			return nil, errors.Wrap(err, "failed to load name/operator map to cand center")
		}
	}
	c.contractsStake = &contractStakeView{}
	checkIndex := func(indexer ContractStakingIndexer) (bool, error) {
		checker := blockdao.GetChecker(ctx)
		if checker == nil {
			return true, nil
		}
		if err := indexer.Start(ctx); err != nil {
			return false, errors.Wrap(err, "failed to start contract staking indexer")
		}
		if indexer.StartHeight() > height {
			return false, nil
		}
		indexerHeight, err := indexer.Height()
		if err != nil {
			return false, errors.Wrap(err, "failed to get contract staking indexer height")
		}
		if indexerHeight > height {
			return false, errors.Errorf("contract staking indexer height %d > current height %d", indexerHeight, height)
		}
		if height == 0 {
			return true, nil
		}
		checkerHeight, err := checker.Height()
		if err != nil {
			return false, errors.Wrap(err, "failed to get checker height")
		}
		if checkerHeight < height {
			return false, errors.Errorf("checker height %d < target height %d", checkerHeight, height)
		}
		if err := checker.CheckIndexer(ctx, indexer, height, func(h uint64) {
			if h%5000 == 0 || h == height {
				log.L().Info("Checking contract staking indexer", zap.Uint64("height", h), zap.String("contract", indexer.ContractAddress().String()))
			}
		}); err != nil {
			return false, err
		}
		return true, nil
	}
	// List of all indexers to process
	indexers := []struct {
		indexer ContractStakingIndexer
		setter  func(ContractStakeView)
		active  bool
	}{
		{indexer: p.contractStakingIndexer, setter: func(v ContractStakeView) { c.contractsStake.v1 = v }},
		{indexer: p.contractStakingIndexerV2, setter: func(v ContractStakeView) { c.contractsStake.v2 = v }},
		{indexer: p.contractStakingIndexerV3, setter: func(v ContractStakeView) { c.contractsStake.v3 = v }},
	}
	// Process all indexers in parallel
	wg := sync.WaitGroup{}
	errChan := make(chan error, len(indexers))
	skipView := p.skipContractStakingView(height)
	for i := range indexers {
		idx := &indexers[i]
		if idx.indexer == nil {
			continue
		}
		wg.Add(1)
		func(indexer ContractStakingIndexer, setter func(ContractStakeView), active *bool) {
			defer wg.Done()
			// First, checking the indexer
			available, err := checkIndex(indexer)
			if err != nil {
				errChan <- errors.Wrapf(err, "failed to check contract staking indexer %s", indexer.ContractAddress())
				return
			}
			*active = available
			// If not skipping view creation, build the view
			if !skipView {
				view, err := NewContractStakeViewBuilder(indexer, p.blockStore).Build(ctx, sr, height)
				if err != nil {
					errChan <- errors.Wrapf(err, "failed to create stake view for contract %s", indexer.ContractAddress())
					return
				}
				setter(view)
			}
		}(idx.indexer, idx.setter, &idx.active)
	}
	wg.Wait()
	close(errChan)
	for err := range errChan {
		if err != nil {
			return nil, err
		}
	}

	return c, nil
}

// CreateGenesisStates is used to setup BootstrapCandidates from genesis config.
func (p *Protocol) CreateGenesisStates(
	ctx context.Context,
	sm protocol.StateManager,
) error {
	if len(p.config.BootstrapCandidates) == 0 && p.genesisStateSeeder == nil {
		return nil
	}
	// TODO: set init values based on ctx
	csm, err := NewCandidateStateManagerWithContext(ctx, sm)
	if err != nil {
		return err
	}
	blkCtx := protocol.MustGetBlockCtx(ctx)
	for _, bc := range p.config.BootstrapCandidates {
		owner, err := address.FromString(bc.OwnerAddress)
		if err != nil {
			return err
		}

		operator, err := address.FromString(bc.OperatorAddress)
		if err != nil {
			return err
		}

		reward, err := address.FromString(bc.RewardAddress)
		if err != nil {
			return err
		}

		selfStake, ok := new(big.Int).SetString(bc.SelfStakingTokens, 10)
		if !ok {
			return action.ErrInvalidAmount
		}
		bucket := NewVoteBucket(owner, owner, selfStake, 7, blkCtx.BlockTimeStamp, true)
		bucketIdx, err := csm.putBucketAndIndex(bucket)
		if err != nil {
			return err
		}
		c := &Candidate{
			Owner:              owner,
			Operator:           operator,
			Reward:             reward,
			Name:               bc.Name,
			Votes:              p.calculateVoteWeight(bucket, true),
			SelfStakeBucketIdx: bucketIdx,
			SelfStake:          selfStake,
		}

		// put in statedb and cand center
		if err := csm.Upsert(c); err != nil {
			return err
		}
		if err := csm.DebitBucketPool(selfStake, true); err != nil {
			return err
		}
	}

	if p.genesisStateSeeder != nil {
		if err := p.genesisStateSeeder(ctx, csm); err != nil {
			return errors.Wrap(err, "genesis state seeder failed")
		}
	}

	// commit updated view
	return errors.Wrap(csm.Commit(ctx), "failed to commit candidate change in CreateGenesisStates")
}

func (p *Protocol) SlashCandidateByOperator(
	ctx context.Context,
	sm protocol.StateManager,
	operator address.Address,
	amount *big.Int,
) error {
	csm, err := NewCandidateStateManagerWithContext(ctx, sm)
	if err != nil {
		return errors.Wrap(err, "failed to create candidate state manager")
	}
	return p.slashCandidate(ctx, csm, csm.GetByOperator(operator), amount)
}

func (p *Protocol) SlashCandidateByID(
	ctx context.Context,
	sm protocol.StateManager,
	id address.Address,
	amount *big.Int,
) error {
	csm, err := NewCandidateStateManagerWithContext(ctx, sm)
	if err != nil {
		return errors.Wrap(err, "failed to create candidate state manager")
	}
	return p.slashCandidate(ctx, csm, csm.GetByIdentifier(id), amount)
}

func (p *Protocol) slashCandidate(
	ctx context.Context,
	csm CandidateStateManager,
	candidate *Candidate,
	amount *big.Int,
) error {
	if amount == nil || amount.Sign() <= 0 {
		return errors.New("nil or non-positive amount")
	}
	if candidate == nil {
		return ErrCandidateNotExist
	}
	if candidate.SelfStakeBucketIdx == candidateNoSelfStakeBucketIndex {
		return errors.Wrap(ErrNoSelfStakeBucket, "failed to slash candidate")
	}
	bucket, err := p.fetchBucket(csm, candidate.SelfStakeBucketIdx)
	if err != nil {
		return errors.Wrap(err, "failed to fetch bucket")
	}
	prevBucket := copyBucket(bucket)
	prevWeightedVotes := p.calculateVoteWeight(bucket, true)
	if bucket.StakedAmount.Cmp(amount) < 0 {
		return errors.Errorf("amount %s is greater than staked amount %s", amount.String(), bucket.StakedAmount.String())
	}
	bucket.StakedAmount.Sub(bucket.StakedAmount, amount)
	if err := csm.updateBucket(bucket.Index, bucket, slashAuth); err != nil {
		return errors.Wrapf(err, "failed to update bucket %d", bucket.Index)
	}
	if err := candidate.SubVote(prevWeightedVotes); err != nil {
		return errors.Wrapf(err, "failed to sub candidate votes")
	}
	weightedVotes := p.calculateVoteWeight(bucket, true)
	if err := candidate.AddVote(weightedVotes); err != nil {
		return errors.Wrapf(err, "failed to add candidate votes")
	}
	if err := candidate.SubSelfStake(amount); err != nil {
		return errors.Wrap(err, "failed to update self stake")
	}
	if err := upsertCandidateAccounting(csm, candidate); err != nil {
		return errors.Wrap(err, "failed to upsert candidate")
	}
	if fCtx, ok := protocol.GetFeatureCtx(ctx); ok && fCtx.EnableQConStageA {
		freeze, err := loadActiveEmergencyFreeze(csm.SR())
		if err != nil {
			return err
		}
		if freeze != nil && bucket.Index < freeze.SnapshotBucketCount {
			cid := candidateID(candidate)
			hasBonus := freeze.HasFrozenSelfStakeBonus(cid, bucket.Index)
			prevEligible := p.eligibleBucketVoteWeight(prevBucket, hasBonus, freeze)
			newEligible := p.eligibleBucketVoteWeight(bucket, hasBonus, freeze)
			if hasBonus {
				newBonus := new(big.Int).Sub(newEligible, p.eligibleBucketVoteWeight(bucket, false, freeze))
				freeze.SetSelfStakeBonus(cid, bucket.Index, newBonus)
			}
			if err := adjustFrozenCandidateWeight(csm.SM(), freeze, cid, prevEligible, newEligible); err != nil {
				return err
			}
		}
	}
	return csm.CreditBucketPool(amount, false)
}

// CreatePreStates updates state manager
func (p *Protocol) CreatePreStates(ctx context.Context, sm protocol.StateManager) error {
	var (
		g          = genesis.MustExtractGenesisContext(ctx)
		blkCtx     = protocol.MustGetBlockCtx(ctx)
		featureCtx = protocol.MustGetFeatureCtx(ctx)
	)
	if blkCtx.BlockHeight == g.GreenlandBlockHeight {
		csr, err := ConstructBaseView(sm)
		if err != nil {
			return err
		}
		view := csr.BaseView()
		if _, err = sm.PutState(view.bucketPool.total, protocol.NamespaceOption(_stakingNameSpace), protocol.KeyOption(_bucketPoolAddrKey)); err != nil {
			return err
		}
		view.bucketPool.EnableSMStorage()
		if err := sm.WriteView(_protocolID, view); err != nil {
			return err
		}
	}
	if blkCtx.BlockHeight == p.config.FixAliasForNonStopHeight &&
		protocol.MustGetFeatureWithHeightCtx(ctx).CandCenterHasAlias(blkCtx.BlockHeight) {
		csm, err := NewCandidateStateManagerWithContext(ctx, sm)
		if err != nil {
			return err
		}
		base := csm.DirtyView().candCenter.base
		owners := base.all()
		if err := base.loadNameOperatorMapOwnerList(owners, owners, nil); err != nil {
			return err
		}
	}
	if p.voteReviser.NeedRevise(blkCtx.BlockHeight) {
		csm, err := NewCandidateStateManagerWithContext(ctx, sm)
		if err != nil {
			return err
		}
		if err := p.voteReviser.Revise(featureCtx, csm, blkCtx.BlockHeight); err != nil {
			return err
		}
	}
	if blkCtx.BlockHeight == g.XinguBlockHeight {
		handler, err := newNFTBucketEventHandler(ctx, sm, p.calculateContractBucketVoteWeight)
		if err != nil {
			return err
		}
		// create pre-states for contract staking
		v, err := sm.ReadView(_protocolID)
		if err != nil {
			return err
		}
		vd := v.(*viewData)
		if err := vd.contractsStake.Migrate(ctx, handler); err != nil {
			return errors.Wrap(err, "failed to flush buckets for contract staking")
		}
	}
	if featureCtx.StoreVoteOfNFTBucketIntoView {
		// create pre-states for contract staking
		v, err := sm.ReadView(_protocolID)
		if err != nil {
			return err
		}
		vd := v.(*viewData)
		if err := vd.contractsStake.CreatePreStates(ctx); err != nil {
			return err
		}
		if blkCtx.BlockHeight == g.WakeBlockHeight {
			vd.contractsStake.Revise(ctx)
		}
	}
	// remove BLS public key of all candidates at XinguBeta
	if blkCtx.BlockHeight == g.XinguBetaBlockHeight {
		csm, err := NewCandidateStateManagerWithContext(ctx, sm)
		if err != nil {
			return err
		}
		csr, err := ConstructBaseView(sm)
		if err != nil {
			return err
		}
		cands := csr.AllCandidates()
		sort.Sort(cands)
		for _, c := range cands {
			c.BLSPubKey = nil
			if err := upsertCandidateAccounting(csm, c); err != nil {
				return errors.Wrapf(err, "failed to update candidate %s", c.GetIdentifier().String())
			}
		}
	}

	// IIP-59: build the owner -> contract-staking bucket index for buckets that
	// predate activation, in one shot.
	//
	// The height is g.ZanzibarBlockHeight rather than a separate constant
	// because that is the same height FeatureCtx.NoVoterRewardDistribution
	// flips at (action/protocol/context.go), and therefore the height
	// contractstaking.OwnerIndexEnabled starts maintaining this index at. A
	// backfill on any other block would leave a gap or redo live work.
	//
	// Placed after the height-keyed migrations above so that a fork activating
	// on the same height as one of them (Xingu flushes every contract bucket
	// into state) sees the state they produced, and before the epoch-boundary
	// indexer work below, which returns early on most blocks.
	if blkCtx.BlockHeight == g.ZanzibarBlockHeight {
		bridge, reader, err := p.delegateProfileFor(sm, g.DelegateProfileContractAddress)
		if err != nil {
			return err
		}
		if err := migrateHermesRewardOptIn(ctx, sm, g.HermesRewardVaultAddresses, bridge, reader); err != nil {
			return err
		}
		if err := backfillOwnerIndex(ctx, sm); err != nil {
			return err
		}
	}

	if featureCtx.EnableQConStageA {
		if err := p.ensureProtectedBucketIndex(ctx, sm); err != nil {
			return err
		}
		if err := p.ensureEpochCommitteeFrozenInPreStates(ctx, sm); err != nil {
			return err
		}
	}

	if p.candBucketsIndexer == nil {
		return nil
	}
	rp := rolldpos.FindProtocol(protocol.MustGetRegistry(ctx))
	if rp == nil {
		return nil
	}
	currentEpochNum := rp.GetEpochNum(blkCtx.BlockHeight)
	if currentEpochNum == 0 {
		return nil
	}
	epochStartHeight := rp.GetEpochHeight(currentEpochNum)
	if epochStartHeight != blkCtx.BlockHeight || featureCtx.SkipStakingIndexer {
		return nil
	}
	return p.handleStakingIndexer(ctx, rp.GetEpochHeight(currentEpochNum-1), sm)
}

func (p *Protocol) CreatePostSystemActions(ctx context.Context, sr protocol.StateReader) ([]action.Envelope, error) {
	featureCtx := protocol.MustGetFeatureCtx(ctx)
	if featureCtx.NoCandidateExitQueue {
		return nil, nil
	}
	rp := rolldpos.FindProtocol(protocol.MustGetRegistry(ctx))
	if rp == nil {
		return nil, nil
	}
	blkCtx := protocol.MustGetBlockCtx(ctx)
	currentEpochNum := rp.GetEpochNum(blkCtx.BlockHeight)
	if currentEpochNum == 0 {
		return nil, nil
	}
	epochStartHeight := rp.GetEpochHeight(currentEpochNum)
	if epochStartHeight == blkCtx.BlockHeight {
		var last lastExitEpoch
		_, err := sr.State(&last, protocol.NamespaceOption(CandsMapNS), protocol.KeyOption(_lastExitEpoch))
		if err != nil && !errors.Is(err, state.ErrStateNotExist) {
			return nil, err
		}
		g := genesis.MustExtractGenesisContext(ctx)
		if last.epoch+g.ExitAdmissionInterval > currentEpochNum {
			return nil, nil
		}
		csr, err := ConstructBaseView(sr)
		if err != nil {
			return nil, err
		}
		cands := csr.AllCandidates()
		sort.Sort(cands)
		for _, c := range cands {
			if c.DeactivatedAt == candidateExitRequested {
				exitAction := action.NewScheduleCandidateDeactivation(c.GetIdentifier())
				builder := action.EnvelopeBuilder{}

				return []action.Envelope{builder.SetNonce(uint64(0)).SetAction(exitAction).Build()}, nil
			}
		}
	}
	return nil, nil
}

func (p *Protocol) handleStakingIndexer(ctx context.Context, epochStartHeight uint64, sm protocol.StateManager) error {
	csr, err := ConstructBaseView(sm)
	if err != nil {
		return err
	}
	allBuckets, _, err := csr.NativeBuckets()
	if err != nil && errors.Cause(err) != state.ErrStateNotExist {
		return err
	}
	buckets, err := toIoTeXTypesVoteBucketList(sm, allBuckets)
	if err != nil {
		return err
	}
	err = p.candBucketsIndexer.PutBuckets(epochStartHeight, buckets)
	if err != nil {
		return err
	}
	cc, _, err := csr.CreateCandidateCenter(protocol.MustGetFeatureCtx(ctx))
	if err != nil {
		return err
	}
	candidateList, err := toIoTeXTypesCandidateListV2(csr, cc.All(), protocol.MustGetFeatureCtx(ctx))
	if err != nil {
		return err
	}
	return p.candBucketsIndexer.PutCandidates(epochStartHeight, candidateList)
}

// PreCommit performs pre-commit
func (p *Protocol) PreCommit(ctx context.Context, sm protocol.StateManager) error {
	height, err := sm.Height()
	if err != nil {
		return err
	}
	if !p.needToWriteCandsMap(ctx, height) {
		return nil
	}
	view, err := sm.ReadView(_protocolID)
	if err != nil {
		return err
	}
	vd := view.(*viewData)
	if !vd.IsDirty() {
		return nil
	}
	if err := vd.Commit(ctx, sm); err != nil {
		return err
	}
	return vd.candCenter.WriteToStateDB(sm)
}

// Commit commits the last change
func (p *Protocol) Commit(ctx context.Context, sm protocol.StateManager) error {
	view, err := sm.ReadView(_protocolID)
	if err != nil {
		return err
	}
	if !view.(*viewData).IsDirty() {
		return nil
	}

	csm, err := NewCandidateStateManagerWithContext(ctx, sm)
	if err != nil {
		return err
	}

	// commit updated view
	return errors.Wrap(csm.Commit(ctx), "failed to commit candidate change in Commit")
}

// Handle handles a staking message
func (p *Protocol) Handle(ctx context.Context, elp action.Envelope, sm protocol.StateManager) (receipt *action.Receipt, err error) {
	csm, err := NewCandidateStateManagerWithContext(ctx, sm)
	if err != nil {
		return nil, err
	}
	view, err := sm.ReadView(_protocolID)
	if err != nil {
		return nil, err
	}
	// The handlers mutate two places: the protocol view (candidate center and
	// bucket pool) and the state manager itself (buckets, bucket indexes,
	// endorsements, accounts). A view snapshot rolls back only the first, so an
	// action that gives up part way through keeps whatever it had already
	// written through to the state manager.
	//
	// Past the gate, handle() takes a state-manager snapshot instead, which
	// covers both -- a working set snapshots every protocol view alongside its
	// own store -- and settles its own rollbacks, so no view snapshot is taken
	// here and the number of view snapshots per action is unchanged.
	if protocol.MustGetFeatureCtx(ctx).RevertStakingStateOnFailedReceipt || protocol.MustGetFeatureCtx(ctx).EnableQConStageA {
		return p.handle(ctx, elp, csm)
	}
	snapshot := view.Snapshot()
	receipt, err = p.handle(ctx, elp, csm)
	if err != nil {
		if err := view.Revert(snapshot); err != nil {
			return nil, errors.Wrap(err, "failed to revert view")
		}
		return receipt, err
	}

	return receipt, nil
}

func (p *Protocol) handle(ctx context.Context, elp action.Envelope, csm CandidateStateManager) (*action.Receipt, error) {
	var (
		rLog              *receiptLog
		tLogs             []*action.TransactionLog
		err               error
		logs              []*action.Log
		nonceUpdateOption = updateNonce
		actionCtx         = protocol.MustGetActionCtx(ctx)
		gasConsumed       = actionCtx.IntrinsicGas
		gasToBeDeducted   = gasConsumed
		isSystemAction    bool
		// snapshot is the pre-action state-manager snapshot the failure paths
		// below roll back to; -1 before the gate, where no snapshot is taken
		// and the old behavior of keeping partial writes is preserved.
		snapshot = -1
	)
	if protocol.MustGetFeatureCtx(ctx).RevertStakingStateOnFailedReceipt || protocol.MustGetFeatureCtx(ctx).EnableQConStageA {
		// Covers the store and every protocol view, which is everything the
		// handlers below write through -- with one exception that costs
		// nothing here. recordOwner writes into candCenter.base rather than
		// the dirty change set, and viewData.Snapshot records only the center
		// size, the pending change count, the pool totals and contractsStake,
		// so a base write would outlive this rollback. Both of its call sites
		// sit behind needToWriteCandsMap, which requires CandCenterHasAlias,
		// that is !IsOkhotsk. That window closed long before any height this
		// gate can be given, so the two are mutually exclusive and no
		// recordOwner write can happen where this rollback applies.
		snapshot = csm.SM().Snapshot()
	}
	switch act := elp.Action().(type) {
	case *action.CreateStake:
		rLog, tLogs, err = p.handleCreateStake(ctx, act, csm)
	case *action.Unstake:
		rLog, err = p.handleUnstake(ctx, act, csm)
	case *action.WithdrawStake:
		rLog, tLogs, err = p.handleWithdrawStake(ctx, act, csm)
	case *action.ChangeCandidate:
		rLog, err = p.handleChangeCandidate(ctx, act, csm)
	case *action.TransferStake:
		rLog, err = p.handleTransferStake(ctx, act, csm)
	case *action.DepositToStake:
		rLog, tLogs, err = p.handleDepositToStake(ctx, act, csm)
	case *action.Restake:
		rLog, err = p.handleRestake(ctx, act, csm)
	case *action.CandidateRegister:
		rLog, tLogs, err = p.handleCandidateRegister(ctx, act, csm)
	case *action.CandidateUpdate:
		rLog, err = p.handleCandidateUpdate(ctx, act, csm)
	case *action.CandidateDeactivate:
		rLog, tLogs, err = p.handleCandidateDeactivate(ctx, act, csm)
	case *action.CandidateActivate:
		rLog, tLogs, err = p.handleCandidateActivate(ctx, act, csm)
	case *action.CandidateEndorsement:
		rLog, tLogs, err = p.handleCandidateEndorsement(ctx, act, csm)
	case *action.CandidateTransferOwnership:
		rLog, tLogs, err = p.handleCandidateTransferOwnership(ctx, act, csm)
	case *action.ScheduleCandidateDeactivation:
		isSystemAction = true
		rLog, tLogs, err = p.handleScheduleCandidateDeactivation(ctx, act, csm)
	case *action.MigrateStake:
		logs, tLogs, gasConsumed, gasToBeDeducted, err = p.handleStakeMigrate(ctx, elp, csm)
		if err == nil {
			nonceUpdateOption = noUpdateNonce
		}
	case *action.SetVoterRewardOptIn:
		rLog, tLogs, err = p.handleSetVoterRewardOptIn(ctx, act, csm)
	case *action.VaultAction:
		if !protocol.MustGetFeatureCtx(ctx).EnableBucketGuard {
			return nil, errors.Wrap(action.ErrInvalidAct, "bucket guard disabled")
		}
		if err := checkGuardEnvelope(elp); err != nil {
			return nil, err
		}
		rLog, tLogs, err = p.handleVaultAction(ctx, act, csm)
	case *action.BindBucketGuard:
		if err := checkGuardEnvelope(elp); err != nil {
			return nil, err
		}
		rLog, tLogs, err = p.handleBindBucketGuard(ctx, act, csm)
	case *action.GuardedBucketOp:
		if err := checkGuardEnvelope(elp); err != nil {
			return nil, err
		}
		rLog, tLogs, err = p.handleGuardedBucketOp(ctx, act, csm)
	case *action.BindCandidateGuard:
		if !protocol.MustGetFeatureCtx(ctx).EnableQConStageA {
			return nil, errors.Wrap(action.ErrInvalidAct, "candidate guard is disabled")
		}
		if err := checkGuardEnvelope(elp); err != nil {
			return nil, err
		}
		if err = p.ensureEpochCommitteeFrozenForHandle(ctx, csm); err == nil {
			logs, err = p.ApplyBindCandidateGuard(ctx, csm, act.Guard())
		}
	case *action.GuardedCandidateOp:
		if !protocol.MustGetFeatureCtx(ctx).EnableQConStageA {
			return nil, errors.Wrap(action.ErrInvalidAct, "candidate guard is disabled")
		}
		if err := checkGuardEnvelope(elp); err != nil {
			return nil, err
		}
		if err = p.ensureEpochCommitteeFrozenForHandle(ctx, csm); err == nil {
			logs, tLogs, err = p.applyGuardedCandidateOpWithLogs(ctx, csm, act.Guard())
		}
	case *action.SubmitEpochCheckpoint:
		if !protocol.MustGetFeatureCtx(ctx).EnableQConStageA {
			return nil, errors.Wrap(action.ErrInvalidAct, "epoch checkpoint is disabled")
		}
		if err := checkGuardEnvelope(elp); err != nil {
			return nil, err
		}
		logs, err = p.handleSubmitEpochCheckpoint(ctx, act, csm)
	default:
		return nil, nil
	}
	if rLog != nil {
		if l := rLog.Build(ctx, err); l != nil {
			logs = append(logs, l...)
		}
	}
	if err == nil {
		receipt, serr := p.settleAction(ctx, csm.SM(), elp, uint64(iotextypes.ReceiptStatus_Success), logs, tLogs, gasConsumed, gasToBeDeducted, nonceUpdateOption, isSystemAction)
		if serr != nil && snapshot >= 0 {
			// settleAction moves the gas fee before it touches the nonce, so a
			// failure here can land between the two. Put the whole action back,
			// its successful handler writes included, rather than leave the
			// caller a half-settled one.
			if rerr := csm.SM().Revert(snapshot); rerr != nil {
				return nil, errors.Wrap(rerr, "failed to revert state")
			}
		}
		return receipt, serr
	}

	if protocol.MustGetFeatureCtx(ctx).EnableQConStageA {
		err = candidateGuardReceiptError(err)
	}
	if receiptErr, ok := err.(ReceiptError); ok {
		actionCtx := protocol.MustGetActionCtx(ctx)
		log.L().With(
			zap.String("actionHash", hex.EncodeToString(actionCtx.ActionHash[:]))).Debug("Failed to commit staking action", zap.Error(err))
		// Discard whatever the handler wrote before it reached its verdict, so
		// that the receipt and the state agree the action did nothing.
		//
		// Order matters. The rollback runs first and settleAction deposits the
		// gas and bumps the nonce afterwards, on top of the restored state, so
		// both survive exactly as they do today -- a failure receipt still
		// charges its caller. Settling first and reverting after would take the
		// gas and the nonce down together with the partial writes.
		if snapshot >= 0 {
			if rerr := csm.SM().Revert(snapshot); rerr != nil {
				return nil, errors.Wrap(rerr, "failed to revert state")
			}
		}
		// No second rollback around settleAction here. The snapshot above has
		// been spent -- reverting to the same index twice is rejected, since
		// the first revert truncates the view snapshot list to it -- so
		// covering a settleAction failure on this path would mean taking a
		// fresh snapshot on the restored state and settling against that. That
		// is the shape that has gone wrong before, and it would be added to a
		// reachable path to cover a failure that is not reachable at all.
		receipt, settleErr := p.settleAction(ctx, csm.SM(), elp, receiptErr.ReceiptStatus(), logs, tLogs, gasConsumed, gasToBeDeducted, nonceUpdateOption, isSystemAction)
		if _, ok := elp.Action().(*action.VaultAction); ok && receipt != nil {
			receipt.SetExecutionRevertMsg(err.Error())
		}
		return receipt, settleErr
	}
	// A non-receipt error abandons the block being built or validated, so the
	// rollback is not what makes the caller safe. It is taken anyway to leave
	// the working set consistent for whoever inspects it next, matching the
	// view rollback Handle performs before the gate.
	if snapshot >= 0 {
		if rerr := csm.SM().Revert(snapshot); rerr != nil {
			return nil, errors.Wrap(rerr, "failed to revert state")
		}
	}
	return nil, err
}

// HandleReceipt handles a receipt
func (p *Protocol) HandleReceipt(ctx context.Context, elp action.Envelope, sm protocol.StateManager, receipt *action.Receipt) error {
	featureCtx, ok := protocol.GetFeatureCtx(ctx)
	if !ok {
		return errors.New("failed to get feature context from action context")
	}
	var (
		handler *nftEventHandler
		err     error
	)
	ccvw := p.calculateContractBucketVoteWeight
	if featureCtx.StoreVoteOfNFTBucketIntoView {
		v, err := sm.ReadView(_protocolID)
		if err != nil {
			return err
		}
		if err := v.(*viewData).contractsStake.Handle(ctx, receipt); err != nil {
			return err
		}
		handler = newNFTBucketEventHandlerErigonOnly(sm, ccvw)
	} else {
		handler, err = newNFTBucketEventHandler(ctx, sm, ccvw)
	}
	if err != nil {
		return err
	}
	if p.contractStakingIndexer != nil {
		processor := p.contractStakingIndexer.CreateEventProcessor(ctx, handler)
		if err := processor.ProcessReceipts(ctx, receipt); err != nil {
			if !errors.Is(err, state.ErrErigonStoreNotSupported) {
				return errors.Wrap(err, "failed to process receipt for contract staking indexer")
			}
			log.L().Debug("skip processing receipt for contract staking indexer due to erigon store not supported")
		}
	}
	if p.contractStakingIndexerV2 != nil {
		processor := p.contractStakingIndexerV2.CreateEventProcessor(ctx, handler)
		if err := processor.ProcessReceipts(ctx, receipt); err != nil {
			if !errors.Is(err, state.ErrErigonStoreNotSupported) {
				return errors.Wrap(err, "failed to process receipt for contract staking indexer v2")
			}
			log.L().Debug("skip processing receipt for contract staking indexer v2 due to erigon store not supported")
		}
	}
	if p.contractStakingIndexerV3 != nil {
		processor := p.contractStakingIndexerV3.CreateEventProcessor(ctx, handler)
		if err := processor.ProcessReceipts(ctx, receipt); err != nil {
			if !errors.Is(err, state.ErrErigonStoreNotSupported) {
				return errors.Wrap(err, "failed to process receipt for contract staking indexer v3")
			}
			log.L().Debug("skip processing receipt for contract staking indexer v3 due to erigon store not supported")
		}
	}
	return nil
}

// Validate validates a staking message
func (p *Protocol) Validate(ctx context.Context, elp action.Envelope, sr protocol.StateReader) error {
	if elp == nil || elp.Action() == nil {
		return action.ErrNilAction
	}
	switch act := elp.Action().(type) {
	case *action.CreateStake:
		return p.validateCreateStake(ctx, act)
	case *action.Unstake:
		return p.validateUnstake(ctx, act)
	case *action.WithdrawStake:
		return p.validateWithdrawStake(ctx, act)
	case *action.ChangeCandidate:
		return p.validateChangeCandidate(ctx, act)
	case *action.TransferStake:
		return p.validateTransferStake(ctx, act)
	case *action.DepositToStake:
		return p.validateDepositToStake(ctx, act)
	case *action.Restake:
		return p.validateRestake(ctx, act)
	case *action.CandidateRegister:
		return p.validateCandidateRegister(ctx, act)
	case *action.CandidateUpdate:
		return p.validateCandidateUpdate(ctx, act)
	case *action.CandidateActivate:
		return p.validateCandidateActivate(ctx, act)
	case *action.CandidateEndorsement:
		return p.validateCandidateEndorsement(ctx, act)
	case *action.CandidateTransferOwnership:
		return p.validateCandidateTransferOwnershipAction(ctx, act)
	case *action.MigrateStake:
		return p.validateMigrateStake(ctx, act)
	case *action.CandidateDeactivate:
		return p.validateCandidateDeactivate(ctx, act)
	case *action.SetVoterRewardOptIn:
		return p.validateSetVoterRewardOptIn(ctx, act)
	case *action.VaultAction:
		return p.validateBindBucketGuard(ctx, elp)
	case *action.BindBucketGuard:
		return p.validateBindBucketGuard(ctx, elp)
	case *action.GuardedBucketOp:
		return p.validateGuardedBucketOp(ctx, elp, act)
	case *action.BindCandidateGuard:
		return p.validateBindCandidateGuard(ctx, elp)
	case *action.GuardedCandidateOp:
		return p.validateGuardedCandidateOp(ctx, elp, act)
	case *action.SubmitEpochCheckpoint:
		return p.validateSubmitEpochCheckpoint(ctx, elp)
	}
	return nil
}

func (p *Protocol) isActiveCandidate(ctx context.Context, csr CandidiateStateCommon, cand *Candidate) (bool, error) {
	featureCtx := protocol.MustGetFeatureCtx(ctx)
	if featureCtx.NotUseMinSelfStakeToBeActive {
		if cand.SelfStake.Cmp(p.config.RegistrationConsts.MinSelfStake) < 0 {
			return false, nil
		}
	} else {
		if cand.SelfStake.Cmp(p.config.MinSelfStakeToBeActive) < 0 {
			return false, nil
		}
	}
	if !featureCtx.NoCandidateExitQueue {
		// A candidate scheduled to exit
		if cand.DeactivatedAt != 0 && cand.DeactivatedAt != candidateExitRequested {
			return false, nil
		}
	}
	if featureCtx.DisableDelegateEndorsement {
		// before endorsement feature, candidates with enough amount must be active
		return true, nil
	}
	bucket, err := csr.NativeBucket(cand.SelfStakeBucketIdx)
	switch {
	case errors.Cause(err) == state.ErrStateNotExist:
		// endorse bucket has been withdrawn
		return false, nil
	case err != nil:
		return false, errors.Wrapf(err, "failed to get bucket %d", cand.SelfStakeBucketIdx)
	default:
	}
	selfStake, err := isSelfStakeBucket(featureCtx, csr, bucket)
	if err != nil {
		return false, errors.Wrapf(err, "failed to check self-stake bucket %d", cand.SelfStakeBucketIdx)
	}
	return selfStake, nil
}

// ActiveCandidates returns all active candidates in candidate center
func (p *Protocol) ActiveCandidates(ctx context.Context, sr protocol.StateReader, height uint64) (state.CandidateList, error) {
	c, err := ConstructBaseView(sr)
	if err != nil {
		return nil, errors.Wrap(err, "failed to get ActiveCandidates")
	}
	list := c.AllCandidates()
	cand := make(CandidateList, 0, len(list))
	fCtx := protocol.MustGetFeatureCtx(ctx)
	freeze, frozen, err := frozenElectionStateForRead(ctx, sr, height)
	if err != nil {
		return nil, err
	}
	for i := range list {
		item := list[i].Clone()
		if frozen {
			item.Votes = freeze.VoteFor(candidateID(item))
		} else if fCtx.StoreVoteOfNFTBucketIntoView {
			var csVotes *big.Int
			csVotes, err = p.contractStakingVotesFromView(ctx, item.GetIdentifier(), c.BaseView())
			if err != nil {
				return nil, err
			}
			item.Votes.Add(item.Votes, csVotes)
		}
		active, err := p.isActiveCandidate(ctx, c, item)
		if err != nil {
			return nil, err
		}
		if active {
			cand = append(cand, item)
		}
	}
	return cand.toStateCandidateList(protocol.MustGetFeatureWithHeightCtx(ctx).CandidateWithoutIdentityStorage(height))
}

// ReadState read the state on blockchain via protocol
func (p *Protocol) ReadState(ctx context.Context, sr protocol.StateReader, method []byte, args ...[]byte) ([]byte, uint64, error) {
	if string(method) == "vaultBucket" || string(method) == "stakingGuardV2" {
		return p.readVaultState(ctx, sr, string(method), args...)
	}
	switch string(method) {
	case ReadMethodCandidateGuard, ReadMethodCandidateSubtreeCerts, ReadMethodConsensusCursor, ReadMethodEpochCheckpoint, ReadMethodEmergencyElectionFreeze:
		return p.readCandidateGuardState(ctx, sr, string(method), args...)
	}
	m := iotexapi.ReadStakingDataMethod{}
	if err := proto.Unmarshal(method, &m); err != nil {
		return nil, uint64(0), errors.Wrap(err, "failed to unmarshal method name")
	}
	if len(args) != 1 {
		return nil, uint64(0), errors.Errorf("invalid number of arguments %d", len(args))
	}
	r := iotexapi.ReadStakingDataRequest{}
	if err := proto.Unmarshal(args[0], &r); err != nil {
		return nil, uint64(0), errors.Wrap(err, "failed to unmarshal request")
	}

	// stakeSR is the stake state reader including native and contract staking
	indexers := []ContractStakingIndexer{}
	if p.contractStakingIndexer != nil {
		index, err := contractStakingIndexerAt(p.contractStakingIndexer, sr, false)
		if err != nil {
			return nil, 0, err
		}
		indexers = append(indexers, NewDelayTolerantIndexerWithBucketType(index.(ContractStakingIndexerWithBucketType), time.Second))
	}
	if p.contractStakingIndexerV2 != nil {
		index, err := contractStakingIndexerAt(p.contractStakingIndexerV2, sr, false)
		if err != nil {
			return nil, 0, err
		}
		indexers = append(indexers, NewDelayTolerantIndexer(index, time.Second))
	}
	if p.contractStakingIndexerV3 != nil {
		index, err := contractStakingIndexerAt(p.contractStakingIndexerV3, sr, false)
		if err != nil {
			return nil, 0, err
		}
		indexers = append(indexers, NewDelayTolerantIndexer(index, time.Second))
	}
	stakeSR, err := newCompositeStakingStateReader(p.candBucketsIndexer, sr, p.calculateVoteWeight, indexers...)
	if err != nil {
		return nil, 0, err
	}

	// get height arg
	inputHeight, err := sr.Height()
	if err != nil {
		return nil, 0, err
	}
	epochStartHeight := inputHeight
	if rp := rolldpos.FindProtocol(protocol.MustGetRegistry(ctx)); rp != nil {
		epochStartHeight = rp.GetEpochHeight(rp.GetEpochNum(inputHeight))
	}
	nativeSR, err := ConstructBaseView(sr)
	if err != nil {
		return nil, 0, err
	}

	var (
		height uint64
		resp   proto.Message
	)
	switch m.GetMethod() {
	case iotexapi.ReadStakingDataMethod_BUCKETS:
		if epochStartHeight != 0 && p.candBucketsIndexer != nil {
			resp, height, err = p.candBucketsIndexer.GetBuckets(epochStartHeight, r.GetBuckets().GetPagination().GetOffset(), r.GetBuckets().GetPagination().GetLimit())
		} else {
			resp, height, err = nativeSR.readStateBuckets(ctx, r.GetBuckets())
		}
	case iotexapi.ReadStakingDataMethod_BUCKETS_BY_VOTER:
		resp, height, err = nativeSR.readStateBucketsByVoter(ctx, r.GetBucketsByVoter())
	case iotexapi.ReadStakingDataMethod_BUCKETS_BY_CANDIDATE:
		resp, height, err = nativeSR.readStateBucketsByCandidate(ctx, r.GetBucketsByCandidate())
	case iotexapi.ReadStakingDataMethod_BUCKETS_BY_INDEXES:
		resp, height, err = nativeSR.readStateBucketByIndices(ctx, r.GetBucketsByIndexes())
	case iotexapi.ReadStakingDataMethod_BUCKETS_COUNT:
		resp, height, err = nativeSR.readStateBucketCount(ctx, r.GetBucketsCount())
	case iotexapi.ReadStakingDataMethod_CANDIDATES:
		resp, height, err = stakeSR.readStateCandidates(ctx, r.GetCandidates())
	case iotexapi.ReadStakingDataMethod_CANDIDATE_BY_NAME:
		resp, height, err = stakeSR.readStateCandidateByName(ctx, r.GetCandidateByName())
	case iotexapi.ReadStakingDataMethod_CANDIDATE_BY_ADDRESS:
		resp, height, err = stakeSR.readStateCandidateByAddress(ctx, r.GetCandidateByAddress())
	case iotexapi.ReadStakingDataMethod_TOTAL_STAKING_AMOUNT:
		resp, height, err = nativeSR.readStateTotalStakingAmount(ctx, r.GetTotalStakingAmount())
	case iotexapi.ReadStakingDataMethod_COMPOSITE_BUCKETS:
		resp, height, err = stakeSR.readStateBuckets(ctx, r.GetBuckets())
	case iotexapi.ReadStakingDataMethod_COMPOSITE_BUCKETS_BY_VOTER:
		resp, height, err = stakeSR.readStateBucketsByVoter(ctx, r.GetBucketsByVoter())
	case iotexapi.ReadStakingDataMethod_COMPOSITE_BUCKETS_BY_CANDIDATE:
		resp, height, err = stakeSR.readStateBucketsByCandidate(ctx, r.GetBucketsByCandidate())
	case iotexapi.ReadStakingDataMethod_COMPOSITE_BUCKETS_BY_INDEXES:
		resp, height, err = stakeSR.readStateBucketByIndices(ctx, r.GetBucketsByIndexes())
	case iotexapi.ReadStakingDataMethod_COMPOSITE_BUCKETS_COUNT:
		resp, height, err = stakeSR.readStateBucketCount(ctx, r.GetBucketsCount())
	case iotexapi.ReadStakingDataMethod_COMPOSITE_TOTAL_STAKING_AMOUNT:
		resp, height, err = stakeSR.readStateTotalStakingAmount(ctx, r.GetTotalStakingAmount())
	case iotexapi.ReadStakingDataMethod_CONTRACT_STAKING_BUCKET_TYPES:
		resp, height, err = stakeSR.readStateContractStakingBucketTypes(ctx, r.GetContractStakingBucketTypes())
	case iotexapi.ReadStakingDataMethod_BUCKET_GUARD:
		resp, err = readStateBucketGuard(sr, r.GetBucketGuard())
		height = inputHeight
	default:
		err = errors.New("corresponding method isn't found")
	}
	if err != nil {
		return nil, height, err
	}
	data, err := proto.Marshal(resp)
	if err != nil {
		return nil, height, err
	}
	return data, height, nil
}

// Register registers the protocol with a unique ID
func (p *Protocol) Register(r *protocol.Registry) error {
	return r.Register(_protocolID, p)
}

// ForceRegister registers the protocol with a unique ID and force replacing the previous protocol if it exists
func (p *Protocol) ForceRegister(r *protocol.Registry) error {
	return r.ForceRegister(_protocolID, p)
}

// Name returns the name of protocol
func (p *Protocol) Name() string {
	return _protocolID
}

func (p *Protocol) convertToVoteBucket(bkt *contractstaking.Bucket, height uint64) *VoteBucket {
	vb := VoteBucket{
		Index:           0,
		StakedAmount:    bkt.StakedAmount,
		AutoStake:       bkt.UnlockedAt == MaxDurationNumber,
		Candidate:       bkt.Candidate,
		Owner:           bkt.Owner,
		ContractAddress: address.ZeroAddress,
		Timestamped:     bkt.IsTimestampBased,
	}
	if bkt.IsTimestampBased {
		vb.StakedDuration = time.Duration(bkt.StakedDuration) * time.Second
		vb.StakeStartTime = time.Unix(int64(bkt.CreatedAt), 0)
		vb.CreateTime = time.Unix(int64(bkt.CreatedAt), 0)
		if bkt.UnlockedAt != MaxDurationNumber {
			vb.StakeStartTime = time.Unix(int64(bkt.UnlockedAt), 0)
		}
		if bkt.UnstakedAt == MaxDurationNumber {
			vb.UnstakeStartTime = time.Unix(0, 0)
		} else {
			vb.UnstakeStartTime = time.Unix(int64(bkt.UnstakedAt), 0)
		}
	} else {
		vb.StakedDuration = p.blocksToDurationFn(bkt.CreatedAt, bkt.CreatedAt+bkt.StakedDuration, height)
		vb.StakedDurationBlockNumber = bkt.StakedDuration
		vb.CreateBlockHeight = bkt.CreatedAt
		vb.StakeStartBlockHeight = bkt.CreatedAt
		vb.UnstakeStartBlockHeight = bkt.UnstakedAt
		if bkt.UnlockedAt != MaxDurationNumber {
			vb.StakeStartBlockHeight = bkt.UnlockedAt
		}
	}
	if bkt.Muted {
		vb.Candidate, _ = address.FromString(address.ZeroAddress)
	}
	return &vb
}

func (p *Protocol) calculateVoteWeight(v *VoteBucket, selfStake bool) *big.Int {
	return CalculateVoteWeight(p.config.VoteWeightCalConsts, v, selfStake)
}

func (p *Protocol) calculateContractBucketVoteWeight(bucket *contractstaking.Bucket, height uint64) *big.Int {
	vb := p.convertToVoteBucket(bucket, height)
	if bucket.Muted || vb.isUnstaked() {
		return big.NewInt(0)
	}
	return p.calculateVoteWeight(vb, false)
}

type nonceUpdateType bool

const (
	updateNonce   nonceUpdateType = true
	noUpdateNonce nonceUpdateType = false
)

// settleAction deposits gas fee and updates caller's nonce
func (p *Protocol) settleAction(
	ctx context.Context,
	sm protocol.StateManager,
	act action.TxDynamicGas,
	status uint64,
	logs []*action.Log,
	tLogs []*action.TransactionLog,
	gasConsumed uint64,
	gasToBeDeducted uint64,
	updateNonce nonceUpdateType,
	isSystemAction bool,
) (*action.Receipt, error) {
	var (
		actionCtx = protocol.MustGetActionCtx(ctx)
		blkCtx    = protocol.MustGetBlockCtx(ctx)
	)
	var depositLog []*action.TransactionLog
	if !isSystemAction {
		priorityFee, baseFee, err := protocol.SplitGas(ctx, act, gasToBeDeducted)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to split gas")
		}
		var err2 error
		depositLog, err2 = p.helperCtx.DepositGas(ctx, sm, baseFee, protocol.PriorityFeeOption(priorityFee))
		if err2 != nil {
			return nil, errors.Wrap(err2, "failed to deposit gas")
		}
		if updateNonce {
			accountCreationOpts := []state.AccountCreationOption{}
			if protocol.MustGetFeatureCtx(ctx).CreateLegacyNonceAccount {
				accountCreationOpts = append(accountCreationOpts, state.LegacyNonceAccountTypeOption())
			}
			acc, err := accountutil.LoadAccount(sm, actionCtx.Caller, accountCreationOpts...)
			if err != nil {
				return nil, err
			}
			if err := acc.SetPendingNonce(actionCtx.Nonce + 1); err != nil {
				return nil, errors.Wrap(err, "failed to set nonce")
			}
			if err := accountutil.StoreAccount(sm, actionCtx.Caller, acc); err != nil {
				return nil, errors.Wrap(err, "failed to update nonce")
			}
		}
	}
	r := action.Receipt{
		Status:            status,
		BlockHeight:       blkCtx.BlockHeight,
		ActionHash:        actionCtx.ActionHash,
		GasConsumed:       gasConsumed,
		ContractAddress:   p.addr.String(),
		EffectiveGasPrice: protocol.EffectiveGasPrice(ctx, act),
	}
	r.AddLogs(logs...).AddTransactionLogs(depositLog...).AddTransactionLogs(tLogs...)
	return &r, nil
}

func (p *Protocol) skipContractStakingView(height uint64) bool {
	return height >= p.config.SkipContractStakingViewHeight
}

func (p *Protocol) needToReadCandsMap(ctx context.Context, height uint64) bool {
	fCtx := protocol.MustGetFeatureWithHeightCtx(ctx)
	return height > p.config.PersistStakingPatchBlock && fCtx.CandCenterHasAlias(height)
}

func (p *Protocol) needToWriteCandsMap(ctx context.Context, height uint64) bool {
	fCtx := protocol.MustGetFeatureWithHeightCtx(ctx)
	return height >= p.config.PersistStakingPatchBlock && fCtx.CandCenterHasAlias(height)
}

func (p *Protocol) contractStakingVotesFromView(ctx context.Context, candidate address.Address, view *viewData) (*big.Int, error) {
	featureCtx := protocol.MustGetFeatureCtx(ctx)
	votes := big.NewInt(0)
	views := []ContractStakeView{}
	if view.contractsStake == nil {
		return votes, nil
	}
	if view.contractsStake.v1 != nil && featureCtx.AddContractStakingVotes {
		views = append(views, view.contractsStake.v1)
	}
	if view.contractsStake.v2 != nil && !featureCtx.LimitedStakingContract {
		views = append(views, view.contractsStake.v2)
	}
	if view.contractsStake.v3 != nil && featureCtx.TimestampedStakingContract {
		views = append(views, view.contractsStake.v3)
	}
	for _, cv := range views {
		v := cv.CandidateStakeVotes(ctx, candidate)
		if v == nil {
			continue
		}
		votes.Add(votes, v)
	}
	return votes, nil
}

func readCandCenterStateFromStateDB(sr protocol.StateReader) (CandidateList, CandidateList, CandidateList, error) {
	var (
		name, operator, owner CandidateList
	)
	if _, err := sr.State(&name, protocol.NamespaceOption(CandsMapNS), protocol.KeyOption(_nameKey)); err != nil {
		return nil, nil, nil, err
	}
	if _, err := sr.State(&operator, protocol.NamespaceOption(CandsMapNS), protocol.KeyOption(_operatorKey)); err != nil {
		return nil, nil, nil, err
	}
	if _, err := sr.State(&owner, protocol.NamespaceOption(CandsMapNS), protocol.KeyOption(_ownerKey)); err != nil {
		return nil, nil, nil, err
	}
	return name, operator, owner, nil
}

func contractStakingIndexerAt(index ContractStakingIndexer, sr protocol.StateReader, delay bool) (ContractStakingIndexer, error) {
	if index == nil {
		return nil, nil
	}
	srHeight, err := sr.Height()
	if err != nil {
		return nil, err
	}
	if delay {
		srHeight--
	}
	indexHeight, err := index.Height()
	if err != nil {
		return nil, err
	}
	if index.StartHeight() > srHeight || indexHeight == srHeight {
		return index, nil
	} else if indexHeight < srHeight {
		return nil, errors.Errorf("indexer height %d is too old for state reader height %d", indexHeight, srHeight)
	}
	return index.IndexerAt(sr), nil
}

// delegateProfileFor builds the bridge and reader the Hermes opt-in migration
// consults, or (nil, nil) when the chain has no DelegateProfile contract or no
// reader was injected. Both nils mean "do not filter" -- see
// hermesMigrationProfileFilter.
func (p *Protocol) delegateProfileFor(
	sm protocol.StateManager, contract string,
) (*delegateprofile.Bridge, delegateprofile.ContractReader, error) {
	if contract == "" || p.delegateProfileReader == nil {
		return nil, nil, nil
	}
	bridge, err := delegateprofile.New(contract)
	if err != nil {
		return nil, nil, errors.Wrap(err, "staking: invalid DelegateProfile contract address")
	}
	return bridge, p.delegateProfileReader(sm), nil
}

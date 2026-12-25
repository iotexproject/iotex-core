// Copyright (c) 2024 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package blockchain

import (
	"context"
	"math/big"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/facebookgo/clock"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/blockdao"
	"github.com/iotexproject/iotex-core/v2/blockchain/filedao"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/lifecycle"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/prometheustimer"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
)

// const
const (
	SigP256k1  = "secp256k1"
	SigP256sm2 = "p256sm2"
)

var (
	_blockMtc = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "iotex_block_metrics",

			Help: "Block metrics.",
		},
		[]string{"type"},
	)
	// ErrInvalidTipHeight is the error returned when the block height is not valid.
	// It aliases filedao.ErrInvalidTipHeight so that a height rejection raised by the
	// block store on CommitBlock still matches the sentinel callers compare against.
	ErrInvalidTipHeight = filedao.ErrInvalidTipHeight
	// ErrInvalidBlock is the error returned when the block is not valid
	ErrInvalidBlock = errors.New("failed to validate the block")
	// ErrActionNonce is the error when the nonce of the action is wrong
	ErrActionNonce = errors.New("invalid action nonce")
	// ErrInsufficientGas indicates the error of insufficient gas value for data storage
	ErrInsufficientGas = errors.New("insufficient intrinsic gas value")
	// ErrBalance indicates the error of balance
	ErrBalance = errors.New("invalid balance")
	// ErrPaused indicates the error of blockchain is paused
	ErrPaused = errors.New("blockchain is paused")
)

func init() {
	prometheus.MustRegister(_blockMtc)
}

type (
	// MintOptions is the options to mint a new block
	MintOptions struct {
		ProducerPrivateKey crypto.PrivateKey
	}
	// MintOption sets the mint options
	MintOption func(*MintOptions)
	// Blockchain represents the blockchain data structure and hosts the APIs to access it
	Blockchain interface {
		lifecycle.StartStopper

		// For exposing blockchain states
		// BlockHeaderByHeight return block header by height
		BlockHeaderByHeight(height uint64) (*block.Header, error)
		// BlockHeader return block header by hash
		BlockHeader(hash hash.Hash256) (*block.Header, error)
		// BlockFooterByHeight return block footer by height
		BlockFooterByHeight(height uint64) (*block.Footer, error)
		// ChainID returns the chain ID
		ChainID() uint32
		// EvmNetworkID returns the evm network ID
		EvmNetworkID() uint32
		// ChainAddress returns chain address on parent chain, the root chain return empty.
		ChainAddress() string
		// TipHash returns tip block's hash
		TipHash() hash.Hash256
		// TipHeight returns tip block's height
		TipHeight() uint64
		// Genesis returns the genesis
		Genesis() genesis.Genesis
		// Context returns current context
		Context(context.Context) (context.Context, error)
		// ContextAtHeight returns context at given height
		ContextAtHeight(context.Context, uint64) (context.Context, error)

		// For block operations
		// MintNewBlock creates a new block with given actions
		// Note: the coinbase transfer will be added to the given transfers when minting a new block
		MintNewBlock(time.Time, ...MintOption) (*block.Block, error)
		// CommitBlock validates and appends a block to the chain
		CommitBlock(blk *block.Block) error
		// ValidateBlock validates a new block before adding it to the blockchain
		ValidateBlock(*block.Block, ...BlockValidationOption) error

		// AddSubscriber make you listen to every single produced block
		AddSubscriber(BlockCreationSubscriber) error

		// RemoveSubscriber make you listen to every single produced block
		RemoveSubscriber(BlockCreationSubscriber) error
		//  Pause pauses the blockchain
		Pause(bool)
	}

	// BlockMinter is the block minter interface
	BlockMinter interface {
		// Mint creates a new block
		Mint(context.Context, crypto.PrivateKey) (*block.Block, error)
	}

	// blockchain implements the Blockchain interface
	blockchain struct {
		mu             sync.RWMutex // mutex to protect utk, tipHeight, tipHash, notifiedHeight and unnotified
		dao            blockdao.BlockDAO
		config         Config
		genesis        genesis.Genesis
		blockValidator block.Validator
		lifecycle      lifecycle.Lifecycle
		clk            clock.Clock
		pubSubManager  PubSubManager
		timerFactory   *prometheustimer.TimerFactory

		// used by account-based model
		bbf   BlockMinter
		pause bool

		// notifiedHeight is the height of the last block sent to subscribers,
		// starting from the block store tip at Start (blocks stored before Start
		// are not replayed). The stored blocks above it are the ones whose commit
		// failed part-way; they are finished and sent before any higher block is
		// committed, so stored blocks reach subscribers once each, in height
		// order. notifyReady is set once Start has set notifiedHeight. Guarded by
		// mu.
		notifiedHeight uint64
		notifyReady    bool
		// unnotified caches the block object of a stored block whose commit
		// failed part-way: unlike the copy read back from the store, it carries
		// the receipts and blob sidecars the commit was given. It is only a
		// cache: which heights still need sending is decided by the store tip and
		// notifiedHeight, and it is used only if its hash matches the stored
		// block at its height. Guarded by mu.
		unnotified *block.Block
	}
)

// WithProducerPrivateKey sets the producer private key
func WithProducerPrivateKey(pk crypto.PrivateKey) MintOption {
	return func(options *MintOptions) {
		options.ProducerPrivateKey = pk
	}
}

// Productivity returns the map of the number of blocks produced per delegate in given epoch
func Productivity(bc Blockchain, startHeight uint64, endHeight uint64) (map[string]uint64, error) {
	stats := make(map[string]uint64)
	for i := startHeight; i <= endHeight; i++ {
		header, err := bc.BlockHeaderByHeight(i)
		if err != nil {
			return nil, err
		}
		producer := header.ProducerAddress()
		stats[producer]++
	}

	return stats, nil
}

// Option sets blockchain construction parameter
type Option func(*blockchain) error

// BlockValidatorOption sets block validator
func BlockValidatorOption(blockValidator block.Validator) Option {
	return func(bc *blockchain) error {
		bc.blockValidator = blockValidator
		return nil
	}
}

// ClockOption overrides the default clock
func ClockOption(clk clock.Clock) Option {
	return func(bc *blockchain) error {
		bc.clk = clk
		return nil
	}
}

type (
	BlockValidationCfg struct {
		skipSidecarValidation bool
	}

	BlockValidationOption func(*BlockValidationCfg)
)

func SkipSidecarValidationOption() BlockValidationOption {
	return func(opts *BlockValidationCfg) {
		opts.skipSidecarValidation = true
	}
}

// NewBlockchain creates a new blockchain and DB instance
func NewBlockchain(cfg Config, g genesis.Genesis, dao blockdao.BlockDAO, bbf BlockMinter, opts ...Option) Blockchain {
	// create the Blockchain
	chain := &blockchain{
		config:        cfg,
		genesis:       g,
		dao:           dao,
		bbf:           bbf,
		clk:           clock.New(),
		pubSubManager: NewPubSub(cfg.StreamingBlockBufferSize),
	}
	for _, opt := range opts {
		if err := opt(chain); err != nil {
			log.S().Panicf("Failed to execute blockchain creation option %p: %v", opt, err)
		}
	}
	timerFactory, err := prometheustimer.New(
		"iotex_blockchain_perf",
		"Performance of blockchain module",
		[]string{"topic", "chainID"},
		[]string{"default", strconv.FormatUint(uint64(cfg.ID), 10)},
	)
	if err != nil {
		log.L().Panic("Failed to generate prometheus timer factory.", zap.Error(err))
	}
	chain.timerFactory = timerFactory
	if chain.dao == nil {
		log.L().Panic("blockdao is nil")
	}
	chain.lifecycle.Add(chain.dao)
	chain.lifecycle.Add(chain.pubSubManager)

	return chain
}

func (bc *blockchain) ChainID() uint32 {
	return atomic.LoadUint32(&bc.config.ID)
}

func (bc *blockchain) EvmNetworkID() uint32 {
	return atomic.LoadUint32(&bc.config.EVMNetworkID)
}

func (bc *blockchain) ChainAddress() string {
	return bc.config.Address
}

// Start starts the blockchain
func (bc *blockchain) Start(ctx context.Context) error {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	// pass registry to be used by state factory's initialization
	ctx = protocol.WithFeatureWithHeightCtx(genesis.WithGenesisContext(
		protocol.WithBlockchainCtx(
			ctx,
			protocol.BlockchainCtx{
				ChainID:      bc.ChainID(),
				EvmNetworkID: bc.EvmNetworkID(),
				GetBlockHash: bc.dao.GetBlockHash,
				GetBlockTime: bc.getBlockTime,
			},
		), bc.genesis))
	if err := bc.lifecycle.OnStart(ctx); err != nil {
		return err
	}
	tipHeight, err := bc.dao.Height()
	if err != nil {
		return err
	}
	bc.notifiedHeight = tipHeight
	bc.notifyReady = true
	bc.unnotified = nil
	return nil
}

// Stop stops the blockchain.
func (bc *blockchain) Stop(ctx context.Context) error {
	if bc.pubSubManager != nil {
		if err := bc.pubSubManager.Stop(ctx); err != nil {
			return err
		}
	}
	bc.mu.Lock()
	defer bc.mu.Unlock()
	return bc.lifecycle.OnStop(ctx)
}

func (bc *blockchain) Pause(pause bool) {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	bc.pause = pause
}

func (bc *blockchain) BlockHeaderByHeight(height uint64) (*block.Header, error) {
	return bc.dao.HeaderByHeight(height)
}

func (bc *blockchain) BlockHeader(hash hash.Hash256) (*block.Header, error) {
	return bc.dao.Header(hash)
}

func (bc *blockchain) BlockFooterByHeight(height uint64) (*block.Footer, error) {
	return bc.dao.FooterByHeight(height)
}

// TipHash returns tip block's hash
func (bc *blockchain) TipHash() hash.Hash256 {
	tipHeight, err := bc.dao.Height()
	if err != nil {
		return hash.ZeroHash256
	}
	tipHash, err := bc.dao.GetBlockHash(tipHeight)
	if err != nil {
		return hash.ZeroHash256
	}
	return tipHash
}

// TipHeight returns tip block's height
func (bc *blockchain) TipHeight() uint64 {
	tipHeight, err := bc.dao.Height()
	if err != nil {
		log.L().Panic("failed to get tip height", zap.Error(err))
	}
	return tipHeight
}

// ValidateBlock validates a new block before adding it to the blockchain
func (bc *blockchain) ValidateBlock(blk *block.Block, opts ...BlockValidationOption) error {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	timer := bc.timerFactory.NewTimer("ValidateBlock")
	defer timer.End()
	if blk == nil {
		return ErrInvalidBlock
	}
	tipHeight, err := bc.dao.Height()
	if err != nil {
		return err
	}
	tip, err := bc.tipInfo(tipHeight)
	if err != nil {
		return err
	}
	// verify new block has height incremented by 1
	if blk.Height() != 0 && blk.Height() != tip.Height+1 {
		return errors.Wrapf(
			ErrInvalidTipHeight,
			"wrong block height %d, expecting %d",
			blk.Height(),
			tip.Height+1,
		)
	}
	// verify new block has correctly linked to current tip
	if blk.PrevHash() != tip.Hash {
		blk.HeaderLogger(log.L()).Error("Previous block hash doesn't match.",
			log.Hex("expectedBlockHash", tip.Hash[:]))
		return errors.Wrapf(
			ErrInvalidBlock,
			"wrong prev hash %x, expecting %x",
			blk.PrevHash(),
			tip.Hash,
		)
	}
	// verify EIP1559 header (baseFee adjustment)
	if blk.Header.BaseFee() != nil {
		if err = protocol.VerifyEIP1559Header(bc.genesis.Blockchain, tip, &blk.Header); err != nil {
			return errors.Wrap(err, "failed to verify EIP1559 header (baseFee adjustment)")
		}
	}
	if !blk.Header.VerifySignature() {
		return errors.Errorf("failed to verify block's signature with public key: %x", blk.PublicKey())
	}
	if err := blk.VerifyTxRoot(); err != nil {
		return err
	}
	// Since Okhotsk, nonce continuity means no valid block carries the same
	// action twice, so such a body is rejected here. Earlier blocks are left to
	// the rules they were produced under.
	if bc.genesis.IsOkhotsk(blk.Height()) {
		if err := verifyNoDuplicateAction(blk); err != nil {
			return err
		}
	}

	producerAddr := blk.PublicKey().Address()
	if producerAddr == nil {
		return errors.New("failed to get address")
	}
	ctx, err := bc.context(context.Background(), tipHeight)
	if err != nil {
		return err
	}
	cfg := BlockValidationCfg{}
	for _, opt := range opts {
		opt(&cfg)
	}
	ctx = protocol.WithBlockCtx(ctx,
		protocol.BlockCtx{
			BlockHeight:           blk.Height(),
			BlockTimeStamp:        blk.Timestamp(),
			GasLimit:              bc.genesis.BlockGasLimitByHeight(blk.Height()),
			Producer:              producerAddr,
			BaseFee:               blk.BaseFee(),
			ExcessBlobGas:         blk.ExcessBlobGas(),
			SkipSidecarValidation: cfg.skipSidecarValidation,
		},
	)
	ctx = protocol.WithFeatureCtx(ctx)
	if bc.blockValidator == nil {
		return nil
	}
	return bc.blockValidator.Validate(ctx, blk)
}

func (bc *blockchain) Context(ctx context.Context) (context.Context, error) {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	tipHeight, err := bc.dao.Height()
	if err != nil {
		return nil, err
	}
	return bc.context(ctx, tipHeight)
}

func (bc *blockchain) ContextAtHeight(ctx context.Context, height uint64) (context.Context, error) {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	return bc.context(ctx, height)
}

// verifyNoDuplicateAction rejects a block that carries an action hash twice.
func verifyNoDuplicateAction(blk *block.Block) error {
	seen := make(map[hash.Hash256]struct{}, len(blk.Actions))
	for _, act := range blk.Actions {
		h, err := act.Hash()
		if err != nil {
			return errors.Wrap(err, "failed to hash block action")
		}
		if _, ok := seen[h]; ok {
			return errors.Wrapf(block.ErrDuplicateAction, "action %x", h[:])
		}
		seen[h] = struct{}{}
	}
	return nil
}

func (bc *blockchain) contextWithBlock(ctx context.Context, producer address.Address, height uint64, timestamp time.Time, baseFee *big.Int, blobgas uint64) context.Context {
	return protocol.WithBlockCtx(
		ctx,
		protocol.BlockCtx{
			BlockHeight:    height,
			BlockTimeStamp: timestamp,
			Producer:       producer,
			GasLimit:       bc.genesis.BlockGasLimitByHeight(height),
			BaseFee:        baseFee,
			ExcessBlobGas:  blobgas,
		})
}

func (bc *blockchain) context(ctx context.Context, height uint64) (context.Context, error) {
	tip, err := bc.tipInfo(height)
	if err != nil {
		return nil, err
	}
	ctx = genesis.WithGenesisContext(
		protocol.WithBlockchainCtx(
			ctx,
			protocol.BlockchainCtx{
				Tip:          *tip,
				ChainID:      bc.ChainID(),
				EvmNetworkID: bc.EvmNetworkID(),
				GetBlockHash: bc.dao.GetBlockHash,
				GetBlockTime: bc.getBlockTime,
			},
		),
		bc.genesis,
	)
	return protocol.WithFeatureWithHeightCtx(ctx), nil
}

func (bc *blockchain) MintNewBlock(timestamp time.Time, opts ...MintOption) (*block.Block, error) {
	bc.mu.RLock()
	defer bc.mu.RUnlock()
	mintNewBlockTimer := bc.timerFactory.NewTimer("MintNewBlock")
	defer mintNewBlockTimer.End()
	var options MintOptions
	for _, opt := range opts {
		opt(&options)
	}
	tipHeight, err := bc.dao.Height()
	if err != nil {
		return nil, err
	}
	newblockHeight := tipHeight + 1
	ctx, err := bc.context(context.Background(), tipHeight)
	if err != nil {
		return nil, err
	}
	tip := protocol.MustGetBlockchainCtx(ctx).Tip
	producerPrivateKey := options.ProducerPrivateKey
	if producerPrivateKey == nil {
		privateKeys := bc.config.ProducerPrivateKeys()
		if len(privateKeys) == 0 {
			return nil, errors.New("no producer private key available")
		}
		producerPrivateKey = privateKeys[0]
	}
	minterAddress := producerPrivateKey.PublicKey().Address()
	log.L().Info("Minting a new block.", zap.Uint64("height", newblockHeight), zap.String("minter", minterAddress.String()))
	ctx = bc.contextWithBlock(ctx, minterAddress, newblockHeight, timestamp, protocol.CalcBaseFee(genesis.MustExtractGenesisContext(ctx).Blockchain, &tip), protocol.CalcExcessBlobGasForHeight(genesis.MustExtractGenesisContext(ctx).Blockchain, newblockHeight, tip.ExcessBlobGas, tip.BlobGasUsed))
	ctx = protocol.WithFeatureCtx(ctx)
	// run execution and update state trie root hash
	blk, err := bc.bbf.Mint(ctx, producerPrivateKey)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to create block")
	}
	_blockMtc.WithLabelValues("MintGas").Set(float64(blk.GasUsed()))
	_blockMtc.WithLabelValues("MintActions").Set(float64(len(blk.Actions)))
	return blk, nil
}

// CommitBlock validates and appends a block to the chain
func (bc *blockchain) CommitBlock(blk *block.Block) error {
	bc.mu.Lock()
	defer bc.mu.Unlock()
	if bc.pause {
		return errors.Wrapf(ErrPaused, "blockchain is paused, cannot commit block %d, %x", blk.Height(), blk.HashBlock())
	}
	timer := bc.timerFactory.NewTimer("CommitBlock")
	defer timer.End()
	return bc.commitBlock(blk)
}

func (bc *blockchain) AddSubscriber(s BlockCreationSubscriber) error {
	log.L().Info("Add a subscriber.")
	if s == nil {
		return errors.New("subscriber could not be nil")
	}

	return bc.pubSubManager.AddBlockListener(s)
}

func (bc *blockchain) RemoveSubscriber(s BlockCreationSubscriber) error {
	return bc.pubSubManager.RemoveBlockListener(s)
}

//======================================
// internal functions
//=====================================

func (bc *blockchain) Genesis() genesis.Genesis {
	return bc.genesis
}

//======================================
// private functions
//=====================================

func (bc *blockchain) tipInfo(tipHeight uint64) (*protocol.TipInfo, error) {
	if tipHeight == 0 {
		return &protocol.TipInfo{
			Height:    0,
			Hash:      bc.genesis.Hash(),
			Timestamp: time.Unix(bc.genesis.Timestamp, 0),
		}, nil
	}
	header, err := bc.dao.HeaderByHeight(tipHeight)
	if err != nil {
		return nil, err
	}

	return &protocol.TipInfo{
		Height:        tipHeight,
		GasUsed:       header.GasUsed(),
		Hash:          header.HashBlock(),
		Timestamp:     header.Timestamp(),
		BaseFee:       header.BaseFee(),
		BlobGasUsed:   header.BlobGasUsed(),
		ExcessBlobGas: header.ExcessBlobGas(),
	}, nil
}

// commitBlock commits a block to the chain
func (bc *blockchain) commitBlock(blk *block.Block) error {
	if err := bc.finishStored(blk.Height()); err != nil {
		return err
	}
	return bc.putBlock(blk)
}

// finishStored completes and sends to subscribers, in height order, every
// block below height that is in the block store but has not been sent (its
// commit failed part-way), so no stored block is skipped or sent after a
// higher one. If it fails, the block at height is not committed; its next
// commit attempt (block sync or consensus offer it again, since the tip has
// not moved past it) tries again.
func (bc *blockchain) finishStored(height uint64) error {
	if !bc.notifyReady {
		return nil
	}
	tipHeight, err := bc.dao.Height()
	if err != nil {
		return err
	}
	for h := bc.notifiedHeight + 1; h < height && h <= tipHeight; h++ {
		blk, err := bc.storedBlock(h)
		if err != nil {
			return errors.Wrapf(err, "failed to load unfinished block %d before block %d", h, height)
		}
		if err := bc.putBlock(blk); err != nil {
			return errors.Wrapf(err, "failed to finish block %d before block %d", h, height)
		}
	}
	return nil
}

// storedBlock returns the block stored at height, preferring the cached object
// of its failed commit, which carries its receipts and blob sidecars.
func (bc *blockchain) storedBlock(height uint64) (*block.Block, error) {
	h, err := bc.dao.GetBlockHash(height)
	if err != nil {
		return nil, err
	}
	if u := bc.unnotified; u != nil && u.Height() == height && u.HashBlock() == h {
		return u, nil
	}
	stored, err := bc.dao.GetBlockByHeight(height)
	if err != nil {
		return nil, err
	}
	// copy: the DAO may return a cached object shared with readers
	blk := *stored
	if blk.Receipts == nil {
		if blk.Receipts, err = bc.dao.GetReceipts(height); err != nil {
			return nil, err
		}
	}
	return &blk, nil
}

// recordUnnotified caches a block whose PutBlock failed, if the block store
// holds it, so finishStored can reuse the object. A block the store does not
// hold (or that cannot be checked) is not cached; if it is stored after all,
// finishStored reads it back from the store.
func (bc *blockchain) recordUnnotified(blk *block.Block) {
	if !bc.notifyReady || blk.Height() <= bc.notifiedHeight {
		return
	}
	tipHeight, err := bc.dao.Height()
	if err != nil || tipHeight < blk.Height() {
		return
	}
	h, err := bc.dao.GetBlockHash(blk.Height())
	if err != nil || h != blk.HashBlock() {
		return
	}
	bc.unnotified = blk
}

// putBlock writes the block through the block DAO, which catches up anything a
// previous attempt left behind, and sends it to subscribers unless they have
// already been sent this height.
func (bc *blockchain) putBlock(blk *block.Block) error {
	tipHeight, err := bc.dao.Height()
	if err != nil {
		return err
	}
	if tipHeight >= blk.Height() && blk.Height() > 0 {
		// the block is already stored (a retry or a duplicate): its indexers
		// must still see its own parent as the tip
		tipHeight = blk.Height() - 1
	}
	ctx, err := bc.context(context.Background(), tipHeight)
	if err != nil {
		return err
	}
	ctx = bc.contextWithBlock(ctx, blk.PublicKey().Address(), blk.Height(), blk.Timestamp(), blk.BaseFee(), blk.ExcessBlobGas())
	ctx = protocol.WithFeatureCtx(ctx)
	// write block into DB
	putTimer := bc.timerFactory.NewTimer("putBlock")
	err = bc.dao.PutBlock(ctx, blk)
	putTimer.End()
	switch errors.Cause(err) {
	case nil, filedao.ErrAlreadyExist, blockdao.ErrAlreadyExist:
		// the block is stored and complete
	default:
		bc.recordUnnotified(blk)
		return err
	}
	if u := bc.unnotified; u != nil && u.Height() <= blk.Height() {
		bc.unnotified = nil
	}
	if blk.Height() <= bc.notifiedHeight {
		// subscribers already have this height, e.g. the block was committed
		// by both consensus and block sync
		return nil
	}
	// observation only, after the block is stored: never fails the commit
	monitorLogsBloom(&bc.genesis.Blockchain, blk)
	blkHash := blk.HashBlock()
	if blk.Height()%100 == 0 {
		blk.HeaderLogger(log.L()).Info("Committed a block.", log.Hex("tipHash", blkHash[:]))
	}
	_blockMtc.WithLabelValues("numActions").Set(float64(len(blk.Actions)))
	if blk.BaseFee() != nil {
		basefeeQev := new(big.Int).Div(blk.BaseFee(), big.NewInt(unit.Qev))
		_blockMtc.WithLabelValues("baseFee").Set(float64(basefeeQev.Int64()))
	}
	_blockMtc.WithLabelValues("excessBlobGas").Set(float64(blk.ExcessBlobGas()))
	_blockMtc.WithLabelValues("blobGasUsed").Set(float64(blk.BlobGasUsed()))
	_blockMtc.WithLabelValues("gasUsed").Set(float64(blk.GasUsed()))
	// emit block to all block subscribers
	bc.emitToSubscribers(blk)
	bc.notifiedHeight = blk.Height()
	return nil
}

func (bc *blockchain) emitToSubscribers(blk *block.Block) {
	if bc.pubSubManager == nil {
		return
	}
	bc.pubSubManager.SendBlockToSubscribers(blk)
}

func (bc *blockchain) getBlockTime(height uint64) (time.Time, error) {
	if height == 0 {
		return time.Unix(bc.genesis.Timestamp, 0), nil
	}
	header, err := bc.dao.HeaderByHeight(height)
	if err != nil {
		return time.Time{}, err
	}
	return header.Timestamp(), nil
}

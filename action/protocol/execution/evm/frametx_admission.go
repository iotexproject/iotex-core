// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"math/big"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	lru "github.com/hashicorp/golang-lru"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
)

const (
	// _maxFrameTxAdmissionVerifyGas caps the total PROOF + VERIFY execution gas
	// allowed for mempool admission checks (enough for 2-of-2 SLH-DSA + ML-DSA
	// plus paymaster verification while preventing admission CPU DoS).
	_maxFrameTxAdmissionVerifyGas = uint64(5_000_000)

	// _frameTxAdmissionTimeout bounds wall-clock admission verification time.
	_frameTxAdmissionTimeout = 250 * time.Millisecond

	// _maxFrameTxAdmissionReadAccounts caps the number of distinct accounts a
	// VERIFY/PROOF prefix may read during admission so Reset cannot be forced
	// to scan thousands of watched accounts per queued transaction.
	_maxFrameTxAdmissionReadAccounts = 64

	// _frameTxGossipCacheSize and _frameTxGossipCacheTTL bound the short-lived
	// cache used to hand a gossip-validated prefix result to actpool.Add at the
	// same (height, baseFee) without executing ExecuteFramePrefix twice.
	_frameTxGossipCacheSize = 1024
	_frameTxGossipCacheTTL  = 15 * time.Second
)

type cachedFramePrefixEval struct {
	height       uint64
	baseFee      string
	payer        address.Address
	reserveCost  *big.Int
	maxGas       uint64
	readAccounts []address.Address
	blockDep     bool
	cachedAt     time.Time
}

// WorkingSetProvider supplies an isolated read-only working set for mempool
// FrameTx admission verification. factory.Factory satisfies this interface.
type WorkingSetProvider interface {
	WorkingSet(context.Context) (protocol.StateManagerWithCloser, error)
}

type frameTxAdmissionValidator struct {
	wsProvider       WorkingSetProvider
	evmNetworkID     uint32
	canSetDelegation CanSetDelegationFunc
	getTipTime       func() time.Time
	getBlockHash     func(uint64) (hash.Hash256, error)
	getNextBaseFee   func() *big.Int
	cacheMu          sync.Mutex
	gossipCache      *lru.Cache
}

// FrameTxAdmissionOption configures a frame transaction admission validator.
type FrameTxAdmissionOption func(*frameTxAdmissionValidator)

// WithAdmissionCanSetDelegation attaches an optional delegation policy hook
// used during prefix verification.
func WithAdmissionCanSetDelegation(fn CanSetDelegationFunc) FrameTxAdmissionOption {
	return func(v *frameTxAdmissionValidator) {
		v.canSetDelegation = fn
	}
}

// WithAdmissionBlockInfo wires the real tip block timestamp and historical
// block-hash lookup into FrameTx admission verification so FrameTxExpiryVerifier
// and BLOCKHASH checks in VERIFY frames match block execution.
func WithAdmissionBlockInfo(getTipTime func() time.Time, getBlockHash func(uint64) (hash.Hash256, error)) FrameTxAdmissionOption {
	return func(v *frameTxAdmissionValidator) {
		v.getTipTime = getTipTime
		v.getBlockHash = getBlockHash
	}
}

// WithAdmissionBaseFee wires the next block's EIP-1559 base fee into FrameTx
// admission verification so fee-cap checks, BASEFEE/GASPRICE opcodes, and
// payer balance checks match the upcoming block rather than assuming baseFee 0.
func WithAdmissionBaseFee(getNextBaseFee func() *big.Int) FrameTxAdmissionOption {
	return func(v *frameTxAdmissionValidator) {
		v.getNextBaseFee = getNextBaseFee
	}
}

// NewFrameTxAdmissionValidator returns an admission-only validator that runs
// prefix-only EIP-8141 PROOF+VERIFY authorization (via vm.ExecuteFramePrefix,
// never executing SENDER or DEFAULT body frames) on an isolated read-only
// working set before admitting a FrameTx into actpool.
//
// It implements EvaluateFrameTx, EvaluateFrameTxWithReads, and
// EvaluateFrameTxWithSnapshot so actpool reserves maxCost strictly against the
// authenticated payer and revalidates pooled FrameTxs only when their watched
// read-set state changes.
//
// Must be registered as a private validator (actpool.WithPrivateValidator),
// never via AddActionEnvelopeValidators.
func NewFrameTxAdmissionValidator(wsProvider WorkingSetProvider, evmNetworkID uint32, opts ...FrameTxAdmissionOption) action.SealedEnvelopeValidator {
	cache, _ := lru.New(_frameTxGossipCacheSize)
	v := &frameTxAdmissionValidator{
		wsProvider:   wsProvider,
		evmNetworkID: evmNetworkID,
		gossipCache:  cache,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(v)
		}
	}
	return v
}

func baseFeeCacheKey(baseFee *big.Int) string {
	if baseFee == nil {
		return "0"
	}
	return baseFee.String()
}

func (v *frameTxAdmissionValidator) resolveBaseFee(blkCtx protocol.BlockCtx) *big.Int {
	if blkCtx.BaseFee != nil {
		return new(big.Int).Set(blkCtx.BaseFee)
	}
	if v.getNextBaseFee != nil {
		if bf := v.getNextBaseFee(); bf != nil {
			return new(big.Int).Set(bf)
		}
	}
	return nil
}

func (v *frameTxAdmissionValidator) Validate(ctx context.Context, selp *action.SealedEnvelope) error {
	if selp.TxType() != action.FrameTxType {
		return nil
	}
	selpHash, err := selp.Hash()
	if err != nil {
		return err
	}
	blkCtx := protocol.MustGetBlockCtx(ctx)
	bfKey := baseFeeCacheKey(v.resolveBaseFee(blkCtx))
	var (
		reads    []address.Address
		blockDep bool
		maxGas   uint64
	)
	payer, reserveCost, err := v.evaluateFrameTx(ctx, selp, false, func(_ protocol.StateReader, _ address.Address, r []address.Address, bd bool, mg uint64) {
		reads = r
		blockDep = bd
		maxGas = mg
	})
	if err != nil {
		if v.gossipCache != nil {
			v.cacheMu.Lock()
			v.gossipCache.Remove(selpHash)
			v.cacheMu.Unlock()
		}
		return err
	}
	if v.gossipCache != nil && payer != nil && reserveCost != nil {
		v.cacheMu.Lock()
		v.gossipCache.Add(selpHash, &cachedFramePrefixEval{
			height:       blkCtx.BlockHeight,
			baseFee:      bfKey,
			payer:        payer,
			reserveCost:  new(big.Int).Set(reserveCost),
			maxGas:       maxGas,
			readAccounts: reads,
			blockDep:     blockDep,
			cachedAt:     time.Now(),
		})
		v.cacheMu.Unlock()
	}
	return nil
}

// EvaluateFrameTx validates only the leading PROOF+VERIFY prefix of a FrameTx
// and returns the exact authenticated payer address and maxCost escrow.
func (v *frameTxAdmissionValidator) EvaluateFrameTx(ctx context.Context, selp *action.SealedEnvelope) (address.Address, *big.Int, error) {
	payer, maxCost, _, err := v.EvaluateFrameTxWithReads(ctx, selp)
	return payer, maxCost, err
}

// EvaluateFrameTxWithReads validates only the leading PROOF+VERIFY prefix of a
// FrameTx and returns the authenticated payer, maxCost escrow, and every
// account whose state was read during the prefix.
func (v *frameTxAdmissionValidator) EvaluateFrameTxWithReads(ctx context.Context, selp *action.SealedEnvelope) (address.Address, *big.Int, []address.Address, error) {
	var readAccounts []address.Address
	payer, maxCost, err := v.EvaluateFrameTxWithSnapshot(ctx, selp, func(_ protocol.StateReader, _ address.Address, reads []address.Address, _ bool) {
		readAccounts = reads
	})
	return payer, maxCost, readAccounts, err
}

// EvaluateFrameTxWithSnapshot validates only the leading PROOF+VERIFY prefix of
// a FrameTx and invokes onSnapshot against the exact read-only WorkingSet used
// for prefix execution before closing it. blockDep is true only when a frame in
// the prefix actually executed a block-environment or gas-price opcode
// (vm.FramePrefixResult.ReadsBlockEnv).
func (v *frameTxAdmissionValidator) EvaluateFrameTxWithSnapshot(
	ctx context.Context,
	selp *action.SealedEnvelope,
	onSnapshot func(sr protocol.StateReader, payer address.Address, readAccounts []address.Address, blockDep bool),
) (address.Address, *big.Int, error) {
	return v.evaluateFrameTx(ctx, selp, true, func(sr protocol.StateReader, payer address.Address, readAccounts []address.Address, blockDep bool, _ uint64) {
		if onSnapshot != nil {
			onSnapshot(sr, payer, readAccounts, blockDep)
		}
	})
}

// EvaluateFrameTxWithDetailedSnapshot is like EvaluateFrameTxWithSnapshot but
// also reports the state-dependent maxGas computed by ExecuteFramePrefix so
// actpool can re-evaluate FrameTxFeeBudget whenever the block base fee changes.
func (v *frameTxAdmissionValidator) EvaluateFrameTxWithDetailedSnapshot(
	ctx context.Context,
	selp *action.SealedEnvelope,
	onSnapshot func(sr protocol.StateReader, payer address.Address, readAccounts []address.Address, blockDep bool, maxGas uint64),
) (address.Address, *big.Int, error) {
	return v.evaluateFrameTx(ctx, selp, true, onSnapshot)
}

func (v *frameTxAdmissionValidator) evaluateFrameTx(
	ctx context.Context,
	selp *action.SealedEnvelope,
	allowGossipCache bool,
	onSnapshot func(sr protocol.StateReader, payer address.Address, readAccounts []address.Address, blockDep bool, maxGas uint64),
) (address.Address, *big.Int, error) {
	if selp.TxType() != action.FrameTxType {
		return nil, nil, nil
	}
	fCtx := protocol.MustGetFeatureCtx(ctx)
	if !fCtx.EnableHegotaPQ {
		return nil, nil, errors.Wrap(action.ErrInvalidAct, "EIP-8141 frame transaction is not active")
	}
	ethTx, err := selp.ToEthTx()
	if err != nil {
		return nil, nil, errors.Wrap(action.ErrInvalidAct, err.Error())
	}
	ftx, ok := ethTx.FrameTxData()
	if !ok {
		return nil, nil, errors.Wrap(action.ErrInvalidAct, "envelope does not contain a frame transaction")
	}
	if err := ethTx.FrameTxValidateStatic(); err != nil {
		return nil, nil, errors.Wrap(action.ErrInvalidAct, err.Error())
	}
	if len(ftx.BlobVersionedHashes) > 0 {
		return nil, nil, errors.Wrap(action.ErrInvalidAct, "blob hashes are not allowed in frame transactions")
	}

	g := genesis.MustExtractGenesisContext(ctx)
	blkCtx := protocol.MustGetBlockCtx(ctx)
	if blkCtx.Producer == nil {
		blkCtx.Producer, _ = address.FromString(address.ZeroAddress)
	}
	if blkCtx.BlockTimeStamp.IsZero() {
		if v.getTipTime != nil {
			if tipTime := v.getTipTime(); !tipTime.IsZero() {
				blkCtx.BlockTimeStamp = tipTime.Add(g.BlockInterval)
			}
		}
		if blkCtx.BlockTimeStamp.IsZero() {
			blkCtx.BlockTimeStamp = time.Unix(g.Timestamp, 0).Add(time.Duration(blkCtx.BlockHeight) * g.BlockInterval)
		}
	}
	if blkCtx.GasLimit == 0 {
		blkCtx.GasLimit = g.BlockGasLimitByHeight(blkCtx.BlockHeight)
	}
	if bf := v.resolveBaseFee(blkCtx); bf != nil {
		blkCtx.BaseFee = bf
	}

	selpHash, err := selp.Hash()
	if err != nil {
		return nil, nil, err
	}

	// Reuse a freshly validated gossip result at the exact same (height, baseFee)
	// so gossip -> actpool.Add does not run ExecuteFramePrefix twice.
	if allowGossipCache && v.gossipCache != nil {
		bfKey := baseFeeCacheKey(blkCtx.BaseFee)
		var cached *cachedFramePrefixEval
		v.cacheMu.Lock()
		if raw, ok := v.gossipCache.Get(selpHash); ok {
			v.gossipCache.Remove(selpHash)
			if entry, ok := raw.(*cachedFramePrefixEval); ok &&
				entry.height == blkCtx.BlockHeight &&
				entry.baseFee == bfKey &&
				time.Since(entry.cachedAt) <= _frameTxGossipCacheTTL {
				cached = entry
			}
		}
		v.cacheMu.Unlock()
		if cached != nil {
			if onSnapshot != nil {
				evalCtx := protocol.WithFeatureCtx(protocol.WithBlockchainCtx(
					protocol.WithBlockCtx(ctx, blkCtx),
					protocol.BlockchainCtx{EvmNetworkID: v.evmNetworkID},
				))
				ws, werr := v.wsProvider.WorkingSet(evalCtx)
				if werr == nil {
					onSnapshot(ws, cached.payer, cached.readAccounts, cached.blockDep, cached.maxGas)
					ws.Close()
					return cached.payer, new(big.Int).Set(cached.reserveCost), nil
				}
			} else {
				return cached.payer, new(big.Int).Set(cached.reserveCost), nil
			}
		}
	}

	baseGetBlockHash := v.getBlockHash
	if baseGetBlockHash == nil {
		baseGetBlockHash = func(uint64) (hash.Hash256, error) {
			return hash.ZeroHash256, nil
		}
	}

	evalCtx := protocol.WithBlockCtx(ctx, blkCtx)
	evalCtx = protocol.WithBlockchainCtx(evalCtx, protocol.BlockchainCtx{
		EvmNetworkID: v.evmNetworkID,
	})
	evalCtx = protocol.WithActionCtx(evalCtx, protocol.ActionCtx{
		Caller:     selp.SenderAddress(),
		ActionHash: selpHash,
		GasPrice:   selp.GasPrice(),
		Nonce:      selp.Nonce(),
		ReadOnly:   true,
	})
	evalCtx = WithHelperCtx(evalCtx, HelperContext{
		GetBlockHash:     baseGetBlockHash,
		CanSetDelegation: v.canSetDelegation,
	})
	evalCtx = protocol.WithFeatureCtx(evalCtx)

	ws, err := v.wsProvider.WorkingSet(evalCtx)
	if err != nil {
		return nil, nil, errors.Wrap(err, "failed to open read-only working set for frame tx admission")
	}
	defer ws.Close()

	stateDB, err := prepareSimulateStateDB(evalCtx, ws)
	if err != nil {
		return nil, nil, errors.Wrap(err, "failed to prepare simulation stateDB for frame tx admission")
	}

	// IIP-64 §8.2 mempool rule: PROOF frames in admitted FrameTxs may only target
	// 0x81a1 (SECP256K1_VERIFIER) or a deployed contract matching the canonical
	// PQProofVerifierAdapter runtime codehash.
	for i := range ftx.Frames {
		if ftx.Frames[i].Mode != types.ModeProof {
			continue
		}
		target := ftx.Frames[i].ResolvedTarget(ftx.Sender)
		if !types.IsLowFloorProofTarget(target, stateDB.GetCodeHash) {
			return nil, nil, errors.Wrapf(action.ErrInvalidAct, "PROOF frame %d target %s is not an allowed verifier", i, target.Hex())
		}
	}

	ps, err := newParams(evalCtx, selp.Envelope)
	if err != nil {
		return nil, nil, errors.Wrap(err, "failed to build EVM params for frame tx admission")
	}
	if ps.context.BaseFee == nil {
		ps.context.BaseFee = big.NewInt(0)
	}
	rules := ps.chainConfig.Rules(ps.context.BlockNumber, ps.genesis.IsSumatra(ps.blkCtx.BlockHeight), ps.context.Time)
	precompiles := activePrecompiles(rules, ps.featureCtx)
	ps.context.CanSetDelegation = buildCanSetDelegationHook(evalCtx, ws, ps, precompiles)
	evmInst := vm.NewEVM(ps.context, stateDB, ps.chainConfig, ps.evmConfig)
	evmInst.SetTxContext(ps.txCtx)
	scrypt := installScryptGuard(evmInst, "admission", ps.featureCtx)
	if scrypt == nil {
		setPrecompiles(evmInst, ps.featureCtx)
	}

	timer := time.AfterFunc(_frameTxAdmissionTimeout, evmInst.Cancel)
	defer timer.Stop()

	// Pass ExpectedNonce for queued future nonces (gap >= 2) so ExecuteFramePrefix
	// validates tx.Nonce against the queued nonce without mutating StateDBAdapter
	// (which enforces strict sequential SetNonce transitions).
	var expectedNoncePtr *uint64
	if confirmedNonce := stateDB.GetNonce(ftx.Sender); ftx.Nonce > confirmedNonce {
		exp := ftx.Nonce
		expectedNoncePtr = &exp
	}

	res, err := vm.ExecuteFramePrefix(evmInst, ftx, precompiles, vm.FrameExecConfig{
		SkipCoinbaseFeeCredit: true,
		MaxPrefixGas:          _maxFrameTxAdmissionVerifyGas,
		ExpectedNonce:         expectedNoncePtr,
	})
	if scrypt.failsExecution() {
		return nil, nil, errors.Wrap(action.ErrInvalidAct, errScryptOverBudget.Error())
	}
	if err != nil {
		if errors.Is(err, vm.ErrFrameTxCancelled) {
			return nil, nil, errors.Wrap(action.ErrInvalidAct, "frame tx admission verification timed out")
		}
		return nil, nil, errors.Wrapf(action.ErrInvalidAct, "frame tx admission prefix verification failed: %v", err)
	}
	if evmInst.Cancelled() {
		return nil, nil, errors.Wrap(action.ErrInvalidAct, "frame tx admission verification timed out")
	}
	if stateDB.Error() != nil {
		return nil, nil, errors.Wrapf(action.ErrInvalidAct, "frame tx admission state error: %v", stateDB.Error())
	}
	if res.Payer == (common.Address{}) {
		return nil, nil, errors.Wrap(action.ErrInvalidAct, "frame tx admission produced empty payer")
	}
	if blkCtx.GasLimit > 0 && res.MaxGas > blkCtx.GasLimit {
		return nil, nil, action.ErrGasLimit
	}
	if len(res.ReadAccounts) > _maxFrameTxAdmissionReadAccounts {
		return nil, nil, errors.Wrapf(action.ErrInvalidAct, "frame tx prefix read %d accounts, exceeding limit %d", len(res.ReadAccounts), _maxFrameTxAdmissionReadAccounts)
	}
	// Reserve up to the transaction's total MaxFee cap (which is always >= res.MaxCost)
	// so a tight-balance payer cannot pass admission at a low baseFee and fail at block
	// build after a baseFee rise, and ensure the payer can cover that full escrow.
	reserveCost := new(big.Int).Set(res.MaxCost)
	if ftx.Fees.MaxFee != nil {
		if maxFeeBig := ftx.Fees.MaxFee.ToBig(); maxFeeBig.Cmp(reserveCost) > 0 {
			reserveCost = maxFeeBig
		}
	}
	if payerBal := stateDB.GetBalance(res.Payer).ToBig(); payerBal.Cmp(reserveCost) < 0 {
		return nil, nil, action.ErrInsufficientFunds
	}
	payerAddr, err := address.FromBytes(res.Payer.Bytes())
	if err != nil {
		return nil, nil, errors.Wrap(action.ErrInvalidAct, "invalid frame tx payer address")
	}
	readAccounts := make([]address.Address, 0, len(res.ReadAccounts))
	for _, a := range res.ReadAccounts {
		if ioAddr, aerr := address.FromBytes(a.Bytes()); aerr == nil {
			readAccounts = append(readAccounts, ioAddr)
		}
	}
	if onSnapshot != nil {
		onSnapshot(ws, payerAddr, readAccounts, res.ReadsBlockEnv, res.MaxGas)
	}
	return payerAddr, reserveCost, nil
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"bytes"
	"context"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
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
	// allowed for mempool admission checks (enough for hybrid sender + hybrid
	// paymaster ~0.54M and 2-of-2 PQ verification while bounding prefix CPU).
	_maxFrameTxAdmissionVerifyGas = uint64(1_500_000)

	// _frameTxAdmissionTimeout bounds wall-clock admission verification time.
	_frameTxAdmissionTimeout = 250 * time.Millisecond

	// _maxFrameTxAdmissionReadAccounts caps the number of distinct accounts a
	// VERIFY/PROOF prefix may read during admission (entity-scoped to sender,
	// payer, their delegation targets, canonical verifiers, and system registry)
	// so Reset cannot be forced to scan dozens of watched accounts per tx.
	_maxFrameTxAdmissionReadAccounts = 16

	// _maxFrameTxAdmissionEcrecoverSigners caps distinct third-party signers
	// recovered via the ecrecover precompile (0x01) during prefix admission.
	_maxFrameTxAdmissionEcrecoverSigners = 8

	// _maxFrameTxAdmissionSenderAssocSlots caps ERC-7562 STO-021 tx.sender-
	// associated 64-byte KECCAK256 mapping slot hashes tracked per admission.
	_maxFrameTxAdmissionSenderAssocSlots = 32

	// _frameTxGossipCacheSize and _frameTxGossipCacheTTL bound the short-lived
	// cache used to hand a gossip-validated prefix result to actpool.Add at the
	// same (stateHeight, height, baseFee) without executing ExecuteFramePrefix twice.
	_frameTxGossipCacheSize = 1024
	_frameTxGossipCacheTTL  = 15 * time.Second
)

var (
	pqAlgRegistryAddress    = common.HexToAddress("0x000000000000000000000000000000000064000c")
	ecrecoverPrecompileAddr = common.BytesToAddress([]byte{1})
)

type cachedFramePrefixEval struct {
	stateHeight      uint64
	height           uint64
	baseFee          string
	payer            address.Address
	reserveCost      *big.Int
	maxGas           uint64
	readAccounts     []address.Address
	ecrecoverSigners []address.Address
	blockDep         bool
	cachedAt         time.Time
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
	getBlockInterval func(uint64) time.Duration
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

// WithAdmissionBlockInterval wires the height-dependent consensus block interval
// into FrameTx admission verification so the projected next-block timestamp
// matches post-upgrade consensus intervals (e.g. 2.5 s after Wake) rather than
// the legacy genesis BlockInterval (10 s).
func WithAdmissionBlockInterval(getBlockInterval func(uint64) time.Duration) FrameTxAdmissionOption {
	return func(v *frameTxAdmissionValidator) {
		v.getBlockInterval = getBlockInterval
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

func (v *frameTxAdmissionValidator) blockInterval(g genesis.Genesis, height uint64) time.Duration {
	if v.getBlockInterval != nil {
		if d := v.getBlockInterval(height); d > 0 {
			return d
		}
	}
	return defaultAdmissionBlockInterval(g, height)
}

func defaultAdmissionBlockInterval(g genesis.Genesis, height uint64) time.Duration {
	if g.IsWake(height) {
		if g.BlockInterval > 0 && g.BlockInterval < 2500*time.Millisecond {
			return g.BlockInterval
		}
		return 2500 * time.Millisecond
	}
	if g.IsDardanelles(height) {
		if g.BlockInterval > 0 && g.BlockInterval < 5*time.Second {
			return g.BlockInterval
		}
		return 5 * time.Second
	}
	return g.BlockInterval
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
	_, err := v.ValidateWithGas(ctx, selp)
	return err
}

// ValidateWithGas runs prefix-only admission verification and returns the
// actual EVM prefix execution gas consumed (0 if validation exited before EVM
// execution) alongside any admission error.
func (v *frameTxAdmissionValidator) ValidateWithGas(ctx context.Context, selp *action.SealedEnvelope) (uint64, error) {
	if selp.TxType() != action.FrameTxType {
		return 0, nil
	}
	selpHash, err := selp.Hash()
	if err != nil {
		return 0, err
	}
	blkCtx := protocol.MustGetBlockCtx(ctx)
	bfKey := baseFeeCacheKey(v.resolveBaseFee(blkCtx))
	var (
		reads         []address.Address
		ecSigners     []address.Address
		blockDep      bool
		maxGas        uint64
		stateHeight   uint64
		prefixGasUsed uint64
	)
	payer, reserveCost, err := v.evaluateFrameTx(ctx, selp, false, &prefixGasUsed, func(sr protocol.StateReader, _ address.Address, r []address.Address, ecs []address.Address, bd bool, mg uint64) {
		reads = r
		ecSigners = ecs
		blockDep = bd
		maxGas = mg
		if sr != nil {
			stateHeight, _ = sr.Height()
		}
	})
	if err != nil {
		if v.gossipCache != nil {
			v.cacheMu.Lock()
			v.gossipCache.Remove(selpHash)
			v.cacheMu.Unlock()
		}
		return prefixGasUsed, err
	}
	if v.gossipCache != nil && payer != nil && reserveCost != nil {
		v.cacheMu.Lock()
		v.gossipCache.Add(selpHash, &cachedFramePrefixEval{
			stateHeight:      stateHeight,
			height:           blkCtx.BlockHeight,
			baseFee:          bfKey,
			payer:            payer,
			reserveCost:      new(big.Int).Set(reserveCost),
			maxGas:           maxGas,
			readAccounts:     reads,
			ecrecoverSigners: ecSigners,
			blockDep:         blockDep,
			cachedAt:         time.Now(),
		})
		v.cacheMu.Unlock()
	}
	return prefixGasUsed, nil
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
	return v.evaluateFrameTx(ctx, selp, true, nil, func(sr protocol.StateReader, payer address.Address, readAccounts []address.Address, _ []address.Address, blockDep bool, _ uint64) {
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
	return v.evaluateFrameTx(ctx, selp, true, nil, func(sr protocol.StateReader, payer address.Address, readAccounts []address.Address, _ []address.Address, blockDep bool, maxGas uint64) {
		if onSnapshot != nil {
			onSnapshot(sr, payer, readAccounts, blockDep, maxGas)
		}
	})
}

// EvaluateFrameTxWithFullSnapshot extends EvaluateFrameTxWithDetailedSnapshot
// with the sorted third-party ecrecover (0x01) signer addresses accessed during
// the prefix so actpool can cap pooled FrameTx fan-out per unstaked signer.
func (v *frameTxAdmissionValidator) EvaluateFrameTxWithFullSnapshot(
	ctx context.Context,
	selp *action.SealedEnvelope,
	onSnapshot func(sr protocol.StateReader, payer address.Address, readAccounts []address.Address, ecrecoverSigners []address.Address, blockDep bool, maxGas uint64),
) (address.Address, *big.Int, error) {
	return v.evaluateFrameTx(ctx, selp, true, nil, onSnapshot)
}

// VerifyFrameTxPrefixFresh executes the PROOF+VERIFY prefix directly against
// the current parent state, bypassing gossipCache, so actpool can determine
// whether a mint-time payer VERIFY failure reproduces on parent state.
func (v *frameTxAdmissionValidator) VerifyFrameTxPrefixFresh(ctx context.Context, selp *action.SealedEnvelope) error {
	_, err := v.VerifyFrameTxPrefixFreshWithGas(ctx, selp)
	return err
}

// VerifyFrameTxPrefixFreshWithGas executes the PROOF+VERIFY prefix directly
// against the current parent state (bypassing gossipCache) and returns the
// actual EVM gas consumed alongside any verification error.
func (v *frameTxAdmissionValidator) VerifyFrameTxPrefixFreshWithGas(ctx context.Context, selp *action.SealedEnvelope) (uint64, error) {
	var prefixGasUsed uint64
	_, _, err := v.evaluateFrameTx(ctx, selp, false, &prefixGasUsed, nil)
	return prefixGasUsed, err
}

func (v *frameTxAdmissionValidator) evaluateFrameTx(
	ctx context.Context,
	selp *action.SealedEnvelope,
	allowGossipCache bool,
	outPrefixGas *uint64,
	onSnapshot func(sr protocol.StateReader, payer address.Address, readAccounts []address.Address, ecrecoverSigners []address.Address, blockDep bool, maxGas uint64),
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
		interval := v.blockInterval(g, blkCtx.BlockHeight)
		// Add one consensus interval of late-block inclusion headroom on top of
		// the projected next block (tip + 2 * consensusInterval, i.e. tip + 5 s
		// post-Wake = 2.5 s block interval + 2.5 s headroom) so FrameTxExpiryVerifier
		// rejects near-expiring transactions that would pass admission and fail
		// at block build.
		if v.getTipTime != nil {
			if tipTime := v.getTipTime(); !tipTime.IsZero() {
				blkCtx.BlockTimeStamp = tipTime.Add(2 * interval)
			}
		}
		if blkCtx.BlockTimeStamp.IsZero() {
			blkCtx.BlockTimeStamp = time.Unix(g.Timestamp, 0).Add(time.Duration(blkCtx.BlockHeight+1) * interval)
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
	wsHeight, _ := ws.Height()

	// Reuse a freshly validated gossip result only when BOTH the exact underlying
	// state height (ws.Height()) and (blockHeight, baseFee) match, eliminating any
	// commit-window race between chain.TipHeight() and sf.Height().
	if allowGossipCache && v.gossipCache != nil {
		bfKey := baseFeeCacheKey(blkCtx.BaseFee)
		var cached *cachedFramePrefixEval
		v.cacheMu.Lock()
		if raw, ok := v.gossipCache.Get(selpHash); ok {
			v.gossipCache.Remove(selpHash)
			if entry, ok := raw.(*cachedFramePrefixEval); ok &&
				entry.stateHeight == wsHeight &&
				entry.height == blkCtx.BlockHeight &&
				entry.baseFee == bfKey &&
				time.Since(entry.cachedAt) <= _frameTxGossipCacheTTL {
				cached = entry
			}
		}
		v.cacheMu.Unlock()
		if cached != nil {
			if onSnapshot != nil {
				onSnapshot(ws, cached.payer, cached.readAccounts, cached.ecrecoverSigners, cached.blockDep, cached.maxGas)
			}
			return cached.payer, new(big.Int).Set(cached.reserveCost), nil
		}
	}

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

	// IIP-64 §8.2 / ERC-7562 admission rules:
	//   - Reject PROOF/VERIFY prefixes that execute opcodes whose values differ
	//     between admission and block minting (COINBASE, PREVRANDAO/DIFFICULTY,
	//     GASLIMIT, BLOBBASEFEE, BLOBHASH) or balance opcodes (BALANCE, SELFBALANCE).
	//   - OP-012: GAS is permitted ONLY immediately before CALL/CALLCODE/DELEGATECALL/STATICCALL.
	//   - OP-020: Any call or subcall running out of gas during prefix execution
	//     rejects admission so cold-vs-warm EIP-2929 gas probing (e.g. COINBASE warm check)
	//     cannot pass admission and revert at block build.
	//   - Track successful ecrecover (0x01) outputs and ERC-7562 STO-021 64-byte
	//     KECCAK256 slot hashes associated with ftx.Sender.
	var (
		forbiddenOp       vm.OpCode
		hasForbiddenOp    bool
		hasPrefixOOG      bool
		evmInst           *vm.EVM
		origTracer        = ps.evmConfig.Tracer
		pendingGasOp      = make(map[int]bool)
		callTargetByDepth = make(map[int]common.Address)
		ecrecoverSigners  = make(map[common.Address]struct{})
		senderAssocSlots  = make(map[common.Hash]struct{})
		paddedSender      [32]byte
	)
	copy(paddedSender[12:], ftx.Sender.Bytes())

	var tracerHooks tracing.Hooks
	if origTracer != nil {
		tracerHooks = *origTracer
		tracerHooks.OnEnterV2 = nil
		tracerHooks.OnExitV2 = nil
		tracerHooks.OnOpcode = nil
	}
	tracerHooks.OnEnter = func(depth int, typ byte, from common.Address, to common.Address, input []byte, gas uint64, value *big.Int) {
		if origTracer != nil {
			origTracer.EmitEnter(depth, typ, from, to, input, tracing.Gas{Execution: gas}, value)
		}
		pendingGasOp[depth] = false
		callTargetByDepth[depth] = to
	}
	tracerHooks.OnExit = func(depth int, output []byte, gasUsed uint64, err error, reverted bool) {
		if origTracer != nil && origTracer.OnExit != nil {
			origTracer.OnExit(depth, output, gasUsed, err, reverted)
		}
		if depth == 0 && outPrefixGas != nil {
			*outPrefixGas += gasUsed
		}
		to := callTargetByDepth[depth]
		delete(callTargetByDepth, depth)
		if pendingGasOp[depth] {
			delete(pendingGasOp, depth)
			if !hasForbiddenOp {
				forbiddenOp = vm.GAS
				hasForbiddenOp = true
				if evmInst != nil {
					evmInst.Cancel()
				}
			}
		}
		if errors.Is(err, vm.ErrOutOfGas) || errors.Is(err, vm.ErrCodeStoreOutOfGas) {
			if !hasPrefixOOG {
				hasPrefixOOG = true
				if evmInst != nil {
					evmInst.Cancel()
				}
			}
		}
		if to == ecrecoverPrecompileAddr && err == nil && !reverted && len(output) == 32 {
			recovered := common.BytesToAddress(output)
			if recovered != (common.Address{}) {
				if _, exists := ecrecoverSigners[recovered]; !exists && len(ecrecoverSigners) < _maxFrameTxAdmissionEcrecoverSigners {
					ecrecoverSigners[recovered] = struct{}{}
				}
			}
		}
	}
	tracerHooks.OnOpcodeV2 = func(pc uint64, op byte, gas tracing.Gas, cost tracing.OpCost, scope tracing.OpContext, rData []byte, depth int, err error) {
		if origTracer != nil {
			origTracer.EmitOpcode(pc, op, gas, cost, scope, rData, depth, err)
		}
		// evm.Run increments evm.depth before running opcodes, so depth in
		// OnOpcodeV2 is 1 higher than the enclosing frame's OnEnter/OnExit depth.
		frameDepth := depth - 1
		if frameDepth < 0 {
			frameDepth = 0
		}
		opCode := vm.OpCode(op)
		if pendingGasOp[frameDepth] {
			pendingGasOp[frameDepth] = false
			isCall := opCode == vm.CALL || opCode == vm.CALLCODE || opCode == vm.DELEGATECALL || opCode == vm.STATICCALL
			if err != nil || !isCall {
				if !hasForbiddenOp {
					forbiddenOp = vm.GAS
					hasForbiddenOp = true
					if evmInst != nil {
						evmInst.Cancel()
					}
				}
				return
			}
		}
		switch opCode {
		case vm.COINBASE, vm.DIFFICULTY, vm.GASLIMIT, vm.BASEFEE, vm.BLOBBASEFEE, vm.BLOBHASH,
			vm.BLOCKHASH, vm.NUMBER, vm.GASPRICE, vm.ORIGIN, vm.BALANCE, vm.SELFBALANCE:
			if !hasForbiddenOp {
				forbiddenOp = opCode
				hasForbiddenOp = true
				if evmInst != nil {
					evmInst.Cancel()
				}
			}
			return
		case vm.TIMESTAMP:
			// ERC-7562 OP-011 / IIP-64 §8.2: TIMESTAMP is forbidden in PROOF/VERIFY
			// frames except when the canonical FrameTxExpiryVerifier system contract
			// is invoked directly as a top-level VERIFY frame target (depth 0), never
			// via an inner subcall whose revert could be caught and inverted.
			if frameDepth != 0 || scope == nil || scope.Address() != params.FrameTxExpiryVerifier || callTargetByDepth[0] != params.FrameTxExpiryVerifier {
				if !hasForbiddenOp {
					forbiddenOp = opCode
					hasForbiddenOp = true
					if evmInst != nil {
						evmInst.Cancel()
					}
				}
				return
			}
		case vm.GAS:
			if err == nil {
				pendingGasOp[frameDepth] = true
			}
		case vm.KECCAK256:
			if err == nil && scope != nil {
				stack := scope.StackData()
				if len(stack) >= 2 {
					offsetWord := &stack[len(stack)-1]
					sizeWord := &stack[len(stack)-2]
					if sizeWord.IsUint64() && sizeWord.Uint64() == 64 && offsetWord.IsUint64() {
						off := offsetWord.Uint64()
						mem := scope.MemoryData()
						var (
							preimage []byte
							buf      [64]byte
						)
						if off <= uint64(len(mem)) && uint64(len(mem))-off >= 64 {
							preimage = mem[off : off+64]
						} else if off <= 1024*1024 {
							if off < uint64(len(mem)) {
								copy(buf[:], mem[off:])
							}
							preimage = buf[:]
						}
						if len(preimage) == 64 {
							_, nestedAssoc := senderAssocSlots[common.BytesToHash(preimage[32:64])]
							if bytes.Equal(preimage[:32], paddedSender[:]) || nestedAssoc {
								h := crypto.Keccak256Hash(preimage)
								if _, exists := senderAssocSlots[h]; !exists && len(senderAssocSlots) < _maxFrameTxAdmissionSenderAssocSlots {
									senderAssocSlots[h] = struct{}{}
								}
							}
						}
					}
				}
			}
		}
	}
	ps.evmConfig.Tracer = &tracerHooks
	evmInst = vm.NewEVM(ps.context, stateDB, ps.chainConfig, ps.evmConfig)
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
	if hasForbiddenOp {
		return nil, nil, errors.Wrapf(action.ErrInvalidAct, "frame tx admission prefix executed forbidden opcode %s", forbiddenOp)
	}
	if hasPrefixOOG {
		return nil, nil, errors.Wrap(action.ErrInvalidAct, "frame tx admission prefix call ran out of gas")
	}
	if scrypt.failsExecution() {
		return nil, nil, errors.Wrap(action.ErrInvalidAct, errScryptOverBudget.Error())
	}
	if err != nil {
		if errors.Is(err, vm.ErrOutOfGas) || strings.Contains(err.Error(), vm.ErrOutOfGas.Error()) {
			return nil, nil, errors.Wrap(action.ErrInvalidAct, "frame tx admission prefix call ran out of gas")
		}
		if errors.Is(err, vm.ErrFrameTxCancelled) {
			return nil, nil, errors.Wrap(action.ErrFrameTxAdmissionTimeout, "frame tx admission verification timed out")
		}
		return nil, nil, errors.Wrapf(action.ErrInvalidAct, "frame tx admission prefix verification failed: %v", err)
	}
	if evmInst.Cancelled() {
		return nil, nil, errors.Wrap(action.ErrFrameTxAdmissionTimeout, "frame tx admission verification timed out")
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
	if err := validateEntityScopedPrefixReads(ftx, res, stateDB, rules.IsBogota, precompiles, ecrecoverSigners, senderAssocSlots); err != nil {
		return nil, nil, err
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
		if a == params.FrameTxEntryPoint || a == params.Secp256k1VerifierAddress || slices.Contains(precompiles, a) {
			continue
		}
		if ioAddr, aerr := address.FromBytes(a.Bytes()); aerr == nil {
			readAccounts = append(readAccounts, ioAddr)
		}
	}
	ecSigners := make([]address.Address, 0, len(ecrecoverSigners))
	if len(ecrecoverSigners) > 0 {
		sortedSigners := make([]common.Address, 0, len(ecrecoverSigners))
		for s := range ecrecoverSigners {
			if s == ftx.Sender || s == res.Payer {
				continue
			}
			sortedSigners = append(sortedSigners, s)
		}
		slices.SortFunc(sortedSigners, func(a, b common.Address) int {
			return bytes.Compare(a.Bytes(), b.Bytes())
		})
		for _, s := range sortedSigners {
			if ioAddr, aerr := address.FromBytes(s.Bytes()); aerr == nil {
				ecSigners = append(ecSigners, ioAddr)
			}
		}
	}
	if onSnapshot != nil {
		onSnapshot(ws, payerAddr, readAccounts, ecSigners, res.ReadsBlockEnv, res.MaxGas)
	}
	return payerAddr, reserveCost, nil
}

// validateEntityScopedPrefixReads enforces ERC-7562-style entity scoping on
// PROOF+VERIFY admission so multiple independent senders/payers cannot couple
// their prefix validity to a shared third-party account and trigger mass unpaid
// block-build invalidations:
//   - Storage slot reads (SLOAD) are allowed on ftx.Sender, res.Payer, the
//     canonical PQAlgRegistry (0x64000c), and ERC-7562 STO-021 tx.sender-
//     associated mapping slots on already-deployed non-delegated contracts
//     (e.g. ERC-20 token balanceOf[tx.sender] and allowance[tx.sender][paymaster]).
//   - Account reads (code/nonce/delegation/existence) are allowed ONLY on
//     ftx.Sender, res.Payer, their 0xef0100/0xef0101 delegation targets,
//     addresses recovered via ecrecover (0x01) during the prefix, allowlisted
//     PROOF targets, PQAlgRegistry (0x64000c), FrameTxEntryPoint, 0x81a1,
//     active precompiles, and already-deployed non-delegated contracts whose
//     storage reads (if any) satisfy STO-021 above.
func validateEntityScopedPrefixReads(
	ftx *types.FrameTx,
	res *vm.FramePrefixResult,
	stateDB vm.StateDB,
	isBogota bool,
	precompiles []common.Address,
	ecrecoverSigners map[common.Address]struct{},
	senderAssocSlots map[common.Hash]struct{},
) error {
	isAnyDelegation := func(code []byte) bool {
		if _, ok := types.ParseDelegation(code); ok {
			return true
		}
		_, ok := types.ParseDelegationForFork(code, true)
		return ok
	}

	for addr, slots := range res.ReadSlots {
		if len(slots) == 0 {
			continue
		}
		if addr != ftx.Sender && addr != res.Payer && addr != pqAlgRegistryAddress {
			code := stateDB.GetCode(addr)
			if len(code) == 0 || isAnyDelegation(code) {
				return errors.Wrapf(action.ErrInvalidAct, "frame tx prefix read storage of unassociated account %s", addr.Hex())
			}
			for _, slot := range slots {
				if _, ok := senderAssocSlots[slot]; !ok {
					return errors.Wrapf(action.ErrInvalidAct, "frame tx prefix read storage of unassociated account %s", addr.Hex())
				}
			}
		}
	}

	allowed := make(map[common.Address]struct{}, len(precompiles)+len(ecrecoverSigners)+8)
	addEntityAndDelegate := func(entity common.Address) {
		if entity == (common.Address{}) {
			return
		}
		allowed[entity] = struct{}{}
		if impl, ok := types.ParseDelegationForFork(stateDB.GetCode(entity), isBogota); ok {
			allowed[impl] = struct{}{}
		}
	}
	addEntityAndDelegate(ftx.Sender)
	addEntityAndDelegate(res.Payer)
	allowed[pqAlgRegistryAddress] = struct{}{}
	allowed[params.FrameTxEntryPoint] = struct{}{}
	allowed[params.Secp256k1VerifierAddress] = struct{}{}
	for _, p := range precompiles {
		allowed[p] = struct{}{}
	}
	for signer := range ecrecoverSigners {
		allowed[signer] = struct{}{}
	}
	for i := range ftx.Frames {
		mode := ftx.Frames[i].Mode
		if mode != types.ModeProof {
			if mode != types.ModeVerify {
				break
			}
			continue
		}
		allowed[ftx.Frames[i].ResolvedTarget(ftx.Sender)] = struct{}{}
	}

	for _, addr := range res.ReadAccounts {
		if _, ok := allowed[addr]; ok {
			continue
		}
		// Permit already-deployed, non-delegated contracts (such as
		// IoTeXPQAccount implementation contracts called via EIP-1167 proxy
		// DELEGATECALL, stateless verifiers like FrameTxExpiryVerifier, or
		// ERC-20 contracts whose read slots passed STO-021 above).
		code := stateDB.GetCode(addr)
		if len(code) > 0 && !isAnyDelegation(code) {
			continue
		}
		return errors.Wrapf(action.ErrInvalidAct, "frame tx prefix read unassociated account %s", addr.Hex())
	}
	return nil
}

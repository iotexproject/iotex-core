// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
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

	// _maxFrameTxAdmissionVerifyGasBunkerNet raises the admission prefix gas
	// cap strictly behind EnableBunkerNet so community RV64IM arena verifiers
	// (up to 25M gas per IIP-67 §3.3) pass mempool admission cleanly without
	// bricking locked 0xef0101 accounts or affecting Mainnet.
	_maxFrameTxAdmissionVerifyGasBunkerNet = uint64(25_500_000)

	// _frameTxAdmissionTimeout bounds wall-clock admission verification time.
	_frameTxAdmissionTimeout          = 250 * time.Millisecond
	_frameTxAdmissionTimeoutBunkerNet = 1 * time.Second
)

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

// NewFrameTxAdmissionValidator returns an admission-only validator that runs
// prefix-only EIP-8141 PROOF+VERIFY authorization (via vm.ExecuteFramePrefix,
// never executing SENDER or DEFAULT body frames) on an isolated read-only
// working set before admitting a FrameTx into actpool.
//
// It implements EvaluateFrameTx and EvaluateFrameTxWithReads so actpool
// reserves maxCost strictly against the authenticated payer and revalidates
// pooled FrameTxs only when their watched read-set state changes.
//
// Must be registered as a private validator (actpool.WithPrivateValidator),
// never via AddActionEnvelopeValidators.
func NewFrameTxAdmissionValidator(wsProvider WorkingSetProvider, evmNetworkID uint32, opts ...FrameTxAdmissionOption) action.SealedEnvelopeValidator {
	v := &frameTxAdmissionValidator{
		wsProvider:   wsProvider,
		evmNetworkID: evmNetworkID,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(v)
		}
	}
	return v
}

func (v *frameTxAdmissionValidator) Validate(ctx context.Context, selp *action.SealedEnvelope) error {
	if selp.TxType() != action.FrameTxType {
		return nil
	}
	_, _, _, err := v.EvaluateFrameTxWithReads(ctx, selp)
	return err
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
// for prefix execution before closing it. blockDep is true when any contract
// read in the prefix contains block-environment opcodes (TIMESTAMP, NUMBER,
// BLOCKHASH, COINBASE, PREVRANDAO, GASLIMIT, BASEFEE, BLOBBASEFEE, CREATE/2)
// or invoked BLOCKHASH, telling actpool to revalidate on new block heights.
func (v *frameTxAdmissionValidator) EvaluateFrameTxWithSnapshot(
	ctx context.Context,
	selp *action.SealedEnvelope,
	onSnapshot func(sr protocol.StateReader, payer address.Address, readAccounts []address.Address, blockDep bool),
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

	blockDep := false
	baseGetBlockHash := v.getBlockHash
	if baseGetBlockHash == nil {
		baseGetBlockHash = func(uint64) (hash.Hash256, error) {
			return hash.ZeroHash256, nil
		}
	}
	getBlockHash := func(height uint64) (hash.Hash256, error) {
		blockDep = true
		return baseGetBlockHash(height)
	}

	selpHash, err := selp.Hash()
	if err != nil {
		return nil, nil, err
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
		GetBlockHash:     getBlockHash,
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
	scrypt := installScryptGuardWithCtx(evalCtx, evmInst, "admission", ps.featureCtx)
	if scrypt == nil {
		setPrecompilesWithCtx(evalCtx, evmInst, ps.featureCtx)
	}

	admitTimeout := _frameTxAdmissionTimeout
	maxPrefixGas := _maxFrameTxAdmissionVerifyGas
	if fCtx.EnableBunkerNet {
		admitTimeout = _frameTxAdmissionTimeoutBunkerNet
		maxPrefixGas = _maxFrameTxAdmissionVerifyGasBunkerNet
	}
	timer := time.AfterFunc(admitTimeout, evmInst.Cancel)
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
		MaxPrefixGas:          maxPrefixGas,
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
	payerAddr, err := address.FromBytes(res.Payer.Bytes())
	if err != nil {
		return nil, nil, errors.Wrap(action.ErrInvalidAct, "invalid frame tx payer address")
	}
	readAccounts := make([]address.Address, 0, len(res.ReadAccounts))
	for _, a := range res.ReadAccounts {
		if !blockDep && bytecodeHasBlockDepOpcode(stateDB.GetCode(a)) {
			blockDep = true
		}
		if ioAddr, aerr := address.FromBytes(a.Bytes()); aerr == nil {
			readAccounts = append(readAccounts, ioAddr)
		}
	}
	if onSnapshot != nil {
		onSnapshot(ws, payerAddr, readAccounts, blockDep)
	}
	return payerAddr, res.MaxCost, nil
}

// bytecodeHasBlockDepOpcode reports whether deployed EVM bytecode contains any
// block-environment opcode (BLOCKHASH, COINBASE, TIMESTAMP, NUMBER, PREVRANDAO,
// GASLIMIT, BASEFEE, BLOBBASEFEE) or dynamic code creation (CREATE/CREATE2),
// skipping PUSH1..PUSH32 immediate operands.
func bytecodeHasBlockDepOpcode(code []byte) bool {
	for i := 0; i < len(code); i++ {
		op := vm.OpCode(code[i])
		if op >= vm.PUSH1 && op <= vm.PUSH32 {
			i += int(op - vm.PUSH1 + 1)
			continue
		}
		switch op {
		case vm.BLOCKHASH, vm.COINBASE, vm.TIMESTAMP, vm.NUMBER,
			vm.DIFFICULTY, vm.GASLIMIT, vm.BASEFEE, vm.BLOBBASEFEE,
			vm.CREATE, vm.CREATE2:
			return true
		}
	}
	return false
}

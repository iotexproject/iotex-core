// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"context"
	"math"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
)

var (
	_ vm.PendingDelegationStateDB = (*StateDBAdapter)(nil)
	_ vm.PendingDelegationStateDB = (*ErigonStateDBAdapter)(nil)
)

// FrameTxPrefixFailureError wraps a mint-time FrameTx execution error with the
// producer gas budget consumed before the failure. Completed frames use their
// receipts and a started frame missing its receipt uses its declaration.
type FrameTxPrefixFailureError struct {
	Err     error
	GasUsed uint64
}

func (e *FrameTxPrefixFailureError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *FrameTxPrefixFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// FrameTxFailedPrefixGas extracts the local gas charge for failed FrameTx work.
func FrameTxFailedPrefixGas(err error) (uint64, bool) {
	var fe *FrameTxPrefixFailureError
	if errors.As(err, &fe) {
		return fe.GasUsed, true
	}
	return 0, false
}

type frameMintGasKey struct{}

// WithFrameTxMintGasObserver records work if the producer must discard the
// transaction after execution, including on a recoverable backend panic.
func WithFrameTxMintGasObserver(ctx context.Context, record func(uint64)) context.Context {
	return context.WithValue(ctx, frameMintGasKey{}, record)
}

// mintFrameGas uses v1.7.6 frame receipts, which include native execution.
// An abort can truncate the current receipt. Only stages observed starting
// via ClearTransientStorage are eligible for a declaration fallback.
func mintFrameGas(fc *vm.FrameContext, lastStarted int) uint64 {
	var total uint64
	for i, frame := range fc.Frames[:lastStarted+1] {
		gas := frame.GasLimits.Execution
		if i < len(fc.Receipts) && fc.Receipts[i].GasUsed <= gas {
			gas = fc.Receipts[i].GasUsed
		}
		if gas > math.MaxUint64-total {
			return math.MaxUint64
		}
		total += gas
	}
	return total
}

// buildCanSetDelegationHook enforces optional IoTeX delegation policy on both
// EIP-7851 SETSELFDELEGATE and EIP-8141 default-code SET_DELEGATE. Note that
// core target safety (zero, self, precompile, 0x81a1, and codeless targets) is
// enforced in-protocol by go-ethereum before this hook runs.
func buildCanSetDelegationHook(
	ctx context.Context,
	sr protocol.StateReader,
	ps *Params,
	precompiles []common.Address,
) func(vm.StateDB, common.Address, common.Address, bool) error {
	return func(db vm.StateDB, sender, target common.Address, isFirstLock bool) error {
		if target == sender {
			return vm.ErrSelfDelegateInvalidTarget
		}
		if slices.Contains(precompiles, target) {
			return vm.ErrSelfDelegateInvalidTarget
		}
		if db != nil && db.GetCodeSize(target) == 0 {
			return vm.ErrSelfDelegateInvalidTarget
		}
		if isFirstLock && ps.helperCtx.CanSetDelegation != nil && sr != nil {
			if err := ps.helperCtx.CanSetDelegation(ctx, sr, sender, target); err != nil {
				return vm.ErrExecutionReverted
			}
		}
		return nil
	}
}

// ExecuteFrameTx executes an EIP-8141 Type 0x06 frame transaction against the
// EVM behind FeatureCtx.EnableHegotaPQ, settling burned and priority fees
// through IoTeX's rewarding protocol DepositGasFunc.
func ExecuteFrameTx(
	ctx context.Context,
	sm protocol.StateManager,
	elp action.Envelope,
) (_ *action.Receipt, resultErr error) {
	fCtx := protocol.MustGetFeatureCtx(ctx)
	if !fCtx.EnableHegotaPQ {
		return nil, errors.Wrap(action.ErrInvalidAct, "EIP-8141 frame transaction is not active")
	}
	ethTx, err := elp.ToEthTx()
	if err != nil {
		return nil, errors.Wrap(action.ErrInvalidAct, err.Error())
	}
	ftx, ok := ethTx.FrameTxData()
	if !ok {
		return nil, errors.Wrap(action.ErrInvalidAct, "envelope does not contain a frame transaction")
	}
	if len(ftx.BlobVersionedHashes) > 0 {
		return nil, errors.Wrap(action.ErrInvalidAct, "blob hashes are not allowed in frame transactions")
	}

	stateDB, err := prepareStateDB(ctx, sm)
	if err != nil {
		return nil, err
	}
	trackGas := isBlockProduction(ctx)
	var erigonReadErr func() error
	var adapter *StateDBAdapter
	if trackGas {
		switch db := stateDB.(type) {
		case *StateDBAdapter:
			adapter = db
		case *ErigonStateDBAdapter:
			adapter = db.StateDBAdapter
			erigonReadErr = db.intra.Error
		}
	}
	checkStateRead := func() error {
		if erigonReadErr != nil {
			if err := erigonReadErr(); err != nil {
				return errors.Wrapf(action.ErrFrameTxStateChanged, "read mint FrameTx Erigon state: %v", err)
			}
		}
		return nil
	}
	ps, err := newParams(ctx, elp)
	if err != nil {
		return nil, err
	}
	stateMaxGas, err := types.FrameTxMaxGasForState(ftx.Frames, ftx.Sender, stateDB.GetCodeHash)
	if readErr := checkStateRead(); readErr != nil {
		return nil, readErr
	}
	if err != nil {
		return nil, errors.Wrap(action.ErrInvalidAct, err.Error())
	}
	if ps.blkCtx.GasLimit > 0 && (ps.gas > ps.blkCtx.GasLimit || stateMaxGas > ps.blkCtx.GasLimit) {
		return nil, action.ErrGasLimit
	}

	rules := ps.chainConfig.Rules(ps.context.BlockNumber, ps.genesis.IsSumatra(ps.blkCtx.BlockHeight), ps.context.Time)
	precompiles := activePrecompiles(rules, ps.featureCtx)
	ps.context.CanSetDelegation = buildCanSetDelegationHook(ctx, sm, ps, precompiles)

	evm := vm.NewEVM(ps.context, stateDB, ps.chainConfig, ps.evmConfig)
	evm.SetTxContext(ps.txCtx)
	scrypt := guardScrypt(ctx, evm, ps.featureCtx)
	if scrypt == nil {
		setPrecompiles(evm, ps.featureCtx)
	}
	if tc := GetTraceCanceller(ctx); tc != nil {
		tc.register(evm.Cancel)
	}

	if adapter != nil {
		var frame *vm.FrameContext
		var lastStarted int
		adapter.onFrameStart = func() {
			if current := evm.TxContext.FrameContext; current != nil {
				frame, lastStarted = current, current.CurrentFrame
			}
		}
		defer func() {
			if frame == nil {
				return
			}
			gas := mintFrameGas(frame, lastStarted)
			if record, ok := ctx.Value(frameMintGasKey{}).(func(uint64)); ok {
				record(gas)
			}
			if resultErr != nil {
				resultErr = &FrameTxPrefixFailureError{Err: resultErr, GasUsed: gas}
			}
		}()
	}

	res, err := vm.ExecuteFrameTx(evm, ftx, precompiles, vm.FrameExecConfig{
		SkipCoinbaseFeeCredit: true,
	})
	if readErr := checkStateRead(); readErr != nil {
		return nil, readErr
	}
	if err != nil {
		return nil, err
	}
	if scrypt.failsExecution() {
		return nil, errScryptOverBudget
	}
	if stateDB.Error() != nil {
		return nil, stateDB.Error()
	}

	totalFee := new(big.Int).Add(res.BurnedFee, res.PriorityFee)
	if ps.helperCtx.DepositGasFunc != nil && totalFee.Sign() > 0 {
		totalFeeU256, overflow := uint256.FromBig(totalFee)
		if overflow {
			return nil, errors.New("frame transaction total fee overflows uint256")
		}
		// Refund totalFee to payer on stateDB before CommitContracts so
		// DepositGasFunc below debits the committed payer account cleanly
		// without double-charging or stale cachedContract overwrite.
		stateDB.AddBalance(res.Payer, totalFeeU256, tracing.BalanceIncreaseGasReturn)
	}

	stateDB.Finalise(rules)
	if err := stateDB.CommitContracts(); err != nil {
		return nil, errors.Wrap(err, "failed to commit frame tx contracts to underlying db")
	}

	var depositLogs []*action.TransactionLog
	if ps.helperCtx.DepositGasFunc != nil && totalFee.Sign() > 0 {
		payerAddr, err := address.FromBytes(res.Payer.Bytes())
		if err != nil {
			return nil, errors.Wrap(err, "failed to convert frame payer address")
		}
		payerActionCtx := ps.actionCtx
		payerActionCtx.Caller = payerAddr
		payerCtx := protocol.WithActionCtx(ctx, payerActionCtx)
		depositLogs, err = ps.helperCtx.DepositGasFunc(payerCtx, sm, res.BurnedFee, protocol.PriorityFeeOption(res.PriorityFee))
		if err != nil {
			return nil, errors.Wrap(err, "failed to deposit frame transaction gas fee")
		}
	}

	if readErr := checkStateRead(); readErr != nil {
		return nil, readErr
	}
	status := uint64(iotextypes.ReceiptStatus_Failure)
	if res.Status == 1 {
		status = uint64(iotextypes.ReceiptStatus_Success)
	}
	effGasPrice := big.NewInt(0)
	if res.UsedGas > 0 && totalFee.Sign() > 0 {
		effGasPrice = new(big.Int).Div(totalFee, new(big.Int).SetUint64(res.UsedGas))
	}

	payerIoAddr, err := address.FromBytes(res.Payer.Bytes())
	if err != nil {
		return nil, errors.Wrap(err, "failed to convert frame payer address")
	}
	frameReceipts := make([]*action.FrameReceipt, len(res.FrameReceipts))
	for i, fr := range res.FrameReceipts {
		frameReceipts[i] = &action.FrameReceipt{
			Status:  fr.Status,
			GasUsed: fr.GasUsed,
		}
	}
	receipt := &action.Receipt{
		GasConsumed:       res.UsedGas,
		BlockHeight:       ps.blkCtx.BlockHeight,
		ActionHash:        ps.actionCtx.ActionHash,
		Status:            status,
		EffectiveGasPrice: effGasPrice,
		Payer:             payerIoAddr.String(),
		FrameReceipts:     frameReceipts,
	}
	receipt.AddLogs(stateDB.Logs()...).AddTransactionLogs(depositLogs...)
	receipt.AddTransactionLogs(stateDB.TransactionLogs()...)
	stateDB.clear()
	return receipt, nil
}

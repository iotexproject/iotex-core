package evm

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
)

// TraceStart starts tracing the execution of the action in the sealed envelope
func TraceStart(ctx context.Context, ws protocol.StateManager, elp action.TxDataForSimulation) error {
	vmCtx, vmCtxExist := protocol.GetVMConfigCtx(ctx)
	if !vmCtxExist || vmCtx.Tracer == nil {
		return nil
	}
	if hasCtxMark(ctx, nativeActionTraceFrameCtxKey{}) {
		return nil
	}
	evm, err := newEVM(ctx, ws, elp)
	if err != nil {
		return errors.Wrap(err, "failed to create EVM instance for tracing")
	}
	actCtx := protocol.MustGetActionCtx(ctx)
	var (
		from  = common.Address(actCtx.Caller.Bytes())
		to    *common.Address
		value = big.NewInt(0)
		input = elp.Data()
		ethTx *types.Transaction
	)
	switch a := elp.Action().(type) {
	case action.EthCompatibleAction:
		to, err = a.EthTo()
		if err != nil {
			return errors.Wrap(err, "failed to get eth compatible action to address")
		}
		if elp.Value() != nil {
			value = elp.Value()
		}
		input, err = a.EthData()
		if err != nil {
			return errors.Wrap(err, "failed to get eth compatible action data")
		}
		ethTx, err = elp.ToEthTx()
		if err != nil {
			return errors.Wrap(err, "failed to convert to eth tx")
		}
	default:
		return errors.New("only eth compatible action is supported for tracing")
	}
	if vmCtx.Tracer.OnTxStart != nil {
		vmCtx.Tracer.OnTxStart(evm.GetVMContext(), ethTx, from)
	}
	if _, isExecution := elp.Action().(*action.Execution); isExecution {
		// CaptureStart will be called in evm
		return nil
	}

	if vmCtx.Tracer.OnEnter != nil {
		vmCtx.Tracer.OnEnter(0, byte(vm.CALL), from, *to, input, elp.Gas(), value)
	}
	return nil
}

type nativeActionTraceFrameCtxKey struct{}

// WithNativeActionTraceFrame marks ctx, when it carries a tracer and elp is
// not an execution, as running inside the top-level frame TraceStart reported
// for elp. An execution such an action runs (the staking contract call of a
// MigrateStake) is then not the transaction's top-level call.
func WithNativeActionTraceFrame(ctx context.Context, elp action.TxDataForSimulation) context.Context {
	if vmCtx, ok := protocol.GetVMConfigCtx(ctx); !ok || vmCtx.Tracer == nil {
		return ctx
	}
	if _, isExecution := elp.Action().(*action.Execution); isExecution {
		return ctx
	}
	return context.WithValue(ctx, nativeActionTraceFrameCtxKey{}, struct{}{})
}

// wrapNestedTracerHooks wraps tracer hooks for an EVM invocation that runs
// inside an already-open native action top-level frame (depth 0). It suppresses
// inner tx lifecycle hooks (OnTxStart/OnTxEnd) and shifts call/opcode depths by
// +1 so tracers such as callTracer and flatCallTracer attach the inner EVM
// execution as a child frame instead of a conflicting second top-level call.
func wrapNestedTracerHooks(orig *tracing.Hooks) *tracing.Hooks {
	if orig == nil {
		return nil
	}
	wrapped := *orig
	wrapped.OnTxStart = nil
	wrapped.OnTxEnd = nil
	if orig.OnEnter != nil {
		onEnter := orig.OnEnter
		wrapped.OnEnter = func(depth int, typ byte, from common.Address, to common.Address, input []byte, gas uint64, value *big.Int) {
			onEnter(depth+1, typ, from, to, input, gas, value)
		}
	}
	if orig.OnExit != nil {
		onExit := orig.OnExit
		wrapped.OnExit = func(depth int, output []byte, gasUsed uint64, err error, reverted bool) {
			onExit(depth+1, output, gasUsed, err, reverted)
		}
	}
	if orig.OnOpcode != nil {
		onOpcode := orig.OnOpcode
		wrapped.OnOpcode = func(pc uint64, op byte, gas, cost uint64, scope tracing.OpContext, rData []byte, depth int, err error) {
			onOpcode(pc, op, gas, cost, scope, rData, depth+1, err)
		}
	}
	if orig.OnFault != nil {
		onFault := orig.OnFault
		wrapped.OnFault = func(pc uint64, op byte, gas, cost uint64, scope tracing.OpContext, depth int, err error) {
			onFault(pc, op, gas, cost, scope, depth+1, err)
		}
	}
	return &wrapped
}

// TraceEnd ends tracing the execution of the action in the sealed envelope
func TraceEnd(ctx context.Context, receipt *action.Receipt) {
	vmCtx, vmCtxExist := protocol.GetVMConfigCtx(ctx)
	if !vmCtxExist || vmCtx.Tracer == nil || receipt == nil {
		return
	}
	output := receipt.Output
	if vmCtx.Tracer.OnExit != nil {
		vmCtx.Tracer.OnExit(0, output, receipt.GasConsumed, traceExitError(receipt.Status), receipt.Status != uint64(iotextypes.ReceiptStatus_Success))
	}
	ethReceipt := ToEthReceipt(receipt)
	if vmCtx.Tracer.OnTxEnd != nil {
		vmCtx.Tracer.OnTxEnd(ethReceipt, nil)
	}
	if t, ok := GetTracerCtx(ctx); ok {
		t.CaptureTx(output, receipt)
	}
}

// traceExitError returns the error the EVM reports for a top-level frame that
// ends with the receipt status, for the two failures whose EVM error is fixed:
// a revert and running out of gas. The top-level exit reported here replaces
// the one the EVM reported, so without it a tracer that takes the failure
// from the exit (the struct logger) reports these as successes.
func traceExitError(status uint64) error {
	switch status {
	case uint64(iotextypes.ReceiptStatus_ErrExecutionReverted):
		return vm.ErrExecutionReverted
	case uint64(iotextypes.ReceiptStatus_ErrOutOfGas):
		return vm.ErrOutOfGas
	default:
		return nil
	}
}

// ToEthReceipt converts iotex receipt to eth receipt
func ToEthReceipt(receipt *action.Receipt) *types.Receipt {
	if receipt == nil {
		return nil
	}
	ethReceipt := &types.Receipt{
		Status:            uint64(receipt.Status),
		CumulativeGasUsed: receipt.GasConsumed,
		Bloom:             types.Bloom{},
		Logs:              []*types.Log{},
		TxHash:            common.Hash{},
		ContractAddress:   common.Address{},
		GasUsed:           receipt.GasConsumed,
	}
	for _, lg := range receipt.Logs() {
		addr, _ := address.FromString(lg.Address)
		ethLog := &types.Log{
			Address:     common.Address(addr.Bytes()),
			Topics:      make([]common.Hash, len(lg.Topics)),
			Data:        lg.Data,
			BlockNumber: lg.BlockHeight,
			TxHash:      common.Hash(lg.ActionHash[:]),
			TxIndex:     uint(lg.TxIndex),
			Index:       uint(lg.Index),
			Removed:     false,
		}
		for i, topic := range lg.Topics {
			ethLog.Topics[i] = common.Hash(topic[:])
		}
		ethReceipt.Logs = append(ethReceipt.Logs, ethLog)
	}
	return ethReceipt
}

func newEVM(ctx context.Context, sm protocol.StateManager, execution action.TxData) (*vm.EVM, error) {
	var stateDB stateDB
	stateDB, err := prepareSimulateStateDB(ctx, sm)
	if err != nil {
		return nil, err
	}
	evmParams, err := newParams(ctx, execution)
	if err != nil {
		return nil, err
	}
	evm := vm.NewEVM(evmParams.context, stateDB, evmParams.chainConfig, evmParams.evmConfig)
	evm.SetTxContext(evmParams.evmTxContext())
	setPrecompiles(evm, evmParams.featureCtx)
	return evm, nil
}

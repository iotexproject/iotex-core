package evm

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/holiman/uint256"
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
	case action.TxContainer:
		ethTx, err = elp.ToEthTx()
		if err != nil {
			return errors.Wrap(err, "failed to convert frame tx to eth tx")
		}
		if ethTx.Type() != types.FrameTxType {
			return errors.New("only eth compatible action is supported for tracing")
		}
		if vmCtx.Tracer.OnTxStart != nil {
			if isPrestateTracerHooks(vmCtx.Tracer) {
				// prestateTracer assumes tx.To() == nil means contract creation
				// and never seeds FrameTx frame targets into its pre map, causing
				// SLOAD/SSTORE in a frame target to dereference a nil account.
				// Start it with a synthetic call tx to from, then seed every
				// frame target (and any delegation target) via its BALANCE hook.
				synthTx := types.NewTx(&types.LegacyTx{To: &from})
				vmCtx.Tracer.OnTxStart(evm.GetVMContext(), synthTx, from)
				if ftx, ok := ethTx.FrameTxData(); ok {
					seedFrameTargetsForPrestate(evm, ftx, vmCtx.Tracer.OnOpcodeV2)
				}
			} else {
				vmCtx.Tracer.OnTxStart(evm.GetVMContext(), ethTx, from)
			}
		}
		return nil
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

	vmCtx.Tracer.EmitEnter(0, byte(vm.CALL), from, *to, input, tracing.Gas{Execution: elp.Gas()}, value)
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

// TraceEnd ends tracing the execution of the action in the sealed envelope
func TraceEnd(ctx context.Context, receipt *action.Receipt) {
	vmCtx, vmCtxExist := protocol.GetVMConfigCtx(ctx)
	if !vmCtxExist || vmCtx.Tracer == nil || receipt == nil {
		return
	}
	output := receipt.Output
	if len(receipt.FrameReceipts) == 0 {
		vmCtx.Tracer.EmitExit(0, output, tracing.Gas{Execution: receipt.GasConsumed}, tracing.Gas{}, traceExitError(receipt.Status), receipt.Status != uint64(iotextypes.ReceiptStatus_Success))
	}
	ethReceipt := ToEthReceipt(receipt)
	vmCtx.Tracer.EmitTxEnd(ethReceipt, nil, nil)
	if t, ok := GetTracerCtx(ctx); ok {
		t.CaptureTx(output, receipt)
	}
}

func isPrestateTracerHooks(h *tracing.Hooks) bool {
	return h != nil &&
		h.OnTxStart != nil &&
		h.OnTxEnd != nil &&
		h.OnOpcodeV2 != nil &&
		h.OnEnter == nil && h.OnEnterV2 == nil &&
		h.OnExit == nil && h.OnExitV2 == nil
}

type prestateSeedOpContext struct {
	stack []uint256.Int
}

func (c prestateSeedOpContext) MemoryData() []byte       { return nil }
func (c prestateSeedOpContext) StackData() []uint256.Int { return c.stack }
func (c prestateSeedOpContext) Caller() common.Address   { return common.Address{} }
func (c prestateSeedOpContext) Address() common.Address  { return common.Address{} }
func (c prestateSeedOpContext) CallValue() *uint256.Int  { return new(uint256.Int) }
func (c prestateSeedOpContext) CallInput() []byte        { return nil }
func (c prestateSeedOpContext) ContractCode() []byte     { return nil }

func seedFrameTargetsForPrestate(evm *vm.EVM, ftx *types.FrameTx, onOpcode tracing.OpcodeHookV2) {
	seen := make(map[common.Address]struct{}, len(ftx.Frames)+1)
	seed := func(addr common.Address) {
		if _, ok := seen[addr]; ok {
			return
		}
		seen[addr] = struct{}{}
		var stackVal uint256.Int
		stackVal.SetBytes(addr.Bytes())
		onOpcode(0, byte(vm.BALANCE), tracing.Gas{}, tracing.OpCost{}, prestateSeedOpContext{
			stack: []uint256.Int{stackVal},
		}, nil, 0, nil)
	}
	seed(ftx.Sender)
	for i := range ftx.Frames {
		target := ftx.Sender
		if ftx.Frames[i].Target != nil {
			target = *ftx.Frames[i].Target
		}
		seed(target)
		if code := evm.StateDB.GetCode(target); len(code) > 0 {
			if delegated, ok := types.ParseDelegation(code); ok {
				seed(delegated)
			}
		}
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

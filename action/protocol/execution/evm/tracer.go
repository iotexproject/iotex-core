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
			vmCtx.Tracer.OnTxStart(evm.GetVMContext(), ethTx, from)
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

// TraceEnd ends tracing the execution of the action in the sealed envelope
func TraceEnd(ctx context.Context, receipt *action.Receipt) {
	vmCtx, vmCtxExist := protocol.GetVMConfigCtx(ctx)
	if !vmCtxExist || vmCtx.Tracer == nil || receipt == nil {
		return
	}
	output := receipt.Output
	vmCtx.Tracer.EmitExit(0, output, tracing.Gas{Execution: receipt.GasConsumed}, tracing.Gas{}, nil, receipt.Status != uint64(iotextypes.ReceiptStatus_Success))
	ethReceipt := ToEthReceipt(receipt)
	vmCtx.Tracer.EmitTxEnd(ethReceipt, nil, nil)
	if t, ok := GetTracerCtx(ctx); ok {
		t.CaptureTx(output, receipt)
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
	evm.SetTxContext(evmParams.txCtx)
	setPrecompilesWithCtx(ctx, evm, evmParams.featureCtx)
	return evm, nil
}

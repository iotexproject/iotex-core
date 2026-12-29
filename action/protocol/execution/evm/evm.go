// Copyright (c) 2024 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"bytes"
	"context"
	"math"
	"math/big"
	"time"

	erigonstate "github.com/erigontech/erigon/core/state"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/pkg/errors"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/tracer"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
)

var (
	kzgPrecompileAddr = common.BytesToAddress([]byte{0x0a})
	// TODO: whenever ActionGasLimit is removed from genesis, we need to hard code it to 5M to make it compatible with
	// the mainnet.
	_preAleutianActionGasLimit = genesis.Default.ActionGasLimit

	_inContractTransfer = hash.BytesToHash256([]byte{byte(iotextypes.TransactionLogType_IN_CONTRACT_TRANSFER)})

	// _revertSelector is a special function selector for revert reason unpacking.
	_revertSelector = crypto.Keccak256([]byte("Error(string)"))[:4]

	// ErrInconsistentNonce is the error that the nonce is different from executor's nonce
	ErrInconsistentNonce = errors.New("Nonce is not identical to executor nonce")
)

type (
	// GetBlockHash gets block hash by height
	GetBlockHash func(uint64) (hash.Hash256, error)

	// GetBlockTime gets block time by height
	GetBlockTime func(uint64) (time.Time, error)
)

// CanTransfer checks whether the from account has enough balance
func CanTransfer(db vm.StateDB, fromHash common.Address, balance *uint256.Int) bool {
	return db.GetBalance(fromHash).Cmp(balance) >= 0
}

// inContractTransferRecorder records a native token transfer that happens inside
// contract execution. It is intentionally NOT part of vm.StateDB: only the node,
// via MakeTransfer, can reach it. A contract therefore cannot forge an
// IN_CONTRACT_TRANSFER transaction log by emitting a crafted LOG opcode.
type inContractTransferRecorder interface {
	AddInContractTransferLog(from, to common.Address, amount *big.Int)
}

// MakeTransfer transfers account
func MakeTransfer(db vm.StateDB, fromHash, toHash common.Address, amount *uint256.Int, _ *params.Rules) {
	db.SubBalance(fromHash, amount, tracing.BalanceChangeUnspecified)
	db.AddBalance(toHash, amount, tracing.BalanceChangeUnspecified)

	// Record the in-contract transfer directly on the state DB rather than routing
	// it through AddLog with a reserved topic. This keeps the node's transfer-log
	// channel physically separate from contract-emitted EVM logs, so contracts can
	// no longer forge IN_CONTRACT_TRANSFER transaction logs.
	if r, ok := db.(inContractTransferRecorder); ok {
		r.AddInContractTransferLog(fromHash, toHash, amount.ToBig())
	}
}

type (
	// Params is the context and parameters
	Params struct {
		context     vm.BlockContext
		txCtx       vm.TxContext
		nonce       uint64
		amount      *big.Int
		contract    *common.Address
		gas         uint64
		data        []byte
		accessList  types.AccessList
		authList    []types.SetCodeAuthorization
		evmConfig   vm.Config
		chainConfig *params.ChainConfig
		genesis     genesis.Blockchain
		blkCtx      protocol.BlockCtx
		featureCtx  protocol.FeatureCtx
		actionCtx   protocol.ActionCtx
		helperCtx   HelperContext
		// evmGasPrice, when set, is the gas price the EVM reports to
		// contracts in place of txCtx.GasPrice; txCtx.GasPrice still prices
		// the security deposit and its refund
		evmGasPrice *uint256.Int
	}

	stateDB interface {
		vm.StateDB

		CommitContracts() error
		Logs() []*action.Log
		TransactionLogs() []*action.TransactionLog
		StateReader() protocol.StateReader
		clear()
		Error() error
	}
)

// txTo returns the destination of the tx, and an error if the destination of
// an execution is a malformed address (rather than treating it as a contract
// creation)
func txTo(tx action.TxData) (*common.Address, error) {
	if elp, ok := tx.(interface{ Action() action.Action }); ok {
		if exec, ok := elp.Action().(*action.Execution); ok {
			to, err := exec.EthTo()
			if err != nil {
				return nil, errors.Wrapf(err, "invalid contract address %s", exec.Contract())
			}
			return to, nil
		}
	}
	return tx.To(), nil
}

// newParams creates a new context for use in the EVM.
func newParams(
	ctx context.Context,
	execution action.TxData,
) (*Params, error) {
	contract, err := txTo(execution)
	if err != nil {
		return nil, err
	}
	var (
		actionCtx    = protocol.MustGetActionCtx(ctx)
		blkCtx       = protocol.MustGetBlockCtx(ctx)
		featureCtx   = protocol.MustGetFeatureCtx(ctx)
		g            = genesis.MustExtractGenesisContext(ctx)
		helperCtx    = mustGetHelperCtx(ctx)
		evmNetworkID = protocol.MustGetBlockchainCtx(ctx).EvmNetworkID
		executorAddr = common.BytesToAddress(actionCtx.Caller.Bytes())
		getBlockHash = helperCtx.GetBlockHash

		vmConfig  vm.Config
		getHashFn vm.GetHashFunc
	)

	gasLimit := execution.Gas()
	// Reset gas limit to the system wide action gas limit cap if it's greater than it
	if blkCtx.BlockHeight > 0 && featureCtx.SystemWideActionGasLimit && gasLimit > _preAleutianActionGasLimit {
		gasLimit = _preAleutianActionGasLimit
	}

	switch {
	case featureCtx.CorrectGetHashFn:
		getHashFn = func(n uint64) common.Hash {
			hash, err := getBlockHash(n)
			if err == nil {
				return common.BytesToHash(hash[:])
			}
			return common.Hash{}
		}
	case featureCtx.FixGetHashFnHeight:
		getHashFn = func(n uint64) common.Hash {
			hash, err := getBlockHash(blkCtx.BlockHeight - (n + 1))
			if err == nil {
				return common.BytesToHash(hash[:])
			}
			return common.Hash{}
		}
	default:
		getHashFn = func(n uint64) common.Hash {
			hash, err := getBlockHash(blkCtx.BlockHeight - n)
			if err != nil {
				// initial implementation did wrong, should return common.Hash{} in case of error
				return common.BytesToHash(hash[:])
			}
			return common.Hash{}
		}
	}

	context := vm.BlockContext{
		CanTransfer: CanTransfer,
		Transfer:    MakeTransfer,
		GetHash:     getHashFn,
		Coinbase:    common.BytesToAddress(blkCtx.Producer.Bytes()),
		GasLimit:    gasLimit,
		BlockNumber: new(big.Int).SetUint64(blkCtx.BlockHeight),
		Time:        new(big.Int).SetInt64(blkCtx.BlockTimeStamp.Unix()).Uint64(),
		Difficulty:  new(big.Int).SetUint64(uint64(50)),
		BaseFee:     new(big.Int),
	}
	if g.IsSumatra(blkCtx.BlockHeight) {
		// Random opcode (EIP-4399) is not supported
		context.Random = &common.Hash{}
	}
	if g.IsVanuatu(blkCtx.BlockHeight) {
		// enable BLOBBASEFEE opcode
		context.BlobBaseFee = protocol.CalcBlobFee(blkCtx.ExcessBlobGas)
		// enable BASEFEE opcode
		if blkCtx.BaseFee != nil {
			context.BaseFee = new(big.Int).Set(blkCtx.BaseFee)
		}
	}

	if vmCfg, ok := protocol.GetVMConfigCtx(ctx); ok {
		vmConfig = vmCfg
	}
	chainConfig, err := getChainConfig(g.Blockchain, blkCtx.BlockHeight, evmNetworkID, func(height uint64) (*time.Time, error) {
		return blockHeightToTime(ctx, height)
	})
	if err != nil {
		return nil, err
	}
	gasPriceU256, overflow := uint256.FromBig(execution.GasPrice())
	if overflow {
		return nil, errors.New("gas price overflows uint256")
	}
	vmTxCtx := vm.TxContext{
		Origin:   executorAddr,
		GasPrice: gasPriceU256,
	}
	var evmGasPrice *uint256.Int
	if featureCtx.UseEffectiveGasPriceInEVM {
		// nil before dynamic-fee transactions are enabled, in which case the
		// gas price is the price the sender pays
		if eff := protocol.EffectiveGasPrice(ctx, execution); eff != nil {
			var effOverflow bool
			evmGasPrice, effOverflow = uint256.FromBig(eff)
			if effOverflow {
				return nil, errors.New("effective gas price overflows uint256")
			}
		}
	}
	// enable BLOBHASH opcode; after the blob sunset no tx carries blobs, so
	// BLOBHASH reads zero even for one a simulation is handed
	if g.IsVanuatu(blkCtx.BlockHeight) && !featureCtx.DisableBlobAndKZG {
		vmTxCtx.BlobHashes = execution.BlobHashes()
	}
	return &Params{
		context,
		vmTxCtx,
		execution.Nonce(),
		execution.Value(),
		contract,
		gasLimit,
		execution.Data(),
		execution.AccessList(),
		execution.SetCodeAuthorizations(),
		vmConfig,
		chainConfig,
		g.Blockchain,
		blkCtx,
		featureCtx,
		actionCtx,
		helperCtx,
		evmGasPrice,
	}, nil
}

// evmTxContext returns the transaction context handed to the EVM
func (ps *Params) evmTxContext() vm.TxContext {
	txCtx := ps.txCtx
	if ps.evmGasPrice != nil {
		txCtx.GasPrice = ps.evmGasPrice.Clone()
	}
	return txCtx
}

func securityDeposit(ps *Params, stateDB vm.StateDB, gasLimit uint64) error {
	executorNonce := stateDB.GetNonce(ps.txCtx.Origin)
	if executorNonce > ps.nonce {
		log.L().Error("Inconsistent nonce.",
			zap.String("origin", ps.txCtx.Origin.Hex()),
			zap.Uint64("executorNonce", executorNonce),
			zap.Uint64("nonce", ps.nonce),
			log.Hex("actionHash", ps.actionCtx.ActionHash[:]))
		// TODO ignore inconsistent nonce problem until the actions are executed sequentially
		// return ErrInconsistentNonce
	}
	if gasLimit < ps.gas {
		return action.ErrGasLimit
	}
	gasConsumed := uint256.MustFromBig(new(big.Int).Mul(new(big.Int).SetUint64(ps.gas), ps.txCtx.GasPrice.ToBig()))
	if stateDB.GetBalance(ps.txCtx.Origin).Cmp(gasConsumed) < 0 {
		return action.ErrInsufficientFunds
	}
	stateDB.SubBalance(ps.txCtx.Origin, gasConsumed, tracing.BalanceChangeUnspecified)
	return nil
}

// DeploySystemContracts deploys system contracts
func DeploySystemContracts(ctx context.Context, sm protocol.StateManager,
	addrs []address.Address, codes [][]byte) error {
	if len(addrs) != len(codes) {
		return errors.Errorf("the length of addresses %d and codes %d are not equal", len(addrs), len(codes))
	}
	if len(addrs) == 0 {
		return nil
	}
	var stateDB stateDB
	stateDB, err := prepareStateDB(ctx, sm)
	if err != nil {
		return err
	}

	for i := range addrs {
		addr := common.BytesToAddress(addrs[i].Bytes())
		stateDB.CreateAccount(addr)
		stateDB.CreateContract(addr)
		stateDB.SetCode(addr, codes[i], tracing.CodeChangeContractCreation)
		stateDB.SetNonce(addr, stateDB.GetNonce(addr)+1, tracing.NonceChangeContractCreator)
	}
	return stateDB.CommitContracts()
}

// ErrKZGPrecompileDisabled is returned by every call to 0x0a after the
// blob/KZG sunset.
var ErrKZGPrecompileDisabled = errors.New("KZG point evaluation precompile is disabled")

// disabledKZGPrecompile occupies 0x0a after the blob/KZG sunset. It keeps 0x0a
// an active precompile, so the address stays in the EIP-2929 warm set and
// CALL/STATICCALL/DELEGATECALL gas is the same before and after the fork, but
// every call fails. A verifier that only checks the call's success flag can
// therefore never accept a proof, unlike an empty account at 0x0a, which
// would succeed with empty return data.
//
// Run returns an error other than ErrExecutionReverted, so the EVM reverts the
// call frame and consumes all gas forwarded to it, the same as a failed point
// evaluation before the fork. RequiredGas returns the pre-fork point
// evaluation price: since a failing call burns the forwarded gas anyway, the
// value does not change the gas charged, but it keeps the out-of-gas boundary
// and tracer gas events identical to a failed call before the fork.
type disabledKZGPrecompile struct{}

func (disabledKZGPrecompile) Name() string {
	return "DISABLED_KZG"
}

func (disabledKZGPrecompile) RequiredGas([]byte) uint64 {
	return params.BlobTxPointEvaluationPrecompileGas
}

func (disabledKZGPrecompile) Run([]byte) ([]byte, error) {
	return nil, ErrKZGPrecompileDisabled
}

// setPrecompiles installs the EVM's precompile table with the IoTeX
// overrides selected by fCtx (see applyPrecompileOverrides). The table is a
// fresh copy for this EVM (vm.ActivePrecompiledContracts clones), so the
// shared geth table is never modified. The EIP-2929 warm set must match the
// table: callers pass activePrecompiles(rules, fCtx) to stateDB.Prepare.
func setPrecompiles(evm *vm.EVM, fCtx protocol.FeatureCtx) {
	setPrecompilesWithCtx(context.Background(), evm, fCtx)
}

func setPrecompilesWithCtx(ctx context.Context, evm *vm.EVM, fCtx protocol.FeatureCtx) {
	if !fCtx.DisableBlobAndKZG && !fCtx.DisablePairingPrecompiles && !fCtx.EnablePQVerifierPrecompile && !fCtx.EnableBunkerNet {
		return
	}
	// same rules NewEVM used to build the EVM's default precompile table
	rules := evm.ChainConfig().Rules(evm.Context.BlockNumber, evm.Context.Random != nil, evm.Context.Time)
	precompiles := vm.ActivePrecompiledContracts(rules)
	if applyPrecompileOverridesWithCtx(ctx, evm, precompiles, fCtx) {
		evm.SetPrecompiles(precompiles)
	}
}

func applyPrecompileOverridesWithCtx(ctx context.Context, evm *vm.EVM, precompiles vm.PrecompiledContracts, fCtx protocol.FeatureCtx) bool {
	changed := applyPrecompileOverrides(precompiles, fCtx)
	if fCtx.EnableBunkerNet {
		installBunkerNetPrecompiles(ctx, evm, precompiles)
		changed = true
	}
	return changed
}

// applyPrecompileOverrides applies the IoTeX changes to a fresh copy of the
// geth precompile table and reports whether it changed any entry:
//   - the precompile sunsets (see sunsetPrecompiles): after the blob/KZG
//     sunset 0x0a becomes disabledKZGPrecompile, and after the pairing sunset
//     the BN254 and BLS12-381 precompiles become disabledPairingPrecompile;
//     they stay active addresses, so the warm set is unchanged;
//   - after the IIP-64 fork, 0x64000B becomes the PQ signature verifier
//     (a new active address, see activePrecompiles).
func applyPrecompileOverrides(precompiles vm.PrecompiledContracts, fCtx protocol.FeatureCtx) bool {
	changed := sunsetPrecompiles(precompiles, fCtx)
	if fCtx.EnablePQVerifierPrecompile {
		precompiles[PQVerifierPrecompileAddr] = pqVerifierPrecompile{}
		changed = true
	}
	return changed
}

// activePrecompiles returns the precompile addresses of the table
// setPrecompiles installs, for the EIP-2929 warm set. It never modifies the
// slice geth returns, which is shared.
func activePrecompiles(rules params.Rules, fCtx protocol.FeatureCtx) []common.Address {
	addrs := vm.ActivePrecompiles(rules)
	if !fCtx.EnablePQVerifierPrecompile && !fCtx.EnableBunkerNet {
		return addrs
	}
	extra := 1
	if fCtx.EnableBunkerNet {
		extra += len(bunkerNetPrecompileAddrs)
	}
	out := make([]common.Address, 0, len(addrs)+extra)
	out = append(out, addrs...)
	if fCtx.EnablePQVerifierPrecompile || fCtx.EnableBunkerNet {
		out = append(out, PQVerifierPrecompileAddr)
	}
	if fCtx.EnableBunkerNet {
		out = append(out, bunkerNetPrecompileAddrs...)
	}
	return out
}

// sunsetPrecompiles applies every precompile sunset enabled in fCtx to
// precompiles and reports whether it replaced any entry.
func sunsetPrecompiles(precompiles vm.PrecompiledContracts, fCtx protocol.FeatureCtx) bool {
	var replaced bool
	if fCtx.DisableBlobAndKZG {
		replaced = disableKZGPrecompile(precompiles)
	}
	if fCtx.DisablePairingPrecompiles {
		replaced = disablePairingPrecompiles(precompiles) || replaced
	}
	return replaced
}

// disableKZGPrecompile replaces 0x0a in precompiles with disabledKZGPrecompile
// and reports whether it was present.
func disableKZGPrecompile(precompiles vm.PrecompiledContracts) bool {
	if _, ok := precompiles[kzgPrecompileAddr]; !ok {
		return false
	}
	precompiles[kzgPrecompileAddr] = disabledKZGPrecompile{}
	return true
}

// HandleSystemContractCall handles system contract call
func HandleSystemContractCall(ctx context.Context, sm protocol.StateManager, execution action.TxData) ([]byte, error) {
	var stateDB stateDB
	stateDB, err := prepareStateDB(ctx, sm)
	if err != nil {
		return nil, err
	}
	params, err := newParams(ctx, execution)
	if err != nil {
		return nil, err
	}
	if params.contract == nil {
		return nil, errors.New("contract address is nil")
	}
	evm := vm.NewEVM(params.context, stateDB, params.chainConfig, params.evmConfig)
	evm.SetTxContext(params.evmTxContext())
	setPrecompilesWithCtx(ctx, evm, params.featureCtx)
	stateDB.AddAddressToAccessList(*params.contract)
	output, _, err := evm.Call(params.txCtx.Origin, *params.contract, params.data, vm.GasBudget{ExecutionGas: params.gas}, uint256.MustFromBig(params.amount))
	if err != nil {
		return nil, errors.Wrapf(err, "failed to call system contract %s", params.contract.String())
	}
	rules := params.chainConfig.Rules(params.context.BlockNumber, params.genesis.IsSumatra(params.blkCtx.BlockHeight), params.context.Time)
	stateDB.Finalise(rules)
	if err := stateDB.CommitContracts(); err != nil {
		return nil, errors.Wrap(err, "failed to commit contracts to underlying db")
	}
	return output, nil
}

// ExecuteContract processes a transfer which contains a contract
func ExecuteContract(
	ctx context.Context,
	sm protocol.StateManager,
	execution action.TxData,
) ([]byte, *action.Receipt, error) {
	ctx, span := tracer.NewSpan(ctx, "evm.ExecuteContract")
	defer span.End()
	var stateDB stateDB
	stateDB, err := prepareStateDB(ctx, sm)
	if err != nil {
		return nil, nil, err
	}
	ps, err := newParams(ctx, execution)
	if err != nil {
		return nil, nil, err
	}
	retval, depositGas, remainingGas, contractAddress, statusCode, err := executeInEVM(ctx, ps, stateDB)
	if err != nil {
		return nil, nil, err
	}
	receipt := &action.Receipt{
		GasConsumed:       ps.gas - remainingGas,
		BlockHeight:       ps.blkCtx.BlockHeight,
		ActionHash:        ps.actionCtx.ActionHash,
		ContractAddress:   contractAddress,
		Status:            uint64(statusCode),
		EffectiveGasPrice: protocol.EffectiveGasPrice(ctx, execution),
		Output:            retval,
	}
	var (
		depositLog  []*action.TransactionLog
		burnLog     *action.TransactionLog
		consumedGas = depositGas - remainingGas
	)
	if ps.featureCtx.FixDoubleChargeGas {
		// Refund all deposit and, actual gas fee will be subtracted when depositing gas fee to the rewarding protocol
		stateDB.AddBalance(ps.txCtx.Origin, uint256.MustFromBig(big.NewInt(0).Mul(big.NewInt(0).SetUint64(depositGas), ps.txCtx.GasPrice.ToBig())), tracing.BalanceChangeUnspecified)
	} else {
		if remainingGas > 0 {
			remainingValue := new(big.Int).Mul(new(big.Int).SetUint64(remainingGas), ps.txCtx.GasPrice.ToBig())
			stateDB.AddBalance(ps.txCtx.Origin, uint256.MustFromBig(remainingValue), tracing.BalanceChangeUnspecified)
		}
		if consumedGas > 0 {
			burnLog = &action.TransactionLog{
				Type:      iotextypes.TransactionLogType_GAS_FEE,
				Sender:    ps.actionCtx.Caller.String(),
				Recipient: "", // burned
				Amount:    new(big.Int).Mul(new(big.Int).SetUint64(consumedGas), ps.txCtx.GasPrice.ToBig()),
			}
		}
	}
	if consumedGas > 0 {
		priorityFee, baseFee, err := protocol.SplitGas(ctx, execution, consumedGas)
		if err != nil {
			return nil, nil, errors.Wrapf(err, "failed to split gas")
		}
		depositLog, err = ps.helperCtx.DepositGasFunc(ctx, sm, baseFee, protocol.PriorityFeeOption(priorityFee))
		if err != nil {
			return nil, nil, err
		}
	}

	// only observes, see observeOriginWrittenBack
	observeOriginWrittenBack(ctx, stateDB, ps)
	if err := stateDB.CommitContracts(); err != nil {
		return nil, nil, errors.Wrap(err, "failed to commit contracts to underlying db")
	}
	receipt.AddLogs(stateDB.Logs()...).AddTransactionLogs(depositLog...)
	receipt.AddTransactionLogs(burnLog)
	if receipt.Status == uint64(iotextypes.ReceiptStatus_Success) ||
		ps.featureCtx.AddOutOfGasToTransactionLog && receipt.Status == uint64(iotextypes.ReceiptStatus_ErrCodeStoreOutOfGas) {
		receipt.AddTransactionLogs(stateDB.TransactionLogs()...)
	}
	stateDB.clear()

	if ps.featureCtx.SetRevertMessageToReceipt && receipt.Status == uint64(iotextypes.ReceiptStatus_ErrExecutionReverted) && len(retval) >= 4 && bytes.Equal(retval[:4], _revertSelector) {
		// in case of the execution revert error, parse the retVal and add to receipt
		msg, err := ExtractRevertMessage(retval)
		if err != nil {
			return nil, nil, err
		}
		receipt.SetExecutionRevertMsg(msg)
	}
	return retval, receipt, nil
}

// ReadContractStorage reads contract's storage
func ReadContractStorage(
	ctx context.Context,
	sm protocol.StateManager,
	contract address.Address,
	key []byte,
) ([]byte, error) {
	bcCtx := protocol.MustGetBlockchainCtx(ctx)
	ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(protocol.WithActionCtx(ctx,
		protocol.ActionCtx{
			ActionHash: hash.ZeroHash256,
		}),
		protocol.BlockCtx{
			BlockHeight: bcCtx.Tip.Height + 1,
		},
	))
	var stateDB stateDB
	stateDB, err := prepareStateDBAdapter(ctx, sm)
	if err != nil {
		return nil, err
	}
	if erigonsm, ok := sm.(interface {
		Erigon() (*erigonstate.IntraBlockState, bool)
	}); ok {
		if in, dryrun := erigonsm.Erigon(); in != nil {
			if !dryrun {
				log.S().Panic("should not happen, use dryrun instead")
			}
			stateDB = NewErigonStateDBAdapterDryrun(stateDB.(*StateDBAdapter), in)
		}
	}
	res := stateDB.GetState(common.BytesToAddress(contract.Bytes()), common.BytesToHash(key))
	return res[:], nil
}

// SlotReader is a read-only handle over the world-state trie. It amortises
// StateDBAdapter construction across many GetSlot calls — the underlying
// setup (contract cache, snapshot buffers, access list, transient storage,
// Erigon dryrun wrap) is heavy enough that per-call ReadContractStorage
// costs ~12× more than reusing a single reader. See
// docs/iip-59-perf-report.md for the measurement supporting per-drain reuse
// in the IIP-59 voter distribution path.
//
// The reader captures state at construction time. It is safe to reuse
// across an entire epoch drain because the IIP-59 compound path writes to
// the staking namespace, not to the AutoDeposit contract's storage; other
// consumers must confirm the same invariant before adopting it.
type SlotReader struct {
	db stateDB
}

// NewSlotReader constructs a reusable read-only slot reader for the current
// working set. It uses the matching Erigon adapter for both block validation
// and simulation so every node reads the same in-block contract state.
func NewSlotReader(ctx context.Context, sm protocol.StateManager) (*SlotReader, error) {
	bcCtx := protocol.MustGetBlockchainCtx(ctx)
	ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(protocol.WithActionCtx(ctx,
		protocol.ActionCtx{
			ActionHash: hash.ZeroHash256,
		}),
		protocol.BlockCtx{
			BlockHeight: bcCtx.Tip.Height + 1,
		},
	))
	db, err := prepareStateDB(ctx, sm)
	if err != nil {
		return nil, err
	}
	return &SlotReader{db: db}, nil
}

// GetSlot returns the 32-byte value stored at (contract, key). Unset
// slots return a zero-filled slice with no error. key must be 32 bytes;
// shorter keys are left-padded, longer keys are truncated to the last 32
// bytes (matching common.BytesToHash).
func (r *SlotReader) GetSlot(contract address.Address, key []byte) ([]byte, error) {
	res := r.db.GetState(common.BytesToAddress(contract.Bytes()), common.BytesToHash(key))
	if err := r.db.Error(); err != nil {
		return nil, err
	}
	return res[:], nil
}

// ReadContractCode reads contract's code
func ReadContractCode(
	ctx context.Context,
	sm protocol.StateManager,
	contract address.Address,
) ([]byte, error) {
	bcCtx := protocol.MustGetBlockchainCtx(ctx)
	ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(protocol.WithActionCtx(ctx,
		protocol.ActionCtx{
			ActionHash: hash.ZeroHash256,
		}),
		protocol.BlockCtx{
			BlockHeight: bcCtx.Tip.Height + 1,
		},
	))
	var stateDB stateDB
	stateDB, err := prepareSimulateStateDB(ctx, sm)
	if err != nil {
		return nil, err
	}
	code := stateDB.GetCode(common.BytesToAddress(contract.Bytes()))
	return code, nil
}

func prepareSimulateStateDB(ctx context.Context, sm protocol.StateManager) (stateDB, error) {
	var stateDB stateDB
	stateDB, err := prepareStateDBAdapter(ctx, sm)
	if err != nil {
		return nil, err
	}
	if erigonsm, ok := sm.(interface {
		Erigon() (*erigonstate.IntraBlockState, bool)
	}); ok {
		if in, dryrun := erigonsm.Erigon(); in != nil {
			if !dryrun {
				log.S().Panic("should not happen, use dryrun instead")
			}
			stateDB = NewErigonStateDBAdapterDryrun(stateDB.(*StateDBAdapter), in)
		}
	}
	return stateDB, nil
}

func prepareStateDB(ctx context.Context, sm protocol.StateManager) (stateDB, error) {
	var stateDB stateDB
	stateDB, err := prepareStateDBAdapter(ctx, sm)
	if err != nil {
		return nil, err
	}
	if erigonsm, ok := sm.(interface {
		Erigon() (*erigonstate.IntraBlockState, bool)
	}); ok {
		if in, dryrun := erigonsm.Erigon(); in != nil {
			if dryrun {
				stateDB = NewErigonStateDBAdapterDryrun(stateDB.(*StateDBAdapter), in)
			} else {
				stateDB = NewErigonStateDBAdapter(stateDB.(*StateDBAdapter), in)
			}
		}
	}
	return stateDB, nil
}

func prepareStateDBAdapter(ctx context.Context, sm protocol.StateManager) (*StateDBAdapter, error) {
	var (
		actionCtx  = protocol.MustGetActionCtx(ctx)
		blkCtx     = protocol.MustGetBlockCtx(ctx)
		featureCtx = protocol.MustGetFeatureCtx(ctx)
		opts       = []StateDBAdapterOption{}
	)
	if featureCtx.CreateLegacyNonceAccount {
		opts = append(opts, LegacyNonceAccountOption())
	}
	if !featureCtx.FixSortCacheContractsAndUsePendingNonce {
		opts = append(opts, DisableSortCachedContractsOption(), UseConfirmedNonceOption())
	}
	// Before featureCtx.RefactorFreshAccountConversion is activated,
	// the type of a legacy fresh account is always 1
	if featureCtx.RefactorFreshAccountConversion {
		opts = append(opts, ZeroNonceForFreshAccountOption())
	}
	if featureCtx.NotFixTopicCopyBug {
		opts = append(opts, NotFixTopicCopyBugOption())
	}
	if featureCtx.AsyncContractTrie {
		opts = append(opts, AsyncContractTrieOption())
	}
	if featureCtx.FixSnapshotOrder {
		opts = append(opts, FixSnapshotOrderOption())
	}
	if featureCtx.RevertLog {
		opts = append(opts, RevertLogOption())
	}
	if !featureCtx.CorrectGasRefund {
		opts = append(opts, ManualCorrectGasRefundOption())
	}
	if featureCtx.SuicideTxLogMismatchPanic {
		opts = append(opts, SuicideTxLogMismatchPanicOption())
	}
	if featureCtx.FixInContractTransferLogTopic {
		opts = append(opts, FixInContractTransferTopicOption())
	}
	if featureCtx.PanicUnrecoverableError {
		opts = append(opts, PanicUnrecoverableErrorOption())
	}
	if featureCtx.EnableCancunEVM {
		opts = append(opts, EnableCancunEVMOption())
	}
	if featureCtx.FixRevertSnapshot || actionCtx.ReadOnly {
		opts = append(opts, FixRevertSnapshotOption())
		opts = append(opts, WithContext(ctx))
	}
	if featureCtx.PrePectraEVM {
		opts = append(opts, IgnoreBalanceChangeTouchAccountOption())
	}
	if !featureCtx.AlwaysWriteCachedContract {
		opts = append(opts, SkipWriteCleanContractOption())
	}
	if featureCtx.CorrectPrestateForAbsentKeys {
		opts = append(opts, CorrectPrestateForAbsentKeysOption())
	}
	if featureCtx.EnableHegotaPQ {
		opts = append(opts, EnableHegotaPQOption())
	}
	return NewStateDBAdapter(
		sm,
		blkCtx.BlockHeight,
		actionCtx.ActionHash,
		opts...,
	)
}

func getChainConfig(g genesis.Blockchain, height uint64, id uint32, getBlockTime func(uint64) (*time.Time, error)) (*params.ChainConfig, error) {
	var chainConfig params.ChainConfig
	chainConfig.ConstantinopleBlock = new(big.Int).SetUint64(0) // Constantinople switch block (nil = no fork, 0 = already activated)
	chainConfig.BeringBlock = new(big.Int).SetUint64(g.BeringBlockHeight)
	// enable earlier Ethereum forks at Greenland
	chainConfig.GreenlandBlock = new(big.Int).SetUint64(g.GreenlandBlockHeight)
	// support chainid and enable Istanbul + MuirGlacier at Iceland
	chainConfig.IstanbulBlock = new(big.Int).SetUint64(g.IcelandBlockHeight)
	chainConfig.MuirGlacierBlock = new(big.Int).SetUint64(g.IcelandBlockHeight)
	if g.IsIceland(height) {
		chainConfig.ChainID = new(big.Int).SetUint64(uint64(id))
	}
	// enable Berlin and London at Okhotsk
	chainConfig.BerlinBlock = new(big.Int).SetUint64(g.OkhotskBlockHeight)
	chainConfig.LondonBlock = new(big.Int).SetUint64(g.OkhotskBlockHeight)
	// enable ArrowGlacier, GrayGlacier at Redsea
	chainConfig.ArrowGlacierBlock = new(big.Int).SetUint64(g.RedseaBlockHeight)
	chainConfig.GrayGlacierBlock = new(big.Int).SetUint64(g.RedseaBlockHeight)
	// enable Merge, Shanghai at Sumatra
	chainConfig.MergeNetsplitBlock = new(big.Int).SetUint64(g.SumatraBlockHeight)
	// Starting Shanghai, fork scheduling on Ethereum was switched from blocks to timestamps
	sumatraTime, err := getBlockTime(g.SumatraBlockHeight)
	if err != nil {
		return nil, err
	} else if sumatraTime != nil {
		sumatraTimestamp := (uint64)(sumatraTime.Unix())
		chainConfig.ShanghaiTime = &sumatraTimestamp
	}
	// enable Cancun at Vanuatu
	cancunTime, err := getBlockTime(g.VanuatuBlockHeight)
	if err != nil {
		return nil, err
	} else if cancunTime != nil {
		cancunTimestamp := (uint64)(cancunTime.Unix())
		chainConfig.CancunTime = &cancunTimestamp
	}
	// enable Prague
	pragueTime, err := getBlockTime(g.YapBlockHeight)
	if err != nil {
		return nil, err
	} else if pragueTime != nil {
		pragueTimestamp := (uint64)(pragueTime.Unix())
		chainConfig.PragueTime = &pragueTimestamp
	}
	// enable Bogota (Atlantic / BunkerNet Hegota PQ: EIP-8151, EIP-7851, EIP-8141)
	// once Shanghai (Sumatra), Cancun (Vanuatu), and Prague (Yap) are active.
	if sumatraTime != nil && cancunTime != nil && pragueTime != nil && (g.IsAtlantic(height) || g.IsBunkerNet(height)) {
		bogotaHeight := g.AtlanticBlockHeight
		if g.IsBunkerNet(height) && (!g.IsAtlantic(height) || g.BunkerNetBlockHeight < bogotaHeight) {
			bogotaHeight = g.BunkerNetBlockHeight
		}
		bogotaTime, err := getBlockTime(bogotaHeight)
		if err != nil {
			return nil, err
		} else if bogotaTime != nil {
			bogotaTimestamp := (uint64)(bogotaTime.Unix())
			chainConfig.BogotaTime = &bogotaTimestamp
		}
	}
	return &chainConfig, nil
}

// blockHeightToTime returns the block time by height
// if height is greater than current block height, return nil
// if height is equal to current block height, return current block time
// otherwise, return a fake time less than current block time
func blockHeightToTime(ctx context.Context, height uint64) (*time.Time, error) {
	blkCtx := protocol.MustGetBlockCtx(ctx)
	if height > blkCtx.BlockHeight {
		return nil, nil
	}
	if height == blkCtx.BlockHeight {
		return &blkCtx.BlockTimeStamp, nil
	}
	t := blkCtx.BlockTimeStamp.Add(time.Duration(height-blkCtx.BlockHeight) * time.Second)
	return &t, nil
}

// traceFloorDataGasShortfall reports to the tracer, if any, the top-level
// frame of a call or create that SettleFloorDataGasShortfall settles before
// it runs. The EVM reports that frame for every call it runs, and a tracer
// builds its result on it; this one runs out of gas at once. Inside a native
// action's frame (see WithNativeActionTraceFrame) the transaction already has
// its top-level frame, and TraceEnd reports its end, so nothing is reported.
// It only reads state, and only when tracing.
func traceFloorDataGasShortfall(ctx context.Context, evm *vm.EVM, stateDB stateDB, evmParams *Params, gas uint64) {
	t := evm.Config.Tracer
	if t == nil || hasCtxMark(ctx, nativeActionTraceFrameCtxKey{}) {
		return
	}
	var (
		origin = evmParams.txCtx.Origin
		typ    = vm.CALL
		to     common.Address
	)
	if evmParams.contract != nil {
		to = *evmParams.contract
	} else {
		// the address the create would have used, before the nonce bump
		typ = vm.CREATE
		to = crypto.CreateAddress(origin, stateDB.GetNonce(origin))
	}
	t.EmitEnter(0, byte(typ), origin, to, evmParams.data, tracing.Gas{Execution: gas}, evmParams.amount)
	t.EmitExit(0, nil, tracing.Gas{Execution: gas}, tracing.Gas{}, vm.ErrOutOfGas, true)
}

// Error in executeInEVM is a consensus issue
func executeInEVM(ctx context.Context, evmParams *Params, stateDB stateDB) ([]byte, uint64, uint64, string, iotextypes.ReceiptStatus, error) {
	var (
		gasLimit     = evmParams.blkCtx.GasLimit
		blockHeight  = evmParams.blkCtx.BlockHeight
		g            = evmParams.genesis
		remainingGas = evmParams.gas
		chainConfig  = evmParams.chainConfig
		rules        = chainConfig.Rules(evmParams.context.BlockNumber, g.IsSumatra(blockHeight), evmParams.context.Time)
	)
	// Prepare the access list before this tx writes any state, so that journal
	// entries refer to the active list. The deposit below does not read or touch
	// the access list of the statedb adapter that the EVM charges gas from, so
	// gas and state are unchanged.
	if rules.IsBerlin {
		stateDB.Prepare(rules, evmParams.txCtx.Origin, evmParams.context.Coinbase, evmParams.contract,
			activePrecompiles(rules, evmParams.featureCtx), evmParams.accessList)
	}
	if err := securityDeposit(evmParams, stateDB, gasLimit); err != nil {
		log.T(ctx).Warn("unexpected error: not enough security deposit", zap.Error(err),
			log.Hex("actionHash", evmParams.actionCtx.ActionHash[:]))
		return nil, 0, 0, action.EmptyAddress, iotextypes.ReceiptStatus_Failure, err
	}
	var (
		accessList   types.AccessList
		floorDataGas uint64
	)
	precompiles := activePrecompiles(rules, evmParams.featureCtx)
	if evmParams.featureCtx.EnableHegotaPQ {
		evmParams.context.CanSetDelegation = buildCanSetDelegationHook(ctx, stateDB.StateReader(), evmParams, precompiles)
	}
	evm := vm.NewEVM(evmParams.context, stateDB, chainConfig, evmParams.evmConfig)
	evm.SetTxContext(evmParams.evmTxContext())
	// bound the scrypt precompile on API simulations and on blocks this node
	// produces; block validation and sync keep the stock precompile.
	// Both guardScrypt and setPrecompiles replace the EVM's precompile table
	// with a fresh copy, so the guard also applies the IoTeX precompile
	// overrides (precompile sunsets, 0x64000B) to the table it installs.
	scrypt := guardScrypt(ctx, evm, evmParams.featureCtx)
	if scrypt == nil {
		setPrecompilesWithCtx(ctx, evm, evmParams.featureCtx)
	}
	// during a traced simulation, register this EVM so the trace-timeout
	// watchdog can abort opcode execution (see TraceCanceller); never set on
	// the consensus path
	if tc := GetTraceCanceller(ctx); tc != nil {
		tc.register(evm.Cancel)
	}
	if g.IsOkhotsk(blockHeight) {
		accessList = evmParams.accessList
	}
	traceGasChange := func(old, new uint64, reason tracing.GasChangeReason) {
		if t := evm.Config.Tracer; t != nil && t.HasGasHook() {
			t.EmitGasChange(tracing.Gas{Execution: old}, tracing.Gas{Execution: new}, reason)
		}
	}
	intriGas, err := intrinsicGas(uint64(len(evmParams.data)), accessList, evmParams.authList)
	if err != nil {
		return nil, evmParams.gas, remainingGas, action.EmptyAddress, iotextypes.ReceiptStatus_Failure, err
	}
	if remainingGas < intriGas {
		// A gas limit below the intrinsic cost is a gas shortfall, not a funds
		// shortfall: no balance is read here, and the branch below is the one
		// that checks whether the sender can pay. ErrIntrinsicGas is what the
		// admission-time check reports for the same condition.
		return nil, evmParams.gas, remainingGas, action.EmptyAddress, iotextypes.ReceiptStatus_Failure, action.ErrIntrinsicGas
	}
	traceGasChange(remainingGas, remainingGas-intriGas, tracing.GasChangeTxIntrinsicGas)
	remainingGas -= intriGas

	if rules.IsPrague {
		floorDataGas, err = action.FloorDataGas(evmParams.data)
		if err != nil {
			return nil, evmParams.gas, remainingGas, action.EmptyAddress, iotextypes.ReceiptStatus_Failure, err
		}
		if evmParams.gas < floorDataGas {
			if evmParams.featureCtx.SettleFloorDataGasShortfall {
				// The call never runs. Settle a failure receipt that consumes
				// the whole gas limit, and bump the nonce as a failed call or
				// create would, rather than returning an error that abandons
				// the block being built or validated.
				log.T(ctx).Debug("gas limit below floor data gas", zap.Uint64("gas", evmParams.gas), zap.Uint64("floorDataGas", floorDataGas),
					log.Hex("actionHash", evmParams.actionCtx.ActionHash[:]))
				traceFloorDataGasShortfall(ctx, evm, stateDB, evmParams, remainingGas)
				stateDB.SetNonce(evmParams.txCtx.Origin, stateDB.GetNonce(evmParams.txCtx.Origin)+1, tracing.NonceChangeUnspecified)
				traceGasChange(remainingGas, 0, tracing.GasChangeTxDataFloor)
				return nil, evmParams.gas, 0, action.EmptyAddress, iotextypes.ReceiptStatus_ErrOutOfGas, nil
			}
			return nil, evmParams.gas, remainingGas, action.EmptyAddress, iotextypes.ReceiptStatus_Failure, errors.Wrapf(action.ErrFloorDataGas, "have %d, want %d", evmParams.gas, floorDataGas)
		}
	}
	var (
		contractRawAddress = action.EmptyAddress
		executor           = evmParams.txCtx.Origin
		ret                []byte
		evmErr             error
		refund             uint64
		amount             = uint256.MustFromBig(evmParams.amount)
	)
	if evmParams.contract == nil {
		// create contract
		var evmContractAddress common.Address
		var createRet []byte
		var remBudget vm.GasBudget
		createRet, evmContractAddress, remBudget, evmErr = evm.Create(executor, evmParams.data, vm.GasBudget{ExecutionGas: remainingGas}, amount)
		remainingGas = remBudget.ExecutionGas
		log.T(ctx).Debug("evm Create.", log.Hex("addrHash", evmContractAddress[:]))
		if evmErr == nil {
			if contractAddress, err := address.FromBytes(evmContractAddress.Bytes()); err == nil {
				contractRawAddress = contractAddress.String()
			}
		}
		// ret updates may need hard fork
		// so we change it only when readonly mode now
		if evmParams.actionCtx.ReadOnly {
			ret = createRet
		}
	} else {
		stateDB.SetNonce(evmParams.txCtx.Origin, stateDB.GetNonce(evmParams.txCtx.Origin)+1, tracing.NonceChangeUnspecified)

		// Apply EIP-7702 authorizations.
		for _, auth := range evmParams.authList {
			// Note errors are ignored, we simply skip invalid authorizations here.
			if err := applyAuthorization(evm, stateDB, &auth, evmParams.helperCtx.IsBlackListed, evmParams.blkCtx.BlockHeight, evmParams.featureCtx.CompareFullAuthorizationChainID); err != nil {
				log.T(ctx).Debug("failed to apply authorization", zap.Error(err), zap.String("auth", auth.Address.String()))
			}
		}

		// Perform convenience warming of sender's delegation target. Although the
		// sender is already warmed in Prepare(..), it's possible a delegation to
		// the account was deployed during this transaction. To handle correctly,
		// simply wait until the final state of delegations is determined before
		// performing the resolution and warming.
		if addr, ok := types.ParseDelegationForFork(stateDB.GetCode(*evmParams.contract), rules.IsBogota); ok {
			stateDB.AddAddressToAccessList(addr)
		}

		// process contract
		var remBudget vm.GasBudget
		ret, remBudget, evmErr = evm.Call(executor, *evmParams.contract, evmParams.data, vm.GasBudget{ExecutionGas: remainingGas}, amount)
		remainingGas = remBudget.ExecutionGas
	}
	if evmErr == nil && rules.IsBogota {
		if pds, ok := stateDB.(vm.PendingDelegationStateDB); ok {
			pds.ApplyPendingDelegations()
		}
	}
	if scrypt.failsExecution() {
		// in mint this producer leaves the action out of its block (other
		// nodes still run it with the stock precompile when it comes in
		// someone else's); a trace replay stops rather than go on from a
		// state the chain never had
		return nil, evmParams.gas, remainingGas, action.EmptyAddress, iotextypes.ReceiptStatus_Failure, errScryptOverBudget
	}
	if evmErr != nil {
		log.T(ctx).Debug("evm error", zap.Error(evmErr), log.Hex("actionHash", evmParams.actionCtx.ActionHash[:]))
		// The only possible consensus-error would be if there wasn't
		// sufficient balance to make the transfer happen.
		// Should be a hard fork (Bering)
		if evmErr == vm.ErrInsufficientBalance && g.IsBering(blockHeight) {
			return nil, evmParams.gas, remainingGas, action.EmptyAddress, iotextypes.ReceiptStatus_Failure, evmErr
		}
	}
	if stateDB.Error() != nil {
		log.T(ctx).Debug("statedb error", zap.Error(stateDB.Error()), log.Hex("actionHash", evmParams.actionCtx.ActionHash[:]))
	}
	if !rules.IsLondon {
		// Before EIP-3529: refunds were capped to gasUsed / 2
		refund = (evmParams.gas - remainingGas) / params.RefundQuotient
	} else {
		// After EIP-3529: refunds are capped to gasUsed / 5
		refund = (evmParams.gas - remainingGas) / params.RefundQuotientEIP3529
	}
	// before London EVM activation (at Okhotsk height), in certain cases dynamicGas
	// has caused gas refund to change, which needs to be manually adjusted after
	// the tx is reverted. After Okhotsk height, it is fixed inside RevertToSnapshot()
	var (
		deltaRefundByDynamicGas = evm.DeltaRefundByDynamicGas
		featureCtx              = evmParams.featureCtx
	)
	if !featureCtx.CorrectGasRefund && deltaRefundByDynamicGas != 0 {
		if deltaRefundByDynamicGas > 0 {
			stateDB.SubRefund(uint64(deltaRefundByDynamicGas))
		} else {
			stateDB.AddRefund(uint64(-deltaRefundByDynamicGas))
		}
	}
	if refund > stateDB.GetRefund() {
		refund = stateDB.GetRefund()
	}
	remainingGas += refund
	traceGasChange(remainingGas-refund, remainingGas, tracing.GasChangeTxRefunds)

	if rules.IsPrague {
		// After EIP-7623: Data-heavy transactions pay the floor gas.
		gasUsed := evmParams.gas - remainingGas
		if gasUsed < floorDataGas {
			prev := remainingGas
			remainingGas = evmParams.gas - floorDataGas
			traceGasChange(prev, remainingGas, tracing.GasChangeTxDataFloor)
		}
	}

	errCode := iotextypes.ReceiptStatus_Success
	if evmErr != nil {
		errCode = evmErrToErrStatusCode(evmErr, g, blockHeight)
		if errCode == iotextypes.ReceiptStatus_ErrUnknown {
			var addr string
			if evmParams.contract != nil {
				ioAddr, _ := address.FromBytes((*evmParams.contract)[:])
				addr = ioAddr.String()
			} else {
				addr = "contract creation"
			}
			log.T(ctx).Warn("evm internal error", zap.Error(evmErr),
				zap.String("address", addr),
				log.Hex("actionHash", evmParams.actionCtx.ActionHash[:]),
				log.Hex("calldata", evmParams.data))
		}
	}
	return ret, evmParams.gas, remainingGas, contractRawAddress, errCode, nil
}

// evmErrToErrStatusCode returns ReceiptStatuscode which describes error type
func evmErrToErrStatusCode(evmErr error, g genesis.Blockchain, height uint64) iotextypes.ReceiptStatus {
	// specific error starting London
	if g.IsOkhotsk(height) {
		if errors.Is(evmErr, vm.ErrInvalidCode) {
			return iotextypes.ReceiptStatus_ErrInvalidCode
		}
	}

	// specific error starting Jutland
	if g.IsJutland(height) {
		switch {
		case errors.Is(evmErr, vm.ErrInsufficientBalance):
			return iotextypes.ReceiptStatus_ErrInsufficientBalance
		case errors.Is(evmErr, vm.ErrInvalidJump):
			return iotextypes.ReceiptStatus_ErrInvalidJump
		case errors.Is(evmErr, vm.ErrReturnDataOutOfBounds):
			return iotextypes.ReceiptStatus_ErrReturnDataOutOfBounds
		case errors.Is(evmErr, vm.ErrGasUintOverflow):
			return iotextypes.ReceiptStatus_ErrGasUintOverflow
		}
	}

	// specific error starting Bering
	if g.IsBering(height) {
		switch {
		// the evm error may be wrapped by fmt.Errorf("%w: ..."), so we use errors.Is to check
		case errors.Is(evmErr, vm.ErrOutOfGas):
			return iotextypes.ReceiptStatus_ErrOutOfGas
		case errors.Is(evmErr, vm.ErrCodeStoreOutOfGas):
			return iotextypes.ReceiptStatus_ErrCodeStoreOutOfGas
		case errors.Is(evmErr, vm.ErrDepth):
			return iotextypes.ReceiptStatus_ErrDepth
		case errors.Is(evmErr, vm.ErrContractAddressCollision):
			return iotextypes.ReceiptStatus_ErrContractAddressCollision
		case errors.Is(evmErr, vm.ErrExecutionReverted):
			return iotextypes.ReceiptStatus_ErrExecutionReverted
		case errors.Is(evmErr, vm.ErrMaxCodeSizeExceeded):
			return iotextypes.ReceiptStatus_ErrMaxCodeSizeExceeded
		case errors.Is(evmErr, vm.ErrWriteProtection):
			return iotextypes.ReceiptStatus_ErrWriteProtection
		default:
			// internal errors from go-ethereum are not directly accessible
			switch evmErr.Error() {
			case "no compatible interpreter":
				return iotextypes.ReceiptStatus_ErrNoCompatibleInterpreter
			default:
				return iotextypes.ReceiptStatus_ErrUnknown
			}
		}
	}
	// before Bering height, return one common failure
	return iotextypes.ReceiptStatus_Failure
}

// intrinsicGas returns the intrinsic gas of an execution
func intrinsicGas(size uint64, list types.AccessList, authList []types.SetCodeAuthorization) (uint64, error) {
	if action.ExecutionDataGas == 0 {
		panic("payload gas price cannot be zero")
	}

	var accessListGas uint64
	if len(list) > 0 {
		accessListGas = uint64(len(list)) * action.TxAccessListAddressGas
		accessListGas += uint64(list.StorageKeys()) * action.TxAccessListStorageKeyGas
	}
	if (math.MaxInt64-action.ExecutionBaseIntrinsicGas-accessListGas)/action.ExecutionDataGas < size {
		return 0, action.ErrInsufficientFunds
	}
	var authListGas uint64
	if len(authList) > 0 {
		authListGas = uint64(len(authList)) * action.CallNewAccountGas
	}
	log.L().Debug("Intrinsic Gas Calculation", zap.Uint64("sizeGas", size*action.ExecutionDataGas),
		zap.Uint64("baseGas", action.ExecutionBaseIntrinsicGas),
		zap.Uint64("accessListGas", accessListGas),
		zap.Uint64("authListGas", authListGas))
	return size*action.ExecutionDataGas + action.ExecutionBaseIntrinsicGas + accessListGas + authListGas, nil
}

// SimulateExecution simulates the execution in evm
func SimulateExecution(
	ctx context.Context,
	sm protocol.StateManager,
	caller address.Address,
	ex action.TxDataForSimulation,
	opts ...protocol.SimulateOption,
) ([]byte, *action.Receipt, error) {
	ctx, span := tracer.NewSpan(ctx, "evm.SimulateExecution")
	defer span.End()
	if err := ex.SanityCheck(); err != nil {
		return nil, nil, err
	}
	bcCtx := protocol.MustGetBlockchainCtx(ctx)
	g := genesis.MustExtractGenesisContext(ctx)
	ctx = protocol.WithActionCtx(
		ctx,
		protocol.ActionCtx{
			Caller:     caller,
			ActionHash: hash.Hash256b(byteutil.Must(proto.Marshal(ex.Proto()))),
			ReadOnly:   true,
		},
	)
	zeroAddr, err := address.FromString(address.ZeroAddress)
	if err != nil {
		return nil, nil, err
	}
	ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(
		ctx,
		protocol.BlockCtx{
			BlockHeight:    bcCtx.Tip.Height + 1,
			BlockTimeStamp: bcCtx.Tip.Timestamp.Add(g.BlockInterval),
			GasLimit:       g.BlockGasLimitByHeight(bcCtx.Tip.Height + 1),
			Producer:       zeroAddr,
			BaseFee:        protocol.CalcBaseFee(g.Blockchain, &bcCtx.Tip),
			ExcessBlobGas:  protocol.CalcExcessBlobGasForHeight(g.Blockchain, bcCtx.Tip.Height+1, bcCtx.Tip.ExcessBlobGas, bcCtx.Tip.BlobGasUsed),
		},
	))
	// a simulation runs the tx as the next block would, which refuses a
	// blob-carrying tx once the blob sunset is active
	if protocol.MustGetFeatureCtx(ctx).DisableBlobAndKZG && txDataHasBlob(ex) {
		return nil, nil, errors.Wrap(action.ErrInvalidAct, "blob transaction is disabled")
	}
	cfg := &protocol.SimulateOptionConfig{}
	for _, opt := range opts {
		opt(cfg)
	}
	if cfg.PreOpt != nil {
		if err := cfg.PreOpt(sm); err != nil {
			return nil, nil, err
		}
	}
	var (
		retval  []byte
		receipt *action.Receipt
	)
	tErr := TraceStart(ctx, sm, ex)
	if tErr != nil {
		log.L().Warn("failed to start trace for simulation", zap.Error(tErr))
	}
	defer func() {
		if tErr == nil {
			TraceEnd(ctx, receipt)
		}
		if tCtx, ok := GetTracerCtx(ctx); ok && tCtx.CaptureTx != nil {
			tCtx.CaptureTx(retval, receipt)
		}
	}()
	retval, receipt, err = ExecuteContract(ctx, sm, ex)
	return retval, receipt, err
}

// txDataHasBlob is action.SealedEnvelope.HasBlob for the tx data a
// simulation is handed: a blob tx type, blob hashes or a sidecar
func txDataHasBlob(tx action.TxData) bool {
	if len(tx.BlobHashes()) > 0 || tx.BlobTxSidecar() != nil {
		return true
	}
	typed, ok := tx.(interface{ TxType() uint32 })
	return ok && typed.TxType() == action.BlobTxType
}

// ExtractRevertMessage extracts the revert message from the return value.
// Returns an error if the payload is not a well-formed Error(string) revert.
func ExtractRevertMessage(ret []byte) (string, error) {
	if len(ret) < 4 || !bytes.Equal(ret[:4], _revertSelector) {
		return "", errors.New("malformed revert payload: missing Error(string) selector")
	}
	data := ret[4:]
	if len(data) < 64 {
		return "", errors.New("malformed revert payload: data shorter than offset+length header")
	}
	msgLength := byteutil.BytesToUint64BigEndian(data[56:64])
	if msgLength > uint64(len(data)-64) {
		return "", errors.New("malformed revert payload: declared length exceeds available data")
	}
	return string(data[64 : 64+msgLength]), nil
}

func validateAuthorization(evm *vm.EVM, sdb stateDB, auth *types.SetCodeAuthorization, isBlackListed IsBlackListedFunc, blockHeight uint64, compareFullChainID bool) (authority common.Address, err error) {
	// Verify chain ID is 0 or equal to current chain ID.
	if compareFullChainID {
		if !auth.ChainID.IsZero() && auth.ChainID.CmpBig(evm.ChainConfig().ChainID) != 0 {
			return authority, errors.Errorf("authorization chain ID %v does not match current chain ID %v", &auth.ChainID, evm.ChainConfig().ChainID)
		}
	} else {
		chainID := evm.ChainConfig().ChainID.Uint64()
		if !auth.ChainID.IsZero() && chainID != (auth.ChainID.Uint64()) {
			return authority, errors.Errorf("authorization chain ID %v does not match current chain ID %v", auth.ChainID, chainID)
		}
	}
	// Limit nonce to 2^64-1 per EIP-2681.
	if auth.Nonce+1 < auth.Nonce {
		return authority, errors.Errorf("authorization nonce %d exceeds maximum value", auth.Nonce)
	}
	// Validate signature values and recover authority.
	authority, err = auth.Authority()
	if err != nil {
		return authority, errors.Wrap(err, "failed to recover authority from authorization")
	}
	// Check if authority is blacklisted
	if isBlackListed != nil {
		ioAddr, err := address.FromBytes(authority.Bytes())
		if err == nil && isBlackListed(ioAddr.String(), blockHeight) {
			return authority, errors.Errorf("authority %s is blacklisted", authority.String())
		}
	}
	// Check the authority account
	//  1) doesn't have code or has exisiting delegation
	//  2) matches the auth's nonce
	//
	// Note it is added to the access list even if the authorization is invalid.
	sdb.AddAddressToAccessList(authority)
	code := sdb.GetCode(authority)
	if _, ok := types.ParseDelegation(code); len(code) != 0 && !ok {
		return authority, errors.Errorf("authorization destination %s has code", authority.String())
	}
	if have := sdb.GetNonce(authority); have != auth.Nonce {
		return authority, errors.Errorf("authorization nonce %d does not match account %s nonce %d", auth.Nonce, authority.String(), have)
	}
	return authority, nil
}

func applyAuthorization(evm *vm.EVM, sdb stateDB, auth *types.SetCodeAuthorization, isBlackListed IsBlackListedFunc, blockHeight uint64, compareFullChainID bool) error {
	authority, err := validateAuthorization(evm, sdb, auth, isBlackListed, blockHeight, compareFullChainID)
	if err != nil {
		return err
	}
	// If the account already exists in state, refund the new account cost
	// charged in the intrinsic calculation.
	if sdb.Exist(authority) {
		log.L().Debug("EVM Authorization Refund", zap.Uint64("refund", action.CallNewAccountGas-action.TxAuthTupleGas))
		sdb.AddRefund(action.CallNewAccountGas - action.TxAuthTupleGas)
	}

	// Update nonce and account code.
	sdb.SetNonce(authority, auth.Nonce+1, tracing.NonceChangeAuthorization)
	if auth.Address == (common.Address{}) {
		// Delegation to zero address means clear.
		sdb.SetCode(authority, nil, tracing.CodeChangeAuthorizationClear)
		return nil
	}

	// Otherwise install delegation to auth.Address.
	sdb.SetCode(authority, types.AddressToDelegation(auth.Address), tracing.CodeChangeAuthorization)

	return nil
}

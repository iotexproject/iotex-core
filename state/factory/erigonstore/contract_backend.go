package erigonstore

import (
	"context"
	"encoding/hex"
	"math"
	"math/big"
	"time"

	"github.com/erigontech/erigon-lib/chain"
	erigonComm "github.com/erigontech/erigon-lib/common"
	erigonstate "github.com/erigontech/erigon/core/state"
	erigonAcc "github.com/erigontech/erigon/core/types/accounts"
	"github.com/erigontech/erigon/core/vm"
	"github.com/erigontech/erigon/core/vm/evmtypes"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	iotexevm "github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

// kzgPrecompileAddr is the EIP-4844 point evaluation precompile.
var kzgPrecompileAddr = common.BytesToAddress([]byte{0x0a})

var (
	bn254PrecompileAddrs = map[common.Address]struct{}{
		common.BytesToAddress([]byte{0x06}): {},
		common.BytesToAddress([]byte{0x07}): {},
		common.BytesToAddress([]byte{0x08}): {},
	}
	bls12381PrecompileAddrs = map[common.Address]struct{}{
		common.BytesToAddress([]byte{0x0b}): {},
		common.BytesToAddress([]byte{0x0c}): {},
		common.BytesToAddress([]byte{0x0d}): {},
		common.BytesToAddress([]byte{0x0e}): {},
		common.BytesToAddress([]byte{0x0f}): {},
		common.BytesToAddress([]byte{0x10}): {},
		common.BytesToAddress([]byte{0x11}): {},
	}
)

type (
	contractBackend struct {
		intraBlockState *erigonstate.IntraBlockState
		org             erigonstate.StateReader

		// helper fields
		height       uint64
		timestamp    time.Time
		producer     erigonComm.Address
		g            *genesis.Genesis
		evmNetworkID uint32

		useZeroNonceForFreshAccount bool
	}
)

// NewContractBackend creates a new contract backend for system contract interaction
func NewContractBackend(intraBlockState *erigonstate.IntraBlockState, org erigonstate.StateReader, height uint64, timestamp time.Time, producer address.Address, g *genesis.Genesis, evmNetworkID uint32, useZeroNonceForFreshAccount bool) *contractBackend {
	var producerAddr erigonComm.Address
	if producer != nil {
		producerAddr = erigonComm.BytesToAddress(producer.Bytes())
	}
	return &contractBackend{
		intraBlockState:             intraBlockState,
		org:                         org,
		height:                      height,
		timestamp:                   timestamp,
		g:                           g,
		evmNetworkID:                evmNetworkID,
		producer:                    producerAddr,
		useZeroNonceForFreshAccount: useZeroNonceForFreshAccount,
	}
}

// checkPrecompileSunset rejects calls targeting 0x0a after the blob/KZG sunset
// and 0x06..0x08 / 0x0b..0x11 after the pairing precompile sunset, matching the
// always-failing precompiles in the main EVM.
//
// Residual: the Erigon EVM reads its precompile table from global maps and
// has no per-instance override, so nested calls to sunset precompiles from
// system-contract bytecode are not blocked here. This is safe today because
// this backend only targets fixed IoTeX system contracts, and none of them
// call 0x0a, BN254, or BLS12-381.
func (backend *contractBackend) checkPrecompileSunset(callMsg *ethereum.CallMsg) error {
	if callMsg.To == nil {
		return nil
	}
	to := *callMsg.To
	if to == kzgPrecompileAddr && (backend.g.IsToBeEnabled(backend.height) || backend.g.IsQConStageA(backend.height) || backend.g.IsBunkerNet(backend.height)) {
		return errors.Wrapf(iotexevm.ErrKZGPrecompileDisabled, "system contract call to %x", to.Bytes())
	}
	if backend.g.IsBunkerNet(backend.height) || backend.g.IsPairingSunset(backend.height) {
		if _, ok := bn254PrecompileAddrs[to]; ok {
			return errors.Wrapf(iotexevm.ErrBN254PrecompileDisabled, "system contract call to %x", to.Bytes())
		}
		if _, ok := bls12381PrecompileAddrs[to]; ok {
			return errors.Wrapf(iotexevm.ErrBLS12381PrecompileDisabled, "system contract call to %x", to.Bytes())
		}
	}
	return nil
}

func (backend *contractBackend) Call(callMsg *ethereum.CallMsg) ([]byte, error) {
	if err := backend.checkPrecompileSunset(callMsg); err != nil {
		return nil, err
	}
	return backend.call(callMsg, erigonstate.New(&intraStateReader{backend.intraBlockState, backend.org}))
}

func (backend *contractBackend) Handle(callMsg *ethereum.CallMsg) error {
	if err := backend.checkPrecompileSunset(callMsg); err != nil {
		return err
	}
	_, err := backend.call(callMsg, backend.intraBlockState)
	return err
}

func (backend *contractBackend) Deploy(callMsg *ethereum.CallMsg) (address.Address, error) {
	if err := backend.checkPrecompileSunset(callMsg); err != nil {
		return nil, err
	}
	evm, err := backend.prepare(backend.intraBlockState)
	if err != nil {
		return nil, errors.Wrap(err, "failed to prepare EVM for contract deployment")
	}
	ret, addr, leftGas, err := evm.Create(vm.AccountRef(callMsg.From), callMsg.Data, callMsg.Gas, uint256.MustFromBig(callMsg.Value), true)
	if err != nil {
		if errors.Is(err, vm.ErrExecutionReverted) {
			revertMsg, msgErr := iotexevm.ExtractRevertMessage(ret)
			if msgErr != nil {
				revertMsg = hex.EncodeToString(ret)
			}
			log.L().Error("EVM deployment reverted",
				zap.String("from", callMsg.From.String()),
				zap.String("data", hex.EncodeToString(callMsg.Data)),
				zap.String("revertMessage", revertMsg),
				zap.String("returnData", hex.EncodeToString(ret)),
			)
			return nil, errors.Wrapf(err, "deployment reverted: %s", revertMsg)
		}
		return nil, errors.Wrap(err, "failed to deploy contract")
	}
	log.L().Debug("EVM deployment result",
		zap.String("from", callMsg.From.String()),
		zap.String("data", hex.EncodeToString(callMsg.Data)),
		zap.String("ret", hex.EncodeToString(ret)),
		zap.String("address", addr.String()),
		zap.Uint64("gasLeft", leftGas),
	)

	return address.FromBytes(addr.Bytes())
}

func (backend *contractBackend) Exists(addr address.Address) bool {
	return backend.intraBlockState.Exist(erigonComm.BytesToAddress(addr.Bytes()))
}

// StorageAt reads a 32-byte word from contract storage.
func (backend *contractBackend) StorageAt(addr common.Address, slot common.Hash) ([]byte, error) {
	stateKey := erigonComm.BytesToHash(slot.Bytes())
	stateVal := new(uint256.Int)
	backend.intraBlockState.GetState(erigonComm.BytesToAddress(addr.Bytes()), &stateKey, stateVal)
	return stateVal.PaddedBytes(32), nil
}

func (backend *contractBackend) prepare(intra evmtypes.IntraBlockState) (*vm.EVM, error) {
	blkCtxE := evmtypes.BlockContext{
		CanTransfer: func(state evmtypes.IntraBlockState, addr erigonComm.Address, amount *uint256.Int) bool {
			log.L().Debug("CanTransfer called in erigon genesis state creation",
				zap.String("address", addr.String()),
				zap.String("amount", amount.String()),
			)
			return true
		},
		Transfer: func(state evmtypes.IntraBlockState, from erigonComm.Address, to erigonComm.Address, amount *uint256.Int, bailout bool) {
			log.L().Debug("Transfer called in erigon genesis state creation",
				zap.String("from", from.String()),
				zap.String("to", to.String()),
				zap.String("amount", amount.String()),
			)
			return
		},
		GetHash: func(block uint64) erigonComm.Hash {
			log.L().Debug("GetHash called in erigon genesis state creation",
				zap.Uint64("block", block),
			)
			return erigonComm.Hash{}
		},
		PostApplyMessage: func(ibs evmtypes.IntraBlockState, sender erigonComm.Address, coinbase erigonComm.Address, result *evmtypes.ExecutionResult) {
			log.L().Debug("PostApplyMessage called in erigon genesis state creation",
				zap.String("sender", sender.String()),
				zap.String("coinbase", coinbase.String()),
			)
			return
		},
		Coinbase:    backend.producer,
		GasLimit:    math.MaxUint64,
		MaxGasLimit: true,
		BlockNumber: backend.height,
		Time:        uint64(backend.timestamp.Unix()),
		Difficulty:  big.NewInt(50),
		BaseFee:     nil,
		PrevRanDao:  nil,
		BlobBaseFee: nil,
	}
	txCtxE := evmtypes.TxContext{
		TxHash:     erigonComm.Hash{},
		Origin:     erigonComm.Address{},
		GasPrice:   uint256.NewInt(0),
		BlobFee:    nil,
		BlobHashes: nil,
	}
	ctx := protocol.WithBlockCtx(context.Background(), protocol.BlockCtx{
		BlockHeight:    backend.height,
		BlockTimeStamp: backend.timestamp})
	ctx = genesis.WithGenesisContext(ctx, *backend.g)
	ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{
		GetBlockTime: func(u uint64) (time.Time, error) {
			if u == backend.height {
				return backend.timestamp, nil
			}
			return time.Time{}, errors.New("only current block is supported")
		},
		EvmNetworkID: backend.evmNetworkID,
	})
	chainCfg, err := evm.NewChainConfig(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create chain config")
	}
	var (
		shanghaiTime *big.Int
		cancunTime   *big.Int
		pragueTime   *big.Int
	)
	if chainCfg.ShanghaiTime != nil {
		shanghaiTime = big.NewInt(int64(*chainCfg.ShanghaiTime))
	}
	if chainCfg.CancunTime != nil {
		cancunTime = big.NewInt(int64(*chainCfg.CancunTime))
	}
	if chainCfg.PragueTime != nil {
		pragueTime = big.NewInt(int64(*chainCfg.PragueTime))
	}
	chainConfig := &chain.Config{
		HomesteadBlock:        chainCfg.ConstantinopleBlock,
		DAOForkBlock:          chainCfg.ConstantinopleBlock,
		TangerineWhistleBlock: chainCfg.ConstantinopleBlock,
		SpuriousDragonBlock:   chainCfg.ConstantinopleBlock,
		ByzantiumBlock:        chainCfg.ConstantinopleBlock,
		ConstantinopleBlock:   chainCfg.ConstantinopleBlock,
		PetersburgBlock:       chainCfg.PetersburgBlock,
		IstanbulBlock:         chainCfg.IstanbulBlock,
		MuirGlacierBlock:      chainCfg.MuirGlacierBlock,
		BerlinBlock:           chainCfg.BerlinBlock,
		LondonBlock:           chainCfg.LondonBlock,
		ArrowGlacierBlock:     chainCfg.ArrowGlacierBlock,
		GrayGlacierBlock:      chainCfg.GrayGlacierBlock,

		ShanghaiTime: shanghaiTime,
		CancunTime:   cancunTime,
		PragueTime:   pragueTime,
	}
	vmConfig := vm.Config{
		NoBaseFee: true,
	}
	evm := vm.NewEVM(blkCtxE, txCtxE, intra, chainConfig, vmConfig)
	return evm, nil
}

func (backend *contractBackend) call(callMsg *ethereum.CallMsg, intra evmtypes.IntraBlockState) ([]byte, error) {
	evm, err := backend.prepare(intra)
	if err != nil {
		return nil, errors.Wrap(err, "failed to prepare EVM for contract call")
	}
	t := time.Now()
	ret, gasLeft, err := evm.Call(vm.AccountRef(callMsg.From), erigonComm.Address(*callMsg.To), callMsg.Data, callMsg.Gas, uint256.MustFromBig(callMsg.Value), true)
	if err != nil {
		// Check if it's a revert error and extract the revert message
		if errors.Is(err, vm.ErrExecutionReverted) {
			revertMsg, msgErr := iotexevm.ExtractRevertMessage(ret)
			if msgErr != nil {
				revertMsg = hex.EncodeToString(ret)
			}
			log.L().Error("EVM call reverted",
				zap.String("from", callMsg.From.String()),
				zap.String("to", callMsg.To.String()),
				zap.Uint64("dataSize", uint64(len(callMsg.Data))),
				zap.String("revertMessage", revertMsg),
				zap.String("returnData", hex.EncodeToString(ret)),
			)
			return ret, errors.Wrapf(err, "execution reverted: %s", revertMsg)
		}
		return ret, errors.Wrapf(err, "error when system contract %x action mutates states", callMsg.To.Bytes())
	}
	log.L().Debug("EVM call result",
		zap.String("from", callMsg.From.String()),
		zap.String("to", callMsg.To.String()),
		zap.Uint64("dataSize", uint64(len(callMsg.Data))),
		zap.String("ret", hex.EncodeToString(ret)),
		zap.Uint64("gasUsed", callMsg.Gas-gasLeft),
		zap.Duration("duration", time.Since(t)),
	)
	return ret, nil
}

type intraStateReader struct {
	intra *erigonstate.IntraBlockState
	org   erigonstate.StateReader
}

func (sr *intraStateReader) ReadAccountData(address erigonComm.Address) (*erigonAcc.Account, error) {
	org, err := sr.org.ReadAccountData(address)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to read account data for address %s", address.String())
	}
	acc := &erigonAcc.Account{
		Initialised:     false,
		Nonce:           sr.intra.GetNonce(address),
		Balance:         *sr.intra.GetBalance(address),
		Root:            erigonComm.Hash{},
		CodeHash:        sr.intra.GetCodeHash(address),
		Incarnation:     sr.intra.GetIncarnation(address),
		PrevIncarnation: 0,
	}
	if org != nil {
		acc.Initialised = org.Initialised
		acc.Root = org.Root
		acc.PrevIncarnation = org.PrevIncarnation
	}
	return acc, nil
}

func (sr *intraStateReader) ReadAccountStorage(address erigonComm.Address, incarnation uint64, key *erigonComm.Hash) ([]byte, error) {
	value := new(uint256.Int)
	sr.intra.GetState(address, key, value)
	return value.Bytes(), nil
}

func (sr *intraStateReader) ReadAccountCode(address erigonComm.Address, incarnation uint64, codeHash erigonComm.Hash) ([]byte, error) {
	code := sr.intra.GetCode(address)
	return code, nil
}
func (sr *intraStateReader) ReadAccountCodeSize(address erigonComm.Address, incarnation uint64, codeHash erigonComm.Hash) (int, error) {
	return len(sr.intra.GetCode(address)), nil
}

func (sr *intraStateReader) ReadAccountIncarnation(address erigonComm.Address) (uint64, error) {
	return sr.intra.GetIncarnation(address), nil
}

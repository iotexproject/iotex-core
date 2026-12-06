package erigonstore

import (
	"context"
	"encoding/hex"
	"math"
	"math/big"
	"slices"
	"time"

	"github.com/erigontech/erigon-lib/chain"
	erigonComm "github.com/erigontech/erigon-lib/common"
	erigontypes "github.com/erigontech/erigon-lib/types"
	erigonstate "github.com/erigontech/erigon/core/state"
	erigoncoretypes "github.com/erigontech/erigon/core/types"
	erigonAcc "github.com/erigontech/erigon/core/types/accounts"
	erigonvm "github.com/erigontech/erigon/core/vm"
	erigonvmtypes "github.com/erigontech/erigon/core/vm/evmtypes"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	ethstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/tracing"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	gethvm "github.com/ethereum/go-ethereum/core/vm"
	gethparams "github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie/utils"
	"github.com/holiman/uint256"
	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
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

// checkPrecompileSunset rejects direct calls targeting 0x0a after the blob/KZG
// sunset and 0x06..0x08 / 0x0b..0x11 after the pairing precompile sunset.
// Execution runs inside a per-call go-ethereum vm.EVM configured via
// ConfigureFeaturePrecompiles so nested calls and constructors also enforce
// per-fork precompile overrides without mutating global precompile tables.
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

func bigToUint256(v *big.Int) *uint256.Int {
	if v == nil {
		return uint256.NewInt(0)
	}
	return uint256.MustFromBig(v)
}

func bigOrZero(v *big.Int) *big.Int {
	if v == nil {
		return big.NewInt(0)
	}
	return new(big.Int).Set(v)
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

func (backend *contractBackend) featureContext() (context.Context, protocol.FeatureCtx) {
	ctx := protocol.WithBlockCtx(context.Background(), protocol.BlockCtx{
		BlockHeight:    backend.height,
		BlockTimeStamp: backend.timestamp,
	})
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
	ctx = protocol.WithFeatureCtx(ctx)
	return ctx, protocol.MustGetFeatureCtx(ctx)
}

func wrapDeployErr(callMsg *ethereum.CallMsg, ret []byte, err, revertSentinel error) error {
	if errors.Is(err, revertSentinel) {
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
		return errors.Wrapf(err, "deployment reverted: %s", revertMsg)
	}
	return errors.Wrap(err, "failed to deploy contract")
}

func wrapCallErr(callMsg *ethereum.CallMsg, ret []byte, err, revertSentinel error) error {
	if errors.Is(err, revertSentinel) {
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
		return errors.Wrapf(err, "execution reverted: %s", revertMsg)
	}
	return errors.Wrapf(err, "error when system contract %x action mutates states", callMsg.To.Bytes())
}

func (backend *contractBackend) Deploy(callMsg *ethereum.CallMsg) (address.Address, error) {
	if err := backend.checkPrecompileSunset(callMsg); err != nil {
		return nil, err
	}
	ctx, fCtx := backend.featureContext()
	if !fCtx.DisableBlobAndKZG && !fCtx.EnableBunkerNet && !fCtx.DisablePairingPrecompiles {
		evm, err := backend.prepareErigon(ctx, backend.intraBlockState)
		if err != nil {
			return nil, errors.Wrap(err, "failed to prepare EVM for contract deployment")
		}
		ret, addr, leftGas, err := evm.Create(erigonvm.AccountRef(callMsg.From), callMsg.Data, callMsg.Gas, bigToUint256(callMsg.Value), true)
		if err != nil {
			return nil, wrapDeployErr(callMsg, ret, err, erigonvm.ErrExecutionReverted)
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
	evm, err := backend.prepareForMsg(ctx, backend.intraBlockState, callMsg)
	if err != nil {
		return nil, errors.Wrap(err, "failed to prepare EVM for contract deployment")
	}
	ret, addr, leftGas, err := evm.Create(callMsg.From, callMsg.Data, callMsg.Gas, bigToUint256(callMsg.Value))
	if err != nil {
		return nil, wrapDeployErr(callMsg, ret, err, gethvm.ErrExecutionReverted)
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

func (backend *contractBackend) prepareErigon(ctx context.Context, intra erigonvmtypes.IntraBlockState) (*erigonvm.EVM, error) {
	blkCtxE := erigonvmtypes.BlockContext{
		CanTransfer: func(state erigonvmtypes.IntraBlockState, addr erigonComm.Address, amount *uint256.Int) bool {
			log.L().Debug("CanTransfer called in erigon genesis state creation",
				zap.String("address", addr.String()),
				zap.String("amount", amount.String()),
			)
			return true
		},
		Transfer: func(state erigonvmtypes.IntraBlockState, from erigonComm.Address, to erigonComm.Address, amount *uint256.Int, bailout bool) {
			log.L().Debug("Transfer called in erigon genesis state creation",
				zap.String("from", from.String()),
				zap.String("to", to.String()),
				zap.String("amount", amount.String()),
			)
		},
		GetHash: func(block uint64) erigonComm.Hash {
			log.L().Debug("GetHash called in erigon genesis state creation",
				zap.Uint64("block", block),
			)
			return erigonComm.Hash{}
		},
		PostApplyMessage: func(ibs erigonvmtypes.IntraBlockState, sender erigonComm.Address, coinbase erigonComm.Address, result *erigonvmtypes.ExecutionResult) {
			log.L().Debug("PostApplyMessage called in erigon genesis state creation",
				zap.String("sender", sender.String()),
				zap.String("coinbase", coinbase.String()),
			)
		},
		Coinbase:    backend.producer,
		GasLimit:    math.MaxUint64,
		MaxGasLimit: true,
		BlockNumber: backend.height,
		Time:        uint64(backend.timestamp.Unix()),
		Difficulty:  big.NewInt(50),
	}
	txCtxE := erigonvmtypes.TxContext{
		GasPrice: uint256.NewInt(0),
	}
	chainCfg, err := iotexevm.NewChainConfig(ctx)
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
	return erigonvm.NewEVM(blkCtxE, txCtxE, intra, chainConfig, erigonvm.Config{NoBaseFee: true}), nil
}

func (backend *contractBackend) prepare(ctx context.Context, intra *erigonstate.IntraBlockState) (*gethvm.EVM, *intraBlockStateDB, gethparams.Rules, error) {
	chainCfg, err := iotexevm.NewChainConfig(ctx)
	if err != nil {
		return nil, nil, gethparams.Rules{}, errors.Wrap(err, "failed to create chain config")
	}
	blkCtx := gethvm.BlockContext{
		CanTransfer: func(gethvm.StateDB, common.Address, *uint256.Int) bool {
			return true
		},
		Transfer: func(gethvm.StateDB, common.Address, common.Address, *uint256.Int) {},
		GetHash: func(uint64) common.Hash {
			return common.Hash{}
		},
		Coinbase:    common.Address(backend.producer),
		GasLimit:    math.MaxUint64,
		BlockNumber: new(big.Int).SetUint64(backend.height),
		Time:        uint64(backend.timestamp.Unix()),
		Difficulty:  big.NewInt(50),
		BaseFee:     new(big.Int),
	}
	if backend.g.IsSumatra(backend.height) {
		blkCtx.Random = &common.Hash{}
	}
	if backend.g.IsVanuatu(backend.height) {
		blkCtx.BlobBaseFee = big.NewInt(0)
	}
	sdb := &intraBlockStateDB{intra: intra}
	vmConfig := gethvm.Config{
		NoBaseFee: true,
	}
	evm := gethvm.NewEVM(blkCtx, sdb, chainCfg, vmConfig)
	evm.SetTxContext(gethvm.TxContext{
		GasPrice:   big.NewInt(0),
		BlobFeeCap: big.NewInt(0),
	})
	fCtx := protocol.MustGetFeatureCtx(ctx)
	iotexevm.ConfigureFeaturePrecompiles(ctx, evm, fCtx.DisableBlobAndKZG, fCtx.EnableBunkerNet, fCtx.DisablePairingPrecompiles)
	rules := chainCfg.Rules(blkCtx.BlockNumber, blkCtx.Random != nil, blkCtx.Time)
	return evm, sdb, rules, nil
}

func (backend *contractBackend) prepareForMsg(ctx context.Context, intra *erigonstate.IntraBlockState, callMsg *ethereum.CallMsg) (*gethvm.EVM, error) {
	evm, sdb, rules, err := backend.prepare(ctx, intra)
	if err != nil {
		return nil, err
	}
	evm.SetTxContext(gethvm.TxContext{
		Origin:     callMsg.From,
		GasPrice:   bigOrZero(callMsg.GasPrice),
		BlobHashes: callMsg.BlobHashes,
		BlobFeeCap: bigOrZero(callMsg.BlobGasFeeCap),
	})
	sdb.Prepare(rules, callMsg.From, evm.Context.Coinbase, callMsg.To, iotexevm.ActivePrecompileAddrs(rules, backend.g.IsBunkerNet(backend.height)), nil)
	return evm, nil
}

func (backend *contractBackend) call(callMsg *ethereum.CallMsg, intra *erigonstate.IntraBlockState) ([]byte, error) {
	if callMsg.To == nil {
		return nil, errors.New("contract address is nil")
	}
	ctx, fCtx := backend.featureContext()
	t := time.Now()
	if !fCtx.DisableBlobAndKZG && !fCtx.EnableBunkerNet && !fCtx.DisablePairingPrecompiles {
		evm, err := backend.prepareErigon(ctx, intra)
		if err != nil {
			return nil, errors.Wrap(err, "failed to prepare EVM for contract call")
		}
		ret, gasLeft, err := evm.Call(erigonvm.AccountRef(callMsg.From), erigonComm.Address(*callMsg.To), callMsg.Data, callMsg.Gas, bigToUint256(callMsg.Value), true)
		if err != nil {
			return ret, wrapCallErr(callMsg, ret, err, erigonvm.ErrExecutionReverted)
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
	evm, err := backend.prepareForMsg(ctx, intra, callMsg)
	if err != nil {
		return nil, errors.Wrap(err, "failed to prepare EVM for contract call")
	}
	ret, gasLeft, err := evm.Call(callMsg.From, *callMsg.To, callMsg.Data, callMsg.Gas, bigToUint256(callMsg.Value))
	if err != nil {
		return ret, wrapCallErr(callMsg, ret, err, gethvm.ErrExecutionReverted)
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

// intraBlockStateDB adapts Erigon's IntraBlockState to go-ethereum's vm.StateDB so
// contractBackend runs with isolated per-instance precompile overrides.
type intraBlockStateDB struct {
	intra *erigonstate.IntraBlockState
}

var _ gethvm.StateDB = (*intraBlockStateDB)(nil)

func (s *intraBlockStateDB) CreateAccount(addr common.Address) {
	s.intra.CreateAccount(erigonComm.Address(addr), false)
}

func (s *intraBlockStateDB) CreateContract(addr common.Address) {
	ea := erigonComm.Address(addr)
	nonce := s.intra.GetNonce(ea)
	s.intra.CreateAccount(ea, true)
	if nonce != 0 {
		s.intra.SetNonce(ea, nonce)
	}
}

func (s *intraBlockStateDB) SubBalance(addr common.Address, amount *uint256.Int, _ tracing.BalanceChangeReason) uint256.Int {
	ea := erigonComm.Address(addr)
	prev := *s.intra.GetBalance(ea)
	s.intra.SubBalance(ea, amount)
	return prev
}

func (s *intraBlockStateDB) AddBalance(addr common.Address, amount *uint256.Int, _ tracing.BalanceChangeReason) uint256.Int {
	ea := erigonComm.Address(addr)
	prev := *s.intra.GetBalance(ea)
	s.intra.AddBalance(ea, amount)
	return prev
}

func (s *intraBlockStateDB) GetBalance(addr common.Address) *uint256.Int {
	return new(uint256.Int).Set(s.intra.GetBalance(erigonComm.Address(addr)))
}

func (s *intraBlockStateDB) IsNewAccount(addr common.Address) bool {
	return s.intra.GetNonce(erigonComm.Address(addr)) == 0
}

func (s *intraBlockStateDB) GetNonce(addr common.Address) uint64 {
	return s.intra.GetNonce(erigonComm.Address(addr))
}

func (s *intraBlockStateDB) SetNonce(addr common.Address, nonce uint64, _ tracing.NonceChangeReason) {
	s.intra.SetNonce(erigonComm.Address(addr), nonce)
}

func (s *intraBlockStateDB) GetCodeHash(addr common.Address) common.Hash {
	return common.Hash(s.intra.GetCodeHash(erigonComm.Address(addr)))
}

func (s *intraBlockStateDB) GetCode(addr common.Address) []byte {
	return s.intra.GetCode(erigonComm.Address(addr))
}

func (s *intraBlockStateDB) SetCode(addr common.Address, code []byte) []byte {
	ea := erigonComm.Address(addr)
	prev := slices.Clone(s.intra.GetCode(ea))
	s.intra.SetCode(ea, code)
	return prev
}

func (s *intraBlockStateDB) GetCodeSize(addr common.Address) int {
	return s.intra.GetCodeSize(erigonComm.Address(addr))
}

func (s *intraBlockStateDB) AddRefund(gas uint64) {
	s.intra.AddRefund(gas)
}

func (s *intraBlockStateDB) SubRefund(gas uint64) {
	s.intra.SubRefund(gas)
}

func (s *intraBlockStateDB) GetRefund() uint64 {
	return s.intra.GetRefund()
}

func (s *intraBlockStateDB) GetCommittedState(addr common.Address, key common.Hash) common.Hash {
	ea := erigonComm.Address(addr)
	ek := erigonComm.Hash(key)
	var val uint256.Int
	s.intra.GetCommittedState(ea, &ek, &val)
	return common.Hash(val.Bytes32())
}

func (s *intraBlockStateDB) GetState(addr common.Address, key common.Hash) common.Hash {
	ea := erigonComm.Address(addr)
	ek := erigonComm.Hash(key)
	var val uint256.Int
	s.intra.GetState(ea, &ek, &val)
	return common.Hash(val.Bytes32())
}

func (s *intraBlockStateDB) SetState(addr common.Address, key, value common.Hash) common.Hash {
	ea := erigonComm.Address(addr)
	ek := erigonComm.Hash(key)
	prev := s.GetState(addr, key)
	var v uint256.Int
	v.SetBytes32(value[:])
	s.intra.SetState(ea, &ek, v)
	return prev
}

func (s *intraBlockStateDB) GetStorageRoot(common.Address) common.Hash {
	return common.Hash{}
}

func (s *intraBlockStateDB) GetTransientState(addr common.Address, key common.Hash) common.Hash {
	val := s.intra.GetTransientState(erigonComm.Address(addr), erigonComm.Hash(key))
	return common.Hash(val.Bytes32())
}

func (s *intraBlockStateDB) SetTransientState(addr common.Address, key, value common.Hash) {
	var v uint256.Int
	v.SetBytes32(value[:])
	s.intra.SetTransientState(erigonComm.Address(addr), erigonComm.Hash(key), v)
}

func (s *intraBlockStateDB) SelfDestruct(addr common.Address) uint256.Int {
	ea := erigonComm.Address(addr)
	prev := *s.intra.GetBalance(ea)
	s.intra.Selfdestruct(ea)
	return prev
}

func (s *intraBlockStateDB) HasSelfDestructed(addr common.Address) bool {
	return s.intra.HasSelfdestructed(erigonComm.Address(addr))
}

func (s *intraBlockStateDB) SelfDestruct6780(addr common.Address) (uint256.Int, bool) {
	ea := erigonComm.Address(addr)
	prev := *s.intra.GetBalance(ea)
	existed := s.intra.Exist(ea)
	s.intra.Selfdestruct6780(ea)
	return prev, existed && s.intra.HasSelfdestructed(ea)
}

func (s *intraBlockStateDB) Exist(addr common.Address) bool {
	return s.intra.Exist(erigonComm.Address(addr))
}

func (s *intraBlockStateDB) Empty(addr common.Address) bool {
	return s.intra.Empty(erigonComm.Address(addr))
}

func (s *intraBlockStateDB) AddressInAccessList(addr common.Address) bool {
	return s.intra.AddressInAccessList(erigonComm.Address(addr))
}

func (s *intraBlockStateDB) SlotInAccessList(addr common.Address, slot common.Hash) (bool, bool) {
	return s.intra.SlotInAccessList(erigonComm.Address(addr), erigonComm.Hash(slot))
}

func (s *intraBlockStateDB) AddAddressToAccessList(addr common.Address) {
	s.intra.AddAddressToAccessList(erigonComm.Address(addr))
}

func (s *intraBlockStateDB) AddSlotToAccessList(addr common.Address, slot common.Hash) {
	s.intra.AddSlotToAccessList(erigonComm.Address(addr), erigonComm.Hash(slot))
}

func (s *intraBlockStateDB) PointCache() *utils.PointCache {
	return nil
}

func (s *intraBlockStateDB) Prepare(rules gethparams.Rules, sender, coinbase common.Address, dest *common.Address, precompiles []common.Address, txAccesses gethtypes.AccessList) {
	var (
		d      *erigonComm.Address
		prec   = make([]erigonComm.Address, len(precompiles))
		access = erigontypes.AccessList{}
	)
	if dest != nil {
		dst := erigonComm.Address(*dest)
		d = &dst
	}
	for i, p := range precompiles {
		prec[i] = erigonComm.Address(p)
	}
	for _, a := range txAccesses {
		acl := erigontypes.AccessTuple{
			Address: erigonComm.Address(a.Address),
		}
		for _, k := range a.StorageKeys {
			acl.StorageKeys = append(acl.StorageKeys, erigonComm.Hash(k))
		}
		access = append(access, acl)
	}
	erigonRules := toErigonChainRules(&rules)
	s.intra.Prepare(erigonRules, erigonComm.Address(sender), erigonComm.Address(coinbase), d, prec, access, nil)
}

func (s *intraBlockStateDB) RevertToSnapshot(id int) {
	s.intra.RevertToSnapshot(id)
}

func (s *intraBlockStateDB) Snapshot() int {
	return s.intra.Snapshot()
}

func (s *intraBlockStateDB) AddLog(l *gethtypes.Log) {
	if l == nil {
		return
	}
	topics := make([]erigonComm.Hash, len(l.Topics))
	for i, t := range l.Topics {
		topics[i] = erigonComm.Hash(t)
	}
	s.intra.AddLog(&erigoncoretypes.Log{
		Address: erigonComm.Address(l.Address),
		Topics:  topics,
		Data:    slices.Clone(l.Data),
	})
}

func (s *intraBlockStateDB) AddPreimage(common.Hash, []byte) {}

func (s *intraBlockStateDB) Witness() *stateless.Witness { return nil }

func (s *intraBlockStateDB) AccessEvents() *ethstate.AccessEvents { return nil }

func (s *intraBlockStateDB) Finalise(bool) {}

func toErigonChainRules(rules *gethparams.Rules) *chain.Rules {
	return &chain.Rules{
		ChainID:            rules.ChainID,
		IsHomestead:        rules.IsHomestead,
		IsTangerineWhistle: rules.IsByzantium,
		IsSpuriousDragon:   rules.IsByzantium,
		IsByzantium:        rules.IsByzantium,
		IsConstantinople:   rules.IsConstantinople,
		IsPetersburg:       rules.IsPetersburg,
		IsIstanbul:         rules.IsIstanbul,
		IsBerlin:           rules.IsBerlin,
		IsLondon:           rules.IsLondon,
		IsShanghai:         rules.IsShanghai,
		IsCancun:           rules.IsCancun,
		IsPrague:           rules.IsPrague,
	}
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

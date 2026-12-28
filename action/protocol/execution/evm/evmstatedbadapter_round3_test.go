// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// TestSelfDestructToSelfTransferLogsPostVanuatu verifies P2-7:
// post-Vanuatu (EIP-6780) SELFDESTRUCT emits the same IN_CONTRACT_TRANSFER
// transaction logs as pre-v1.17 master:
//   - existing contract -> self: 1 self-to-self transfer log
//   - constructor -> self: 2 transfer logs (endowment + self-to-self)
//   - existing contract -> beneficiary: 1 contract->beneficiary log
//   - reverted subcall SELFDESTRUCT -> self: 0 transfer logs
func TestSelfDestructToSelfTransferLogsPostVanuatu(t *testing.T) {
	r := require.New(t)
	origin := common.BytesToAddress(identityset.Address(27).Bytes())
	beneficiary := common.BytesToAddress(identityset.Address(28).Bytes())
	beneficiaryIo, err := address.FromBytes(beneficiary.Bytes())
	r.NoError(err)

	newEVM := func(t *testing.T) (*vm.EVM, *StateDBAdapter) {
		db := newAdapter(t, EnableCancunEVMOption(), SuicideTxLogMismatchPanicOption(), RevertLogOption())
		cfg := *params.AllDevChainProtocolChanges
		cfg.OsakaTime = nil
		cfg.AmsterdamTime = nil
		cfg.BogotaTime = nil
		blockCtx := vm.BlockContext{
			BlockNumber: big.NewInt(100),
			Time:        1_800_000_000,
			Random:      &common.Hash{},
			BaseFee:     big.NewInt(1),
			BlobBaseFee: big.NewInt(1),
			CanTransfer: CanTransfer,
			Transfer:    MakeTransfer,
		}
		m := vm.NewEVM(blockCtx, db, &cfg, vm.Config{})
		db.AddBalance(origin, uint256.NewInt(10_000_000), tracing.BalanceChangeUnspecified)
		return m, db
	}

	// 1. Genuinely existing contract (committed in a prior tx, so not in createdAccount)
	//    calls SELFDESTRUCT(ADDRESS) -> 1 self-to-self transfer log.
	t.Run("existing contract selfdestruct to self", func(t *testing.T) {
		r := require.New(t)
		sm, err := initMockStateManager(gomock.NewController(t))
		r.NoError(err)
		contract := common.HexToAddress("0x000000000000000000000000000000000000c001")
		contractIo, _ := address.FromBytes(contract.Bytes())

		// Transaction 0: deploy & fund contract and commit to StateManager.
		setupDB, err := NewStateDBAdapter(sm, 100, hash.ZeroHash256, EnableCancunEVMOption(), SuicideTxLogMismatchPanicOption(), RevertLogOption())
		r.NoError(err)
		setupDB.AddBalance(origin, uint256.NewInt(10_000_000), tracing.BalanceChangeUnspecified)
		setupDB.CreateAccount(contract)
		setupDB.SetCode(contract, []byte{byte(vm.ADDRESS), byte(vm.SELFDESTRUCT)}, tracing.CodeChangeUnspecified)
		setupDB.AddBalance(contract, uint256.NewInt(1000), tracing.BalanceChangeUnspecified)
		r.NoError(setupDB.CommitContracts())

		// Transaction 1: fresh StateDBAdapter on the committed WorkingSet (not in createdAccount).
		db, err := NewStateDBAdapter(sm, 100, hash.Hash256{0x01}, EnableCancunEVMOption(), SuicideTxLogMismatchPanicOption(), RevertLogOption())
		r.NoError(err)
		_, createdInTx := db.createdAccount[contract]
		r.False(createdInTx, "contract must take the existing-contract (non-EIP-6780-delete) path")
		cfg := *params.AllDevChainProtocolChanges
		cfg.OsakaTime = nil
		cfg.AmsterdamTime = nil
		cfg.BogotaTime = nil
		blockCtx := vm.BlockContext{
			BlockNumber: big.NewInt(100),
			Time:        1_800_000_000,
			Random:      &common.Hash{},
			BaseFee:     big.NewInt(1),
			BlobBaseFee: big.NewInt(1),
			CanTransfer: CanTransfer,
			Transfer:    MakeTransfer,
		}
		m := vm.NewEVM(blockCtx, db, &cfg, vm.Config{})
		rules := m.ChainConfig().Rules(m.Context.BlockNumber, true, m.Context.Time)
		db.Prepare(rules, origin, common.Address{}, &contract, vm.ActivePrecompiles(rules), nil)

		_, _, err = m.Call(origin, contract, nil, vm.GasBudget{ExecutionGas: 100_000}, new(uint256.Int))
		r.NoError(err)
		r.NoError(db.CommitContracts())
		r.Len(db.TransactionLogs(), 1)
		r.Equal(iotextypes.TransactionLogType_IN_CONTRACT_TRANSFER, db.TransactionLogs()[0].Type)
		r.Equal(contractIo.String(), db.TransactionLogs()[0].Sender)
		r.Equal(contractIo.String(), db.TransactionLogs()[0].Recipient)
		r.Equal("1000", db.TransactionLogs()[0].Amount.String())
	})

	// 2. Genuinely existing contract calls SELFDESTRUCT(beneficiary) -> 1 contract->beneficiary log.
	t.Run("existing contract selfdestruct to beneficiary", func(t *testing.T) {
		r := require.New(t)
		sm, err := initMockStateManager(gomock.NewController(t))
		r.NoError(err)
		contract := common.HexToAddress("0x000000000000000000000000000000000000c002")
		contractIo, _ := address.FromBytes(contract.Bytes())
		code := append([]byte{byte(vm.PUSH20)}, beneficiary.Bytes()...)
		code = append(code, byte(vm.SELFDESTRUCT))

		setupDB, err := NewStateDBAdapter(sm, 100, hash.ZeroHash256, EnableCancunEVMOption(), SuicideTxLogMismatchPanicOption(), RevertLogOption())
		r.NoError(err)
		setupDB.AddBalance(origin, uint256.NewInt(10_000_000), tracing.BalanceChangeUnspecified)
		setupDB.CreateAccount(contract)
		setupDB.SetCode(contract, code, tracing.CodeChangeUnspecified)
		setupDB.AddBalance(contract, uint256.NewInt(1000), tracing.BalanceChangeUnspecified)
		r.NoError(setupDB.CommitContracts())

		db, err := NewStateDBAdapter(sm, 100, hash.Hash256{0x02}, EnableCancunEVMOption(), SuicideTxLogMismatchPanicOption(), RevertLogOption())
		r.NoError(err)
		_, createdInTx := db.createdAccount[contract]
		r.False(createdInTx)
		cfg := *params.AllDevChainProtocolChanges
		cfg.OsakaTime = nil
		cfg.AmsterdamTime = nil
		cfg.BogotaTime = nil
		blockCtx := vm.BlockContext{
			BlockNumber: big.NewInt(100),
			Time:        1_800_000_000,
			Random:      &common.Hash{},
			BaseFee:     big.NewInt(1),
			BlobBaseFee: big.NewInt(1),
			CanTransfer: CanTransfer,
			Transfer:    MakeTransfer,
		}
		m := vm.NewEVM(blockCtx, db, &cfg, vm.Config{})
		rules := m.ChainConfig().Rules(m.Context.BlockNumber, true, m.Context.Time)
		db.Prepare(rules, origin, common.Address{}, &contract, vm.ActivePrecompiles(rules), nil)

		_, _, err = m.Call(origin, contract, nil, vm.GasBudget{ExecutionGas: 100_000}, new(uint256.Int))
		r.NoError(err)
		r.NoError(db.CommitContracts())
		r.Len(db.TransactionLogs(), 1)
		r.Equal(contractIo.String(), db.TransactionLogs()[0].Sender)
		r.Equal(beneficiaryIo.String(), db.TransactionLogs()[0].Recipient)
		r.Equal("1000", db.TransactionLogs()[0].Amount.String())
	})

	// 3. Constructor calls SELFDESTRUCT(ADDRESS) -> 2 logs (endowment + self-to-self).
	t.Run("constructor selfdestruct to self", func(t *testing.T) {
		r := require.New(t)
		m, db := newEVM(t)
		rules := m.ChainConfig().Rules(m.Context.BlockNumber, true, m.Context.Time)
		db.Prepare(rules, origin, common.Address{}, nil, vm.ActivePrecompiles(rules), nil)
		db.transactionLogs = nil
		initCode := []byte{byte(vm.ADDRESS), byte(vm.SELFDESTRUCT)}
		_, createdAddr, _, err := m.Create(origin, initCode, vm.GasBudget{ExecutionGas: 200_000}, uint256.NewInt(1000))
		r.NoError(err)
		r.NoError(db.CommitContracts())
		createdIo, _ := address.FromBytes(createdAddr.Bytes())
		r.Len(db.TransactionLogs(), 2, "constructor self-destruct to self must emit endowment + self-to-self logs matching master")
		r.Equal(createdIo.String(), db.TransactionLogs()[1].Sender)
		r.Equal(createdIo.String(), db.TransactionLogs()[1].Recipient)
		r.Equal("1000", db.TransactionLogs()[1].Amount.String())
	})

	// 4. Reverted subcall SELFDESTRUCT(ADDRESS) -> 0 transfer logs!
	t.Run("reverted subcall selfdestruct to self emits no log", func(t *testing.T) {
		r := require.New(t)
		m, db := newEVM(t)
		victim := common.HexToAddress("0x000000000000000000000000000000000000c004")
		caller := common.HexToAddress("0x000000000000000000000000000000000000c005")
		db.CreateAccount(victim)
		db.SetCode(victim, []byte{byte(vm.ADDRESS), byte(vm.SELFDESTRUCT)}, tracing.CodeChangeUnspecified)
		db.AddBalance(victim, uint256.NewInt(1000), tracing.BalanceChangeUnspecified)
		// caller: CALL victim then REVERT
		var callerCode []byte
		callerCode = append(callerCode, byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.PUSH20))
		callerCode = append(callerCode, victim.Bytes()...)
		callerCode = append(callerCode, byte(vm.PUSH2), 0xc3, 0x50, byte(vm.CALL), byte(vm.POP), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.REVERT))
		db.CreateAccount(caller)
		db.SetCode(caller, callerCode, tracing.CodeChangeUnspecified)
		db.transactionLogs = nil
		rules := m.ChainConfig().Rules(m.Context.BlockNumber, true, m.Context.Time)
		db.Prepare(rules, origin, common.Address{}, &caller, vm.ActivePrecompiles(rules), nil)

		_, _, err := m.Call(origin, caller, nil, vm.GasBudget{ExecutionGas: 200_000}, new(uint256.Int))
		r.ErrorIs(err, vm.ErrExecutionReverted)
		r.Empty(db.TransactionLogs(), "reverted SELFDESTRUCT must not leak tentative transfer log")
	})
}

// TestGetStateAndCommittedStateSstoreGas verifies P2-12 group 1:
// GetStateAndCommittedState returns the pre-transaction committed value rather
// than the dirty current value. When a pre-existing non-zero slot (1) is
// overwritten to 2 and then overwritten again to 3 in the same tx, EIP-2200/2929
// charges 100 gas (warm dirty write) for the second SSTORE rather than 5,000 gas
// (treating current == committed) — an exact 4,900 gas difference.
func TestGetStateAndCommittedStateSstoreGas(t *testing.T) {
	r := require.New(t)
	origin := common.BytesToAddress(identityset.Address(27).Bytes())
	contract := common.HexToAddress("0x0000000000000000000000000000000000005501")
	slot0 := common.Hash{}

	// 1. Setup contract with committed slot 0 = 1, then commit contracts so slot 0
	//    is persisted as the pre-tx committed value.
	db := newAdapter(t, EnableCancunEVMOption())
	// Bytecode: SSTORE(0, 2); SSTORE(0, 3); STOP
	code := []byte{
		byte(vm.PUSH1), 2, byte(vm.PUSH0), byte(vm.SSTORE),
		byte(vm.PUSH1), 3, byte(vm.PUSH0), byte(vm.SSTORE),
		byte(vm.STOP),
	}
	db.CreateAccount(contract)
	db.SetCode(contract, code, tracing.CodeChangeUnspecified)
	db.SetState(contract, slot0, common.BigToHash(big.NewInt(1)))
	r.NoError(db.CommitContracts())

	// 2. Start a fresh StateDBAdapter on the same underlying StateManager (simulating next tx).
	db2, err := NewStateDBAdapter(db.sm, 101, hash.Hash256{0xaa}, EnableCancunEVMOption(), FixSnapshotOrderOption())
	r.NoError(err)
	cur0, orig0 := db2.GetStateAndCommittedState(contract, slot0)
	r.Equal(common.BigToHash(big.NewInt(1)), cur0)
	r.Equal(common.BigToHash(big.NewInt(1)), orig0)

	// Execute SSTORE(0, 2); SSTORE(0, 3) on db2 and verify exact gas!
	cfg := *params.AllDevChainProtocolChanges
	cfg.OsakaTime = nil
	cfg.AmsterdamTime = nil
	cfg.BogotaTime = nil
	blockCtx := vm.BlockContext{
		BlockNumber: big.NewInt(101),
		Time:        1_800_000_000,
		Random:      &common.Hash{},
		BaseFee:     big.NewInt(1),
		BlobBaseFee: big.NewInt(1),
		CanTransfer: CanTransfer,
		Transfer:    MakeTransfer,
	}
	machine := vm.NewEVM(blockCtx, db2, &cfg, vm.Config{})
	rules := cfg.Rules(blockCtx.BlockNumber, true, blockCtx.Time)
	db2.Prepare(rules, origin, common.Address{}, &contract, vm.ActivePrecompiles(rules), nil)

	const startGas = uint64(100_000)
	_, rem, err := machine.Call(origin, contract, nil, vm.GasBudget{ExecutionGas: startGas}, new(uint256.Int))
	r.NoError(err)
	r.NoError(db2.Error())
	curAfter, origAfter := db2.GetStateAndCommittedState(contract, slot0)
	r.Equal(common.BigToHash(big.NewInt(3)), curAfter, "current value must be 3 after SSTORE(0,2); SSTORE(0,3)")
	r.Equal(common.BigToHash(big.NewInt(1)), origAfter, "committed value must stay 1 (pre-tx committed value), not dirty 3")
	used := startGas - rem.ExecutionGas
	// Exact EVM execution gas breakdown (EIP-2200 + EIP-2929):
	//   PUSH1(3) + PUSH0(2) + SSTORE cold 1->2 (2100 + 2900 = 5000)
	// + PUSH1(3) + PUSH0(2) + SSTORE warm dirty 2->3 (100)
	// + STOP(0)
	// = 5,110 gas (+ 21,000 intrinsic in a full tx = 26,110).
	// If GetStateAndCommittedState erroneously returned current (2) instead of committed (1),
	// the second SSTORE would charge 2,900 instead of 100 (total 7,910 instead of 5,110)!
	r.Equal(uint64(5_110), used, "exact SSTORE gas proves committed state (1) was returned instead of dirty state (2)")
}

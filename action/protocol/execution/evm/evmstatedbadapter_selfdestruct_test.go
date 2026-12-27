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
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// newSDTranslateEnv returns an adapter in a second transaction where sdSeqC
// (and sdSeqW) exist with the given balance, with account writes recorded.
func newSDTranslateEnv(t *testing.T, cancun bool, balance int64) (*StateDBAdapter, *sdRecordingSM) {
	// transaction logs of SELFDESTRUCT exist from Upernavik, which also
	// panics on mismatching amounts; Cancun (Vanuatu) comes after it
	return newSDTranslateEnvWithPanic(t, cancun, cancun, balance)
}

func newSDTranslateEnvWithPanic(t *testing.T, cancun, mismatchPanic bool, balance int64) (*StateDBAdapter, *sdRecordingSM) {
	ctrl := gomock.NewController(t)
	mock, err := initMockStateManager(ctrl)
	require.NoError(t, err)
	sm := &sdRecordingSM{StateManager: mock, names: map[hash.Hash160]string{}}
	for addr, name := range map[common.Address]string{sdSeqOrigin: "origin", sdSeqBenef: "benef", sdSeqC: "C", sdSeqD: "D", sdSeqW: "W"} {
		sm.names[hash.BytesToHash160(addr[:])] = name
	}
	setup, err := NewStateDBAdapter(sm, 1, hash.ZeroHash256, sdSeqAdapterOpts(cancun, false)...)
	require.NoError(t, err)
	setup.AddBalance(sdSeqOrigin, uint256.NewInt(1_000_000), tracing.BalanceChangeUnspecified)
	for _, addr := range []common.Address{sdSeqC, sdSeqW} {
		setup.CreateAccount(addr)
		setup.SetCode(addr, sdSeqSelfdestructSelf, tracing.CodeChangeUnspecified)
		if balance > 0 {
			setup.AddBalance(addr, uint256.NewInt(uint64(balance)), tracing.BalanceChangeUnspecified)
		}
	}
	require.NoError(t, setup.CommitContracts())
	db, err := NewStateDBAdapter(sm, 2, hash.Hash256{1}, sdSeqAdapterOpts(cancun, mismatchPanic)...)
	require.NoError(t, err)
	// load C as a running contract would be
	_ = db.GetCode(sdSeqC)
	_ = db.GetCode(sdSeqW)
	sm.on = true
	return db, sm
}

// TestSelfDestructToSelfWrittenBeforeNextCall: after Cancun, go-ethereum v1.17
// makes no StateDB call when an existing contract self-destructs to itself.
// The previous base wrote Sub(this)+Add(this) at that point, so the adapter
// must write the pair before whatever the next call writes, logs, snapshots,
// reverts or commits.
func TestSelfDestructToSelfWrittenBeforeNextCall(t *testing.T) {
	one := uint256.NewInt(1)
	for _, tc := range []struct {
		name string
		next func(db *StateDBAdapter, snap int)
		want []string // writes after the pair
	}{
		{"AddBalance", func(db *StateDBAdapter, _ int) { db.AddBalance(sdSeqBenef, one, tracing.BalanceChangeTransfer) }, []string{"benef=0", "benef=1"}},
		{"SubBalance", func(db *StateDBAdapter, _ int) { db.SubBalance(sdSeqOrigin, one, tracing.BalanceChangeTransfer) }, []string{"origin=999999"}},
		{"SubBalance of another contract", func(db *StateDBAdapter, _ int) { db.SubBalance(sdSeqW, one, tracing.BalanceDecreaseSelfdestruct) }, []string{"W=999"}},
		{"SetNonce", func(db *StateDBAdapter, _ int) { db.SetNonce(sdSeqOrigin, 1, tracing.NonceChangeUnspecified) }, []string{"origin=1000000"}},
		{"SetState", func(db *StateDBAdapter, _ int) { db.SetState(sdSeqC, common.Hash{1}, common.Hash{2}) }, nil},
		{"SetCode", func(db *StateDBAdapter, _ int) { db.SetCode(sdSeqD, []byte{1}, tracing.CodeChangeUnspecified) }, nil},
		{"CreateAccount", func(db *StateDBAdapter, _ int) { db.CreateAccount(sdSeqD) }, []string{"D=0"}},
		{"CreateContract", func(db *StateDBAdapter, _ int) { db.CreateContract(sdSeqD) }, nil},
		{"AddInContractTransferLog", func(db *StateDBAdapter, _ int) { db.AddInContractTransferLog(sdSeqW, sdSeqBenef, big.NewInt(1)) }, nil},
		{"IsNewContract", func(db *StateDBAdapter, _ int) { db.IsNewContract(sdSeqW) }, nil},
		{"SelfDestruct", func(db *StateDBAdapter, _ int) { db.SelfDestruct(sdSeqD) }, nil},
		{"Snapshot", func(db *StateDBAdapter, _ int) { db.Snapshot() }, nil},
		{"Finalise", func(db *StateDBAdapter, _ int) { db.Finalise(params.Rules{}) }, nil},
		{"CommitContracts", func(db *StateDBAdapter, _ int) { require.NoError(t, db.CommitContracts()) }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, sm := newSDTranslateEnv(t, true, 1000)
			snap := db.Snapshot()
			require.False(t, db.IsNewContract(sdSeqC))
			require.Empty(t, sm.writes, "nothing is written before the beneficiary is known")
			tc.next(db, snap)
			require.GreaterOrEqual(t, len(sm.writes), 2)
			require.Equal(t, []string{"C=0", "C=1000"}, sm.writes[:2])
			if tc.want != nil {
				require.Equal(t, tc.want, sm.writes[2:2+len(tc.want)])
			}
			logs := db.TransactionLogs()
			require.NotEmpty(t, logs)
			require.Equal(t, "1000", logs[0].Amount.String())
			require.Equal(t, logs[0].Sender, logs[0].Recipient)
			require.Equal(t, uint64(1000), db.GetBalance(sdSeqC).Uint64())
		})
	}

	t.Run("RevertToSnapshot writes then reverts the pair", func(t *testing.T) {
		db, sm := newSDTranslateEnv(t, true, 1000)
		snap := db.Snapshot()
		require.False(t, db.IsNewContract(sdSeqC))
		db.RevertToSnapshot(snap)
		require.Equal(t, []string{"C=0", "C=1000"}, sm.writes)
		require.Empty(t, db.TransactionLogs())
		require.Equal(t, uint64(1000), db.GetBalance(sdSeqC).Uint64())
		sm.writes = nil
		require.NoError(t, db.CommitContracts())
		require.NotContains(t, sm.writes, "C=0")
	})

	t.Run("SubBalance(this) means another beneficiary", func(t *testing.T) {
		db, sm := newSDTranslateEnv(t, true, 1000)
		require.False(t, db.IsNewContract(sdSeqC))
		db.SubBalance(sdSeqC, uint256.NewInt(1000), tracing.BalanceDecreaseSelfdestruct)
		db.AddBalance(sdSeqBenef, uint256.NewInt(1000), tracing.BalanceIncreaseSelfdestruct)
		require.NoError(t, db.CommitContracts())
		require.Equal(t, []string{"C=0", "benef=0", "benef=1000"}, sdSeqWritesOf(sm.writes, "C", "benef")[:3])
		require.NotContains(t, sm.writes, "C=1000")
		require.Len(t, db.TransactionLogs(), 1)
	})

	t.Run("zero balance writes nothing", func(t *testing.T) {
		db, sm := newSDTranslateEnv(t, true, 0)
		require.False(t, db.IsNewContract(sdSeqC))
		db.AddBalance(sdSeqBenef, one, tracing.BalanceChangeTransfer)
		require.Equal(t, []string{"benef=0", "benef=1"}, sm.writes)
		require.Empty(t, db.TransactionLogs())
	})

	t.Run("discarded transaction does not leak the pair", func(t *testing.T) {
		db, sm := newSDTranslateEnv(t, true, 1000)
		require.False(t, db.IsNewContract(sdSeqC))
		db.clear()
		db.AddBalance(sdSeqBenef, one, tracing.BalanceChangeTransfer)
		require.NoError(t, db.CommitContracts())
		require.Equal(t, []string{"benef=0", "benef=1"}, sdSeqWritesOf(sm.writes, "C", "benef"))
	})
}

// TestSelfDestructNewContractCreditOrder: for a contract created in the
// transaction, v1.17 credits the beneficiary before debiting the contract;
// the previous base debited first.
func TestSelfDestructNewContractCreditOrder(t *testing.T) {
	newContract := func(t *testing.T, balance uint64) (*StateDBAdapter, *sdRecordingSM) {
		db, sm := newSDTranslateEnv(t, true, 0)
		db.CreateAccount(sdSeqD)
		db.AddBalance(sdSeqD, uint256.NewInt(balance), tracing.BalanceChangeTransfer)
		sm.writes = nil
		require.True(t, db.IsNewContract(sdSeqD))
		return db, sm
	}
	t.Run("beneficiary", func(t *testing.T) {
		db, sm := newContract(t, 1000)
		db.AddBalance(sdSeqBenef, uint256.NewInt(1000), tracing.BalanceIncreaseSelfdestruct)
		require.Empty(t, sm.writes, "the credit waits for the debit")
		db.SubBalance(sdSeqD, uint256.NewInt(1000), tracing.BalanceDecreaseSelfdestruct)
		db.SelfDestruct(sdSeqD)
		require.Equal(t, []string{"D=0", "benef=0", "benef=1000"}, sm.writes)
		require.True(t, db.HasSelfDestructed(sdSeqD))
		require.Len(t, db.TransactionLogs(), 1)
	})
	t.Run("self", func(t *testing.T) {
		db, sm := newContract(t, 1000)
		db.SubBalance(sdSeqD, uint256.NewInt(1000), tracing.BalanceDecreaseSelfdestruct)
		db.SelfDestruct(sdSeqD)
		require.Equal(t, []string{"D=0", "D=1000"}, sm.writes)
		require.True(t, db.HasSelfDestructed(sdSeqD))
	})
	t.Run("zero balance", func(t *testing.T) {
		db, sm := newContract(t, 0)
		db.AddBalance(sdSeqBenef, uint256.NewInt(0), tracing.BalanceIncreaseSelfdestruct)
		db.SubBalance(sdSeqD, uint256.NewInt(0), tracing.BalanceDecreaseSelfdestruct)
		db.SelfDestruct(sdSeqD)
		require.Empty(t, sm.writes)
		require.Empty(t, db.TransactionLogs())
	})
}

// TestSelfDestructPreCancunCreditIsPerOpcode: before Cancun the adapter tells
// "beneficiary == this" from the missing AddBalance before SubBalance(this).
// A credit of an earlier SELFDESTRUCT in the same transaction (same amount,
// no value transfer in between, e.g. a later self-destruct through
// DELEGATECALL) must not be taken for this one's.
func TestSelfDestructPreCancunCreditIsPerOpcode(t *testing.T) {
	db, sm := newSDTranslateEnv(t, false, 500)
	amount := uint256.NewInt(500)
	// C self-destructs to the beneficiary
	db.AddBalance(sdSeqBenef, amount, tracing.BalanceIncreaseSelfdestruct)
	db.SubBalance(sdSeqC, amount, tracing.BalanceDecreaseSelfdestruct)
	db.SelfDestruct(sdSeqC)
	// W self-destructs to itself with the same balance
	db.SubBalance(sdSeqW, amount, tracing.BalanceDecreaseSelfdestruct)
	db.SelfDestruct(sdSeqW)
	require.Equal(t, []string{"benef=0", "benef=500", "C=0", "W=1000", "W=0"}, sm.writes)
}

// TestSelfDestructPreCancunZeroBalanceSelfCredit: before Cancun the previous
// base called AddBalance(this, 0) when a zero-balance contract self-destructed
// to itself. That call resets lastAddBalanceAmount, which SelfDestruct then
// compares with the cleared balance (SuicideTxLogMismatchPanic, Upernavik to
// Vanuatu). Without it, an earlier non-zero AddBalance in the same transaction
// makes SelfDestruct panic where the previous base did not.
func TestSelfDestructPreCancunZeroBalanceSelfCredit(t *testing.T) {
	db, sm := newSDTranslateEnvWithPanic(t, false, true, 0)
	// an earlier value transfer in the transaction
	db.AddBalance(sdSeqBenef, uint256.NewInt(5), tracing.BalanceChangeTransfer)
	// W, with a zero balance, self-destructs to itself
	require.NotPanics(t, func() {
		db.SubBalance(sdSeqW, uint256.NewInt(0), tracing.BalanceDecreaseSelfdestruct)
		db.SelfDestruct(sdSeqW)
	})
	require.Equal(t, []string{"benef=0", "benef=5", "W=0"}, sm.writes)
	require.True(t, db.HasSelfDestructed(sdSeqW))
	require.Empty(t, db.TransactionLogs())
}

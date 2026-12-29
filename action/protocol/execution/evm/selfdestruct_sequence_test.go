// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/state"
)

// sdRecordingSM records the writes of the adapter in order. The delta state
// digest of a block is the hash of these writes, so the order and number of
// writes made by SELFDESTRUCT must match the previous base (go-ethereum
// v1.15), whatever StateDB calls go-ethereum makes. writes holds the account
// writes of the named accounts ("C=1000"); all holds every PutState and
// DelState, whatever the key, namespace or type.
type sdRecordingSM struct {
	protocol.StateManager
	names  map[hash.Hash160]string
	on     bool
	writes []string
	all    []string
}

func (r *sdRecordingSM) PutState(s interface{}, opts ...protocol.StateOption) (uint64, error) {
	if r.on {
		cfg, err := protocol.CreateStateConfig(opts...)
		if err != nil {
			return 0, err
		}
		entry := fmt.Sprintf("put %s/%x", cfg.Namespace, cfg.Key)
		if acct, ok := s.(*state.Account); ok && cfg.Namespace == "" {
			if name, ok := r.names[hash.BytesToHash160(cfg.Key)]; ok {
				entry = fmt.Sprintf("%s=%s", name, acct.Balance)
				r.writes = append(r.writes, entry)
			}
		}
		r.all = append(r.all, entry)
	}
	return r.StateManager.PutState(s, opts...)
}

func (r *sdRecordingSM) DelState(opts ...protocol.StateOption) (uint64, error) {
	if r.on {
		cfg, err := protocol.CreateStateConfig(opts...)
		if err != nil {
			return 0, err
		}
		r.all = append(r.all, fmt.Sprintf("del %s/%x", cfg.Namespace, cfg.Key))
	}
	return r.StateManager.DelState(opts...)
}

type sdSeqEnv struct {
	t      *testing.T
	sm     *sdRecordingSM
	db     *StateDBAdapter
	evm    *vm.EVM
	cancun bool
	panic  bool
	origin common.Address
}

var (
	sdSeqOrigin = common.HexToAddress("0x00000000000000000000000000000000000a0001")
	sdSeqBenef  = common.HexToAddress("0x00000000000000000000000000000000000b0001")
	sdSeqC      = common.HexToAddress("0x00000000000000000000000000000000000c0001")
	sdSeqD      = common.HexToAddress("0x00000000000000000000000000000000000c0002")
	sdSeqW      = common.HexToAddress("0x00000000000000000000000000000000000c0003")
	sdSeqLib    = common.HexToAddress("0x00000000000000000000000000000000000c0004")
)

// sdSeqChainConfig is an IoTeX chain config (GreenlandBlock set, as in
// getChainConfig) with every fork up to Shanghai active, and Cancun if asked.
func sdSeqChainConfig(cancun bool) *params.ChainConfig {
	zero, big0 := uint64(0), big.NewInt(0)
	cfg := &params.ChainConfig{
		ChainID: big.NewInt(4689), ConstantinopleBlock: big0, BeringBlock: big0, GreenlandBlock: big0,
		IstanbulBlock: big0, MuirGlacierBlock: big0, BerlinBlock: big0, LondonBlock: big0,
		ArrowGlacierBlock: big0, GrayGlacierBlock: big0, MergeNetsplitBlock: big0, ShanghaiTime: &zero,
	}
	if cancun {
		cfg.CancunTime = &zero
	}
	return cfg
}

func sdSeqAdapterOpts(cancun, mismatchPanic bool) []StateDBAdapterOption {
	opts := []StateDBAdapterOption{NotFixTopicCopyBugOption(), FixSnapshotOrderOption(), RevertLogOption()}
	if cancun {
		opts = append(opts, EnableCancunEVMOption())
	}
	if mismatchPanic {
		opts = append(opts, SuicideTxLogMismatchPanicOption(), PanicUnrecoverableErrorOption())
	}
	return opts
}

// newSDSeqEnv deploys code at the given addresses with the given balances in
// a first transaction, then returns a second transaction in which those
// contracts already exist (EIP-6780 does not delete them).
func newSDSeqEnv(t *testing.T, cancun, mismatchPanic bool, contracts map[common.Address][]byte, balances map[common.Address]int64, tracer *tracing.Hooks) *sdSeqEnv {
	ctrl := gomock.NewController(t)
	mock, err := initMockStateManager(ctrl)
	require.NoError(t, err)
	sm := &sdRecordingSM{StateManager: mock, names: map[hash.Hash160]string{}}
	for addr, name := range map[common.Address]string{sdSeqOrigin: "origin", sdSeqBenef: "benef", sdSeqC: "C", sdSeqD: "D", sdSeqW: "W", sdSeqLib: "lib"} {
		sm.names[hash.BytesToHash160(addr[:])] = name
	}
	setup, err := NewStateDBAdapter(sm, 1, hash.ZeroHash256, sdSeqAdapterOpts(cancun, mismatchPanic)...)
	require.NoError(t, err)
	setup.AddBalance(sdSeqOrigin, uint256.NewInt(1_000_000), tracing.BalanceChangeUnspecified)
	for addr, code := range contracts {
		setup.CreateAccount(addr)
		setup.SetCode(addr, code, tracing.CodeChangeUnspecified)
		if b := balances[addr]; b > 0 {
			setup.AddBalance(addr, uint256.NewInt(uint64(b)), tracing.BalanceChangeUnspecified)
		}
	}
	require.NoError(t, setup.CommitContracts())

	db, err := NewStateDBAdapter(sm, 2, hash.Hash256{1}, sdSeqAdapterOpts(cancun, mismatchPanic)...)
	require.NoError(t, err)
	blockCtx := vm.BlockContext{
		BlockNumber: big.NewInt(100),
		Time:        1_000,
		Random:      &common.Hash{},
		BaseFee:     big.NewInt(0),
		BlobBaseFee: big.NewInt(0),
		CanTransfer: CanTransfer,
		Transfer:    MakeTransfer,
		GetHash:     func(uint64) common.Hash { return common.Hash{} },
	}
	cfg := sdSeqChainConfig(cancun)
	m := vm.NewEVM(blockCtx, db, cfg, vm.Config{Tracer: tracer})
	m.SetTxContext(vm.TxContext{Origin: sdSeqOrigin, GasPrice: uint256.NewInt(0)})
	rules := cfg.Rules(blockCtx.BlockNumber, true, blockCtx.Time)
	db.Prepare(rules, sdSeqOrigin, common.Address{}, nil, vm.ActivePrecompiles(rules), nil)
	return &sdSeqEnv{t: t, sm: sm, db: db, evm: m, cancun: cancun, panic: mismatchPanic, origin: sdSeqOrigin}
}

// call runs a transaction to `to` and returns the account writes of the
// transaction: those made while the EVM runs, then those of CommitContracts at
// the end of the transaction. Writes that are reverted are still listed.
func (e *sdSeqEnv) call(to common.Address, value uint64) ([]string, error) {
	e.sm.on, e.sm.writes = true, nil
	_, _, err := e.evm.Call(e.origin, to, nil, vm.GasBudget{ExecutionGas: 1_000_000}, uint256.NewInt(value))
	require.NoError(e.t, e.db.CommitContracts())
	e.sm.on = false
	return e.sm.writes, err
}

// create runs a contract creation transaction; the new contract is named "C".
func (e *sdSeqEnv) create(init []byte, value uint64) []string {
	addr := crypto.CreateAddress(e.origin, e.db.GetNonce(e.origin))
	e.sm.names[hash.BytesToHash160(addr[:])] = "C"
	e.sm.on, e.sm.writes = true, nil
	_, created, _, err := e.evm.Create(e.origin, init, vm.GasBudget{ExecutionGas: 1_000_000}, uint256.NewInt(value))
	require.NoError(e.t, err)
	require.Equal(e.t, addr, created)
	require.NoError(e.t, e.db.CommitContracts())
	e.sm.on = false
	return e.sm.writes
}

func (e *sdSeqEnv) txLogs() []string {
	name := func(ioAddr string) string {
		a, err := address.FromString(ioAddr)
		require.NoError(e.t, err)
		return e.sm.names[hash.BytesToHash160(a.Bytes())]
	}
	var logs []string
	for _, l := range e.db.TransactionLogs() {
		logs = append(logs, fmt.Sprintf("%s->%s:%s", name(l.Sender), name(l.Recipient), l.Amount))
	}
	return logs
}

func sdSeqSelfdestructTo(benef common.Address) []byte {
	return append(append([]byte{byte(vm.PUSH20)}, benef.Bytes()...), byte(vm.SELFDESTRUCT))
}

var sdSeqSelfdestructSelf = []byte{byte(vm.ADDRESS), byte(vm.SELFDESTRUCT)}

func sdSeqCall(op vm.OpCode, target common.Address, value byte) []byte {
	code := []byte{byte(vm.PUSH1), 0, byte(vm.PUSH1), 0, byte(vm.PUSH1), 0, byte(vm.PUSH1), 0}
	if op == vm.CALL || op == vm.CALLCODE {
		code = append(code, byte(vm.PUSH1), value)
	}
	code = append(append(append(code, byte(vm.PUSH20)), target.Bytes()...), byte(vm.GAS), byte(op), byte(vm.POP))
	return code
}

// TestSelfDestructWriteSequence checks the account writes and transaction
// logs of SELFDESTRUCT, through the real EVM and an IoTeX chain config,
// against those of the node before the go-ethereum v1.17 upgrade (go-ethereum
// v1.15). The expected writes follow the v1.15 call sequence: before Cancun
// AddBalance(beneficiary) then SelfDestruct, which always writes the contract
// with a zero balance; after Cancun SubBalance(this) then
// AddBalance(beneficiary), even when the beneficiary is the contract itself.
// TestSelfDestructDeltaStateDigest in e2etest compares whole blocks with
// digests produced by that node.
func TestSelfDestructWriteSequence(t *testing.T) {
	self, toBenef := sdSeqSelfdestructSelf, sdSeqSelfdestructTo(sdSeqBenef)
	for _, tc := range []struct {
		name          string
		cancun        bool
		mismatchPanic bool
		code          []byte
		balance       int64
		want          []string
		wantLogs      []string
	}{
		{"pre-cancun/existing to benef", false, true, toBenef, 1000, []string{"benef=0", "benef=1000", "C=0"}, []string{"C->benef:1000"}},
		{"pre-cancun/existing zero to benef", false, true, toBenef, 0, []string{"C=0"}, nil},
		{"pre-cancun/existing self", false, false, self, 1000, []string{"C=2000", "C=0"}, nil},
		{"pre-cancun/existing zero self", false, true, self, 0, []string{"C=0"}, nil},
		{"cancun/existing to benef", true, true, toBenef, 1000, []string{"C=0", "benef=0", "benef=1000"}, []string{"C->benef:1000"}},
		{"cancun/existing zero to benef", true, true, toBenef, 0, nil, nil},
		{"cancun/existing self", true, true, self, 1000, []string{"C=0", "C=1000"}, []string{"C->C:1000"}},
		{"cancun/existing zero self", true, true, self, 0, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSDSeqEnv(t, tc.cancun, tc.mismatchPanic, map[common.Address][]byte{sdSeqC: tc.code}, map[common.Address]int64{sdSeqC: tc.balance}, nil)
			writes, err := e.call(sdSeqC, 0)
			require.NoError(t, err)
			require.Equal(t, tc.want, writes)
			require.Equal(t, tc.wantLogs, e.txLogs())
		})
	}

	t.Run("pre-cancun/existing self panics on log mismatch", func(t *testing.T) {
		// the previous base credited the contract itself, so the cleared
		// balance did not match the credit and SuicideTxLogMismatchPanic
		// (Upernavik) panicked
		e := newSDSeqEnv(t, false, true, map[common.Address][]byte{sdSeqC: self}, map[common.Address]int64{sdSeqC: 1000}, nil)
		require.Panics(t, func() { _, _ = e.call(sdSeqC, 0) })
	})

	t.Run("pre-cancun/zero balance self after an earlier transfer", func(t *testing.T) {
		// C forwards its call value, then self-destructs to itself with a zero
		// balance. The previous base called AddBalance(C, 0), which resets the
		// amount SuicideTxLogMismatchPanic compares, so the transaction succeeds.
		code := sdSeqCode(sdSeqCallValue(sdSeqBenef), self)
		e := newSDSeqEnv(t, false, true, map[common.Address][]byte{sdSeqC: code}, nil, nil)
		writes, err := e.call(sdSeqC, 5)
		require.NoError(t, err)
		require.Equal(t, []string{"origin=999995", "C=5", "benef=0", "C=0", "benef=5", "C=0"}, writes)
		require.Equal(t, []string{"origin->C:5", "C->benef:5"}, e.txLogs())
	})

	// the constructor self-destructs; the first writes are the creation and
	// the endowment of 1000
	created := []string{"origin=1000000", "C=0", "C=0", "origin=999000", "C=1000"}
	for _, tc := range []struct {
		name          string
		cancun        bool
		mismatchPanic bool
		init          []byte
		want          []string
		wantLogs      []string
	}{
		{"pre-cancun/constructor to benef", false, true, toBenef, []string{"benef=0", "benef=1000", "C=0"}, []string{"origin->C:1000", "C->benef:1000"}},
		{"pre-cancun/constructor self", false, false, self, []string{"C=2000", "C=0"}, []string{"origin->C:1000"}},
		{"cancun/constructor to benef", true, true, toBenef, []string{"C=0", "benef=0", "benef=1000"}, []string{"origin->C:1000", "C->benef:1000"}},
		{"cancun/constructor self", true, true, self, []string{"C=0", "C=1000"}, []string{"origin->C:1000", "C->C:1000"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSDSeqEnv(t, tc.cancun, tc.mismatchPanic, nil, nil, nil)
			writes := e.create(tc.init, 1000)
			require.Equal(t, append(append([]string{}, created...), tc.want...), writes)
			require.Equal(t, tc.wantLogs, e.txLogs())
		})
	}

	// the caller keeps running after an existing contract self-destructed to
	// itself: the contract's writes come first (calling the fresh beneficiary
	// with value creates it before the transfer)
	sstore := []byte{byte(vm.PUSH1), 1, byte(vm.PUSH1), 1, byte(vm.SSTORE)}
	t.Run("cancun/existing self then caller writes", func(t *testing.T) {
		w := sdSeqCode(sdSeqCall(vm.CALL, sdSeqC, 0), sstore, sdSeqCall(vm.CALL, sdSeqBenef, 3))
		e := newSDSeqEnv(t, true, true, map[common.Address][]byte{sdSeqC: self, sdSeqW: w}, map[common.Address]int64{sdSeqC: 1000, sdSeqW: 100}, nil)
		writes, err := e.call(sdSeqW, 0)
		require.NoError(t, err)
		require.Equal(t, []string{"C=0", "C=1000", "benef=0", "W=97", "benef=3", "W=97"}, writes)
		require.Equal(t, []string{"C->C:1000", "W->benef:3"}, e.txLogs())
	})
	for _, op := range []vm.OpCode{vm.DELEGATECALL, vm.CALLCODE} {
		t.Run("cancun/"+op.String()+" self then caller writes", func(t *testing.T) {
			// SELFDESTRUCT runs in W's context and W's frame continues
			w := sdSeqCode(sdSeqCall(op, sdSeqLib, 0), sstore, sdSeqCall(vm.CALL, sdSeqBenef, 3))
			e := newSDSeqEnv(t, true, true, map[common.Address][]byte{sdSeqLib: self, sdSeqW: w}, map[common.Address]int64{sdSeqW: 100}, nil)
			writes, err := e.call(sdSeqW, 0)
			require.NoError(t, err)
			require.Equal(t, []string{"W=0", "W=100", "benef=0", "W=97", "benef=3", "W=97"}, writes)
			require.Equal(t, []string{"W->W:100", "W->benef:3"}, e.txLogs())
		})
	}
	t.Run("cancun/existing self then value sent to it", func(t *testing.T) {
		w := sdSeqCode(sdSeqCall(vm.CALL, sdSeqC, 0), sdSeqCall(vm.CALL, sdSeqC, 5))
		e := newSDSeqEnv(t, true, true, map[common.Address][]byte{sdSeqC: self, sdSeqW: w}, map[common.Address]int64{sdSeqC: 1000, sdSeqW: 100}, nil)
		writes, err := e.call(sdSeqW, 0)
		require.NoError(t, err)
		// the second call self-destructs C to itself again, with 1005
		require.Equal(t, []string{"C=0", "C=1000", "W=95", "C=1005", "C=0", "C=1005"}, writes)
		require.Equal(t, []string{"C->C:1000", "W->C:5", "C->C:1005"}, e.txLogs())
	})
	t.Run("cancun/two contracts self-destruct in one tx", func(t *testing.T) {
		w := sdSeqCode(sdSeqCall(vm.CALL, sdSeqC, 0), sdSeqCall(vm.CALL, sdSeqD, 0))
		e := newSDSeqEnv(t, true, true, map[common.Address][]byte{sdSeqC: self, sdSeqD: toBenef, sdSeqW: w},
			map[common.Address]int64{sdSeqC: 1000, sdSeqD: 700}, nil)
		writes, err := e.call(sdSeqW, 0)
		require.NoError(t, err)
		require.Equal(t, []string{"C=0", "C=1000", "D=0", "benef=0", "benef=700"}, sdSeqWritesOf(writes, "C", "D", "benef")[:5])
		require.Equal(t, []string{"C->C:1000", "D->benef:700"}, e.txLogs())
	})
	// the caller fails after the self-destruct: the writes are made and then
	// reverted together with the transaction logs
	for _, tail := range []struct {
		name string
		code []byte
	}{
		{"revert", []byte{byte(vm.PUSH1), 0, byte(vm.DUP1), byte(vm.REVERT)}},
		{"invalid opcode", []byte{byte(vm.INVALID)}},
		{"out of gas", []byte{byte(vm.JUMPDEST), byte(vm.PUSH1), 0, byte(vm.JUMP)}},
	} {
		t.Run("cancun/existing self then caller "+tail.name, func(t *testing.T) {
			call := sdSeqCall(vm.CALL, sdSeqC, 0)
			code := append([]byte{}, tail.code...)
			if tail.name == "out of gas" {
				code[2] = byte(len(call)) // jump back to the JUMPDEST
			}
			e := newSDSeqEnv(t, true, true, map[common.Address][]byte{sdSeqC: self, sdSeqW: sdSeqCode(call, code)}, map[common.Address]int64{sdSeqC: 1000}, nil)
			writes, err := e.call(sdSeqW, 0)
			require.Error(t, err)
			require.Equal(t, []string{"C=0", "C=1000"}, sdSeqWritesOf(writes, "C")[:2])
			require.Empty(t, e.txLogs())
			require.Equal(t, uint64(1000), e.db.GetBalance(sdSeqC).Uint64())
		})
	}
	t.Run("cancun/existing self with a tracer", func(t *testing.T) {
		var changes int
		hooks := &tracing.Hooks{OnBalanceChange: func(common.Address, *big.Int, *big.Int, tracing.BalanceChangeReason) { changes++ }}
		e := newSDSeqEnv(t, true, true, map[common.Address][]byte{sdSeqC: self}, map[common.Address]int64{sdSeqC: 1000}, hooks)
		writes, err := e.call(sdSeqC, 0)
		require.NoError(t, err)
		require.Equal(t, []string{"C=0", "C=1000"}, writes)
		require.Equal(t, []string{"C->C:1000"}, e.txLogs())
	})
	t.Run("cancun/nothing leaks into the next transaction", func(t *testing.T) {
		e := newSDSeqEnv(t, true, true, map[common.Address][]byte{sdSeqC: self}, map[common.Address]int64{sdSeqC: 1000}, nil)
		_, err := e.call(sdSeqC, 0)
		require.NoError(t, err)
		e.db.clear()
		e.sm.on, e.sm.writes = true, nil
		e.db.AddBalance(sdSeqBenef, uint256.NewInt(1), tracing.BalanceChangeUnspecified)
		require.NoError(t, e.db.CommitContracts())
		require.Equal(t, []string{"benef=0", "benef=1"}, e.sm.writes)
		require.Empty(t, e.txLogs())
	})
}

// sdSeqCallValue is CALL(target, CALLVALUE) with no data; the result is popped.
func sdSeqCallValue(target common.Address) []byte {
	code := []byte{byte(vm.PUSH1), 0, byte(vm.PUSH1), 0, byte(vm.PUSH1), 0, byte(vm.PUSH1), 0, byte(vm.CALLVALUE), byte(vm.PUSH20)}
	return append(append(code, target.Bytes()...), byte(vm.GAS), byte(vm.CALL), byte(vm.POP))
}

func sdSeqCode(parts ...[]byte) []byte {
	var code []byte
	for _, p := range parts {
		code = append(code, p...)
	}
	return append(code, byte(vm.STOP))
}

// sdSeqWritesOf returns the writes of the named accounts.
func sdSeqWritesOf(writes []string, names ...string) []string {
	var out []string
	for _, w := range writes {
		for _, n := range names {
			if strings.HasPrefix(w, n+"=") {
				out = append(out, w)
				break
			}
		}
	}
	return out
}

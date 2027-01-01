// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"go/ast"
	"go/parser"
	"go/token"
	"math/big"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"
)

// The write of an existing contract that self-destructs to itself after
// Cancun is deferred to the next adapter call (flushSelfDestructToSelf). A
// method that writes the working set or the transaction logs, or takes or
// reverts a snapshot, without writing the pending pair first would put the
// writes in a different order than the previous base, and nodes would reject
// each other's blocks. TestSelfDestructFlushClassification makes every
// exported method of StateDBAdapter be classified here, and every exported
// method of a type that embeds it call the embedded method first (or be
// listed in sdWrapperExceptions); a new method fails the test until then.

// sdFlushingMethods write the pending pair before anything else. Each entry
// calls the method (snap is a snapshot taken before the self-destruct); the
// test checks that the pair is the first write.
var sdFlushingMethods = map[string]func(t *testing.T, db *StateDBAdapter, snap int){
	"AddBalance": func(_ *testing.T, db *StateDBAdapter, _ int) {
		db.AddBalance(sdSeqBenef, uint256.NewInt(1), tracing.BalanceChangeTransfer)
	},
	"SubBalance": func(_ *testing.T, db *StateDBAdapter, _ int) {
		db.SubBalance(sdSeqOrigin, uint256.NewInt(1), tracing.BalanceChangeTransfer)
	},
	"SetNonce": func(_ *testing.T, db *StateDBAdapter, _ int) {
		db.SetNonce(sdSeqOrigin, 1, tracing.NonceChangeUnspecified)
	},
	"SetState": func(_ *testing.T, db *StateDBAdapter, _ int) { db.SetState(sdSeqC, common.Hash{1}, common.Hash{2}) },
	"SetCode": func(_ *testing.T, db *StateDBAdapter, _ int) {
		db.SetCode(sdSeqD, []byte{1}, tracing.CodeChangeUnspecified)
	},
	"CreateAccount":  func(_ *testing.T, db *StateDBAdapter, _ int) { db.CreateAccount(sdSeqD) },
	"CreateContract": func(_ *testing.T, db *StateDBAdapter, _ int) { db.CreateContract(sdSeqD) },
	"AddInContractTransferLog": func(_ *testing.T, db *StateDBAdapter, _ int) {
		db.AddInContractTransferLog(sdSeqW, sdSeqBenef, big.NewInt(1))
	},
	"IsNewContract":    func(_ *testing.T, db *StateDBAdapter, _ int) { db.IsNewContract(sdSeqW) },
	"SelfDestruct":     func(_ *testing.T, db *StateDBAdapter, _ int) { db.SelfDestruct(sdSeqD) },
	"Snapshot":         func(_ *testing.T, db *StateDBAdapter, _ int) { db.Snapshot() },
	"RevertToSnapshot": func(_ *testing.T, db *StateDBAdapter, snap int) { db.RevertToSnapshot(snap) },
	"Finalise":         func(_ *testing.T, db *StateDBAdapter, _ int) { db.Finalise(params.Rules{}) },
	"CommitContracts":  func(t *testing.T, db *StateDBAdapter, _ int) { require.NoError(t, db.CommitContracts()) },
	// writes code through SetCode, before which it only reads
	"ApplyPendingDelegations": func(_ *testing.T, db *StateDBAdapter, _ int) {
		db.SetPendingDelegation(sdSeqD, sdSeqW)
		db.ApplyPendingDelegations()
	},
}

// sdNonFlushingMethods neither write the working set or the transaction
// logs nor take or revert a snapshot. Each entry gives the reason and a call;
// the test checks that the call makes no PutState or DelState at all, adds no
// transaction log, and leaves the pending pair to the next flushing method.
var sdNonFlushingMethods = map[string]struct {
	reason string
	call   func(db *StateDBAdapter) // required
}{
	"GetBalance":                {"read; the pending pair leaves the balance unchanged", func(db *StateDBAdapter) { db.GetBalance(sdSeqC) }},
	"GetNonce":                  {"read", func(db *StateDBAdapter) { db.GetNonce(sdSeqC) }},
	"GetCode":                   {"read", func(db *StateDBAdapter) { db.GetCode(sdSeqC) }},
	"GetCodeHash":               {"read", func(db *StateDBAdapter) { db.GetCodeHash(sdSeqC) }},
	"GetCodeSize":               {"read", func(db *StateDBAdapter) { db.GetCodeSize(sdSeqC) }},
	"GetState":                  {"read", func(db *StateDBAdapter) { db.GetState(sdSeqC, common.Hash{1}) }},
	"GetCommittedState":         {"read", func(db *StateDBAdapter) { db.GetCommittedState(sdSeqC, common.Hash{1}) }},
	"GetStateAndCommittedState": {"read", func(db *StateDBAdapter) { db.GetStateAndCommittedState(sdSeqC, common.Hash{1}) }},
	"GetStorageRoot":            {"read", func(db *StateDBAdapter) { db.GetStorageRoot(sdSeqC) }},
	"ForEachStorage": {"read", func(db *StateDBAdapter) {
		_ = db.ForEachStorage(sdSeqC, func(common.Hash, common.Hash) bool { return true })
	}},
	"Exist":                  {"read; the account exists before and after the pair", func(db *StateDBAdapter) { db.Exist(sdSeqC) }},
	"Empty":                  {"read; the balance is unchanged by the pair", func(db *StateDBAdapter) { db.Empty(sdSeqC) }},
	"IsNewAccount":           {"read", func(db *StateDBAdapter) { db.IsNewAccount(sdSeqC) }},
	"HasSelfDestructed":      {"read", func(db *StateDBAdapter) { db.HasSelfDestructed(sdSeqC) }},
	"GetRefund":              {"read", func(db *StateDBAdapter) { db.GetRefund() }},
	"GetTransientState":      {"read", func(db *StateDBAdapter) { db.GetTransientState(sdSeqC, common.Hash{1}) }},
	"GetPendingDelegation":   {"read", func(db *StateDBAdapter) { db.GetPendingDelegation(sdSeqC) }},
	"AddressInAccessList":    {"read", func(db *StateDBAdapter) { db.AddressInAccessList(sdSeqC) }},
	"SlotInAccessList":       {"read", func(db *StateDBAdapter) { db.SlotInAccessList(sdSeqC, common.Hash{1}) }},
	"Logs":                   {"read", func(db *StateDBAdapter) { db.Logs() }},
	"TransactionLogs":        {"read", func(db *StateDBAdapter) { db.TransactionLogs() }},
	"Error":                  {"read", func(db *StateDBAdapter) { _ = db.Error() }},
	"StateReader":            {"returns the state reader", func(db *StateDBAdapter) { db.StateReader() }},
	"Witness":                {"no-op", func(db *StateDBAdapter) { db.Witness() }},
	"Touch":                  {"no-op", func(db *StateDBAdapter) { db.Touch(sdSeqC) }},
	"SetTxContext":           {"no-op", func(db *StateDBAdapter) { db.SetTxContext(common.Hash{}, 0, 0) }},
	"AddRefund":              {"refund counter only", func(db *StateDBAdapter) { db.AddRefund(1) }},
	"SubRefund":              {"refund counter only", func(db *StateDBAdapter) { db.AddRefund(1); db.SubRefund(1) }},
	"AddLog":                 {"EVM logs, a list separate from the transaction logs", func(db *StateDBAdapter) { db.AddLog(&types.Log{Address: sdSeqW}) }},
	"SetTransientState":      {"transient storage and its revert journal; RevertToSnapshot writes the pair before undoing it", func(db *StateDBAdapter) { db.SetTransientState(sdSeqC, common.Hash{1}, common.Hash{2}) }},
	"ClearTransientStorage":  {"transient storage only", func(db *StateDBAdapter) { db.ClearTransientStorage() }},
	"SetPendingDelegation":   {"pending delegation map and its revert journal; written later by ApplyPendingDelegations", func(db *StateDBAdapter) { db.SetPendingDelegation(sdSeqD, sdSeqW) }},
	"AddPreimage":            {"preimage map and its revert journal; written in CommitContracts after the flush", func(db *StateDBAdapter) { db.AddPreimage(common.Hash{1}, []byte{1}) }},
	"AddAddressToAccessList": {"access list and its revert journal", func(db *StateDBAdapter) { db.AddAddressToAccessList(sdSeqD) }},
	"AddSlotToAccessList":    {"access list and its revert journal", func(db *StateDBAdapter) { db.AddSlotToAccessList(sdSeqD, common.Hash{1}) }},
	"Prepare": {"access list at the start of a transaction", func(db *StateDBAdapter) {
		db.Prepare(params.Rules{}, sdSeqOrigin, common.Address{}, nil, nil, nil)
	}},
}

// sdWrapperExceptions lists the exported methods of types embedding the
// adapter that do not start by calling the embedded method, with the reason.
var sdWrapperExceptions = map[string]string{
	"ErigonStateDBAdapterDryrun.GetCode":     "reads code from the Erigon state; writes nothing",
	"ErigonStateDBAdapterDryrun.GetCodeHash": "reads code from the Erigon state; writes nothing",
	"ErigonStateDBAdapterDryrun.GetCodeSize": "reads code from the Erigon state; writes nothing",
}

type sdMethod struct {
	recv string // receiver type, pointer or value
	decl *ast.FuncDecl
}

// sdAdapterSource parses this package (without tests) and returns the
// exported methods of StateDBAdapter and of every struct type embedding it,
// directly or through another such type, and the embedded type of each.
func sdAdapterSource(t *testing.T) ([]sdMethod, map[string]string) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	var parsed []*ast.File
	for _, f := range files {
		if !strings.HasSuffix(f, "_test.go") {
			file, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
			require.NoError(t, err)
			parsed = append(parsed, file)
		}
	}
	typeName := func(e ast.Expr) string {
		if star, ok := e.(*ast.StarExpr); ok {
			e = star.X
		}
		if id, ok := e.(*ast.Ident); ok {
			return id.Name
		}
		return ""
	}
	embeds := map[string]string{"StateDBAdapter": ""}
	for changed := true; changed; {
		changed = false
		for _, file := range parsed {
			ast.Inspect(file, func(n ast.Node) bool {
				ts, ok := n.(*ast.TypeSpec)
				if !ok {
					return true
				}
				st, ok := ts.Type.(*ast.StructType)
				if _, done := embeds[ts.Name.Name]; !ok || done {
					return true
				}
				for _, f := range st.Fields.List {
					if _, isAdapter := embeds[typeName(f.Type)]; len(f.Names) == 0 && isAdapter {
						embeds[ts.Name.Name], changed = typeName(f.Type), true
					}
				}
				return true
			})
		}
	}
	var methods []sdMethod
	for _, file := range parsed {
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || !fn.Name.IsExported() {
				continue
			}
			if recv := typeName(fn.Recv.List[0].Type); recv != "" {
				if _, ok := embeds[recv]; ok {
					methods = append(methods, sdMethod{recv, fn})
				}
			}
		}
	}
	sort.Slice(methods, func(i, j int) bool {
		return methods[i].recv+"."+methods[i].decl.Name.Name < methods[j].recv+"."+methods[j].decl.Name.Name
	})
	return methods, embeds
}

// sdCallsEmbeddedFirst reports whether the first statement of fn is a call
// of the method of the same name on the embedded field.
func sdCallsEmbeddedFirst(fn *ast.FuncDecl, embedded string) bool {
	if fn.Body == nil || len(fn.Body.List) == 0 {
		return false
	}
	var call ast.Expr
	switch s := fn.Body.List[0].(type) {
	case *ast.ExprStmt:
		call = s.X
	case *ast.ReturnStmt:
		if len(s.Results) == 1 {
			call = s.Results[0]
		}
	case *ast.AssignStmt:
		if len(s.Rhs) == 1 {
			call = s.Rhs[0]
		}
	}
	c, ok := call.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := c.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != fn.Name.Name {
		return false
	}
	field, ok := sel.X.(*ast.SelectorExpr)
	return ok && field.Sel.Name == embedded
}

func TestSelfDestructFlushClassification(t *testing.T) {
	r := require.New(t)
	for name := range sdFlushingMethods {
		_, dup := sdNonFlushingMethods[name]
		r.False(dup, "%s is in both lists", name)
	}
	for name, m := range sdNonFlushingMethods {
		r.NotEmpty(m.reason, name)
		r.NotNil(m.call, "%s needs a call", name)
	}

	methods, embeds := sdAdapterSource(t)
	declared := map[string]bool{}
	for _, m := range methods {
		name := m.recv + "." + m.decl.Name.Name
		if m.recv == "StateDBAdapter" {
			declared[m.decl.Name.Name] = true
			_, flushes := sdFlushingMethods[m.decl.Name.Name]
			_, other := sdNonFlushingMethods[m.decl.Name.Name]
			r.True(flushes || other, "%s is not classified: add it to sdFlushingMethods (and call flushSelfDestructToSelf first) or to sdNonFlushingMethods with the reason", name)
			continue
		}
		// a wrapper must call the embedded method first, so that the pair
		// is written before the wrapper does anything
		if _, ok := sdWrapperExceptions[name]; !ok {
			r.True(sdCallsEmbeddedFirst(m.decl, embeds[m.recv]), "%s must call %s.%s as its first statement, or be listed in sdWrapperExceptions", name, embeds[m.recv], m.decl.Name.Name)
		}
	}
	for name := range sdFlushingMethods {
		r.True(declared[name], "stale entry %s", name)
	}
	for name := range sdNonFlushingMethods {
		r.True(declared[name], "stale entry %s", name)
	}
	ifc := reflect.TypeOf((*vm.StateDB)(nil)).Elem()
	for i := 0; i < ifc.NumMethod(); i++ {
		r.True(declared[ifc.Method(i).Name], "vm.StateDB.%s is not declared on StateDBAdapter", ifc.Method(i).Name)
	}

	for name, call := range sdFlushingMethods {
		t.Run("flushes/"+name, func(t *testing.T) {
			db, sm := newSDTranslateEnv(t, true, 1000)
			snap := db.Snapshot()
			require.False(t, db.IsNewContract(sdSeqC))
			require.Empty(t, sm.all)
			call(t, db, snap)
			require.GreaterOrEqual(t, len(sm.all), 2)
			require.Equal(t, []string{"C=0", "C=1000"}, sm.all[:2], "the pair must be the first writes")
			logs := db.TransactionLogs()
			if name == "RevertToSnapshot" {
				// written, then reverted with its log
				require.Empty(t, logs)
			} else {
				require.NotEmpty(t, logs)
				require.Equal(t, sdSeqIoAddr(sdSeqC), logs[0].Sender, "the pair's log must be the first log")
				require.Equal(t, sdSeqIoAddr(sdSeqC), logs[0].Recipient)
				require.Equal(t, "1000", logs[0].Amount.String())
			}
			require.Equal(t, uint64(1000), db.GetBalance(sdSeqC).Uint64())
		})
	}
	for name, m := range sdNonFlushingMethods {
		t.Run("does not flush/"+name, func(t *testing.T) {
			db, sm := newSDTranslateEnv(t, true, 1000)
			require.False(t, db.IsNewContract(sdSeqC))
			m.call(db)
			require.Empty(t, sm.all, "%s wrote the working set", name)
			require.Empty(t, db.TransactionLogs(), "%s added a transaction log", name)
			// the pair is still pending and written by the next flushing call
			require.NoError(t, db.CommitContracts())
			require.Equal(t, []string{"C=0", "C=1000"}, sm.all[:2])
		})
	}
}

func sdSeqIoAddr(addr common.Address) string {
	a, _ := address.FromBytes(addr.Bytes())
	return a.String()
}

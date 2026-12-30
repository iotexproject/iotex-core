package evm

import (
	"context"
	"math/big"
	"sort"
	"time"

	erigonchain "github.com/erigontech/erigon-lib/chain"
	libcommon "github.com/erigontech/erigon-lib/common"
	erigonstate "github.com/erigontech/erigon/core/state"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	"github.com/iotexproject/go-pkgs/hash"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/systemcontracts"
)

var _ vm.StateDB = (*ErigonStateDBAdapter)(nil)

type incarnationChange struct {
	addr libcommon.Address
	prev uint64
}

type incarnationSnap struct {
	id         int
	journalLen int
}

// ErigonStateDBAdapter is an adapter for persisted both in erigon intra block state and statedb
// reads are based on statedb
type ErigonStateDBAdapter struct {
	*StateDBAdapter
	intra              *erigonstate.IntraBlockState
	incarnationJournal []incarnationChange
	incarnationSnaps   []incarnationSnap
}

// ErigonStateDBAdapterDryrun is an adapter for simulation
// reads are based on erigon intra block state, writes not persisted
type ErigonStateDBAdapterDryrun struct {
	*ErigonStateDBAdapter
}

// NewErigonStateDBAdapter creates a new ErigonStateDBAdapter
func NewErigonStateDBAdapter(adapter *StateDBAdapter,
	intra *erigonstate.IntraBlockState,
) *ErigonStateDBAdapter {
	adapter.newContract = func(addr hash.Hash160, account *state.Account) (Contract, error) {
		return newContractAdapter(addr, account, adapter.sm, intra, adapter.asyncContractTrie, adapter.correctPrestateForAbsentKeys)
	}
	a := &ErigonStateDBAdapter{
		StateDBAdapter: adapter,
		intra:          intra,
	}
	// Post-Atlantic (EnableHegotaPQ), bump Erigon incarnation 0 -> 1 before
	// writing non-empty code on an in-place upgraded EOA so archive PlainState
	// readers preserve delegated code and storage, and journal the change so
	// RevertToSnapshot restores incarnation alongside code and storage.
	adapter.onSetCode = func(evmAddr common.Address, code []byte) {
		if !adapter.enableHegotaPQ || len(code) == 0 {
			return
		}
		addr := libcommon.Address(evmAddr)
		if systemcontracts.IsSystemContractAddress(addr) {
			return
		}
		if prev := intra.GetIncarnation(addr); prev == 0 {
			a.incarnationJournal = append(a.incarnationJournal, incarnationChange{addr: addr, prev: prev})
			intra.SetIncarnation(addr, 1)
		}
	}
	return a
}

// NewErigonStateDBAdapterDryrun creates a new ErigonStateDBAdapterDryrun
func NewErigonStateDBAdapterDryrun(adapter *StateDBAdapter,
	intra *erigonstate.IntraBlockState,
) *ErigonStateDBAdapterDryrun {
	a := NewErigonStateDBAdapter(adapter, intra)
	adapter.newContract = func(addr hash.Hash160, account *state.Account) (Contract, error) {
		return newContractErigon(addr, account, intra, adapter.sm)
	}
	return &ErigonStateDBAdapterDryrun{
		ErigonStateDBAdapter: a,
	}
}

// SubBalance subtracts the balance of the given address by the given value
func (s *ErigonStateDBAdapter) SubBalance(evmAddr common.Address, v *uint256.Int, r tracing.BalanceChangeReason) uint256.Int {
	return s.StateDBAdapter.SubBalance(evmAddr, v, r)
	// balance updates for erigon will be done in statedb
}

// AddBalance adds the balance of the given address by the given value
func (s *ErigonStateDBAdapter) AddBalance(evmAddr common.Address, v *uint256.Int, r tracing.BalanceChangeReason) uint256.Int {
	return s.StateDBAdapter.AddBalance(evmAddr, v, r)
	// balance updates for erigon will be done in statedb
}

// SetCode set the code of the given address
func (s *ErigonStateDBAdapter) SetCode(evmAddr common.Address, c []byte, r tracing.CodeChangeReason) []byte {
	return s.StateDBAdapter.SetCode(evmAddr, c, r)
	// code updates for erigon will be done by Contract
}

// SetState set the state of the given address
func (s *ErigonStateDBAdapter) SetState(evmAddr common.Address, k common.Hash, v common.Hash) common.Hash {
	return s.StateDBAdapter.SetState(evmAddr, k, v)
	// state updates for erigon will be done by Contract
}

// CommitContracts commits the contracts to the state database
func (s *ErigonStateDBAdapter) CommitContracts() error {
	return s.StateDBAdapter.CommitContracts()
}

// RevertToSnapshot reverts the state database to the given snapshot
func (s *ErigonStateDBAdapter) RevertToSnapshot(sn int) {
	s.StateDBAdapter.RevertToSnapshot(sn)
	n := len(s.incarnationSnaps)
	if n == 0 {
		return
	}
	idx := n - 1
	if s.incarnationSnaps[idx].id != sn {
		idx = sort.Search(n, func(i int) bool {
			return s.incarnationSnaps[i].id >= sn
		})
		if idx >= n || s.incarnationSnaps[idx].id != sn {
			return
		}
	}
	target := s.incarnationSnaps[idx].journalLen
	for i := len(s.incarnationJournal) - 1; i >= target; i-- {
		ch := s.incarnationJournal[i]
		s.intra.SetIncarnation(ch.addr, ch.prev)
	}
	s.incarnationJournal = s.incarnationJournal[:target]
	if s.fixRevertSnapshot {
		s.incarnationSnaps = s.incarnationSnaps[:idx+1]
	} else {
		s.incarnationSnaps = s.incarnationSnaps[:idx]
	}
}

func (s *ErigonStateDBAdapter) clear() {
	s.StateDBAdapter.clear()
	s.incarnationJournal = nil
	s.incarnationSnaps = nil
}

// Snapshot creates a snapshot of the state database
func (s *ErigonStateDBAdapter) Snapshot() int {
	sn := s.StateDBAdapter.Snapshot()
	if !s.enableHegotaPQ {
		return sn
	}
	jLen := len(s.incarnationJournal)
	if n := len(s.incarnationSnaps); n > 0 && s.incarnationSnaps[n-1].id == sn {
		s.incarnationSnaps[n-1].journalLen = jLen
		return sn
	}
	s.incarnationSnaps = append(s.incarnationSnaps, incarnationSnap{
		id:         sn,
		journalLen: jLen,
	})
	return sn
}

// AddLog adds a log to the state database
func (s *ErigonStateDBAdapter) AddLog(l *types.Log) {
	s.StateDBAdapter.AddLog(l)
}

// AddPreimage adds a preimage to the state database
func (s *ErigonStateDBAdapter) AddPreimage(k common.Hash, v []byte) {
	s.StateDBAdapter.AddPreimage(k, v)
}

// CreateAccount creates a new account in the state database
func (s *ErigonStateDBAdapter) CreateAccount(evmAddr common.Address) {
	s.StateDBAdapter.CreateAccount(evmAddr)
	// Internal storage contracts exist only in Erigon; preserve them when the
	// primary DB creates an account at the same address.
	if !systemcontracts.IsSystemContractAddress(libcommon.Address(evmAddr)) {
		s.intra.CreateAccount(libcommon.Address(evmAddr), true)
	}
}

// SetNonce sets the nonce of the given address
func (s *ErigonStateDBAdapter) SetNonce(evmAddr common.Address, n uint64, r tracing.NonceChangeReason) {
	s.StateDBAdapter.SetNonce(evmAddr, n, r)
	// nonce updates for erigon will be done in statedb
}

// AddRefund adds the refund of the given address
func (s *ErigonStateDBAdapter) AddRefund(r uint64) {
	s.StateDBAdapter.AddRefund(r)
	s.intra.AddRefund(r)
}

// SubRefund subtracts the refund of the given address
func (s *ErigonStateDBAdapter) SubRefund(r uint64) {
	s.StateDBAdapter.SubRefund(r)
	s.intra.SubRefund(r)
}

// SelfDestruct marks the given address for self-destruction
func (s *ErigonStateDBAdapter) SelfDestruct(evmAddr common.Address) {
	s.StateDBAdapter.SelfDestruct(evmAddr)
	if !systemcontracts.IsSystemContractAddress(libcommon.Address(evmAddr)) {
		s.intra.Selfdestruct(libcommon.Address(evmAddr))
	}
}

// AddAddressToAccessList adds the given address to the access list
func (s *ErigonStateDBAdapter) AddAddressToAccessList(addr common.Address) {
	s.StateDBAdapter.AddAddressToAccessList(addr)
	s.intra.AddAddressToAccessList(libcommon.Address(addr))
}

// AddSlotToAccessList adds the given slot to the access list
func (s *ErigonStateDBAdapter) AddSlotToAccessList(addr common.Address, slot common.Hash) {
	s.StateDBAdapter.AddSlotToAccessList(addr, slot)
	s.intra.AddSlotToAccessList(libcommon.Address(addr), libcommon.Hash(slot))
}

// Prepare prepares the state database
func (s *ErigonStateDBAdapter) Prepare(rules params.Rules, sender, coinbase common.Address, dest *common.Address, precompiles []common.Address, txAccesses types.AccessList) {
	s.StateDBAdapter.Prepare(rules, sender, coinbase, dest, precompiles, txAccesses)
	// State-manager snapshots can precede this call (notably MigrateStake's
	// withdrawal). Replacing intra's access list would invalidate their journal.
	// Only system-contract gas uses this list; user EVM gas uses the adapter's
	// per-execution list above. System calls run with unlimited gas.
	if rules.IsBerlin {
		s.intra.AddAddressToAccessList(libcommon.Address(sender))
		if dest != nil {
			s.intra.AddAddressToAccessList(libcommon.Address(*dest))
		}
		for _, addr := range precompiles {
			s.intra.AddAddressToAccessList(libcommon.Address(addr))
		}
		for _, access := range txAccesses {
			s.intra.AddAddressToAccessList(libcommon.Address(access.Address))
			for _, slot := range access.StorageKeys {
				s.intra.AddSlotToAccessList(libcommon.Address(access.Address), libcommon.Hash(slot))
			}
		}
		if rules.IsShanghai {
			s.intra.AddAddressToAccessList(libcommon.Address(coinbase))
		}
	}
	if rules.IsPrague && dest != nil {
		if delegated, ok := s.intra.GetDelegatedDesignation(libcommon.Address(*dest)); ok {
			s.intra.AddAddressToAccessList(delegated)
		}
	}
	// User transient storage belongs to the fresh StateDBAdapter. Erigon's
	// transient storage is reset by the store after FinalizeTx, when resetting
	// it cannot invalidate an outstanding state-manager snapshot.
}

// GetCode gets the code saved in hash
func (stateDB *ErigonStateDBAdapterDryrun) GetCode(evmAddr common.Address) []byte {
	return stateDB.intra.GetCode(libcommon.Address(evmAddr))
}

// GetCodeSize gets the code size saved in hash
func (stateDB *ErigonStateDBAdapterDryrun) GetCodeSize(evmAddr common.Address) int {
	code := stateDB.intra.GetCodeSize(libcommon.Address(evmAddr))
	log.T(stateDB.ctx).Debug("Called GetCodeSize.", log.Hex("addrHash", evmAddr[:]))
	return code
}

// GetCodeHash gets the code hash saved in hash
func (stateDB *ErigonStateDBAdapterDryrun) GetCodeHash(evmAddr common.Address) common.Hash {
	codeHash := stateDB.intra.GetCodeHash(libcommon.Address(evmAddr))
	return common.Hash(codeHash)
}

// NewErigonRules creates a new Erigon rules
func NewErigonRules(chainID *big.Int, rules *params.Rules) *erigonchain.Rules {
	return &erigonchain.Rules{
		ChainID:            chainID,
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

// NewChainConfig creates a new chain config
func NewChainConfig(ctx context.Context) (*params.ChainConfig, error) {
	blkCtx := protocol.MustGetBlockCtx(ctx)
	g := genesis.MustExtractGenesisContext(ctx)
	bcCtx := protocol.MustGetBlockchainCtx(ctx)
	return getChainConfig(g.Blockchain, blkCtx.BlockHeight, bcCtx.EvmNetworkID, func(height uint64) (*time.Time, error) {
		return blockHeightToTime(ctx, height)
	})
}

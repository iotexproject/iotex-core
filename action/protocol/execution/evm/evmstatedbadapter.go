// Copyright (c) 2024 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"math/big"
	"sort"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	ethbal "github.com/ethereum/go-ethereum/core/types/bal"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/db/trie"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/state"
)

type (
	// deleteAccount records the account/contract to be deleted
	deleteAccount map[common.Address]struct{}

	// createdAccount contains new accounts created in this tx
	createdAccount map[common.Address]struct{}

	// contractMap records the contracts being changed
	contractMap map[common.Address]Contract

	// preimageMap records the preimage of hash reported by VM
	preimageMap map[common.Hash]protocol.SerializableBytes

	// StateDBAdapter represents the state db adapter for evm to access iotx blockchain
	StateDBAdapter struct {
		ctx                        context.Context
		sm                         protocol.StateManager
		logs                       []*action.Log
		transactionLogs            []*action.TransactionLog
		err                        error
		blockHeight                uint64
		executionHash              hash.Hash256
		lastAddBalanceAddr         string
		lastAddBalanceAmount       *big.Int
		lastAddBalanceReason       tracing.BalanceChangeReason
		pendingSelfDestructFrom    string
		pendingSelfDestructAmount  *big.Int
		tentativeSelfDestructIdx   int
		tentativeSelfDestructAddr  common.Address
		refund                     uint64
		refundSnapshot             map[int]uint64
		snapshotJournal            mutationJournal
		contractJournal            mutationJournal
		selfDestructJournal        mutationJournal
		preimageJournal            mutationJournal
		createdAccountJournal      mutationJournal
		contractChanges            map[common.Address]struct{}
		lastContractSnapshot       contractMap
		cachedContract             contractMap
		cachedContractSnapshots    map[int]contractMap      // legacy unsorted snapshots
		contractSnapshot           map[int]*journalRevision // snapshots of contracts
		revertedSnapshots          map[int]struct{}
		selfDestructed             deleteAccount            // account/contract calling SelfDestruct
		selfDestructedSnapshot     map[int]*journalRevision // snapshots of SelfDestruct accounts
		preimages                  preimageMap
		preimageSnapshot           map[int]*journalRevision
		accessList                 *accessList // per-transaction access list
		accessListSnapshot         map[int]*journalRevision
		transientStorage           transientStorage // Transient storage
		transientStorageSnapshot   map[int]*journalRevision
		pendingDelegations         map[common.Address]common.Address // EIP-7851 pending delegations
		createdAccount             createdAccount
		createdAccountSnapshot     map[int]*journalRevision
		logsSnapshot               map[int]int // logs is an array, save len(logs) at time of snapshot suffices
		txLogsSnapshot             map[int]int
		newContract                func(addr hash.Hash160, account *state.Account) (Contract, error)
		onSetCode                  func(addr common.Address, code []byte)
		notFixTopicCopyBug         bool
		asyncContractTrie          bool
		disableSortCachedContracts bool
		useConfirmedNonce          bool
		legacyNonceAccount         bool
		fixSnapshotOrder           bool
		revertLog                  bool
		manualCorrectGasRefund     bool
		suicideTxLogMismatchPanic  bool
		zeroNonceForFreshAccount   bool
		panicUnrecoverableError    bool
		enableCancun               bool
		enableHegotaPQ             bool
		fixRevertSnapshot          bool
		fixInContractTransferTopic bool
		// ignoreBalanceChangeTouchAccount indicates whether to ignore balance change touch account
		ignoreBalanceChangeTouchAccount bool
		// skipWriteCleanContract indicates whether to skip writing back read-only
		// contracts in CommitContracts; when true, only contracts with dirty state
		// or code are committed and written back to the state trie
		skipWriteCleanContract bool
		// correctPrestateForAbsentKeys, when true, records storage slots observed
		// absent in the pre-tx trie in a dedicated `missing` map on the contract,
		// and returns trie.ErrNotExist from GetCommittedState for those slots.
		// This corrects a long-standing EIP-2200 non-conformance where the
		// contract-level committed[] cache would be populated with the
		// post-mutation value from a later intra-tx GetState, causing SSTORE
		// dynamic gas to be miscomputed as SSTORE_RESET on dirty in-place writes.
		correctPrestateForAbsentKeys bool
	}
)

// StateDBAdapterOption set StateDBAdapter construction param
type StateDBAdapterOption func(*StateDBAdapter) error

// DisableSortCachedContractsOption set disable sort cached contracts as true
func DisableSortCachedContractsOption() StateDBAdapterOption {
	return func(adapter *StateDBAdapter) error {
		adapter.disableSortCachedContracts = true
		return nil
	}
}

// NotFixTopicCopyBugOption set notFixTopicCopyBug as true
func NotFixTopicCopyBugOption() StateDBAdapterOption {
	return func(adapter *StateDBAdapter) error {
		adapter.notFixTopicCopyBug = true
		return nil
	}
}

// AsyncContractTrieOption set asyncContractTrie as true
func AsyncContractTrieOption() StateDBAdapterOption {
	return func(adapter *StateDBAdapter) error {
		adapter.asyncContractTrie = true
		return nil
	}
}

// UseConfirmedNonceOption set usePendingNonce as true
func UseConfirmedNonceOption() StateDBAdapterOption {
	return func(adapter *StateDBAdapter) error {
		adapter.useConfirmedNonce = true
		return nil
	}
}

// EnableHegotaPQOption marks the adapter as running at or after the Atlantic
// (Hegota PQ) fork height.
func EnableHegotaPQOption() StateDBAdapterOption {
	return func(adapter *StateDBAdapter) error {
		adapter.enableHegotaPQ = true
		return nil
	}
}

// LegacyNonceAccountOption set legacyNonceAccount as true
func LegacyNonceAccountOption() StateDBAdapterOption {
	return func(adapter *StateDBAdapter) error {
		adapter.legacyNonceAccount = true
		return nil
	}
}

// FixSnapshotOrderOption set fixSnapshotOrder as true
func FixSnapshotOrderOption() StateDBAdapterOption {
	return func(adapter *StateDBAdapter) error {
		adapter.fixSnapshotOrder = true
		return nil
	}
}

// RevertLogOption set revertLog as true
func RevertLogOption() StateDBAdapterOption {
	return func(adapter *StateDBAdapter) error {
		adapter.revertLog = true
		return nil
	}
}

// ManualCorrectGasRefundOption set manualCorrectGasRefund as true
func ManualCorrectGasRefundOption() StateDBAdapterOption {
	return func(adapter *StateDBAdapter) error {
		// before London EVM activation (at Okhotsk height), in certain cases dynamicGas
		// has caused gas refund to change, which needs to be manually adjusted after
		// the tx is reverted. After Okhotsk height, it is fixed inside RevertToSnapshot()
		adapter.manualCorrectGasRefund = true
		return nil
	}
}

// SuicideTxLogMismatchPanicOption set suicideTxLogMismatchPanic as true
func SuicideTxLogMismatchPanicOption() StateDBAdapterOption {
	return func(adapter *StateDBAdapter) error {
		adapter.suicideTxLogMismatchPanic = true
		return nil
	}
}

// FixInContractTransferTopicOption drops reserved-topic logs with an unexpected
// topic count uniformly instead of special-casing them.
func FixInContractTransferTopicOption() StateDBAdapterOption {
	return func(adapter *StateDBAdapter) error {
		adapter.fixInContractTransferTopic = true
		return nil
	}
}

// ZeroNonceForFreshAccountOption set zeroNonceForFreshAccount as true
func ZeroNonceForFreshAccountOption() StateDBAdapterOption {
	return func(adapter *StateDBAdapter) error {
		adapter.zeroNonceForFreshAccount = true
		return nil
	}
}

// PanicUnrecoverableErrorOption set panicUnrecoverableError as true
func PanicUnrecoverableErrorOption() StateDBAdapterOption {
	return func(adapter *StateDBAdapter) error {
		adapter.panicUnrecoverableError = true
		return nil
	}
}

// EnableCancunEVMOption indicates that Cancun EVM is activated
func EnableCancunEVMOption() StateDBAdapterOption {
	return func(adapter *StateDBAdapter) error {
		adapter.enableCancun = true
		return nil
	}
}

// FixRevertSnapshotOption set fixRevertSnapshot as true
func FixRevertSnapshotOption() StateDBAdapterOption {
	return func(adapter *StateDBAdapter) error {
		adapter.fixRevertSnapshot = true
		return nil
	}
}

func WithContext(ctx context.Context) StateDBAdapterOption {
	return func(adapter *StateDBAdapter) error {
		adapter.ctx = ctx
		return nil
	}
}

// IgnoreBalanceChangeTouchAccountOption set ignoreBalanceChangeTouchAccount as true
func IgnoreBalanceChangeTouchAccountOption() StateDBAdapterOption {
	return func(adapter *StateDBAdapter) error {
		adapter.ignoreBalanceChangeTouchAccount = true
		return nil
	}
}

// SkipWriteCleanContractOption set skipWriteCleanContract as true
func SkipWriteCleanContractOption() StateDBAdapterOption {
	return func(adapter *StateDBAdapter) error {
		adapter.skipWriteCleanContract = true
		return nil
	}
}

// CorrectPrestateForAbsentKeysOption enables recording of prestate-absent
// storage slots so that GetCommittedState returns the true zero prestate
// instead of a post-mutation cache-poisoned value. See FeatureCtx doc.
func CorrectPrestateForAbsentKeysOption() StateDBAdapterOption {
	return func(adapter *StateDBAdapter) error {
		adapter.correctPrestateForAbsentKeys = true
		return nil
	}
}

// NewStateDBAdapter creates a new state db with iotex blockchain
func NewStateDBAdapter(
	sm protocol.StateManager,
	blockHeight uint64,
	executionHash hash.Hash256,
	opts ...StateDBAdapterOption,
) (*StateDBAdapter, error) {
	s := &StateDBAdapter{
		sm:                        sm,
		logs:                      []*action.Log{},
		err:                       nil,
		blockHeight:               blockHeight,
		executionHash:             executionHash,
		lastAddBalanceAmount:      new(big.Int),
		pendingSelfDestructAmount: new(big.Int),
		tentativeSelfDestructIdx:  -1,
		refundSnapshot:            make(map[int]uint64),
		cachedContract:            make(contractMap),
		contractChanges:           make(map[common.Address]struct{}),
		contractSnapshot:          make(map[int]*journalRevision),
		revertedSnapshots:         make(map[int]struct{}),
		cachedContractSnapshots:   make(map[int]contractMap),
		selfDestructed:            make(deleteAccount),
		selfDestructedSnapshot:    make(map[int]*journalRevision),
		preimages:                 make(preimageMap),
		preimageSnapshot:          make(map[int]*journalRevision),
		accessList:                newAccessList(),
		accessListSnapshot:        make(map[int]*journalRevision),
		logsSnapshot:              make(map[int]int),
		txLogsSnapshot:            make(map[int]int),
		ctx:                       context.Background(),
	}
	for _, opt := range opts {
		if err := opt(s); err != nil {
			return nil, errors.Wrap(err, "failed to execute stateDB creation option")
		}
	}
	// TODO: add combination limitation for useZeroNonceForFreshAccount
	if !s.legacyNonceAccount && s.useConfirmedNonce {
		return nil, errors.New("invalid parameter combination")
	}
	if s.enableCancun {
		s.transientStorage = newTransientStorage()
		s.transientStorageSnapshot = make(map[int]*journalRevision)
		s.createdAccount = make(createdAccount)
		s.createdAccountSnapshot = make(map[int]*journalRevision)
	}
	if !s.disableSortCachedContracts {
		s.lastContractSnapshot = make(contractMap)
	}
	s.newContract = func(addr hash.Hash160, account *state.Account) (Contract, error) {
		return newContract(addr, account, s.sm, s.asyncContractTrie, s.correctPrestateForAbsentKeys)
	}
	return s, nil
}

func (stateDB *StateDBAdapter) logError(err error) {
	if stateDB.err == nil {
		stateDB.err = err
	}
}

// actionHashField returns the hash of the action being executed as a log
// field, to correlate EVM troubleshooting logs with the transaction
func (stateDB *StateDBAdapter) actionHashField() zap.Field {
	return log.Hex("actionHash", stateDB.executionHash[:])
}

func (stateDB *StateDBAdapter) assertError(err error, msg string, fields ...zap.Field) bool {
	if err == nil {
		return false
	}
	fields = append(fields, stateDB.actionHashField())
	if stateDB.panicUnrecoverableError {
		log.T(stateDB.ctx).Panic(msg, fields...)
	}
	log.T(stateDB.ctx).Error(msg, fields...)
	stateDB.logError(err)
	return true
}

// Error returns the first stored error during evm contract execution
func (stateDB *StateDBAdapter) Error() error {
	return stateDB.err
}

// StateReader returns the underlying protocol state reader backing this adapter.
func (stateDB *StateDBAdapter) StateReader() protocol.StateReader {
	return stateDB.sm
}

func (stateDB *StateDBAdapter) accountCreationOpts() []state.AccountCreationOption {
	if stateDB.legacyNonceAccount {
		return []state.AccountCreationOption{state.LegacyNonceAccountTypeOption()}
	}
	return nil
}

// CreateAccount creates an account in iotx blockchain
func (stateDB *StateDBAdapter) CreateAccount(evmAddr common.Address) {
	addr, err := address.FromBytes(evmAddr.Bytes())
	if stateDB.assertError(err, "Failed to convert evm address.", zap.Error(err)) {
		return
	}
	// TODO: possibly remove the enableCancun flag after hard-fork
	if _, ok := stateDB.cachedContract[evmAddr]; !ok || !stateDB.enableCancun {
		_, err = accountutil.LoadOrCreateAccount(stateDB.sm, addr, stateDB.accountCreationOpts()...)
		if stateDB.assertError(err, "Failed to create account.", zap.Error(err), zap.String("address", evmAddr.Hex())) {
			return
		}
	}
	if stateDB.enableCancun {
		if _, ok := stateDB.createdAccount[evmAddr]; !ok {
			stateDB.createdAccountJournal.append(stateDB, mutation{kind: createdAccountMutation, addr: evmAddr})
			stateDB.createdAccount[evmAddr] = struct{}{}
		}
	}
	log.T(stateDB.ctx).Debug("Called CreateAccount.", log.Hex("addrHash", evmAddr[:]))
}

// CreateContract creates a contract in iotx blockchain
func (stateDB *StateDBAdapter) CreateContract(evmAddr common.Address) {
	// TODO(pectra): implement CreateContract
}

// SubBalance subtracts balance from account
func (stateDB *StateDBAdapter) SubBalance(evmAddr common.Address, a256 *uint256.Int, reason tracing.BalanceChangeReason) uint256.Int {
	amount := a256.ToBig()
	if amount.Cmp(big.NewInt(int64(0))) == 0 {
		org, err := accountutil.Recorded(stateDB.sm, evmAddr)
		switch errors.Cause(err) {
		case nil:
			return *uint256.MustFromBig(org.Balance)
		case state.ErrStateNotExist:
			return *common.U2560
		default:
			stateDB.assertError(err, "Failed to get account.", zap.Error(err), zap.String("address", evmAddr.Hex()))
			return *common.U2560
		}
	}
	log.T(stateDB.ctx).Debug(fmt.Sprintf("SubBalance %v from %s", a256, evmAddr.Hex()))
	addr, err := address.FromBytes(evmAddr.Bytes())
	if stateDB.assertError(err, "Failed to convert evm address.", zap.Error(err)) {
		return *common.U2560
	}
	state, err := stateDB.accountState(evmAddr)
	if stateDB.assertError(err, "Failed to get account.", zap.Error(err), zap.String("address", evmAddr.Hex())) {
		return *common.U2560
	}
	stateDB.markContractChanged(evmAddr)
	err = state.SubBalance(amount)
	if stateDB.assertError(err, "Failed to sub balance.", zap.Error(err), zap.String("amount", amount.String())) {
		return *uint256.MustFromBig(state.Balance)
	}
	err = accountutil.StoreAccount(stateDB.sm, addr, state)
	if stateDB.assertError(err, "Failed to store account.", zap.Error(err), zap.String("address", evmAddr.Hex())) {
		return *uint256.MustFromBig(state.Balance)
	}
	if reason == tracing.BalanceDecreaseSelfdestruct {
		// If IsNewContract tentatively logged a post-Vanuatu existing-contract
		// self-to-self transfer log, geth is now transferring to a distinct
		// beneficiary: pop that tentative log so AddBalance emits the real one.
		if stateDB.tentativeSelfDestructIdx >= 0 &&
			stateDB.tentativeSelfDestructIdx == len(stateDB.transactionLogs)-1 &&
			stateDB.tentativeSelfDestructAddr == evmAddr {
			stateDB.transactionLogs = stateDB.transactionLogs[:stateDB.tentativeSelfDestructIdx]
		}
		stateDB.tentativeSelfDestructIdx = -1
		if stateDB.lastAddBalanceReason == tracing.BalanceIncreaseSelfdestruct && stateDB.lastAddBalanceAmount.Sign() > 0 {
			stateDB.generateSelfDestructTransferLog(addr.String(), stateDB.lastAddBalanceAmount.Cmp(amount) == 0)
			stateDB.lastAddBalanceAmount.SetUint64(0)
			stateDB.lastAddBalanceReason = 0
		} else {
			stateDB.pendingSelfDestructFrom = addr.String()
			stateDB.pendingSelfDestructAmount.SetBytes(amount.Bytes())
		}
	}
	return *uint256.MustFromBig(state.Balance)
}

// AddBalance adds balance to account
func (stateDB *StateDBAdapter) AddBalance(evmAddr common.Address, a256 *uint256.Int, reason tracing.BalanceChangeReason) uint256.Int {
	if stateDB.ignoreBalanceChangeTouchAccount && reason == tracing.BalanceChangeTouchAccount {
		if a256.Sign() != 0 {
			log.T(stateDB.ctx).Panic("Invalid non-zero amount for touch account.", zap.String("address", evmAddr.Hex()), zap.String("amount", a256.String()), stateDB.actionHashField())
		}
		log.T(stateDB.ctx).Debug("Ignore AddBalance for touch account.", zap.String("address", evmAddr.Hex()))
		return *common.U2560
	}
	amount := a256.ToBig()
	stateDB.lastAddBalanceAmount.SetUint64(0)
	stateDB.lastAddBalanceReason = 0
	if amount.Cmp(big.NewInt(int64(0))) == 0 {
		org, err := accountutil.Recorded(stateDB.sm, evmAddr)
		switch errors.Cause(err) {
		case nil:
			return *uint256.MustFromBig(org.Balance)
		case state.ErrStateNotExist:
			return *common.U2560
		default:
			stateDB.assertError(err, "Failed to get account.", zap.Error(err), zap.String("address", evmAddr.Hex()))
			return *common.U2560
		}
	}

	log.T(stateDB.ctx).Debug(fmt.Sprintf("AddBalance %v to %s", a256, evmAddr.Hex()))

	addr, err := address.FromBytes(evmAddr.Bytes())
	if stateDB.assertError(err, "Failed to convert evm address.", zap.Error(err)) {
		return *common.U2560
	}
	var (
		state *state.Account
	)
	if contract, ok := stateDB.cachedContract[evmAddr]; ok {
		state = contract.SelfState()
	} else {
		state, err = accountutil.LoadOrCreateAccount(stateDB.sm, addr, stateDB.accountCreationOpts()...)
		if stateDB.assertError(err, "Failed to get account.", zap.Error(err), zap.String("address", evmAddr.Hex())) {
			return *common.U2560
		}
	}
	stateDB.markContractChanged(evmAddr)
	err = state.AddBalance(amount)
	if stateDB.assertError(err, "Failed to add balance.", zap.Error(err), zap.String("amount", amount.String())) {
		return *uint256.MustFromBig(state.Balance)
	}
	err = accountutil.StoreAccount(stateDB.sm, addr, state)
	if stateDB.assertError(err, "Failed to store account.", zap.Error(err), zap.String("address", evmAddr.Hex())) {
		return *uint256.MustFromBig(state.Balance)
	} else {
		// keep a record of latest add balance
		stateDB.lastAddBalanceAddr = addr.String()
		stateDB.lastAddBalanceAmount.SetBytes(amount.Bytes())
		stateDB.lastAddBalanceReason = reason
		if reason == tracing.BalanceIncreaseSelfdestruct && stateDB.pendingSelfDestructAmount.Sign() > 0 {
			stateDB.generateSelfDestructTransferLog(stateDB.pendingSelfDestructFrom, stateDB.lastAddBalanceAmount.Cmp(stateDB.pendingSelfDestructAmount) == 0)
			stateDB.pendingSelfDestructAmount.SetUint64(0)
			stateDB.lastAddBalanceAmount.SetUint64(0)
			stateDB.lastAddBalanceReason = 0
		}
	}
	return *uint256.MustFromBig(state.Balance)
}

// GetBalance gets the balance of account
func (stateDB *StateDBAdapter) GetBalance(evmAddr common.Address) *uint256.Int {
	state, err := stateDB.accountState(evmAddr)
	if stateDB.assertError(err, "Failed to get balance.", zap.Error(err), zap.String("address", evmAddr.Hex())) {
		return common.U2560
	}
	log.T(stateDB.ctx).Debug(fmt.Sprintf("Balance of %s is %v", evmAddr.Hex(), state.Balance))

	return uint256.MustFromBig(state.Balance)
}

// IsNewAccount returns true if this is a new account
func (stateDB *StateDBAdapter) IsNewAccount(evmAddr common.Address) bool {
	state, err := stateDB.accountState(evmAddr)
	if stateDB.assertError(err, "Failed to get account.", zap.Error(err), zap.String("address", evmAddr.Hex())) {
		return false
	}

	return state.IsNewbieAccount()
}

// GetNonce gets the nonce of account
func (stateDB *StateDBAdapter) GetNonce(evmAddr common.Address) uint64 {
	var pendingNonce uint64
	if stateDB.legacyNonceAccount {
		pendingNonce = uint64(1)
	} else {
		pendingNonce = uint64(0)
	}
	state, err := stateDB.accountState(evmAddr)
	if err != nil {
		if stateDB.panicUnrecoverableError {
			log.T(stateDB.ctx).Panic("Failed to get nonce.", zap.Error(err), zap.String("address", evmAddr.Hex()), stateDB.actionHashField())
		} else {
			log.T(stateDB.ctx).Error("Failed to get nonce.", zap.Error(err), zap.String("address", evmAddr.Hex()), stateDB.actionHashField())
			stateDB.logError(err)
		}
	} else {
		if stateDB.zeroNonceForFreshAccount {
			pendingNonce = state.PendingNonceConsideringFreshAccount()
		} else {
			pendingNonce = state.PendingNonce()
		}
	}
	if stateDB.useConfirmedNonce {
		if pendingNonce == 0 {
			log.T(stateDB.ctx).Panic("invalid pending nonce", zap.String("address", evmAddr.Hex()), stateDB.actionHashField())
		}
		pendingNonce--
	}
	log.T(stateDB.ctx).Debug("Called GetNonce.",
		zap.String("address", evmAddr.Hex()),
		zap.Uint64("pendingNonce", pendingNonce))

	return pendingNonce
}

// SetNonce sets the nonce of account
func (stateDB *StateDBAdapter) SetNonce(evmAddr common.Address, nonce uint64, _ tracing.NonceChangeReason) {
	stateDB.markContractChanged(evmAddr)
	addr, err := address.FromBytes(evmAddr.Bytes())
	if stateDB.assertError(err, "Failed to convert evm address.", zap.Error(err)) {
		return
	}
	s, err := stateDB.accountState(evmAddr)
	if stateDB.assertError(err, "Failed to get account.", zap.Error(err), zap.String("address", evmAddr.Hex())) {
		return
	}
	if !stateDB.useConfirmedNonce {
		if nonce == 0 {
			log.T(stateDB.ctx).Panic("invalid nonce zero", zap.String("address", evmAddr.Hex()), stateDB.actionHashField())
		}
		nonce--
	}
	log.T(stateDB.ctx).Debug("Called SetNonce.",
		zap.String("address", addr.String()),
		zap.Uint64("nonce", nonce))
	if !s.IsNewbieAccount() || s.AccountType() != 0 || nonce != 0 || stateDB.zeroNonceForFreshAccount {
		if err := s.SetPendingNonce(nonce + 1); err != nil {
			log.T(stateDB.ctx).Panic("Failed to set nonce.", zap.Error(err), zap.String("addr", addr.Hex()), zap.Uint64("pendingNonce", s.PendingNonce()), zap.Uint64("nonce", nonce), stateDB.actionHashField())
			stateDB.logError(err)
		}
	}
	err = accountutil.StoreAccount(stateDB.sm, addr, s)
	stateDB.assertError(err, "Failed to store account.", zap.Error(err), zap.String("address", evmAddr.Hex()))
}

// SubRefund subtracts refund
func (stateDB *StateDBAdapter) SubRefund(gas uint64) {
	log.T(stateDB.ctx).Debug("Called SubRefund.", zap.Uint64("gas", gas))
	// stateDB.journal.append(refundChange{prev: self.refund})
	if gas > stateDB.refund {
		log.T(stateDB.ctx).Panic("Refund counter not enough!", zap.Uint64("gas", gas), zap.Uint64("refund", stateDB.refund), stateDB.actionHashField())
	}
	stateDB.refund -= gas
}

// AddRefund adds refund
func (stateDB *StateDBAdapter) AddRefund(gas uint64) {
	log.T(stateDB.ctx).Debug("Called AddRefund.", zap.Uint64("gas", gas))
	// stateDB.journal.append(refundChange{prev: self.refund})
	stateDB.refund += gas
}

// GetRefund gets refund
func (stateDB *StateDBAdapter) GetRefund() uint64 {
	log.T(stateDB.ctx).Debug("Called GetRefund.")
	return stateDB.refund
}

// SelfDestruct kills the contract
// SelfDestruct marks the account for deletion (balance has already been moved/burned by the EVM in v1.17+).
func (stateDB *StateDBAdapter) SelfDestruct(evmAddr common.Address) {
	stateDB.markContractChanged(evmAddr)
	pendingAmt := new(big.Int).Set(stateDB.pendingSelfDestructAmount)
	pendingFrom := stateDB.pendingSelfDestructFrom
	stateDB.pendingSelfDestructAmount.SetUint64(0)
	stateDB.tentativeSelfDestructIdx = -1
	if !stateDB.Exist(evmAddr) {
		log.T(stateDB.ctx).Debug("Account does not exist.", zap.String("address", evmAddr.Hex()))
		return
	}
	s, err := stateDB.accountState(evmAddr)
	if stateDB.assertError(err, "Failed to get account.", zap.Error(err), zap.String("address", evmAddr.Hex())) {
		return
	}
	// If balance was not already cleared by SubBalance (e.g., direct unit-test calls),
	// clear it and emit the legacy transfer log.
	if s.Balance.Sign() > 0 {
		actBalance := new(big.Int).Set(s.Balance)
		log.T(stateDB.ctx).Info("SelfDestruct contract", zap.String("Balance", actBalance.String()))
		err = s.SubBalance(s.Balance)
		if stateDB.assertError(err, "Failed to clear balance.", zap.Error(err), zap.String("address", evmAddr.Hex())) {
			return
		}
		_, err = stateDB.sm.PutState(s, protocol.KeyOption(evmAddr[:]))
		if stateDB.assertError(err, "Failed to kill contract.", zap.Error(err), zap.String("address", evmAddr.Hex())) {
			return
		}
		from, _ := address.FromBytes(evmAddr[:])
		stateDB.generateSelfDestructTransferLog(from.String(), stateDB.lastAddBalanceAmount.Cmp(actBalance) == 0)
	} else if pendingAmt.Sign() > 0 && stateDB.suicideTxLogMismatchPanic {
		// Constructor self-destructing to itself: v1.17+ opSelfdestruct6780 calls
		// SubBalance(this, balance) without AddBalance, then SelfDestruct(this).
		// Emit the same self-to-self IN_CONTRACT_TRANSFER log as pre-v1.17 master
		// so re-indexed historical transaction logs remain identical.
		stateDB.addTransactionLogs(&action.TransactionLog{
			Type:      iotextypes.TransactionLogType_IN_CONTRACT_TRANSFER,
			Sender:    pendingFrom,
			Recipient: pendingFrom,
			Amount:    pendingAmt,
		})
	}
	// mark it as deleted
	stateDB.markSelfDestructed(evmAddr)
}

// HasSelfDestructed returns whether the contract has been killed
func (stateDB *StateDBAdapter) HasSelfDestructed(evmAddr common.Address) bool {
	_, ok := stateDB.selfDestructed[evmAddr]
	return ok
}

// IsNewContract reports whether the contract at evmAddr was created during the
// current transaction (used by EIP-6780 SELFDESTRUCT in go-ethereum v1.17+).
func (stateDB *StateDBAdapter) IsNewContract(evmAddr common.Address) bool {
	stateDB.tentativeSelfDestructIdx = -1
	if _, ok := stateDB.createdAccount[evmAddr]; ok {
		return true
	}
	// In go-ethereum v1.17+, opSelfdestruct6780 skips SubBalance/AddBalance/
	// SelfDestruct completely when an existing contract self-destructs to itself.
	// Emit a tentative self-to-self transfer log matching pre-v1.17 master; if
	// beneficiary != this, geth immediately calls SubBalance(..., BalanceDecreaseSelfdestruct)
	// which pops this tentative entry before AddBalance emits the real log.
	if stateDB.suicideTxLogMismatchPanic {
		if s, err := stateDB.accountState(evmAddr); err == nil && s != nil && s.Balance != nil && s.Balance.Sign() > 0 {
			if addr, aerr := address.FromBytes(evmAddr.Bytes()); aerr == nil {
				stateDB.addTransactionLogs(&action.TransactionLog{
					Type:      iotextypes.TransactionLogType_IN_CONTRACT_TRANSFER,
					Sender:    addr.String(),
					Recipient: addr.String(),
					Amount:    new(big.Int).Set(s.Balance),
				})
				stateDB.tentativeSelfDestructIdx = len(stateDB.transactionLogs) - 1
				stateDB.tentativeSelfDestructAddr = evmAddr
			}
		}
	}
	return false
}

// Touch is a no-op on IoTeX (used by EIP-7928 block access lists in Amsterdam+).
func (stateDB *StateDBAdapter) Touch(common.Address) {}

// SetTransientState sets transient storage for a given account
func (stateDB *StateDBAdapter) SetTransientState(addr common.Address, key, value common.Hash) {
	prev := stateDB.transientStorage.Get(addr, key)
	if prev == value {
		return
	}
	stateDB.snapshotJournal.append(stateDB, storageChange(addr, key, prev, value))
	stateDB.transientStorage.Set(addr, key, value)
}

// GetTransientState gets transient storage for a given account.
func (stateDB *StateDBAdapter) GetTransientState(addr common.Address, key common.Hash) common.Hash {
	return stateDB.transientStorage.Get(addr, key)
}

// Exist checks the existence of an address
func (stateDB *StateDBAdapter) Exist(evmAddr common.Address) bool {
	addr, err := address.FromBytes(evmAddr.Bytes())
	if stateDB.assertError(err, "Failed to convert evm address.", zap.Error(err)) {
		return false
	}
	log.T(stateDB.ctx).Debug("Check existence.", zap.String("address", addr.String()), log.Hex("addrHash", evmAddr[:]))
	if _, ok := stateDB.cachedContract[evmAddr]; ok {
		return true
	}
	_, err = accountutil.Recorded(stateDB.sm, addr)
	if errors.Is(err, state.ErrStateNotExist) {
		log.T(stateDB.ctx).Debug("Account does not exist.", zap.String("address", addr.String()))
		return false
	}
	if stateDB.assertError(err, "Account does not exist.", zap.Error(err), zap.String("address", evmAddr.Hex())) {
		return false
	}
	return true
}

// Prepare handles the preparatory steps for executing a state transition with.
// This method must be invoked before state transition.
//
// Berlin fork:
// - Add sender to access list (2929)
// - Add destination to access list (2929)
// - Add precompiles to access list (2929)
// - Add the contents of the optional tx access list (2930)
//
// Potential EIPs:
// - Reset access list (Berlin)
// - Add coinbase to access list (EIP-3651)
// - Reset transient storage (EIP-1153)
func (stateDB *StateDBAdapter) Prepare(rules params.Rules, sender, coinbase common.Address, dst *common.Address, precompiles []common.Address, list types.AccessList) {
	if !rules.IsBerlin {
		return
	}
	stateDB.AddAddressToAccessList(sender)
	if dst != nil {
		stateDB.AddAddressToAccessList(*dst)
		// If it's a create-tx, the destination will be added inside evm.create
	}
	for _, addr := range precompiles {
		stateDB.AddAddressToAccessList(addr)
	}
	for _, el := range list {
		stateDB.AddAddressToAccessList(el.Address)
		for _, key := range el.StorageKeys {
			stateDB.AddSlotToAccessList(el.Address, key)
		}
	}
	if rules.IsShanghai { // EIP-3651: warm coinbase
		stateDB.AddAddressToAccessList(coinbase)
	}
	stateDB.pendingDelegations = nil
}

// ClearTransientStorage discards all EIP-1153 transient storage (used between
// EIP-8141 frames).
func (stateDB *StateDBAdapter) ClearTransientStorage() {
	if stateDB.transientStorage != nil {
		stateDB.transientStorage = newTransientStorage()
	}
}

// GetPendingDelegation returns the pending EIP-7851 delegation target for addr,
// or the zero address if none is scheduled.
func (stateDB *StateDBAdapter) GetPendingDelegation(addr common.Address) common.Address {
	return stateDB.pendingDelegations[addr]
}

// SetPendingDelegation schedules an EIP-7851 delegation for addr, journaled for revert.
func (stateDB *StateDBAdapter) SetPendingDelegation(addr, target common.Address) {
	prev := stateDB.pendingDelegations[addr]
	if prev == target {
		return
	}
	stateDB.snapshotJournal.append(stateDB, pendingDelegationChange(addr, prev, target))
	stateDB.setPendingDelegationRaw(addr, target)
}

func (stateDB *StateDBAdapter) setPendingDelegationRaw(addr, target common.Address) {
	if target == (common.Address{}) {
		delete(stateDB.pendingDelegations, addr)
		return
	}
	if stateDB.pendingDelegations == nil {
		stateDB.pendingDelegations = make(map[common.Address]common.Address)
	}
	stateDB.pendingDelegations[addr] = target
}

// ApplyPendingDelegations writes all pending EIP-7851 delegations in
// deterministic address order and clears the pending map.
func (stateDB *StateDBAdapter) ApplyPendingDelegations() {
	if len(stateDB.pendingDelegations) == 0 {
		return
	}
	addrs := make([]common.Address, 0, len(stateDB.pendingDelegations))
	for addr := range stateDB.pendingDelegations {
		addrs = append(addrs, addr)
	}
	sortContractAddresses(addrs)
	for _, addr := range addrs {
		target := stateDB.pendingDelegations[addr]
		code := types.AddressToEIP7851Delegation(target)
		if !bytes.Equal(stateDB.GetCode(addr), code) {
			stateDB.SetCode(addr, code, tracing.CodeChangeUnspecified)
		}
		stateDB.SetPendingDelegation(addr, common.Address{})
	}
}

// AddressInAccessList returns true if the given address is in the access list
func (stateDB *StateDBAdapter) AddressInAccessList(addr common.Address) bool {
	return stateDB.accessList.ContainsAddress(addr)
}

// SlotInAccessList returns true if the given (address, slot)-tuple is in the access list
func (stateDB *StateDBAdapter) SlotInAccessList(addr common.Address, slot common.Hash) (addressOk bool, slotOk bool) {
	return stateDB.accessList.Contains(addr, slot)
}

// AddAddressToAccessList adds the given address to the access list. This operation is safe to perform
// even if the feature/fork is not active yet
func (stateDB *StateDBAdapter) AddAddressToAccessList(addr common.Address) {
	if stateDB.accessList.AddAddress(addr) {
		stateDB.snapshotJournal.append(stateDB, accessChange(addr, common.Hash{}, true, false))
	}
}

// AddSlotToAccessList adds the given (address,slot) to the access list. This operation is safe to perform
// even if the feature/fork is not active yet
func (stateDB *StateDBAdapter) AddSlotToAccessList(addr common.Address, slot common.Hash) {
	a, s := stateDB.accessList.AddSlot(addr, slot)
	if a || s {
		stateDB.snapshotJournal.append(stateDB, accessChange(addr, slot, a, s))
	}
}

// Empty returns true if the contract is empty
func (stateDB *StateDBAdapter) Empty(evmAddr common.Address) bool {
	log.T(stateDB.ctx).Debug("Check whether the contract is empty.")
	s, err := stateDB.accountState(evmAddr)
	if stateDB.assertError(err, "Failed to get account.", zap.Error(err), zap.String("address", evmAddr.Hex())) {
		return true
	}
	// TODO: delete hash.ZeroHash256
	return s.IsNewbieAccount() &&
		s.Balance.Sign() == 0 &&
		(len(s.CodeHash) == 0 || bytes.Equal(s.CodeHash, hash.ZeroHash256[:]))
}

// RevertToSnapshot reverts the state factory to the state at a given snapshot
func (stateDB *StateDBAdapter) RevertToSnapshot(snapshot int) {
	ds, ok := stateDB.selfDestructedSnapshot[snapshot]
	if !ok && stateDB.panicUnrecoverableError {
		log.T(stateDB.ctx).Panic("Failed to revert to snapshot.", zap.Int("snapshot", snapshot), stateDB.actionHashField())
	}
	err := stateDB.sm.Revert(snapshot)
	if stateDB.assertError(err, "state manager's Revert() failed.", zap.Error(err), zap.Int("snapshot", snapshot)) {
		return
	}
	stateDB.tentativeSelfDestructIdx = -1
	stateDB.pendingSelfDestructAmount.SetUint64(0)
	if !ok {
		// this should not happen, b/c we save the SelfDestruct accounts on a successful return of Snapshot(), but check anyway
		log.T(stateDB.ctx).Error("Failed to revert to snapshot.", zap.Int("snapshot", snapshot), stateDB.actionHashField())
		return
	}
	_, alreadyReverted := stateDB.revertedSnapshots[snapshot]
	deleteSnapshot := snapshot
	if stateDB.fixRevertSnapshot {
		deleteSnapshot++
		stateDB.revertedSnapshots[snapshot] = struct{}{}
	}
	// restore gas refund
	if !stateDB.manualCorrectGasRefund {
		stateDB.refund = stateDB.refundSnapshot[snapshot]
		for i := deleteSnapshot; ; i++ {
			if _, ok := stateDB.refundSnapshot[i]; ok {
				delete(stateDB.refundSnapshot, i)
			} else {
				break
			}
		}
	}
	// restore access list
	stateDB.snapshotJournal.revert(stateDB, stateDB.accessListSnapshot[snapshot])
	{
		for i := deleteSnapshot; ; i++ {
			if _, ok := stateDB.accessListSnapshot[i]; ok {
				delete(stateDB.accessListSnapshot, i)
			} else {
				break
			}
		}
	}
	if stateDB.enableCancun {
		// Transient storage is restored by the shared mutation journal above.
		{
			for i := deleteSnapshot; ; i++ {
				if _, ok := stateDB.transientStorageSnapshot[i]; ok {
					delete(stateDB.transientStorageSnapshot, i)
				} else {
					break
				}
			}
		}
		// restore created accounts
		revision := stateDB.createdAccountSnapshot[snapshot]
		if stateDB.createdAccount == nil {
			stateDB.createdAccount = make(createdAccount)
		}
		if revision == nil {
			// Legacy repeated reverts can retain the contract snapshot after
			// deleting the created-account revision. Map lookup then restored nil.
			stateDB.createdAccountJournal.revert(stateDB, &journalRevision{})
			stateDB.createdAccount = nil
		} else {
			stateDB.createdAccountJournal.revert(stateDB, revision)
		}
		{
			for i := deleteSnapshot; ; i++ {
				if _, ok := stateDB.createdAccountSnapshot[i]; ok {
					delete(stateDB.createdAccountSnapshot, i)
				} else {
					break
				}
			}
		}
	}
	// restore logs and txLogs
	if stateDB.revertLog {
		stateDB.logs = stateDB.logs[:stateDB.logsSnapshot[snapshot]]
		for i := deleteSnapshot; ; i++ {
			if _, ok := stateDB.logsSnapshot[i]; ok {
				delete(stateDB.logsSnapshot, i)
			} else {
				break
			}
		}
		stateDB.transactionLogs = stateDB.transactionLogs[:stateDB.txLogsSnapshot[snapshot]]
		for i := deleteSnapshot; ; i++ {
			if _, ok := stateDB.txLogsSnapshot[i]; ok {
				delete(stateDB.txLogsSnapshot, i)
			} else {
				break
			}
		}
	}
	// restore the SelfDestruct accounts
	stateDB.selfDestructJournal.revert(stateDB, ds)
	if stateDB.fixSnapshotOrder {
		for i := deleteSnapshot; ; i++ {
			if _, ok := stateDB.selfDestructedSnapshot[i]; ok {
				delete(stateDB.selfDestructedSnapshot, i)
			} else {
				break
			}
		}
	}
	// Restore only affected contracts on the first revert with active ordering.
	// Retained snapshots can follow in-place mutations; repeated reverts must
	// preserve the legacy full-cache clone and root reload.
	var restoreAddrs []common.Address
	if stateDB.fixSnapshotOrder && !stateDB.disableSortCachedContracts && !alreadyReverted {
		stateDB.journalContracts(false)
		changed := stateDB.contractJournal.revert(stateDB, stateDB.contractSnapshot[snapshot])
		restoreAddrs = make([]common.Address, 0, len(changed))
		for addr := range changed {
			restoreAddrs = append(restoreAddrs, addr)
		}
		sortContractAddresses(restoreAddrs)
		loadAddrs := restoreAddrs[:0]
		for _, addr := range restoreAddrs {
			c := stateDB.lastContractSnapshot[addr]
			if c == nil {
				delete(stateDB.cachedContract, addr)
				continue
			}
			stateDB.cachedContract[addr] = cloneContract(c)
			stateDB.trackContract(addr, stateDB.cachedContract[addr])
			loadAddrs = append(loadAddrs, addr)
		}
		restoreAddrs = loadAddrs
	} else if stateDB.disableSortCachedContracts {
		// Give the retained snapshot its own live objects before loading roots.
		// Unchanged snapshots may share immutable contract copies.
		stateDB.lastContractSnapshot = stateDB.cachedContractSnapshots[snapshot]
		stateDB.cachedContract = cloneContractMap(stateDB.lastContractSnapshot)
		stateDB.cachedContractSnapshots[snapshot] = stateDB.cachedContract
		clear(stateDB.contractChanges)
		for addr := range stateDB.cachedContract {
			stateDB.trackContract(addr, stateDB.cachedContract[addr])
		}
	} else {
		stateDB.journalContracts(false)
		stateDB.contractJournal.revert(stateDB, stateDB.contractSnapshot[snapshot])
		stateDB.cachedContract = make(contractMap, len(stateDB.lastContractSnapshot))
		for addr, c := range stateDB.lastContractSnapshot {
			stateDB.cachedContract[addr] = cloneContract(c)
			stateDB.trackContract(addr, stateDB.cachedContract[addr])
		}
	}
	if !stateDB.fixSnapshotOrder || stateDB.disableSortCachedContracts || alreadyReverted {
		restoreAddrs = stateDB.cachedContractAddrs()
	}
	for _, addr := range restoreAddrs {
		c := stateDB.cachedContract[addr]
		if err := c.LoadRoot(); err != nil {
			log.T(stateDB.ctx).Error("Failed to load root for contract.", zap.Error(err), log.Hex("addrHash", addr[:]), stateDB.actionHashField())
			return
		}
	}
	if stateDB.fixSnapshotOrder {
		for i := deleteSnapshot; ; i++ {
			if stateDB.disableSortCachedContracts {
				if _, ok := stateDB.cachedContractSnapshots[i]; !ok {
					break
				}
				delete(stateDB.cachedContractSnapshots, i)
			} else {
				if _, ok := stateDB.contractSnapshot[i]; !ok {
					break
				}
				delete(stateDB.contractSnapshot, i)
			}
			delete(stateDB.revertedSnapshots, i)
		}
	}
	// restore preimages
	stateDB.preimageJournal.revert(stateDB, stateDB.preimageSnapshot[snapshot])
	if stateDB.fixSnapshotOrder {
		for i := deleteSnapshot; ; i++ {
			if _, ok := stateDB.preimageSnapshot[i]; ok {
				delete(stateDB.preimageSnapshot, i)
			} else {
				break
			}
		}
	}
}

func (stateDB *StateDBAdapter) cachedContractAddrs() []common.Address {
	addrs := make([]common.Address, 0, len(stateDB.cachedContract))
	for addr := range stateDB.cachedContract {
		addrs = append(addrs, addr)
	}
	if !stateDB.disableSortCachedContracts {
		sort.Slice(addrs, func(i, j int) bool { return bytes.Compare(addrs[i][:], addrs[j][:]) < 0 })
	}
	return addrs
}

// Snapshot returns the snapshot id
func (stateDB *StateDBAdapter) Snapshot() int {
	// save a copy of modified contracts
	var c contractMap
	var revision *journalRevision
	if stateDB.fixSnapshotOrder {
		if stateDB.disableSortCachedContracts {
			c = stateDB.snapshotContracts()
		} else {
			revision = stateDB.snapshotContractJournal()
		}
	}
	sn := stateDB.sm.Snapshot()
	if _, ok := stateDB.selfDestructedSnapshot[sn]; ok {
		err := errors.New("unexpected error: duplicate snapshot version")
		if stateDB.fixSnapshotOrder {
			log.T(stateDB.ctx).Panic("Failed to snapshot.", zap.Error(err), stateDB.actionHashField())
		} else {
			log.T(stateDB.ctx).Error("Failed to snapshot.", zap.Error(err), stateDB.actionHashField())
		}
		// stateDB.err = err
		return sn
	}
	// record the current gas refund
	stateDB.refundSnapshot[sn] = stateDB.refund
	// record the current log size
	if stateDB.revertLog {
		stateDB.logsSnapshot[sn] = len(stateDB.logs)
		stateDB.txLogsSnapshot[sn] = len(stateDB.transactionLogs)
	}
	// Record constant-size revisions of the append-only maps.
	stateDB.selfDestructedSnapshot[sn] = stateDB.selfDestructJournal.snapshot()
	if !stateDB.fixSnapshotOrder {
		if stateDB.disableSortCachedContracts {
			c = stateDB.snapshotContracts()
		} else {
			revision = stateDB.snapshotContractJournal()
		}
	}
	if stateDB.disableSortCachedContracts {
		stateDB.cachedContractSnapshots[sn] = c
	} else {
		stateDB.contractSnapshot[sn] = revision
	}
	// Record the preimage revision.
	stateDB.preimageSnapshot[sn] = stateDB.preimageJournal.snapshot()
	// Record an O(1) revision for access-list and transient-storage mutations.
	stateDB.accessListSnapshot[sn] = stateDB.snapshotJournal.snapshot()
	if stateDB.enableCancun {
		// Both maps use the same revision so retained snapshots stay live together.
		stateDB.transientStorageSnapshot[sn] = stateDB.accessListSnapshot[sn]
		// Record the created-account revision.
		stateDB.createdAccountSnapshot[sn] = stateDB.createdAccountJournal.snapshot()
	}
	return sn
}

// AddLog adds log whose transaction amount is larger than 0
func (stateDB *StateDBAdapter) AddLog(evmLog *types.Log) {
	log.T(stateDB.ctx).Debug("Called AddLog.", zap.Any("log", evmLog))
	addr, err := address.FromBytes(evmLog.Address.Bytes())
	if stateDB.assertError(err, "Failed to convert evm address.", zap.Error(err)) {
		return
	}
	var topics []hash.Hash256
	for _, evmTopic := range evmLog.Topics {
		var topic hash.Hash256
		copy(topic[:], evmTopic.Bytes())
		topics = append(topics, topic)
	}
	if len(topics) > 0 && topics[0] == _inContractTransfer && !stateDB.fixInContractTransferTopic {
		// Before the upgrade: the reserved in-contract-transfer topic is emitted
		// only by the node's own MakeTransfer, which records the transaction log
		// directly via AddInContractTransferLog. Any EVM log reaching AddLog with
		// this topic is therefore contract-emitted (i.e. forged) and must NOT
		// become a transaction log. It is dropped here, exactly as before it was
		// never appended to stateDB.logs, so receipt.Logs (and thus the receipt
		// root) is unchanged. Kept verbatim (including the malformed-topic-count
		// panic) so block replay stays byte-identical pre-upgrade.
		if len(topics) != 3 {
			log.T(stateDB.ctx).Panic("Invalid in contract transfer topics", zap.String("address", addr.String()), stateDB.actionHashField())
		}
		return
	}

	stateDB.logs = append(stateDB.logs, &action.Log{
		Address:            addr.String(),
		Topics:             topics,
		Data:               evmLog.Data,
		BlockHeight:        stateDB.blockHeight,
		ActionHash:         stateDB.executionHash,
		NotFixTopicCopyBug: stateDB.notFixTopicCopyBug,
	})
}

// AddInContractTransferLog records a native token transfer that occurs inside
// contract execution. It is invoked only by MakeTransfer (the EVM's Transfer
// callback), so from/to/amount always correspond to a real SubBalance/AddBalance
// pair — a contract cannot reach this path and therefore cannot forge an
// IN_CONTRACT_TRANSFER transaction log. The log is appended to transactionLogs,
// which is snapshotted and reverted together with the balance changes.
func (stateDB *StateDBAdapter) AddInContractTransferLog(from, to common.Address, amount *big.Int) {
	if amount == nil || amount.Sign() <= 0 {
		return
	}
	// common.Address is always 20 bytes, so FromBytes never errors here; this
	// mirrors the previous derivation from the log topics.
	fromAddr, _ := address.FromBytes(from.Bytes())
	toAddr, _ := address.FromBytes(to.Bytes())
	stateDB.addTransactionLogs(&action.TransactionLog{
		Type:      iotextypes.TransactionLogType_IN_CONTRACT_TRANSFER,
		Sender:    fromAddr.String(),
		Recipient: toAddr.String(),
		Amount:    new(big.Int).Set(amount),
	})
}

// Logs returns the logs
func (stateDB *StateDBAdapter) Logs() []*action.Log {
	return stateDB.logs
}

// TransactionLogs returns the transaction logs
func (stateDB *StateDBAdapter) TransactionLogs() []*action.TransactionLog {
	return stateDB.transactionLogs
}

// AddPreimage adds the preimage of a hash
func (stateDB *StateDBAdapter) AddPreimage(hash common.Hash, preimage []byte) {
	if _, ok := stateDB.preimages[hash]; !ok {
		b := make([]byte, len(preimage))
		copy(b, preimage)
		stateDB.preimageJournal.append(stateDB, mutation{kind: preimageMutation, key: hash, preimage: b})
		stateDB.preimages[hash] = b
	}
}

// ForEachStorage loops each storage
func (stateDB *StateDBAdapter) ForEachStorage(addr common.Address, cb func(common.Hash, common.Hash) bool) error {
	ctt, err := stateDB.getContract(addr)
	if stateDB.assertError(err, "Failed to get contract.", zap.Error(err), zap.String("address", addr.Hex())) {
		return err
	}
	iter, err := ctt.Iterator()
	if stateDB.assertError(err, "Failed to get Iterator.", zap.Error(err), zap.String("address", addr.Hex())) {
		return err
	}

	for {
		key, value, err := iter.Next()
		if err == trie.ErrEndOfIterator {
			// hit the end of the iterator, exit now
			return nil
		}
		if stateDB.assertError(err, "Failed to get next storage.", zap.Error(err), zap.String("address", addr.Hex())) {
			return err
		}
		ckey := common.Hash{}
		copy(ckey[:], key[:])
		cvalue := common.Hash{}
		copy(cvalue[:], value[:])
		if !cb(ckey, cvalue) {
			return nil
		}
	}
}

// accountState returns an account state
func (stateDB *StateDBAdapter) accountState(evmAddr common.Address) (*state.Account, error) {
	if contract, ok := stateDB.cachedContract[evmAddr]; ok {
		return contract.SelfState(), nil
	}
	return accountutil.LoadAccountByHash160(stateDB.sm, hash.BytesToHash160(evmAddr[:]), stateDB.accountCreationOpts()...)
}

func (stateDB *StateDBAdapter) generateSelfDestructTransferLog(sender string, amountMatch bool) {
	// To ensure data consistency, generate this log after the hard-fork
	// a separate patch file will be created later to provide missing logs before the hard-fork
	// TODO: remove this gating once the hard-fork has passed
	if stateDB.suicideTxLogMismatchPanic {
		if amountMatch {
			if stateDB.lastAddBalanceAmount.Cmp(big.NewInt(0)) > 0 {
				stateDB.addTransactionLogs(&action.TransactionLog{
					Type:      iotextypes.TransactionLogType_IN_CONTRACT_TRANSFER,
					Sender:    sender,
					Recipient: stateDB.lastAddBalanceAddr,
					// Copy the amount: lastAddBalanceAmount is a mutable *big.Int that is
					// modified in place by every subsequent AddBalance (e.g. the gas-deposit
					// refund done right after the EVM returns). Aliasing it here retroactively
					// corrupts this already-recorded log with a later value.
					Amount: new(big.Int).Set(stateDB.lastAddBalanceAmount),
				})
			}
		} else {
			log.T(stateDB.ctx).Panic("SelfDestruct contract's balance does not match",
				zap.String("beneficiary", stateDB.lastAddBalanceAmount.String()),
				stateDB.actionHashField())
		}
	}
}

func (stateDB *StateDBAdapter) addTransactionLogs(tlog *action.TransactionLog) {
	stateDB.transactionLogs = append(stateDB.transactionLogs, tlog)
}

//======================================
// Contract functions
//======================================

// GetCodeHash returns contract's code hash
func (stateDB *StateDBAdapter) GetCodeHash(evmAddr common.Address) common.Hash {
	codeHash := common.Hash{}
	if contract, ok := stateDB.cachedContract[evmAddr]; ok {
		copy(codeHash[:], contract.SelfState().CodeHash)
		return codeHash
	}
	account, err := accountutil.LoadAccountByHash160(stateDB.sm, hash.BytesToHash160(evmAddr[:]), stateDB.accountCreationOpts()...)
	if stateDB.assertError(err, "Failed to load account.", zap.Error(err), zap.String("address", evmAddr.Hex())) {
		return codeHash
	}
	copy(codeHash[:], account.CodeHash)
	return codeHash
}

// GetCode returns contract's code
func (stateDB *StateDBAdapter) GetCode(evmAddr common.Address) []byte {
	if contract, ok := stateDB.cachedContract[evmAddr]; ok {
		code, err := contract.GetCode()
		if err != nil {
			// an account without code (e.g. touched by EXTCODESIZE/EXTCODEHASH or
			// called before deployment) has no entry in the code namespace, which
			// surfaces as ErrStateNotExist -- this is expected, not a failure
			if errors.Is(err, state.ErrStateNotExist) {
				log.T(stateDB.ctx).Debug("Account has no code.", zap.String("address", evmAddr.Hex()), stateDB.actionHashField())
			} else {
				log.T(stateDB.ctx).Error("Failed to get code.", zap.Error(err), zap.String("address", evmAddr.Hex()), stateDB.actionHashField())
			}
			return nil
		}
		return code
	}
	account, err := accountutil.LoadAccountByHash160(stateDB.sm, hash.BytesToHash160(evmAddr[:]), stateDB.accountCreationOpts()...)
	if stateDB.assertError(err, "Failed to load account.", zap.Error(err), zap.String("address", evmAddr.Hex())) {
		return nil
	}
	var code protocol.SerializableBytes
	if _, err = stateDB.sm.State(&code, protocol.NamespaceOption(CodeKVNameSpace), protocol.KeyOption(account.CodeHash[:])); err != nil {
		if !errors.Is(err, state.ErrStateNotExist) {
			log.T(stateDB.ctx).Error("Failed to get code from trie.", zap.Error(err), zap.String("address", evmAddr.Hex()), stateDB.actionHashField())
		}
		return nil
	}
	return code[:]
}

// GetCodeSize gets the code size saved in hash
func (stateDB *StateDBAdapter) GetCodeSize(evmAddr common.Address) int {
	code := stateDB.GetCode(evmAddr)
	log.T(stateDB.ctx).Debug("Called GetCodeSize.", log.Hex("addrHash", evmAddr[:]))
	return len(code)
}

// SetCode sets contract's code
func (stateDB *StateDBAdapter) SetCode(evmAddr common.Address, code []byte, _ tracing.CodeChangeReason) []byte {
	contract, err := stateDB.getContract(evmAddr)
	if err != nil {
		log.T(stateDB.ctx).Error("Failed to get contract.", zap.Error(err), zap.String("address", evmAddr.Hex()), stateDB.actionHashField())
		stateDB.logError(err)
		return nil
	}
	prev, err := contract.GetCode()
	if err != nil && !errors.Is(err, state.ErrStateNotExist) {
		log.T(stateDB.ctx).Error("Failed to get code.", zap.Error(err), zap.String("address", evmAddr.Hex()), stateDB.actionHashField())
		stateDB.logError(err)
	}
	if stateDB.onSetCode != nil {
		stateDB.onSetCode(evmAddr, code)
	}
	contract.SetCode(hash.Hash256b(code), code)
	return prev
}

// GetStateAndCommittedState returns both current and committed storage values.
func (stateDB *StateDBAdapter) GetStateAndCommittedState(evmAddr common.Address, k common.Hash) (common.Hash, common.Hash) {
	return stateDB.GetState(evmAddr, k), stateDB.GetCommittedState(evmAddr, k)
}

// GetCommittedState gets committed state
func (stateDB *StateDBAdapter) GetCommittedState(evmAddr common.Address, k common.Hash) common.Hash {
	contract, err := stateDB.getContract(evmAddr)
	if err != nil {
		log.T(stateDB.ctx).Error("Failed to get contract.", zap.Error(err), zap.String("address", evmAddr.Hex()), stateDB.actionHashField())
		stateDB.logError(err)
		return common.Hash{}
	}
	v, err := contract.GetCommittedState(hash.BytesToHash256(k[:]))
	if err != nil && !errors.Is(err, state.ErrStateNotExist) && !errors.Is(err, trie.ErrNotExist) {
		log.T(stateDB.ctx).Debug("Failed to get committed state.", zap.Error(err))
		stateDB.logError(err)
		return common.Hash{}
	}
	return common.BytesToHash(v)
}

// GetState gets state
func (stateDB *StateDBAdapter) GetState(evmAddr common.Address, k common.Hash) common.Hash {
	contract, err := stateDB.getContract(evmAddr)
	if err != nil {
		log.T(stateDB.ctx).Error("Failed to get contract.", zap.Error(err), zap.String("address", evmAddr.Hex()), stateDB.actionHashField())
		stateDB.logError(err)
		return common.Hash{}
	}
	v, err := contract.GetState(hash.BytesToHash256(k[:]))
	if err != nil && !errors.Is(err, trie.ErrNotExist) {
		log.T(stateDB.ctx).Debug("Failed to get state.", zap.Error(err))
		stateDB.logError(err)
		return common.Hash{}
	}
	return common.BytesToHash(v)
}

// SetState sets state
func (stateDB *StateDBAdapter) SetState(evmAddr common.Address, k, v common.Hash) common.Hash {
	contract, err := stateDB.getContract(evmAddr)
	if err != nil {
		log.T(stateDB.ctx).Error("Failed to get contract.", zap.Error(err), zap.String("address", evmAddr.Hex()), stateDB.actionHashField())
		stateDB.logError(err)
		return common.Hash{}
	}
	log.T(stateDB.ctx).Debug("Called SetState", log.Hex("addrHash", evmAddr[:]), log.Hex("k", k[:]))
	prev, err := contract.GetState(hash.BytesToHash256(k[:]))
	if err != nil && !errors.Is(err, trie.ErrNotExist) && !errors.Is(err, state.ErrStateNotExist) {
		stateDB.assertError(err, "Failed to get previous state.", zap.Error(err), zap.String("address", evmAddr.Hex()))
	}
	err = contract.SetState(hash.BytesToHash256(k[:]), v[:])
	stateDB.assertError(err, "Failed to set state.", zap.Error(err), zap.String("address", evmAddr.Hex()))
	return common.BytesToHash(prev)
}

func (stateDB *StateDBAdapter) GetStorageRoot(evmAddr common.Address) common.Hash {
	// check the contract cache first for up-to-date Root
	if contract, ok := stateDB.cachedContract[evmAddr]; ok {
		return common.BytesToHash(contract.SelfState().Root[:])
	}
	// read the account directly without adding to cachedContract, so that
	// CommitContracts won't write back an unmodified account with a recomputed
	// (non-zero) empty-trie Root
	account, err := accountutil.Recorded(stateDB.sm, evmAddr)
	switch errors.Cause(err) {
	case nil:
		return common.BytesToHash(account.Root[:])
	case state.ErrStateNotExist:
		return common.Hash{}
	default:
		log.T(stateDB.ctx).Error("Failed to get account.", zap.Error(err), zap.String("address", evmAddr.Hex()), stateDB.actionHashField())
		stateDB.logError(err)
		return common.Hash{}
	}
}

func (stateDB *StateDBAdapter) Witness() *stateless.Witness {
	return nil
}

// Finalise must be invoked at the end of a transaction
func (stateDB *StateDBAdapter) Finalise(params.Rules) *ethbal.ConstructionBlockAccessList {
	return nil
}

// SetTxContext is a no-op on IoTeX (used by EIP-7928 block access lists in Amsterdam+).
func (stateDB *StateDBAdapter) SetTxContext(common.Hash, int, uint32) {}

// CommitContracts commits contract code to db and update pending contract account changes to trie
func (stateDB *StateDBAdapter) CommitContracts() error {
	contractAddrs := make([]common.Address, 0)
	for addr := range stateDB.cachedContract {
		contractAddrs = append(contractAddrs, addr)
	}
	sort.Slice(contractAddrs, func(i, j int) bool { return bytes.Compare(contractAddrs[i][:], contractAddrs[j][:]) < 0 })

	for _, addr := range contractAddrs {
		contract := stateDB.cachedContract[addr]
		if !stateDB.writesBack(addr, contract) {
			continue
		}
		err := contract.Commit()
		if stateDB.assertError(err, "failed to commit contract", zap.Error(err), zap.String("address", addr.Hex())) {
			return errors.Wrap(err, "failed to commit contract")
		}
		// store the account (with new storage trie root) into account trie
		_, err = stateDB.sm.PutState(contract.SelfState(), protocol.KeyOption(addr[:]))
		if stateDB.assertError(err, "failed to store contract", zap.Error(err), zap.String("address", addr.Hex())) {
			return errors.Wrap(err, "failed to store contract")
		}
	}
	// delete suicided accounts/contract
	contractAddrs = contractAddrs[:0]
	for addr := range stateDB.selfDestructed {
		contractAddrs = append(contractAddrs, addr)
	}
	sort.Slice(contractAddrs, func(i, j int) bool { return bytes.Compare(contractAddrs[i][:], contractAddrs[j][:]) < 0 })

	for _, addr := range contractAddrs {
		_, err := stateDB.sm.DelState(protocol.KeyOption(addr[:]), protocol.ObjectOption(&state.Account{}))
		if stateDB.assertError(err, "failed to delete SelfDestruct account/contract", zap.Error(err), zap.String("address", addr.Hex())) {
			return errors.Wrapf(err, "failed to delete SelfDestruct account/contract %x", addr[:])
		}
	}
	// write preimages to DB
	addrStrs := make([]string, 0)
	for addr := range stateDB.preimages {
		addrStrs = append(addrStrs, hex.EncodeToString(addr[:]))
	}
	sort.Strings(addrStrs)

	for _, addrStr := range addrStrs {
		var k common.Hash
		addrBytes, err := hex.DecodeString(addrStr)
		if stateDB.assertError(err, "failed to decode address hash", zap.Error(err), zap.String("address", addrStr)) {
			return errors.Wrap(err, "failed to decode address hash")
		}
		copy(k[:], addrBytes)
		_, err = stateDB.sm.PutState(stateDB.preimages[k], protocol.NamespaceOption(PreimageKVNameSpace), protocol.KeyOption(k[:]))
		if stateDB.assertError(err, "failed to update preimage to db", zap.Error(err), zap.String("address", addrStr)) {
			return errors.Wrap(err, "failed to update preimage to db")
		}
	}
	return nil
}

// writesBack reports whether CommitContracts writes the cached contract of
// addr back to the state.
func (stateDB *StateDBAdapter) writesBack(addr common.Address, contract Contract) bool {
	if _, ok := stateDB.selfDestructed[addr]; ok {
		// no need to update a SelfDestruct account/contract
		return false
	}
	if stateDB.skipWriteCleanContract && !contract.Dirty() {
		// a read-only contract (loaded by GetState/GetCommittedState but never
		// modified by SetState/SetCode) does not need Commit or PutState;
		// skipping it avoids writing back a stale Root that was recomputed by
		// Snapshot() on an empty storage trie
		return false
	}
	return true
}

// getContract returns the contract of addr
func (stateDB *StateDBAdapter) getContract(addr common.Address) (Contract, error) {
	if contract, ok := stateDB.cachedContract[addr]; ok {
		return contract, nil
	}
	return stateDB.getNewContract(addr)
}

func (stateDB *StateDBAdapter) getNewContract(evmAddr common.Address) (Contract, error) {
	addr := hash.BytesToHash160(evmAddr.Bytes())
	account, err := accountutil.LoadAccountByHash160(stateDB.sm, addr, stateDB.accountCreationOpts()...)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to load account state for address %x", addr)
	}
	contract, err := stateDB.newContract(addr, account)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to create storage trie for new contract %x", addr)
	}
	// add to contract cache
	stateDB.cachedContract[evmAddr] = contract
	stateDB.contractChanges[evmAddr] = struct{}{}
	stateDB.trackContract(evmAddr, contract)
	return contract, nil
}

// clear clears local changes
func (stateDB *StateDBAdapter) clear() {
	stateDB.refundSnapshot = make(map[int]uint64)
	stateDB.snapshotJournal = mutationJournal{}
	stateDB.contractChanges = make(map[common.Address]struct{})
	stateDB.lastContractSnapshot = nil
	if !stateDB.disableSortCachedContracts {
		stateDB.lastContractSnapshot = make(contractMap)
	}
	stateDB.contractJournal = mutationJournal{}
	stateDB.selfDestructJournal = mutationJournal{}
	stateDB.preimageJournal = mutationJournal{}
	stateDB.createdAccountJournal = mutationJournal{}
	stateDB.cachedContract = make(contractMap)
	stateDB.contractSnapshot = make(map[int]*journalRevision)
	stateDB.revertedSnapshots = make(map[int]struct{})
	stateDB.cachedContractSnapshots = make(map[int]contractMap)
	stateDB.selfDestructed = make(deleteAccount)
	stateDB.selfDestructedSnapshot = make(map[int]*journalRevision)
	stateDB.preimages = make(preimageMap)
	stateDB.preimageSnapshot = make(map[int]*journalRevision)
	stateDB.accessList = newAccessList()
	stateDB.accessListSnapshot = make(map[int]*journalRevision)
	stateDB.logsSnapshot = make(map[int]int)
	stateDB.txLogsSnapshot = make(map[int]int)
	stateDB.logs = []*action.Log{}
	stateDB.transactionLogs = []*action.TransactionLog{}
	if stateDB.enableCancun {
		stateDB.transientStorage = newTransientStorage()
		stateDB.transientStorageSnapshot = make(map[int]*journalRevision)
		stateDB.createdAccount = make(createdAccount)
		stateDB.createdAccountSnapshot = make(map[int]*journalRevision)
	}
	stateDB.pendingDelegations = nil
}

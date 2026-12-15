// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package protocol

import (
	"context"
	"math/big"
	"sort"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/state"
)

var (
	// ErrUnimplemented indicates a method is not implemented yet
	ErrUnimplemented = errors.New("method is unimplemented")
	// ErrNoName indicates the name is not found
	ErrNoName = errors.New("name is not found")
)

const (
	// SystemNamespace is the namespace to store system information such as candidates/probationList/unproductiveDelegates
	SystemNamespace = state.SystemNamespace
)

// Protocol defines the protocol interfaces atop IoTeX blockchain
type Protocol interface {
	ActionHandler
	ReadState(context.Context, StateReader, []byte, ...[]byte) ([]byte, uint64, error)
	Register(*Registry) error
	ForceRegister(*Registry) error
	Name() string
}

// Starter starts the protocol
type Starter interface {
	Start(context.Context, StateReader) (View, error)
}

// GenesisStateCreator creates some genesis states
type GenesisStateCreator interface {
	CreateGenesisStates(context.Context, StateManager) error
}

// PreStatesCreator creates preliminary states for state manager
type PreStatesCreator interface {
	CreatePreStates(context.Context, StateManager) error
}

// PreCommitter performs pre-commit action of the protocol
type PreCommitter interface {
	PreCommit(context.Context, StateManager) error
}

// Committer performs commit action of the protocol
type Committer interface {
	Commit(context.Context, StateManager) error
}

// PostSystemActionsCreator creates a list of system actions to be appended to block actions
type PostSystemActionsCreator interface {
	CreatePostSystemActions(context.Context, StateReader) ([]action.Envelope, error)
}

// ActionValidator is the interface of validating an action
type ActionValidator interface {
	Validate(context.Context, action.Envelope, StateReader) error
}

// ActionHandler is the interface for the action handlers. For each incoming action, the assembled actions will be
// called one by one to process it. ActionHandler implementation is supposed to parse the sub-type of the action to
// decide if it wants to handle this action or not.
type ActionHandler interface {
	Handle(context.Context, action.Envelope, StateManager) (*action.Receipt, error)
}

// PostActionHandler is the interface for the post action handlers. For each incoming action, the assembled actions
type PostActionHandler interface {
	HandleReceipt(ctx context.Context, elp action.Envelope, sm StateManager, receipt *action.Receipt) error
}

type (
	DepositOptionCfg struct {
		PriorityFee *big.Int
		BlobGasFee  *big.Int
	}

	DepositOption func(*DepositOptionCfg)
)

func PriorityFeeOption(priorityFee *big.Int) DepositOption {
	return func(opts *DepositOptionCfg) {
		opts.PriorityFee = priorityFee
	}
}

func BlobGasFeeOption(blobGasFee *big.Int) DepositOption {
	return func(opts *DepositOptionCfg) {
		opts.BlobGasFee = blobGasFee
	}
}

type (
	// DepositGas deposits gas to rewarding pool and burns baseFee
	DepositGas func(context.Context, StateManager, *big.Int, ...DepositOption) ([]*action.TransactionLog, error)

	View interface {
		Fork() View
		Snapshot() int
		Revert(int) error
		Commit(context.Context, StateManager) error
	}

	// Views stores the view for all protocols
	Views interface {
		Snapshot() int
		Revert(id int) error
		Fork() Views
		Commit(ctx context.Context, sm StateManager) error
		Read(name string) (View, error)
		Write(name string, v View)
	}
	viewSnapshot struct {
		name string
		id   int
	}
	viewSnapshotRange struct {
		start, end int
	}
	views struct {
		snapshotID int
		snapshots  map[int]viewSnapshotRange
		journal    []viewSnapshot
		keys       []string
		vm         map[string]View
	}
)

func NewViews() Views {
	return &views{
		snapshotID: 0,
		snapshots:  make(map[int]viewSnapshotRange),
		vm:         make(map[string]View),
	}
}

func (views *views) Snapshot() int {
	views.snapshotID++
	if views.keys == nil {
		views.keys = make([]string, 0, len(views.vm))
		for key := range views.vm {
			views.keys = append(views.keys, key)
		}
		sort.Strings(views.keys)
	}
	start := len(views.journal)
	for _, key := range views.keys {
		views.journal = append(views.journal, viewSnapshot{key, views.vm[key].Snapshot()})
	}
	views.snapshots[views.snapshotID] = viewSnapshotRange{start, len(views.journal)}
	return views.snapshotID
}

// Revert rolls every view back to snapshot id and consumes it, along with
// every snapshot taken after it. A view may hand a consumed snapshot's index
// out again (the staking view does), so reverting to id a second time could
// restore a later state; it is refused instead.
func (views *views) Revert(id int) error {
	if id > views.snapshotID || id < 0 {
		return errors.Errorf("invalid snapshot id %d, max id is %d", id, views.snapshotID)
	}
	snapshot, ok := views.snapshots[id]
	if !ok {
		return errors.Errorf("snapshot id %d has already been reverted", id)
	}
	for _, entry := range views.journal[snapshot.start:snapshot.end] {
		if err := views.vm[entry.name].Revert(entry.id); err != nil {
			return err
		}
	}
	for i := id; i <= views.snapshotID; i++ {
		delete(views.snapshots, i)
	}
	clear(views.journal[snapshot.start:])
	views.journal = views.journal[:snapshot.start]
	views.snapshotID = id
	return nil
}

func (viewss *views) Fork() Views {
	fork := NewViews().(*views)
	for key, view := range viewss.vm {
		fork.vm[key] = view.Fork()
	}
	return fork
}

func (views *views) Commit(ctx context.Context, sm StateManager) error {
	for _, view := range views.vm {
		if err := view.Commit(ctx, sm); err != nil {
			return err
		}
	}
	return nil
}

func (views *views) Read(name string) (View, error) {
	if v, hit := views.vm[name]; hit {
		return v, nil
	}
	return nil, ErrNoName
}

func (views *views) Write(name string, v View) {
	views.vm[name] = v
	views.keys = nil
}

// HashStringToAddress generates the contract address from the protocolID of each protocol
func HashStringToAddress(str string) address.Address {
	h := hash.Hash160b([]byte(str))
	addr, err := address.FromBytes(h[:])
	if err != nil {
		log.L().Panic("Error when constructing the address of account protocol", zap.Error(err))
	}
	return addr
}

func SplitGas(ctx context.Context, tx action.TxDynamicGas, usedGas uint64) (*big.Int, *big.Int, error) {
	var (
		baseFee  = MustGetBlockCtx(ctx).BaseFee
		gas      = new(big.Int).SetUint64(usedGas)
		readOnly = MustGetActionCtx(ctx).ReadOnly
	)
	if baseFee == nil || readOnly {
		// treat as basefee if before enabling EIP-1559
		return new(big.Int), new(big.Int).Mul(tx.GasFeeCap(), gas), nil
	}
	priority, err := action.EffectiveGasTip(tx, baseFee)
	if err != nil {
		return nil, nil, err
	}
	// after enabling EIP-1559, fee is split into 2 parts
	// priority fee goes to the rewarding pool (or block producer) as before
	// base fee will be burnt
	base := new(big.Int).Set(baseFee)
	return priority.Mul(priority, gas), base.Mul(base, gas), nil
}

func EffectiveGasPrice(ctx context.Context, tx action.TxDynamicGas) *big.Int {
	if !MustGetFeatureCtx(ctx).EnableDynamicFeeTx {
		return nil
	}
	return tx.EffectiveGasPrice(MustGetBlockCtx(ctx).BaseFee)
}

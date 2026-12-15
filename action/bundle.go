package action

import (
	"math"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
)

// Bundle represents a collection of actions or items grouped together.
type Bundle struct {
	items             []*SealedEnvelope
	targetBlockHeight uint64
}

// NewBundle creates a new Bundle
func NewBundle() *Bundle {
	return &Bundle{}
}

func (b *Bundle) validateItem(item *SealedEnvelope) error {
	if item == nil || item.Envelope == nil {
		return ErrNilAction
	}
	switch item.Action().(type) {
	case *Transfer, *Execution, *txContainer:
		// Transfer, Execution, and txContainer actions are allowed in bundles
	default:
		return ErrInvalidAct
	}
	return nil
}

// Add appends an item to the bundle.
func (b *Bundle) Add(items ...*SealedEnvelope) error {
	for _, item := range items {
		if err := b.validateItem(item); err != nil {
			return err
		}
	}
	b.items = append(b.items, items...)
	return nil
}

// SetTargetBlockHeight sets the target block height for the bundle.
func (b *Bundle) SetTargetBlockHeight(height uint64) {
	b.targetBlockHeight = height
}

// TargetBlockHeight returns the target block height for the bundle.
func (b *Bundle) TargetBlockHeight() uint64 {
	return b.targetBlockHeight
}

// Len returns the number of items in the bundle.
func (b *Bundle) Len() int {
	return len(b.items)
}

// Proto converts the Bundle to its protobuf representation.
func (b *Bundle) Proto() *iotextypes.Bundle {
	if b == nil {
		return nil
	}
	pbBundle := &iotextypes.Bundle{
		Actions: make([]*iotextypes.Action, 0, len(b.items)),
	}
	for _, item := range b.items {
		pbBundle.Actions = append(pbBundle.Actions, item.Proto())
	}
	pbBundle.TargetBlockNumber = b.targetBlockHeight
	return pbBundle
}

// MaxBundleActions bounds how many actions one bundle may carry. Every action
// costs a full signature recovery at decode and another at pool admission, and
// the inbound bundle path is untrusted, so the count is bounded before any of
// that work is done. Bundles are not part of the block wire format -- a block
// carries the expanded actions -- so this is a p2p/mempool bound only.
const MaxBundleActions = 64

// ErrBundleTooLarge is returned when a bundle carries more actions than
// MaxBundleActions.
var ErrBundleTooLarge = errors.New("bundle carries too many actions")

// LoadProto populates the Bundle from its protobuf representation.
func (b *Bundle) LoadProto(pbBundle *iotextypes.Bundle, d *Deserializer) error {
	if pbBundle == nil || len(pbBundle.Actions) == 0 {
		return ErrNilProto
	}
	if b == nil {
		return ErrNilAction
	}
	if len(pbBundle.Actions) > MaxBundleActions {
		return errors.Wrapf(ErrBundleTooLarge, "actions = %d, max %d", len(pbBundle.Actions), MaxBundleActions)
	}
	selps := make([]*SealedEnvelope, 0, len(pbBundle.Actions))
	for _, pbAction := range pbBundle.Actions {
		selp, err := d.ActionToSealedEnvelope(pbAction)
		if err != nil {
			return err
		}
		if err := b.validateItem(selp); err != nil {
			return err
		}
		selps = append(selps, selp)
	}
	b.items = selps
	b.targetBlockHeight = pbBundle.TargetBlockNumber
	return nil
}

// Serialize converts the Bundle to its byte representation.
func (b *Bundle) Serialize() []byte {
	return byteutil.Must(proto.Marshal(b.Proto()))
}

func (b *Bundle) Hash() hash.Hash256 {
	if b == nil || len(b.items) == 0 {
		return hash.ZeroHash256
	}

	// hash.BytesToHash256 keeps only the trailing 32 bytes of the input
	// instead of hashing it, so two bundles sharing the same final action
	// and target height collide on the pool's dedup key. Use a real digest
	// over the full serialization so the identity covers every action.
	return hash.Hash256b(b.Serialize())
}

// Gas calculates the total gas of all items in the bundle.
func (b *Bundle) Gas() uint64 {
	if b == nil || len(b.items) == 0 {
		return 0
	}

	var totalGas uint64
	for _, item := range b.items {
		g := item.Gas()
		if totalGas > math.MaxUint64-g {
			return math.MaxUint64
		}
		totalGas += g
	}
	return totalGas
}

// ForEach executes the given function for each item in the bundle.
func (b *Bundle) ForEach(f func(item *SealedEnvelope) error) error {
	for _, item := range b.items {
		if err := f(item); err != nil {
			return err
		}
	}
	return nil
}

// ByteSize returns the total serialized size of the actions in the bundle.
func (b *Bundle) ByteSize() int {
	if b == nil {
		return 0
	}
	var size int
	for _, item := range b.items {
		size += proto.Size(item.Proto())
	}
	return size
}

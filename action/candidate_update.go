// Copyright (c) 2020 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"bytes"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/pkg/errors"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
)

const (
	// CandidateUpdateBaseIntrinsicGas represents the base intrinsic gas for CandidateUpdate
	CandidateUpdateBaseIntrinsicGas = uint64(10000)
)

var (
	// _candidateUpdateMethod is the interface of the abi encoding of stake action
	_candidateUpdateMethod        abi.Method
	_candidateUpdateWithBLSMethod abi.Method
	// _candidateUpdateWithBLSAndPoPMethod is the V2 ABI entry that adds the
	// BLS proof-of-possession parameter alongside the existing WithBLS
	// fields. Required post-fork (EnforceBLSPoP gate) — the handler rejects
	// updates that rotate the blsPubKey without a fresh PoP.
	_candidateUpdateWithBLSAndPoPMethod abi.Method
	_candidateUpdateWithBLSEvent        abi.Event
	_                                   EthCompatibleAction = (*CandidateUpdate)(nil)
)

// CandidateUpdate is the action to update a candidate
type CandidateUpdate struct {
	stake_common
	name            string
	operatorAddress address.Address
	rewardAddress   address.Address
	blsPubKey       []byte
	// blsPop is the proof-of-possession for blsPubKey. Required at
	// handler time once EnforceBLSPoP is active: any update that
	// introduces or rotates the BLS key must carry a fresh PoP to
	// prevent rogue-key attacks.
	blsPop []byte
}

// CandidateUpdateOption defines the method to customize CandidateUpdate
type CandidateUpdateOption func(*CandidateUpdate) error

// WithCandidateUpdatePubKey sets the BLS public key for CandidateUpdate
func WithCandidateUpdatePubKey(pubKey []byte) CandidateUpdateOption {
	return func(cu *CandidateUpdate) error {
		_, err := crypto.BLS12381PublicKeyFromBytes(pubKey)
		if err != nil {
			return errors.Wrap(err, "failed to parse BLS public key")
		}
		cu.blsPubKey = make([]byte, len(pubKey))
		copy(cu.blsPubKey, pubKey)
		return nil
	}
}

func init() {
	var ok bool
	_candidateUpdateMethod, ok = NativeStakingContractABI().Methods["candidateUpdate"]
	if !ok {
		panic("fail to load the method")
	}
	_candidateUpdateWithBLSMethod, ok = NativeStakingContractABI().Methods["candidateUpdateWithBLS"]
	if !ok {
		panic("fail to load the method")
	}
	_candidateUpdateWithBLSAndPoPMethod, ok = NativeStakingContractABI().Methods["candidateUpdateWithBLSAndPoP"]
	if !ok {
		panic("fail to load the candidateUpdateWithBLSAndPoP method")
	}
	_candidateUpdateWithBLSEvent, ok = NativeStakingContractABI().Events["CandidateUpdated"]
	if !ok {
		panic("fail to load the event")
	}
}

// NewCandidateUpdate creates a CandidateUpdate instance
func NewCandidateUpdate(name, operatorAddrStr, rewardAddrStr string) (*CandidateUpdate, error) {
	cu := &CandidateUpdate{
		name: name,
	}

	var err error
	if len(operatorAddrStr) > 0 {
		cu.operatorAddress, err = address.FromString(operatorAddrStr)
		if err != nil {
			return nil, err
		}
	}

	if len(rewardAddrStr) > 0 {
		cu.rewardAddress, err = address.FromString(rewardAddrStr)
		if err != nil {
			return nil, err
		}
	}
	return cu, nil
}

// NewCandidateUpdateWithBLS creates a CandidateUpdate instance with BLS public key
// and proof-of-possession. blsPop may be empty for pre-fork callers; the
// handler enforces non-empty PoP once EnforceBLSPoP is active.
func NewCandidateUpdateWithBLS(name, operatorAddrStr, rewardAddrStr string, pubkey []byte, pop []byte) (*CandidateUpdate, error) {
	cu, err := NewCandidateUpdate(name, operatorAddrStr, rewardAddrStr)
	if err != nil {
		return nil, err
	}
	_, err = crypto.BLS12381PublicKeyFromBytes(pubkey)
	if err != nil {
		return nil, errors.Wrap(err, "failed to parse BLS public key")
	}
	cu.blsPubKey = make([]byte, len(pubkey))
	copy(cu.blsPubKey, pubkey)
	if len(pop) > 0 {
		cu.blsPop = make([]byte, len(pop))
		copy(cu.blsPop, pop)
	}
	return cu, nil
}

// Name returns candidate name to update
func (cu *CandidateUpdate) Name() string { return cu.name }

// OperatorAddress returns candidate operatorAddress to update
func (cu *CandidateUpdate) OperatorAddress() address.Address { return cu.operatorAddress }

// RewardAddress returns candidate rewardAddress to update
func (cu *CandidateUpdate) RewardAddress() address.Address { return cu.rewardAddress }

// BLSPubKey returns candidate public key to update
func (cu *CandidateUpdate) BLSPubKey() []byte {
	return cu.blsPubKey
}

// BLSPop returns the proof-of-possession for the BLS pubkey carried
// by this update. Empty for updates that do not rotate the BLS key
// and for pre-fork updates; required once EnforceBLSPoP is active.
func (cu *CandidateUpdate) BLSPop() []byte {
	return cu.blsPop
}

// WithBLS returns true if the candidate update action is with BLS public key
func (cu *CandidateUpdate) WithBLS() bool {
	return len(cu.blsPubKey) > 0
}

// Serialize returns a raw byte stream of the CandidateUpdate struct
func (cu *CandidateUpdate) Serialize() []byte {
	return byteutil.Must(proto.Marshal(cu.Proto()))
}

func (act *CandidateUpdate) FillAction(core *iotextypes.ActionCore) {
	core.Action = &iotextypes.ActionCore_CandidateUpdate{CandidateUpdate: act.Proto()}
}

// Proto converts to protobuf CandidateUpdate Action
func (cu *CandidateUpdate) Proto() *iotextypes.CandidateBasicInfo {
	act := &iotextypes.CandidateBasicInfo{
		Name: cu.name,
	}

	if cu.operatorAddress != nil {
		act.OperatorAddress = cu.operatorAddress.String()
	}

	if cu.rewardAddress != nil {
		act.RewardAddress = cu.rewardAddress.String()
	}

	// blsPop is nested under the pubkey, matching CandidateRegister.Proto().
	// The two have to agree: a PoP can only ever attest to a key, so emitting
	// one without its key would put a message on the wire that no decode path
	// produces and that validateBLSPairing exists to reject.
	if len(cu.blsPubKey) > 0 {
		act.BlsPubKey = make([]byte, len(cu.blsPubKey))
		copy(act.BlsPubKey, cu.blsPubKey)
		if len(cu.blsPop) > 0 {
			act.BlsPop = make([]byte, len(cu.blsPop))
			copy(act.BlsPop, cu.blsPop)
		}
	}
	return act
}

// LoadProto converts a protobuf's Action to CandidateUpdate
func (cu *CandidateUpdate) LoadProto(pbAct *iotextypes.CandidateBasicInfo) error {
	if pbAct == nil {
		return ErrNilProto
	}
	var next CandidateUpdate

	next.name = pbAct.GetName()

	if len(pbAct.GetOperatorAddress()) > 0 {
		operatorAddr, err := address.FromString(pbAct.GetOperatorAddress())
		if err != nil {
			return err
		}
		next.operatorAddress = operatorAddr
	}

	if len(pbAct.GetRewardAddress()) > 0 {
		rewardAddr, err := address.FromString(pbAct.GetRewardAddress())
		if err != nil {
			return err
		}
		next.rewardAddress = rewardAddr
	}
	if len(pbAct.GetBlsPubKey()) > 0 {
		next.blsPubKey = make([]byte, len(pbAct.GetBlsPubKey()))
		copy(next.blsPubKey, pbAct.GetBlsPubKey())
		if pop := pbAct.GetBlsPop(); len(pop) > 0 {
			next.blsPop = make([]byte, len(pop))
			copy(next.blsPop, pop)
		}
	}
	*cu = next
	return nil
}

// IntrinsicGas returns the intrinsic gas of a CandidateUpdate
func (cu *CandidateUpdate) IntrinsicGas() (uint64, error) {
	return CandidateUpdateBaseIntrinsicGas, nil
}

// SanityCheck validates the variables in the action
func (cu *CandidateUpdate) SanityCheck() error {
	if !IsValidCandidateName(cu.Name()) {
		return ErrInvalidCanName
	}
	return nil
}

// EthData returns the ABI-encoded data for converting to eth tx
func (cu *CandidateUpdate) EthData() ([]byte, error) {
	if cu.operatorAddress == nil {
		return nil, ErrAddress
	}
	if cu.rewardAddress == nil {
		return nil, ErrAddress
	}
	switch {
	case cu.WithBLS() && len(cu.blsPop) > 0:
		// Post-fork path: rotate the BLS pubkey with a fresh PoP. V2
		// selector signals the calldata carries proof-of-possession.
		data, err := _candidateUpdateWithBLSAndPoPMethod.Inputs.Pack(cu.name,
			common.BytesToAddress(cu.operatorAddress.Bytes()),
			common.BytesToAddress(cu.rewardAddress.Bytes()), cu.blsPubKey, cu.blsPop)
		if err != nil {
			return nil, err
		}
		return append(_candidateUpdateWithBLSAndPoPMethod.ID, data...), nil
	case cu.WithBLS():
		// Legacy WithBLS without PoP — works pre-fork; post-fork the
		// handler rejects this for lacking proof-of-possession.
		data, err := _candidateUpdateWithBLSMethod.Inputs.Pack(cu.name,
			common.BytesToAddress(cu.operatorAddress.Bytes()),
			common.BytesToAddress(cu.rewardAddress.Bytes()), cu.blsPubKey)
		if err != nil {
			return nil, err
		}
		return append(_candidateUpdateWithBLSMethod.ID, data...), nil
	default:
		data, err := _candidateUpdateMethod.Inputs.Pack(cu.name,
			common.BytesToAddress(cu.operatorAddress.Bytes()),
			common.BytesToAddress(cu.rewardAddress.Bytes()))
		if err != nil {
			return nil, err
		}
		return append(_candidateUpdateMethod.ID, data...), nil
	}
}

// NewCandidateUpdateFromABIBinary decodes data into CandidateUpdate action
func NewCandidateUpdateFromABIBinary(data []byte) (*CandidateUpdate, error) {
	var (
		paramsMap = map[string]interface{}{}
		ok        bool
		err       error
		cu        CandidateUpdate
		method    *abi.Method
		withBLS   bool
	)
	// sanity check
	if len(data) <= 4 {
		return nil, errDecodeFailure
	}
	withPoP := false
	switch {
	case bytes.Equal(_candidateUpdateMethod.ID, data[:4]):
		method = &_candidateUpdateMethod
	case bytes.Equal(_candidateUpdateWithBLSMethod.ID, data[:4]):
		method = &_candidateUpdateWithBLSMethod
		withBLS = true
	case bytes.Equal(_candidateUpdateWithBLSAndPoPMethod.ID, data[:4]):
		method = &_candidateUpdateWithBLSAndPoPMethod
		withBLS = true
		withPoP = true
	default:
		return nil, errors.Wrapf(errDecodeFailure, "unknown method prefix %x", data[:4])
	}
	if err := method.Inputs.UnpackIntoMap(paramsMap, data[4:]); err != nil {
		return nil, err
	}
	if cu.name, ok = paramsMap["name"].(string); !ok {
		return nil, errDecodeFailure
	}
	if cu.operatorAddress, err = ethAddrToNativeAddr(paramsMap["operatorAddress"]); err != nil {
		return nil, err
	}
	if cu.rewardAddress, err = ethAddrToNativeAddr(paramsMap["rewardAddress"]); err != nil {
		return nil, err
	}
	if withBLS {
		if cu.blsPubKey, ok = paramsMap["blsPubKey"].([]byte); !ok {
			return nil, errors.Wrapf(errDecodeFailure, "blsPubKey is not []byte: %v", paramsMap["pubKey"])
		}
		if len(cu.blsPubKey) == 0 {
			return nil, errors.Wrapf(errDecodeFailure, "empty BLS public key")
		}
		_, err := crypto.BLS12381PublicKeyFromBytes(cu.blsPubKey)
		if err != nil {
			return nil, errors.Wrap(err, "failed to parse BLS public key")
		}
		if withPoP {
			pop, ok := paramsMap["blsPop"].([]byte)
			if !ok {
				return nil, errors.Wrapf(errDecodeFailure, "blsPop is not []byte: %v", paramsMap["blsPop"])
			}
			if len(pop) == 0 {
				return nil, errors.Wrap(errDecodeFailure, "blsPop is empty")
			}
			cu.blsPop = pop
		}
	}
	return &cu, nil
}

func PackCandidateUpdatedEvent(
	candidate,
	operatorAddress,
	ownerAddress address.Address,
	name string,
	rewardAddress address.Address,
	blsPubKey []byte,
) (Topics, []byte, error) {
	data, err := _candidateUpdateWithBLSEvent.Inputs.NonIndexed().Pack(
		common.BytesToAddress(rewardAddress.Bytes()),
		name,
		common.BytesToAddress(operatorAddress.Bytes()),
		blsPubKey,
	)
	if err != nil {
		return nil, nil, errors.Wrap(err, "failed to pack CandidateUpdateWithBLS event data")
	}
	topics := make(Topics, 3)
	topics[0] = hash.Hash256(_candidateUpdateWithBLSEvent.ID)
	topics[1] = hash.BytesToHash256(candidate.Bytes())
	topics[2] = hash.BytesToHash256(ownerAddress.Bytes())
	return topics, data, nil
}

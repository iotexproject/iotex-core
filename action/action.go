// Copyright (c) 2024 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"bytes"
	"context"
	"math"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
)

const (
	LegacyTxType      = 0
	AccessListTxType  = 1
	DynamicFeeTxType  = 2
	BlobTxType        = 3
	SetCodeTxType     = 4
	FrameTxType       = 6
	MaxFrameTxRawSize = 96 * 1024
)

type (
	// Action is the action that can be executed in protocols. The method is added to avoid mistakenly using empty interface as action.
	Action interface {
		SanityCheck() error
	}

	// EthCompatibleAction is the action which is compatible to be converted to eth tx
	EthCompatibleAction interface {
		EthTo() (*common.Address, error)
		Value() *big.Int
		EthData() ([]byte, error)
	}

	TxContainer interface {
		Unfold(*SealedEnvelope, context.Context, func(context.Context, *common.Address) (bool, bool, bool, error)) error // unfold the tx inside the container
	}

	actionPayload interface {
		IntrinsicGas() (uint64, error)
		SanityCheck() error
		FillAction(*iotextypes.ActionCore)
	}

	hasDestination interface{ Destination() string }

	hasSize interface{ Size() uint32 }

	amountForCost interface{ Amount() *big.Int }

	gasLimitForCost interface{ GasLimitForCost() }

	validateSidecar interface{ ValidateSidecar() error }

	protoForRawHash interface{ ProtoForRawHash() *iotextypes.ActionCore }
)

// Sign signs the action using sender's private key
func Sign(act Envelope, sk crypto.PrivateKey) (*SealedEnvelope, error) {
	sealed := &SealedEnvelope{
		Envelope:  act,
		srcPubkey: sk.PublicKey(),
	}

	h, err := sealed.envelopeHash()
	if err != nil {
		return sealed, errors.Wrap(err, "failed to generate envelope hash")
	}
	sig, err := sk.Sign(h[:])
	if err != nil {
		return sealed, ErrInvalidSender
	}
	sealed.signature = sig
	return sealed, nil
}

// FakeSeal creates a SealedActionEnvelope without signature.
// This method should be only used in tests.
func FakeSeal(act Envelope, pubk crypto.PublicKey) *SealedEnvelope {
	return FakeSealWithEncoding(act, pubk, iotextypes.Encoding_IOTEX_PROTOBUF)
}

// FakeSealWithEncoding creates a SealedEnvelope with a specific encoding without signature.
// This method should be only used in tests.
func FakeSealWithEncoding(act Envelope, pubk crypto.PublicKey, encoding iotextypes.Encoding) *SealedEnvelope {
	return &SealedEnvelope{
		Envelope:  act,
		srcPubkey: pubk,
		encoding:  encoding,
	}
}

// AssembleSealedEnvelope assembles a SealedEnvelope using Envelope, Sender Address and Signature.
// This method should be only used in tests.
func AssembleSealedEnvelope(act Envelope, pk crypto.PublicKey, sig []byte) *SealedEnvelope {
	sealed := &SealedEnvelope{
		Envelope:  act,
		srcPubkey: pk,
		signature: sig,
	}
	return sealed
}

// CalculateIntrinsicGas returns the intrinsic gas of an action
func CalculateIntrinsicGas(baseIntrinsicGas uint64, payloadGas uint64, payloadSize uint64) (uint64, error) {
	if payloadGas == 0 && payloadSize == 0 {
		return baseIntrinsicGas, nil
	}
	if (math.MaxUint64-baseIntrinsicGas)/payloadGas < payloadSize {
		return 0, ErrInsufficientFunds
	}
	return payloadSize*payloadGas + baseIntrinsicGas, nil
}

// FloorDataGas computes the minimum gas required for a transaction based on its data tokens (EIP-7623).
func FloorDataGas(data []byte) (uint64, error) {
	var (
		z      = uint64(bytes.Count(data, []byte{0}))
		nz     = uint64(len(data)) - z
		tokens = nz*TxTokenPerNonZeroByte + z
	)
	// Check for overflow
	if (math.MaxUint64-TxGas)/TxCostFloorPerToken < tokens {
		return 0, ErrGasUintOverflow
	}
	// Minimum gas required for a transaction based on its data tokens (EIP-7623).
	return TxGas + tokens*TxCostFloorPerToken, nil
}

// IsSystemAction determine whether input action belongs to system action
func IsSystemAction(act *SealedEnvelope) bool {
	switch act.Action().(type) {
	case *GrantReward, *PutPollResult, *ScheduleCandidateDeactivation:
		return true
	default:
		return false
	}
}

func CheckTransferAddress(act Action) error {
	switch act := act.(type) {
	case *Transfer:
		if _, err := address.FromString(act.recipient); err != nil {
			return errors.Wrapf(err, "invalid address %s", act.recipient)
		}
	default:
		// other actions have this check in their SanityCheck
	}
	return nil
}

// ethAddress converts an IoTeX address with a 20-byte representation to Ethereum.
// Special text addresses are valid for native actions but have no such representation.
func ethAddress(addr address.Address) (common.Address, error) {
	if addr == nil {
		return common.Address{}, ErrAddress
	}
	if address.IsAddrV1Special(addr.String()) {
		return common.Address{}, errors.Wrap(ErrAddress, "special address has no Ethereum representation")
	}
	b := addr.Bytes()
	if len(b) != common.AddressLength {
		return common.Address{}, errors.Wrapf(ErrAddress, "Ethereum address must be %d bytes", common.AddressLength)
	}
	return common.BytesToAddress(b), nil
}

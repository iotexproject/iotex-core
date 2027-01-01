// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"github.com/pkg/errors"
)

// constants for EIP-1559 dynamic fee
const (
	DefaultBaseFeeChangeDenominator = 8             // Bounds the amount the base fee can change between blocks.
	DefaultElasticityMultiplier     = 2             // Bounds the maximum gas limit an EIP-1559 block may have.
	InitialBaseFee                  = 1000000000000 // Initial base fee for EIP-1559 blocks.
)

// vars
var (
	ErrAddress            = errors.New("invalid address")
	ErrVotee              = errors.New("votee is not a candidate")
	ErrNotFound           = errors.New("action not found")
	ErrChainID            = errors.New("invalid chainID")
	ErrExistedInPool      = errors.New("known transaction")
	ErrReplaceUnderpriced = errors.New("replacement transaction underpriced")
	ErrSystemActionNonce  = errors.New("invalid system action nonce")
	ErrNonceTooLow        = errors.New("nonce too low")
	ErrUnderpriced        = errors.New("transaction underpriced")
	ErrNegativeValue      = errors.New("negative value")
	ErrGasFeeCapTooLow    = errors.New("fee cap less than base fee")
	ErrIntrinsicGas       = errors.New("intrinsic gas too low")
	ErrInsufficientFunds  = errors.New("insufficient funds for gas * price + value")
	ErrNonceTooHigh       = errors.New("nonce too high")
	ErrInvalidSender      = errors.New("invalid sender")
	ErrTxPoolOverflow     = errors.New("txpool is full")
	ErrGasLimit           = errors.New("exceeds block gas limit")
	ErrOversizedData      = errors.New("oversized data")
	ErrNilProto           = errors.New("empty action proto to load")
	ErrInvalidProto       = errors.New("invalid action proto to load")
	ErrNilAction          = errors.New("nil action to load proto")
	ErrInvalidAct         = errors.New("invalid action type")
	ErrInvalidABI         = errors.New("invalid abi binary data")
	ErrGasTipOverFeeCap   = errors.New("tip cap is greater than fee cap")
	ErrMissRequiredField  = errors.New("missing required field")
	ErrValueVeryHigh      = errors.New("value is very high")
	ErrGasUintOverflow    = errors.New("gas uint64 overflow")
	// ErrFloorDataGas is returned if the transaction is specified to use less gas
	// than required for the data floor cost.
	ErrFloorDataGas = errors.New("insufficient gas for floor data gas cost")
	// ErrFrameTxAdmissionTimeout is returned when local Type 0x06 FrameTx
	// prefix verification exceeds the wall-clock admission timeout. Callers
	// must not penalize forwarding peers for local timeouts.
	ErrFrameTxAdmissionTimeout = errors.New("frame tx admission verification timed out")
	// ErrFrameTxStateChanged asks admission to retry on a stable local parent.
	ErrFrameTxStateChanged = errors.New("frame tx admission state changed")
	// ErrFrameTxExpired is returned when a Type 0x06 FrameTx's expiry
	// verifier frame would reject the block time admission checks against.
	// It reflects the local view of the chain tip, so gossip treats it as a
	// stale transaction rather than a failure of the forwarding peer.
	ErrFrameTxExpired = errors.New("frame tx expires before the projected block time")
	// ErrFrameTxAdmissionDisabled is returned when node-local FrameTx
	// admission policy mode is set to "off".
	ErrFrameTxAdmissionDisabled = errors.New("frame tx admission is disabled by local policy")
	// ErrFrameTxPolicyRejected is returned when a Type 0x06 FrameTx does not
	// satisfy the node's local FrameTx admission policy mode (e.g. "official").
	ErrFrameTxPolicyRejected = errors.New("frame tx rejected by local admission policy")
)

// LoadErrorDescription loads corresponding description related to the error
func LoadErrorDescription(err error) string {
	switch errors.Cause(err) {
	case ErrOversizedData, ErrTxPoolOverflow, ErrInvalidSender, ErrNonceTooHigh, ErrInsufficientFunds, ErrIntrinsicGas, ErrChainID, ErrNotFound, ErrVotee, ErrAddress, ErrExistedInPool, ErrReplaceUnderpriced, ErrNonceTooLow, ErrUnderpriced, ErrNegativeValue:
		return err.Error()
	default:
		return "Unknown"
	}
}

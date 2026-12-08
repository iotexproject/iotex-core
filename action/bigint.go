// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"fmt"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
)

// uint256 needs at most 78 decimal digits; 256 leaves ample headroom while
// preventing quadratic parsing of untrusted significant digits.
const maxDecimalBigIntLen = 256

// ErrDecimalTooLong is returned by ValidateProtoDecimalLengths when a decimal
// string field carries more significant digits than any valid amount can.
var ErrDecimalTooLong = errors.New("decimal string is too long")

// ValidateProtoDecimalLengths rejects an action whose decimal string fields
// carry more than maxDecimalBigIntLen significant digits. big.Int.SetString is
// quadratic in the number of digits and runs before the signature is checked,
// so an unbounded field is costly to parse.
//
// It is an ingress-only check: call it on actions received from untrusted
// remote sources (p2p gossip, API requests) BEFORE the action is decoded. It
// must NOT be called from, or folded into, LoadProto / block deserialization:
// an oversized field that decoded on some historical block has to keep
// decoding identically, or block replay diverges.
//
// The scan is linear in the field length and never parses the number, so a
// field that is not a valid decimal but is short enough passes here and is
// left for LoadProto to reject.
func ValidateProtoDecimalLengths(pbAct *iotextypes.Action) error {
	core := pbAct.GetCore()
	if core == nil {
		return nil
	}
	fields := [...]struct {
		name, value string
	}{
		{"gasPrice", core.GetGasPrice()},
		{"gasFeeCap", core.GetGasFeeCap()},
		{"gasTipCap", core.GetGasTipCap()},
		{"blobFeeCap", core.GetBlobTxData().GetBlobFeeCap()},
		{"transfer amount", core.GetTransfer().GetAmount()},
		{"execution amount", core.GetExecution().GetAmount()},
		{"stakeCreate stakedAmount", core.GetStakeCreate().GetStakedAmount()},
		{"stakeAddDeposit amount", core.GetStakeAddDeposit().GetAmount()},
		{"candidateRegister stakedAmount", core.GetCandidateRegister().GetStakedAmount()},
		{"claimFromRewardingFund amount", core.GetClaimFromRewardingFund().GetAmount()},
		{"depositToRewardingFund amount", core.GetDepositToRewardingFund().GetAmount()},
	}
	for _, f := range fields {
		if n := significantDecimalLen(f.value); n > maxDecimalBigIntLen {
			return errors.Wrapf(ErrDecimalTooLong, "%s has %d significant digits, max %d", f.name, n, maxDecimalBigIntLen)
		}
	}
	return nil
}

// significantDecimalLen returns the length of s after dropping an optional
// sign and all leading zeros, in time linear in len(s).
func significantDecimalLen(s string) int {
	if len(s) > 0 && (s[0] == '+' || s[0] == '-') {
		s = s[1:]
	}
	i := 0
	for i < len(s) && s[i] == '0' {
		i++
	}
	return len(s) - i
}

// formatDecimalForErr bounds the size of untrusted decimals in errors.
func formatDecimalForErr(s string) string {
	if len(s) <= 64 {
		return s
	}
	return fmt.Sprintf("<len=%d>", len(s))
}

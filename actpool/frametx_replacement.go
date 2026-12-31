// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"math/big"

	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/action"
)

// FrameTxReplacementBumpPercent is how much a FrameTx must raise both its
// MaxFee and its MaxPriorityFeePerGas to replace a FrameTx with the same
// sender and nonce, whether that nonce is executable or gapped. It is the
// usual Ethereum txpool rule. The raw fields are compared: GasFeeCap() is
// MaxFee divided by gas and rounded down, which would turn away a raise of
// exactly 10%.
const FrameTxReplacementBumpPercent = 10

// frameTxFeeRaised reports whether newFee is strictly higher than oldFee
// and at least FrameTxReplacementBumpPercent higher; nil counts as zero.
func frameTxFeeRaised(oldFee, newFee *big.Int) bool {
	o, n := new(big.Int), new(big.Int)
	if oldFee != nil {
		o.Set(oldFee)
	}
	if newFee != nil {
		n.Set(newFee)
	}
	if n.Cmp(o) <= 0 {
		return false
	}
	lhs := n.Mul(n, big.NewInt(100))
	rhs := o.Mul(o, big.NewInt(100+FrameTxReplacementBumpPercent))
	return lhs.Cmp(rhs) >= 0
}

// FrameTxReplacementAllowed reports whether a FrameTx with newMaxFee and
// newTip may replace a FrameTx with oldMaxFee and oldTip. The pool and
// gossip both use it.
func FrameTxReplacementAllowed(oldMaxFee, oldTip, newMaxFee, newTip *big.Int) bool {
	return frameTxFeeRaised(oldMaxFee, newMaxFee) && frameTxFeeRaised(oldTip, newTip)
}

// FrameTxFees returns the MaxFee and MaxPriorityFeePerGas fields of a FrameTx.
func FrameTxFees(selp *action.SealedEnvelope) (maxFee, tip *big.Int, err error) {
	ethTx, err := selp.ToEthTx()
	if err != nil {
		return nil, nil, err
	}
	ftx, ok := ethTx.FrameTxData()
	if !ok {
		return nil, nil, errors.New("not a frame transaction")
	}
	if ftx.Fees.MaxFee != nil {
		maxFee = ftx.Fees.MaxFee.ToBig()
	}
	if ftx.Fees.MaxPriorityFeePerGas != nil {
		tip = ftx.Fees.MaxPriorityFeePerGas.ToBig()
	}
	return maxFee, tip, nil
}

func checkFrameTxReplacement(old, act *action.SealedEnvelope) error {
	oldMaxFee, oldTip, err := FrameTxFees(old)
	if err != nil {
		return err
	}
	newMaxFee, newTip, err := FrameTxFees(act)
	if err != nil {
		return err
	}
	if !FrameTxReplacementAllowed(oldMaxFee, oldTip, newMaxFee, newTip) {
		return errors.Wrapf(action.ErrReplaceUnderpriced,
			"frame tx replacement must raise max fee and max priority fee by %d%%: max fee %s -> %s, tip %s -> %s",
			FrameTxReplacementBumpPercent, oldMaxFee, newMaxFee, oldTip, newTip)
	}
	return nil
}

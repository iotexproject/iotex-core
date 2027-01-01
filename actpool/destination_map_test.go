// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"bytes"
	"math/big"
	"testing"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestDestinationMapActionsByDestinationDeterministicOrder(t *testing.T) {
	r := require.New(t)
	dest := identityset.Address(0).String()

	dm := &destinationMap{
		acts: make(map[string]map[hash.Hash256]*action.SealedEnvelope),
	}

	makeTransfer := func(senderIdx int, nonce uint64, amount int64) *action.SealedEnvelope {
		tsf := action.NewTransfer(big.NewInt(amount), dest, nil)
		elp := (&action.EnvelopeBuilder{}).SetNonce(nonce).SetGasLimit(20000).SetGasPrice(big.NewInt(1)).SetAction(tsf).Build()
		selp, err := action.Sign(elp, identityset.PrivateKey(senderIdx))
		r.NoError(err)
		return selp
	}

	// Multiple senders with the same nonce, plus same sender + same nonce with different payloads (hashes),
	// plus a higher nonce to verify primary ordering.
	acts := []*action.SealedEnvelope{
		makeTransfer(1, 2, 10),
		makeTransfer(2, 1, 10),
		makeTransfer(3, 1, 10),
		makeTransfer(4, 1, 10),
		makeTransfer(2, 1, 20),
		makeTransfer(2, 1, 30),
	}
	for _, a := range acts {
		r.NoError(dm.addAction(a))
	}

	var firstOrder []hash.Hash256
	for iter := 0; iter < 50; iter++ {
		got := dm.actionsByDestination(dest)
		r.Len(got, len(acts))

		hashes := make([]hash.Hash256, len(got))
		for i, a := range got {
			h, err := a.Hash()
			r.NoError(err)
			hashes[i] = h
			if i > 0 {
				prev := got[i-1]
				prevH := hashes[i-1]
				if prev.Nonce() != a.Nonce() {
					r.Less(prev.Nonce(), a.Nonce())
				} else if prev.SenderAddress().String() != a.SenderAddress().String() {
					r.Less(prev.SenderAddress().String(), a.SenderAddress().String())
				} else {
					r.Less(bytes.Compare(prevH[:], h[:]), 0)
				}
			}
		}
		if iter == 0 {
			firstOrder = hashes
		} else {
			r.Equal(firstOrder, hashes)
		}
	}
}

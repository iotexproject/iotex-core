// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
)

func TestTxContainerSetCodeSanityCheck(t *testing.T) {
	r := require.New(t)

	validAuth := types.SetCodeAuthorization{
		ChainID: *uint256.NewInt(4689),
		Address: common.HexToAddress("0x000000000000000000000000000000000000dEaD"),
		Nonce:   1,
	}

	t.Run("valid SetCodeTx passes sanity check", func(t *testing.T) {
		tx := types.NewTx(&types.SetCodeTx{
			ChainID:   uint256.NewInt(4689),
			Nonce:     1,
			GasTipCap: uint256.NewInt(10),
			GasFeeCap: uint256.NewInt(20),
			Gas:       50_000,
			To:        common.HexToAddress("0x0000000000000000000000000000000000001234"),
			Value:     uint256.NewInt(0),
			AuthList:  []types.SetCodeAuthorization{validAuth},
		})
		c := &txContainer{tx: tx}
		r.NoError(c.SanityCheck())
	})

	t.Run("rejects SetCodeTx with empty authorizations", func(t *testing.T) {
		tx := types.NewTx(&types.SetCodeTx{
			ChainID:   uint256.NewInt(4689),
			Nonce:     1,
			GasTipCap: uint256.NewInt(10),
			GasFeeCap: uint256.NewInt(20),
			Gas:       50_000,
			To:        common.HexToAddress("0x0000000000000000000000000000000000001234"),
			Value:     uint256.NewInt(0),
			AuthList:  nil,
		})
		c := &txContainer{tx: tx}
		r.ErrorIs(c.SanityCheck(), ErrInvalidAct)
	})

	t.Run("rejects SetCodeTx with tipCap exceeding feeCap", func(t *testing.T) {
		tx := types.NewTx(&types.SetCodeTx{
			ChainID:   uint256.NewInt(4689),
			Nonce:     1,
			GasTipCap: uint256.NewInt(30),
			GasFeeCap: uint256.NewInt(20),
			Gas:       50_000,
			To:        common.HexToAddress("0x0000000000000000000000000000000000001234"),
			Value:     uint256.NewInt(0),
			AuthList:  []types.SetCodeAuthorization{validAuth},
		})
		c := &txContainer{tx: tx}
		r.ErrorIs(c.SanityCheck(), ErrGasTipOverFeeCap)
	})
}

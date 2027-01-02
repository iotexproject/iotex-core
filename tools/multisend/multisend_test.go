// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"fmt"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMultiSendAmountValidation(t *testing.T) {
	maxUint256 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	overUint256 := new(big.Int).Lsh(big.NewInt(1), 256)
	validAddr := "io19sdfxkwegeaenvxk2kjqf98al52gm56wa2eqks"

	tests := []struct {
		name    string
		amount  string
		wantErr bool
	}{
		{"positive small", "1", false},
		{"max uint256", maxUint256.String(), false},
		{"zero rejected", "0", true},
		{"negative rejected", "-1", true},
		{"overflow uint256 rejected", overUint256.String(), true},
		{"non-numeric rejected", "abc", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			payload := fmt.Sprintf(`{"targets":[{"recipient":%q,"amount":%q}],"payload":"test"}`, validAddr, tc.amount)
			out, err := multiSend([]string{payload})
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NotEmpty(t, out)
		})
	}
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package validator

import (
	"math"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateStakeDuration(t *testing.T) {
	r := require.New(t)

	twoPow64 := new(big.Int).Lsh(big.NewInt(1), 64)
	overMaxInt64 := new(big.Int).Add(big.NewInt(math.MaxInt64), big.NewInt(1))

	cases := []struct {
		name    string
		val     *big.Int
		wantErr bool
	}{
		{"nil rejected", nil, true},
		{"zero valid", big.NewInt(0), false},
		{"multiple of 7 valid", big.NewInt(14), false},
		{"max 1050 valid", big.NewInt(1050), false},
		{"negative rejected", big.NewInt(-7), true},
		{"non-multiple rejected", big.NewInt(10), true},
		{"over 1050 rejected", big.NewInt(1057), true},
		{"2^64 overflow rejected", twoPow64, true},
		{"MaxInt64+1 rejected", overMaxInt64, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			r.NotPanics(func() {
				err = ValidateStakeDuration(tc.val)
			})
			if tc.wantErr {
				r.ErrorIs(err, ErrInvalidStakeDuration)
			} else {
				r.NoError(err)
			}
		})
	}
}

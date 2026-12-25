// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package genesis

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateAtlanticHeight(t *testing.T) {
	r := require.New(t)

	// Unset (MaxUint64) passes.
	g := TestDefault()
	g.ZanzibarBlockHeight = math.MaxUint64
	g.AtlanticBlockHeight = math.MaxUint64
	r.NoError(g.validate())

	// Atlantic < Yap fails.
	g.YapBlockHeight = 100
	g.AtlanticBlockHeight = 99
	r.ErrorContains(g.validate(), "atlanticHeight")

	// Atlantic == 0 fails (even when Yap == 0, because system contracts deploy on height >= 1).
	g.YapBlockHeight = 0
	g.AtlanticBlockHeight = 0
	r.ErrorContains(g.validate(), "atlanticHeight must be >= 1")

	// Atlantic >= Yap && >= 1 passes.
	g.YapBlockHeight = 100
	g.AtlanticBlockHeight = 100
	r.NoError(g.validate())
	g.AtlanticBlockHeight = 150
	r.NoError(g.validate())
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

//go:build purego

package sysinfo

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Run with `go test -tags purego`: a purego build must never report acceleration.
func TestDetectPureGoNeverYes(t *testing.T) {
	require.True(t, CurrentFeatures().PureGo)
	require.NotEqual(t, Yes, Detect().SHA2Accel)
}

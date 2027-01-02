// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/config"
)

func TestRedactConfig(t *testing.T) {
	orig := config.Default
	orig.Chain.ProducerPrivKey = "deadbeef01"
	orig.Chain.ProducerPrivKeyRange = "[deadbeef02]"
	orig.Network.MasterKey = "deadbeef03"

	redacted := redactConfig(orig)
	logged := fmt.Sprintf("%+v", redacted)

	require.NotContains(t, logged, "deadbeef01")
	require.NotContains(t, logged, "deadbeef02")
	require.NotContains(t, logged, "deadbeef03")
	require.Equal(t, "[REDACTED]", redacted.Chain.ProducerPrivKey)
	require.Equal(t, "[REDACTED]", redacted.Chain.ProducerPrivKeyRange)
	require.Equal(t, "[REDACTED]", redacted.Network.MasterKey)

	// Original config must remain untouched for server initialization.
	require.Equal(t, "deadbeef01", orig.Chain.ProducerPrivKey)
	require.Equal(t, "[deadbeef02]", orig.Chain.ProducerPrivKeyRange)
	require.Equal(t, "deadbeef03", orig.Network.MasterKey)

	// Empty fields stay empty.
	empty := redactConfig(config.Config{})
	require.Empty(t, empty.Chain.ProducerPrivKey)
	require.Empty(t, empty.Chain.ProducerPrivKeyRange)
	require.Empty(t, empty.Network.MasterKey)
}

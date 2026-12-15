// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
)

// cancelDuringReplay cancels the request while its preceding actions replay.
type cancelDuringReplay struct {
	*replaySpyFactory
	cancel context.CancelFunc
}

func (f *cancelDuringReplay) WorkingSetAtTransaction(ctx context.Context, height uint64, acts ...*action.SealedEnvelope) (protocol.StateManagerWithCloser, error) {
	f.cancel()
	return f.replaySpyFactory.WorkingSetAtTransaction(ctx, height, acts...)
}

// A request cancelled during the replay of preceding actions stops at the
// replay, as a timeout does, instead of going on to trace.
func TestTraceTransactionReplayStopsOnRequestCancel(t *testing.T) {
	core, spy, hash, cleanup := setupTwoTxBlock(t)
	defer cleanup()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	core.sf = &cancelDuringReplay{replaySpyFactory: spy, cancel: cancel}
	_, _, _, err := core.TraceTransaction(ctx, hash, traceCfg())
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "replaying 1 preceding actions")
	require.Equal(t, 1, spy.replays)
	// the slot is released on the error path
	fillTraceSlots(t)()
}

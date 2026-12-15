// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"context"
	"encoding/hex"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/eth/tracers/logger"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/state/factory"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

// replaySpyFactory counts the historical replays a request starts.
type replaySpyFactory struct {
	factory.Factory
	replays int
}

func (f *replaySpyFactory) WorkingSetAtTransaction(ctx context.Context, height uint64, acts ...*action.SealedEnvelope) (protocol.StateManagerWithCloser, error) {
	f.replays++
	return f.Factory.WorkingSetAtTransaction(ctx, height, acts...)
}

// fillTraceSlots takes every trace slot and returns the release func.
func fillTraceSlots(t *testing.T) func() {
	t.Helper()
	var releases []func()
	for {
		release, err := acquireTraceSlot()
		if err != nil {
			require.ErrorIs(t, err, errTooManyTraces)
			break
		}
		releases = append(releases, release)
	}
	require.Len(t, releases, maxConcurrentTraces)
	return func() {
		for _, r := range releases {
			r()
		}
	}
}

// setupTwoTxBlock commits one block holding two executions and returns the
// hash of the second one, which has one preceding action to replay.
func setupTwoTxBlock(t *testing.T) (*coreService, *replaySpyFactory, string, func()) {
	t.Helper()
	r := require.New(t)
	chainCfg := newConfig()
	chainCfg.chain.HistoryIndexPath = t.TempDir()
	svr, bc, _, ap, cleanup := setupTestCoreServiceWithConfig(chainCfg)
	ctx := context.Background()
	for nonce := uint64(1); nonce <= 2; nonce++ {
		tsf, err := action.SignedExecution(identityset.Address(29).String(),
			identityset.PrivateKey(29), nonce, big.NewInt(0), testutil.TestGasLimit,
			big.NewInt(testutil.TestGasPriceInt64), []byte{})
		r.NoError(err)
		r.NoError(ap.Add(ctx, tsf))
	}
	blk, err := bc.MintNewBlock(testutil.TimestampNow())
	r.NoError(err)
	r.NoError(bc.CommitBlock(blk))
	core := svr.(*coreService)
	spy := &replaySpyFactory{Factory: core.sf}
	core.sf = spy
	// the second execution has one action to replay before it
	r.Len(blk.Actions, 2+1) // two executions and the block reward
	last, err := blk.Actions[1].Hash()
	r.NoError(err)
	return core, spy, hex.EncodeToString(last[:]), func() {
		r.NoError(bc.Stop(ctx))
		cleanup()
	}
}

func traceCfg() *tracers.TraceConfig {
	return &tracers.TraceConfig{Config: &logger.Config{EnableMemory: true, EnableReturnData: true}}
}

func TestTraceTransactionSlotsFullSkipsReplay(t *testing.T) {
	core, spy, hash, cleanup := setupTwoTxBlock(t)
	defer cleanup()
	release := fillTraceSlots(t)
	_, _, _, err := core.TraceTransaction(context.Background(), hash, traceCfg())
	require.ErrorIs(t, err, errTooManyTraces)
	require.Zero(t, spy.replays, "no historical working set may be built without a trace slot")
	release()

	// with slots free the same request replays and traces as before
	_, receipt, _, err := core.TraceTransaction(context.Background(), hash, traceCfg())
	require.NoError(t, err)
	require.Equal(t, uint64(1), receipt.Status)
	require.Equal(t, 1, spy.replays)
	// and gives its slot back
	release2 := fillTraceSlots(t)
	release2()
}

func TestTraceTransactionReplayTimeout(t *testing.T) {
	core, spy, hash, cleanup := setupTwoTxBlock(t)
	defer cleanup()
	timeout := "1ns"
	cfg := traceCfg()
	cfg.Timeout = &timeout
	_, _, _, err := core.TraceTransaction(context.Background(), hash, cfg)
	require.ErrorIs(t, err, errTraceReplayTimeout)
	require.Equal(t, 1, spy.replays)
	// the slot is released on the error path
	fillTraceSlots(t)()
}

// Every other trace entry point takes its slot before building any state.
func TestTraceEntryPointsSlotsFull(t *testing.T) {
	core, spy, _, cleanup := setupTwoTxBlock(t)
	defer cleanup()
	release := fillTraceSlots(t)
	defer release()
	ctx := context.Background()

	_, _, _, err := core.TraceBlockByNumber(ctx, core.bc.TipHeight(), traceCfg())
	require.ErrorIs(t, err, errTooManyTraces)
	_, _, _, err = core.TraceCall(ctx, identityset.Address(29), 0, identityset.Address(28).String(), 0, big.NewInt(0), 0, nil, traceCfg())
	require.ErrorIs(t, err, errTooManyTraces)
	require.Zero(t, spy.replays)
}

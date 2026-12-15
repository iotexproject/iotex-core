// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rewarding

import (
	"context"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/eracow"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// rangeScanRefusingSM behaves like the erigon simulation store: everything
// works except an ordered range scan, which fails with scanErr.
type rangeScanRefusingSM struct {
	protocol.StateManager
	scanErr error
	scans   int
}

func (s *rangeScanRefusingSM) States(opts ...protocol.StateOption) (uint64, state.Iterator, error) {
	cfg, err := protocol.CreateStateConfig(opts...)
	if err != nil {
		return 0, nil, err
	}
	if cfg.RangeMin != nil || cfg.RangeMax != nil {
		s.scans++
		return 0, nil, s.scanErr
	}
	return s.StateManager.States(opts...)
}

func erigonLikeScanErr() error {
	return errors.Wrap(db.ErrNotSupported, "erigon store does not support ordered range scan")
}

// plantStaleEraCopy writes one copy under a sealed era (no window is open, so
// it is garbage) and returns its key.
func plantStaleEraCopy(t *testing.T, sm protocol.StateManager) []byte {
	t.Helper()
	key := eracow.EntryKey(10, eracow.Kind(1), []byte("stale"))
	_, err := sm.PutState(
		&eracow.Entry{Exists: true, Data: []byte("v")},
		protocol.NamespaceOption(eracow.Namespace),
		protocol.KeyOption(key),
	)
	require.NoError(t, err)
	return key
}

func staleEraCopyExists(t *testing.T, sm protocol.StateReader, key []byte) bool {
	t.Helper()
	var e eracow.Entry
	_, err := sm.State(&e, protocol.NamespaceOption(eracow.Namespace), protocol.KeyOption(key))
	if errors.Cause(err) == state.ErrStateNotExist {
		return false
	}
	require.NoError(t, err)
	return true
}

func TestCreatePreStatesEraCOWGarbageOnRangeScanlessStore(t *testing.T) {
	marks := map[string]func(context.Context) context.Context{
		"real block":     func(ctx context.Context) context.Context { return ctx },
		"trace replay":   evm.WithTraceReplayCtx,
		"api simulation": evm.WithAPISimulationCtx,
	}
	for name, mark := range marks {
		simulated := name != "real block"
		t.Run(name+"/refusing store", func(t *testing.T) {
			r := require.New(t)
			ctx, sm, p, _, _ := newVoterRewardCtx(t, true)
			key := plantStaleEraCopy(t, sm)
			wrapped := &rangeScanRefusingSM{StateManager: sm, scanErr: erigonLikeScanErr()}
			err := p.collectEraCOWGarbage(mark(ctx), wrapped)
			r.Equal(1, wrapped.scans, "the collection must have tried the scan")
			if simulated {
				// the replay goes on; nothing was deleted
				r.NoError(err)
			} else {
				// a real block still fails, byte-for-byte the previous behaviour
				r.Error(err)
				r.ErrorIs(err, db.ErrNotSupported)
				r.Contains(err.Error(), "failed to collect era copy-on-write garbage")
			}
			r.True(staleEraCopyExists(t, sm, key))
		})
		t.Run(name+"/scannable store", func(t *testing.T) {
			r := require.New(t)
			ctx, sm, p, _, _ := newVoterRewardCtx(t, true)
			key := plantStaleEraCopy(t, sm)
			r.NoError(p.collectEraCOWGarbage(mark(ctx), sm))
			r.False(staleEraCopyExists(t, sm, key), "the collection runs as usual when ranges can be scanned")
		})
	}
}

// Only ErrNotSupported is forgiven, and only for a simulation.
func TestCreatePreStatesEraCOWGarbageOtherScanErrors(t *testing.T) {
	for name, mark := range map[string]func(context.Context) context.Context{
		"real block":   func(ctx context.Context) context.Context { return ctx },
		"trace replay": evm.WithTraceReplayCtx,
	} {
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			ctx, sm, p, _, _ := newVoterRewardCtx(t, true)
			plantStaleEraCopy(t, sm)
			boom := errors.New("disk on fire")
			err := p.collectEraCOWGarbage(mark(ctx), &rangeScanRefusingSM{StateManager: sm, scanErr: boom})
			r.ErrorIs(err, boom)
		})
	}
}

// A simulation and a real block must leave identical state when the scan
// works, so the skip is the only difference between them.
func TestCreatePreStatesEraCOWGarbageSimulationMatchesRealBlock(t *testing.T) {
	r := require.New(t)
	ctx, real, p, _, _ := newVoterRewardCtx(t, true)
	_, sim, _, _, _ := newVoterRewardCtx(t, true)
	for _, sm := range []protocol.StateManager{real, sim} {
		plantStaleEraCopy(t, sm)
	}
	r.NoError(p.collectEraCOWGarbage(ctx, real))
	r.NoError(p.collectEraCOWGarbage(evm.WithTraceReplayCtx(ctx), sim))
	rn, rIter, rErr := real.States(protocol.NamespaceOption(eracow.Namespace))
	sn, sIter, sErr := sim.States(protocol.NamespaceOption(eracow.Namespace))
	r.Equal(rErr == nil, sErr == nil)
	r.Equal(rn, sn)
	if rErr == nil {
		r.Equal(rIter.Size(), sIter.Size())
	}
}

// The garbage collection is the only range scan a simulation may skip. The
// voter drain scans the frozen voter index to decide who is paid, so skipping it
// would change rewards and every later state: on a store that cannot scan, a
// simulated drain must fail with the store's error, not go on.
func TestSimulatedVoterDrainFailsOnRangeScanlessStore(t *testing.T) {
	r := require.New(t)
	ctx, sm, p, _, _ := newVoterRewardCtx(t, true)
	delegate := identityset.Address(4)
	newDrainScenario(t, ctx, sm, p, make([]byte, 20), 1_000_000,
		[]iip59NativeSeed{{delegate: delegate, voter: voterWithPrefix(0x20, 0), amount: 1_000_000_000_000_000_000}}, nil)

	wrapped := &rangeScanRefusingSM{StateManager: sm, scanErr: erigonLikeScanErr()}
	_, _, err := p.GrantVoterRewardChunk(evm.WithTraceReplayCtx(ctx), wrapped)
	r.ErrorIs(err, db.ErrNotSupported)
	r.Contains(err.Error(), "scan voter range")
}

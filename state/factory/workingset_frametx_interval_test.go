// Copyright (c) 2026 IoTeX Foundation
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

type skippedSlotRecorder struct {
	actpool.ActPool
	skipped []bool
}

func (*skippedSlotRecorder) FrameTxPayer(*action.SealedEnvelope) address.Address { return nil }

func (p *skippedSlotRecorder) ReportFrameTxMintFailureWithContext(_ context.Context, _ *action.SealedEnvelope, _ uint64, _ error, skippedSlot bool) (bool, uint64) {
	p.skipped = append(p.skipped, skippedSlot)
	return false, 0
}

func TestFrameTxSkippedSlotUsesInjectedInterval(t *testing.T) {
	for _, tc := range []struct {
		name     string
		interval time.Duration
		after    time.Duration
		skipped  bool
		injected bool
	}{
		{"one interval", 2500 * time.Millisecond, 2500 * time.Millisecond, false, true},
		{"exactly two intervals", 2500 * time.Millisecond, 5 * time.Second, false, true},
		{"three intervals", 2500 * time.Millisecond, 7500 * time.Millisecond, true, true},
		{"within custom interval", 5 * time.Second, 7500 * time.Millisecond, false, true},
		{"past custom interval", 5 * time.Second, 12500 * time.Millisecond, true, true},
		{"direct factory fallback", 0, time.Minute, true, false},
		{"zero callback falls back", 0, time.Minute, true, true},
		{"negative callback falls back", -time.Second, time.Minute, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			h, senders := latePassFixture(t, 1, func(context.Context, common.Address) error {
				return &evm.FrameTxPrefixFailureError{Err: errors.New("modeled prefix failure"), GasUsed: 200}
			})
			if tc.injected {
				h.sf.(*stateDB).blockInterval = func(uint64) time.Duration { return tc.interval }
			}
			r.NoError(h.ap.Add(context.Background(), makeDeclaredGasFrameTx(t, senders[0], 1, 40_000, 100, nil)))
			pool := &skippedSlotRecorder{ActPool: h.ap}
			ctx := h.nextBlockContext(context.Background(), h.tip.Timestamp.Add(tc.after))
			_, err := h.sf.Mint(ctx, pool, identityset.PrivateKey(h.producer))
			r.NoError(err)
			r.Equal([]bool{tc.skipped}, pool.skipped)
		})
	}
}

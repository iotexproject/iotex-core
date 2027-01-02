// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_actpool"
)

func TestMint_ShortCircuitsOptionalSelectionOnExpiredContext(t *testing.T) {
	for _, tc := range []struct {
		name    string
		makeCtx func() (context.Context, context.CancelFunc)
	}{
		{
			name: "expired deadline",
			makeCtx: func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			},
		},
		{
			name: "canceled context",
			makeCtx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, cancel
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			baseCtx, cancel := tc.makeCtx()
			defer cancel()

			proposer, validator, ctx := newPoisonMintEnv(t, &poisonProtocol{}, false, baseCtx)
			ctrl := gomock.NewController(t)
			ap := mock_actpool.NewMockActPool(ctrl)
			// With an expired/canceled context, optional user-action and bundle
			// selection must be short-circuited without calling PendingActionMap
			// or BundlePool.
			ap.EXPECT().PendingActionMap().Times(0)
			ap.EXPECT().BundlePool().Times(0)

			blk, err := proposer.Mint(ctx, ap, identityset.PrivateKey(27))
			r.NoError(err)
			r.Empty(blk.Actions, "expired mint must fall back to empty block without user actions")
			r.NoError(validator.Validate(context.WithoutCancel(ctx), blk))
		})
	}
}

func TestNewMintNonceGate_HonorsContextCancellation(t *testing.T) {
	r := require.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	ws := &workingSet{}
	pending := map[string][]*action.SealedEnvelope{
		identityset.Address(26).String(): {makeTransferFrom(t, 26, 1, 1)},
	}
	gate, err := ws.newMintNonceGate(ctx, pending)
	r.Nil(gate)
	r.ErrorIs(err, errMintDeadline)
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package itx

import (
	"context"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/chainservice"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func makeSponsoredGossipFrameTxPB(t *testing.T, chainID uint32, sender, payer common.Address, nonce uint64) *iotextypes.Action {
	t.Helper()
	ftx := types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   nonce,
		Sender:  sender,
		Fees: types.Fees{
			MaxFee:               uint256.NewInt(1_000_000_000_000_000),
			MaxPriorityFeePerGas: uint256.NewInt(1_000_000_000),
		},
		Frames: []types.Frame{
			{
				Mode:      types.ModeVerify,
				Flags:     types.ApproveExecution,
				GasLimits: types.Limits{Execution: 50_000},
				Value:     new(uint256.Int),
			},
			{
				Mode:      types.ModeVerify,
				Target:    &payer,
				Flags:     types.ApprovePayment,
				GasLimits: types.Limits{Execution: 50_000},
				Value:     new(uint256.Int),
			},
		},
	})
	selp, err := action.NewFrameTxSealedEnvelope(chainID, 4689, ftx)
	require.NoError(t, err)
	return selp.Proto()
}

func TestFrameTxGossipAdmissionModes(t *testing.T) {
	sender := common.HexToAddress("0x00000000000000000000000000000000000077aa")
	payer := common.HexToAddress("0x00000000000000000000000000000000000088bb")

	makeTransfer := func(t *testing.T, nonce uint64) *iotextypes.Action {
		tsf, err := action.SignedTransfer(
			identityset.Address(2).String(),
			identityset.PrivateKey(1),
			nonce,
			big.NewInt(100),
			nil,
			10_000,
			big.NewInt(1),
		)
		require.NoError(t, err)
		return tsf.Proto()
	}

	t.Run("NewServer rejects invalid FrameTxAdmissionMode", func(t *testing.T) {
		r := require.New(t)
		cfg, cleanup := newConfig(t)
		defer cleanup()
		cfg.ActPool.Store = nil
		cfg.ActPool.FrameTxAdmissionMode = "invalid"
		_, err := NewServer(cfg)
		r.Error(err)
		r.Contains(err.Error(), "invalid frameTxAdmissionMode")
	})

	t.Run("off mode drops FrameTxs with zero EVM/retry work while mixed batches deliver and relay ordinary txs", func(t *testing.T) {
		r := require.New(t)
		var validateCalls atomic.Int32
		v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error {
			validateCalls.Add(1)
			return nil
		})
		v.admissionMode = evm.FrameTxAdmissionModeOff
		v.retryBackoffs = fastTestRetryBackoffs

		var (
			mu        sync.Mutex
			delivered []*iotextypes.Actions
			relayed   []*iotextypes.Actions
		)
		v.deliverLocal = func(_ string, b *iotextypes.Actions) {
			mu.Lock()
			defer mu.Unlock()
			delivered = append(delivered, b)
		}
		v.relaySubset = func(b *iotextypes.Actions) {
			mu.Lock()
			defer mu.Unlock()
			relayed = append(relayed, b)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		v.start(ctx)
		defer v.stop()

		framePB := makeGossipFrameTxPB(t, 1, sender, 0)
		tsfPB := makeTransfer(t, 1)

		retryCount := func() int {
			v.retryMu.Lock()
			defer v.retryMu.Unlock()
			return len(v.retryByHash)
		}

		// Single FrameTx is ignored immediately with zero validator calls and zero retries.
		r.True(v.shouldIgnoreWithPublisher("pub-1", "relay-1", framePB))
		r.Zero(validateCalls.Load())
		r.Zero(retryCount())

		// Mixed batch delivers and relays ONLY the ordinary transfer while dropping the FrameTx.
		mixed := &iotextypes.Actions{Actions: []*iotextypes.Action{tsfPB, framePB}}
		r.True(v.shouldIgnoreWithPublisher("pub-2", "relay-2", mixed))
		r.Zero(validateCalls.Load())
		r.Zero(retryCount())

		mu.Lock()
		r.Len(delivered, 1)
		r.Len(delivered[0].GetActions(), 1)
		r.Equal(tsfPB.GetEncoding(), delivered[0].GetActions()[0].GetEncoding())
		r.Len(relayed, 1)
		r.Len(relayed[0].GetActions(), 1)
		r.Equal(tsfPB.GetEncoding(), relayed[0].GetActions()[0].GetEncoding())
		mu.Unlock()
	})

	t.Run("official mode rejects paymaster pre-EVM and stateful policy rejections without retry or peer failure debit", func(t *testing.T) {
		r := require.New(t)
		var validateCalls atomic.Int32
		version := chainservice.FrameTxBroadcastVersion{ParentHeight: 10}
		v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
		v.admissionMode = evm.FrameTxAdmissionModeOfficial
		v.retryBackoffs = fastTestRetryBackoffs
		v.getVersion = func() (chainservice.FrameTxBroadcastVersion, error) { return version, nil }
		v.validateAt = func(selp *action.SealedEnvelope, _ chainservice.FrameTxBroadcastVersion) (uint64, error) {
			validateCalls.Add(1)
			switch selp.Nonce() {
			case 100:
				return 0, action.ErrFrameTxPolicyRejected
			case 101:
				return 0, fmt.Errorf("%w: %w", chainservice.ErrFrameTxNotAcceptedByPool, action.ErrFrameTxPolicyRejected)
			default:
				return 25_000, nil
			}
		}

		var (
			mu        sync.Mutex
			delivered []*iotextypes.Actions
			relayed   []*iotextypes.Actions
		)
		v.deliverLocal = func(_ string, b *iotextypes.Actions) {
			mu.Lock()
			defer mu.Unlock()
			delivered = append(delivered, b)
		}
		v.relaySubset = func(b *iotextypes.Actions) {
			mu.Lock()
			defer mu.Unlock()
			relayed = append(relayed, b)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		v.start(ctx)
		defer v.stop()

		retryCount := func() int {
			v.retryMu.Lock()
			defer v.retryMu.Unlock()
			return len(v.retryByHash)
		}

		// 1. Third-party paymaster is rejected statically before validateAt / EVM.
		sponsoredPB := makeSponsoredGossipFrameTxPB(t, 1, sender, payer, 50)
		r.True(v.shouldIgnoreWithPublisher("pub-1", "peer-a", sponsoredPB))
		r.Zero(validateCalls.Load(), "third-party paymaster must fail statically before validateAt")
		r.Zero(retryCount())

		// 2. Stateful ErrFrameTxPolicyRejected (e.g., custom VERIFY contract) is
		//    rejected, cached for the parent version, NOT retried, and does NOT mark
		//    the forwarding peer as a failing peer.
		customCodePB := makeGossipFrameTxPB(t, 1, sender, 100)
		r.True(v.shouldIgnoreWithPublisher("pub-2", "peer-b", customCodePB))
		r.Equal(int32(1), validateCalls.Load())
		r.Zero(retryCount())
		r.False(v.isRecentFailingPeer("peer-b"), "local policy rejection must not penalize forwarding peer")

		// Repeat on same parent uses cached rejection without re-invoking validateAt.
		r.True(v.shouldIgnoreWithPublisher("pub-2", "peer-b", customCodePB))
		r.Equal(int32(1), validateCalls.Load())
		r.Zero(retryCount())

		// 2b. ErrFrameTxPolicyRejected wrapped inside ErrFrameTxNotAcceptedByPool is
		//     likewise classified as a deterministic policy rejection: cached, never
		//     enqueued in the retry queue, and never penalizes the forwarding peer.
		wrappedPolicyPB := makeGossipFrameTxPB(t, 1, sender, 101)
		r.True(v.shouldIgnoreWithPublisher("pub-2b", "peer-b", wrappedPolicyPB))
		r.Equal(int32(2), validateCalls.Load())
		r.Zero(retryCount())
		r.False(v.isRecentFailingPeer("peer-b"), "wrapped policy rejection must not penalize forwarding peer")
		r.True(v.shouldIgnoreWithPublisher("pub-2b", "peer-b", wrappedPolicyPB))
		r.Equal(int32(2), validateCalls.Load())
		r.Zero(retryCount())

		// Direct classifier check for both direct and wrapped ErrFrameTxPolicyRejected.
		for name, perr := range map[string]error{
			"direct":  action.ErrFrameTxPolicyRejected,
			"wrapped": fmt.Errorf("%w: %w", chainservice.ErrFrameTxNotAcceptedByPool, action.ErrFrameTxPolicyRejected),
		} {
			cacheDecision := false
			r.Equal(frameGossipInvalid, v.classifyFrameGossipError("peer-direct", perr, &cacheDecision), name)
			r.True(cacheDecision, name)
			r.False(v.isRecentFailingPeer("peer-direct"), name)
		}

		// 3. Official self-paid FrameTx is accepted and relayed.
		officialPB := makeGossipFrameTxPB(t, 1, sender, 200)
		r.False(v.shouldIgnoreWithPublisher("pub-3", "peer-b", officialPB))
		r.Equal(int32(3), validateCalls.Load())

		// 4. Mixed batch with ordinary transfer + rejected paymaster delivers & relays the transfer.
		tsfPB := makeTransfer(t, 2)
		mixed := &iotextypes.Actions{Actions: []*iotextypes.Action{tsfPB, sponsoredPB}}
		r.True(v.shouldIgnoreWithPublisher("pub-4", "peer-c", mixed))
		mu.Lock()
		r.Len(delivered, 1)
		r.Len(delivered[0].GetActions(), 1)
		r.Len(relayed, 1)
		r.Len(relayed[0].GetActions(), 1)
		mu.Unlock()

		// Confirm nothing was queued into the retry worker.
		time.Sleep(30 * time.Millisecond)
		r.Zero(retryCount())
	})
}

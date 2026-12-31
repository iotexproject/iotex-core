// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package itx

import (
	"context"
	"encoding/binary"
	"math/big"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/chainservice"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// TestFrameTxGossipDeclaredGasCaps: a FrameTx whose prefix declares more
// VERIFY gas than the admission cap is dropped before validation, without
// spending gas budget or counting a failure against the relay, while
// first-time senders keep getting through.
func TestFrameTxGossipDeclaredGasCaps(t *testing.T) {
	r := require.New(t)
	var calls atomic.Int32
	v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
	v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
		calls.Add(1)
		return 30_000, nil
	}
	honest := func(i int) bool {
		sender := common.BigToAddress(common.Big1)
		sender[0], sender[19] = 0xab, byte(i)
		return !v.shouldIgnore("relay", makeCustomGossipFrameTxPB(t, 1, sender, 0, 60_000, 1_000_000_000, 1_000, nil))
	}
	for i := 0; i < 3; i++ {
		r.True(honest(i))
	}
	peerTokens := v.getPeerGasLimiter("relay").Tokens()
	globalTokens := v.globalGasLimiter.Tokens()
	before := calls.Load()
	for i := 0; i < 50; i++ {
		sender := common.BigToAddress(common.Big2)
		sender[0], sender[19] = 0xcd, byte(i)
		over := makeCustomGossipFrameTxPB(t, 1, sender, 0, 1_400_000, 1_000_000_000, 1_000, nil)
		r.True(v.shouldIgnore("relay", over))
	}
	r.Equal(before, calls.Load(), "over-cap prefixes are not validated")
	r.GreaterOrEqual(v.getPeerGasLimiter("relay").Tokens(), peerTokens, "no peer gas spent")
	r.GreaterOrEqual(v.globalGasLimiter.Tokens(), globalTokens, "no global gas spent")
	r.Equal(_frameTxGossipPeerFailBurst, v.peerFailLimiter.Remainings("relay"), "not a relay failure")
	for i := 3; i < 6; i++ {
		r.True(honest(i))
	}
}

func TestFrameTxGossipExpiredKeepsGasWithoutRelayFailure(t *testing.T) {
	r := require.New(t)
	tip := time.Unix(1_800_000_000, 0)
	parent := protocol.TipInfo{Height: 10, Hash: hash.Hash256{10}, Timestamp: tip, BaseFee: big.NewInt(1)}
	g := genesis.TestDefault()
	g.AtlanticBlockHeight, g.VanuatuBlockHeight = 5, 5
	ctx := genesis.WithGenesisContext(context.Background(), g)
	ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: 11}))
	validator := evm.NewFrameTxAdmissionValidator(nil, 4689,
		evm.WithAdmissionParent(func() (protocol.TipInfo, error) { return parent, nil }),
		evm.WithAdmissionBlockInterval(func(uint64) time.Duration { return time.Second }),
	).(interface {
		ValidateWithGas(context.Context, *action.SealedEnvelope) (uint64, error)
	})
	sender := common.BytesToAddress(identityset.Address(1).Bytes())
	expiry := params.FrameTxExpiryVerifier
	data := make([]byte, 8)
	binary.BigEndian.PutUint64(data, uint64(tip.Add(time.Second).Unix()))
	tx, err := action.NewFrameTxSealedEnvelope(1, 4689, types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689), Nonce: 1, Sender: sender,
		Fees: types.Fees{MaxFee: uint256.NewInt(1_000_000_000), MaxPriorityFeePerGas: uint256.NewInt(1)},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 40_000}, Value: new(uint256.Int)},
			{Mode: types.ModeVerify, Target: &expiry, GasLimits: types.Limits{Execution: 5_000}, Value: new(uint256.Int), Data: data},
		},
	}))
	r.NoError(err)
	gas, err := validator.ValidateWithGas(ctx, tx)
	r.ErrorIs(err, action.ErrFrameTxExpired)
	r.Zero(gas, "expiry was established before execution")

	v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
	clk := &frozenClock{t: tip}
	v.now = clk.now
	v.globalGasLimiter = newGasBucket(0, 200_000, true, v.now)
	v.validateWithGas = func(selp *action.SealedEnvelope) (uint64, error) {
		if selp.Nonce() == 1 {
			return validator.ValidateWithGas(ctx, selp)
		}
		return 30_000, action.ErrInvalidAct
	}
	peer := v.getPeerGasLimiter("relay")
	initialPeer := peer.Tokens()
	r.True(v.shouldIgnore("relay", tx.Proto()))
	r.EqualValues(initialPeer-45_000, peer.Tokens())
	r.EqualValues(155_000, v.globalGasLimiter.Tokens())
	r.Equal(_frameTxGossipPeerFailBurst, v.peerFailLimiter.Remainings("relay"))

	invalid := makeCustomGossipFrameTxPB(t, 1, sender, 2, 60_000, 1_000_000_000, 1_000, nil)
	r.True(v.shouldIgnore("relay", invalid))
	r.EqualValues(initialPeer-75_000, peer.Tokens())
	r.EqualValues(125_000, v.globalGasLimiter.Tokens())
	r.Equal(_frameTxGossipPeerFailBurst-1, v.peerFailLimiter.Remainings("relay"))
}

func TestFrameTxGossipChecksStableRejectionOncePerBlock(t *testing.T) {
	r := require.New(t)
	var height uint64 = 10
	var calls int
	v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
	v.getVersion = func() (chainservice.FrameTxBroadcastVersion, error) {
		return chainservice.FrameTxBroadcastVersion{ParentHeight: height}, nil
	}
	v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
		calls++
		return 30_000, action.ErrInvalidAct
	}
	sender := common.BytesToAddress(identityset.Address(1).Bytes())
	pb := makeCustomGossipFrameTxPB(t, 1, sender, 0, 60_000, 1_000_000_000, 1_000, nil)
	r.True(v.shouldIgnore("relay-1", pb))
	r.True(v.shouldIgnore("relay-2", &iotextypes.Actions{Actions: []*iotextypes.Action{pb}}))
	r.Equal(1, calls)
	r.Equal(_frameTxGossipPeerFailBurst, v.peerFailLimiter.Remainings("relay-2"))
	height++
	r.True(v.shouldIgnore("relay-2", pb))
	r.Equal(2, calls)
}

func TestFrameTxGossipRetriesTimeoutCapacityAndUndeliveredBatchAtSameParent(t *testing.T) {
	r := require.New(t)
	v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
	tip := time.Unix(1_800_000_000, 0)
	clk := &frozenClock{t: tip}
	v.now = clk.now
	v.globalGasLimiter = newGasBucket(0, 500_000, true, v.now)
	v.getVersion = func() (chainservice.FrameTxBroadcastVersion, error) {
		return chainservice.FrameTxBroadcastVersion{ParentHeight: 10}, nil
	}
	var checks int
	v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
		checks++
		switch checks {
		case 1:
			return 0, action.ErrFrameTxAdmissionTimeout
		case 2:
			return 30_000, action.ErrTxPoolOverflow
		default:
			return 0, nil
		}
	}
	pb := makeCustomGossipFrameTxPB(t, 1, common.BytesToAddress(identityset.Address(1).Bytes()), 0, 60_000, 1_000_000_000, 1_000, nil)
	batch := &iotextypes.Actions{Actions: []*iotextypes.Action{pb}}
	r.True(v.shouldIgnore("relay", batch))
	r.EqualValues(440_000, v.globalGasLimiter.Tokens())
	r.True(v.shouldIgnore("relay", batch))
	r.EqualValues(410_000, v.globalGasLimiter.Tokens())
	r.False(v.shouldIgnore("relay", batch))
	r.Equal(batch, v.filterDeliveredBatch(batch))
	// No OnAdded acknowledgement: the dispatcher may have dropped the
	// delivery or the pool may have refused it by the time it was handled.
	r.False(v.shouldIgnore("relay", batch))
	r.Equal(batch, v.filterDeliveredBatch(batch))
	act, err := v.deserializer.ActionToSealedEnvelope(pb)
	r.NoError(err)
	v.OnAdded(context.Background(), act)
	r.True(v.shouldIgnore("relay", batch))
	r.Equal(4, checks)
	r.Equal(_frameTxGossipPeerFailBurst, v.peerFailLimiter.Remainings("relay"))
}

func TestFrameTxGossipCoalescesPendingChecksAcrossTipChange(t *testing.T) {
	r := require.New(t)
	v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
	var tip atomic.Uint32
	v.getVersion = func() (chainservice.FrameTxBroadcastVersion, error) {
		return chainservice.FrameTxBroadcastVersion{ParentHeight: uint64(tip.Load())}, nil
	}
	started := make(chan struct{})
	finish := make(chan struct{})
	var calls atomic.Int32
	v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-finish
		}
		return 30_000, nil
	}
	sender := common.BytesToAddress(identityset.Address(1).Bytes())
	pb := makeCustomGossipFrameTxPB(t, 1, sender, 0, 60_000, 1_000_000_000, 1_000, nil)
	result := make(chan bool, 1)
	go func() { result <- v.shouldIgnore("relay-1", pb) }()
	defer func() {
		if finish != nil {
			close(finish)
		}
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("prefix check did not start")
	}
	copyResult := make(chan bool, 1)
	go func() { copyResult <- v.shouldIgnore("relay-2", pb) }()
	select {
	case ignored := <-copyResult:
		r.True(ignored)
	case <-time.After(time.Second):
		t.Fatal("a concurrent copy waited for the pending check")
	}
	tip.Add(1)
	r.True(v.shouldIgnore("relay-2", pb))
	close(finish)
	r.True(<-result)
	finish = nil
	r.Equal(int32(1), calls.Load())
	r.False(v.shouldIgnore("relay-2", pb), "completion at the previous tip did not fill the new cache")
	act, err := v.deserializer.ActionToSealedEnvelope(pb)
	r.NoError(err)
	v.OnAdded(context.Background(), act)
	r.True(v.shouldIgnore("relay-2", pb))
	r.Equal(int32(2), calls.Load())
}

func TestFrameTxGossipReservedWorkersForConnectedPeers(t *testing.T) {
	r := require.New(t)
	v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
	clk := &frozenClock{t: time.Unix(1_800_000_000, 0)}
	v.now = clk.now
	v.peerConns.update(map[string]time.Time{"relay": clk.now().Add(-_frameTxGossipGuaranteedMinAge)})
	for i := byte(0); i < _frameTxGossipMaxConcurrentChecks; i++ {
		if i >= _frameTxGossipMaxConcurrentChecks-_frameTxGossipReservedChecks {
			_, blocked := v.beginPrefixCheck(hash.Hash256{i}, "new-peer")
			r.Equal(frameGossipOverQuota, blocked)
		}
		_, claimed := v.beginPrefixCheck(hash.Hash256{i}, "relay")
		r.Equal(frameGossipValid, claimed)
	}
	_, blocked := v.beginPrefixCheck(hash.Hash256{255}, "relay")
	r.Equal(frameGossipOverQuota, blocked)
}

// Distinct, validated candidates only become a replacement baseline in the pool.
func TestFrameTxGossipUsesPoolReplacementDecision(t *testing.T) {
	r := require.New(t)
	var calls atomic.Int32
	var poolHasIncumbent atomic.Bool
	v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
	v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
		calls.Add(1)
		if poolHasIncumbent.Load() {
			return 0, chainservice.ErrFrameTxNotAcceptedByPool
		}
		return 30_000, nil
	}
	sender := common.BytesToAddress(identityset.Address(1).Bytes())
	first := makeCustomGossipFrameTxPB(t, 1, sender, 0, 60_000, 1_000_000_000, 1_000, nil)
	second := makeCustomGossipFrameTxPB(t, 1, sender, 0, 60_000, 1_000_000_001, 1_001, nil)
	r.False(v.shouldIgnore("relay", first))
	poolHasIncumbent.Store(true)
	r.True(v.shouldIgnore("relay", second))
	poolHasIncumbent.Store(false)
	r.False(v.shouldIgnore("relay", second), "a refusal before prefix execution is retryable after pool eviction")
	r.Equal(int32(3), calls.Load())
}

func TestFrameTxGossipNotRelayedWhenPoolWouldRefuse(t *testing.T) {
	r := require.New(t)
	v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
	v.validateWithGas = func(selp *action.SealedEnvelope) (uint64, error) {
		if selp.Nonce() >= 100 {
			return 30_000, chainservice.ErrFrameTxNotAcceptedByPool
		}
		return 30_000, nil
	}
	sender := func(group, i byte) common.Address {
		var a common.Address
		a[0], a[1], a[19] = 0xef, group, i
		return a
	}
	tsf, err := action.SignedTransfer(identityset.Address(2).String(), identityset.PrivateKey(1), 1, big.NewInt(1), nil, 10_000, big.NewInt(1))
	r.NoError(err)
	var delivered []*iotextypes.Actions
	v.deliverLocal = func(_ string, b *iotextypes.Actions) { delivered = append(delivered, b) }
	for i := byte(0); i < 20; i++ {
		batch := &iotextypes.Actions{Actions: []*iotextypes.Action{tsf.Proto(), makeCustomGossipFrameTxPB(t, 1, sender(2, i), 100, 60_000, 1_000_000_000, 1_000, nil)}}
		r.True(v.shouldIgnoreWithPublisher("pub", "relay", batch), "batch with it is not relayed as is")
	}
	r.Len(delivered, 20)
	for _, b := range delivered {
		r.Len(b.GetActions(), 1, "only the transfer is delivered")
	}
	r.Equal(_frameTxGossipPeerFailBurst, v.peerFailLimiter.Remainings("relay"), "not a relay failure")
	for i := byte(0); i < 5; i++ {
		r.False(v.shouldIgnore("relay", makeCustomGossipFrameTxPB(t, 1, sender(1, i), 0, 60_000, 1_000_000_000, 1_000, nil)))
	}
}

func TestFrameTxGossipEvictionMakesHashRetryable(t *testing.T) {
	r := require.New(t)
	v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
	v.getVersion = func() (chainservice.FrameTxBroadcastVersion, error) {
		return chainservice.FrameTxBroadcastVersion{ParentHeight: 1}, nil
	}
	var checks int
	v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
		checks++
		return 30_000, nil
	}
	sender := common.BytesToAddress(identityset.Address(1).Bytes())
	pb := makeCustomGossipFrameTxPB(t, 1, sender, 0, 60_000, 1_000_000_000, 1_000, nil)
	act, err := v.deserializer.ActionToSealedEnvelope(pb)
	r.NoError(err)
	r.False(v.shouldIgnore("relay", pb))
	v.OnAdded(context.Background(), act)
	r.True(v.shouldIgnore("relay", pb))
	r.Equal(1, checks)
	v.OnRemoved(act)
	r.False(v.shouldIgnore("relay", pb), "an evicted hash can be submitted again on the same parent")
	r.Equal(2, checks)
}

func TestFrameTxGossipTransientPrefixCapacityIsRetryable(t *testing.T) {
	r := require.New(t)
	v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
	v.getVersion = func() (chainservice.FrameTxBroadcastVersion, error) {
		return chainservice.FrameTxBroadcastVersion{ParentHeight: 1}, nil
	}
	v.globalGasLimiter = newGasBucket(0, 100_000, false, v.now)
	var checks int
	v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
		checks++
		return 30_000, nil
	}
	sender := common.BytesToAddress(identityset.Address(1).Bytes())
	pb := makeCustomGossipFrameTxPB(t, 1, sender, 0, 60_000, 1_000_000_000, 1_000, nil)
	r.True(v.shouldIgnore("relay", pb))
	r.Zero(checks)
	v.globalGasLimiter.give(60_000)
	r.False(v.shouldIgnore("relay", pb))
	r.Equal(1, checks)
}

func TestFrameTxGossipMixedRetryOnlyRelaysNewlyApprovedFrame(t *testing.T) {
	r := require.New(t)
	v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
	clk := &frozenClock{t: time.Unix(1_800_000_000, 0)}
	v.now = clk.now
	v.globalGasLimiter = newGasBucket(0, 100_000, false, clk.now)
	v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) { return 30_000, nil }
	transfer, err := action.SignedTransfer(identityset.Address(2).String(), identityset.PrivateKey(1), 1, big.NewInt(1), nil, 10_000, big.NewInt(1))
	r.NoError(err)
	frame := makeCustomGossipFrameTxPB(t, 1, common.BytesToAddress(identityset.Address(3).Bytes()), 0, 60_000, 1_000_000_000, 1_000, nil)
	signed := transfer.Proto()
	batch := &iotextypes.Actions{Actions: []*iotextypes.Action{signed, frame}}
	var subsets [][]*iotextypes.Action
	v.relaySubset = func(batch *iotextypes.Actions) { subsets = append(subsets, batch.GetActions()) }
	r.True(v.shouldIgnore("relay", batch))
	v.globalGasLimiter.give(60_000)
	r.True(v.shouldIgnore("relay", batch))
	r.Equal([][]*iotextypes.Action{{signed}, {frame}}, subsets)
}

func TestFrameTxGossipConfirmedNonceDoesNotDebitRelay(t *testing.T) {
	r := require.New(t)
	v := newFrameTxGossipValidator(1, 4689, func(*action.SealedEnvelope) error { return nil })
	v.validateWithGas = func(*action.SealedEnvelope) (uint64, error) {
		return 0, action.ErrNonceTooLow
	}
	sender := common.BytesToAddress(identityset.Address(1).Bytes())
	pb := makeCustomGossipFrameTxPB(t, 1, sender, 0, 60_000, 1_000_000_000, 1_000, nil)
	for range 3 {
		r.True(v.shouldIgnore("relay", pb))
	}
	r.True(v.canRunPrefixCheck("relay"))
	r.False(v.isRecentFailingPeerLocked("relay"))
}

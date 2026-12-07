// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package dispatcher

import (
	"context"
	"testing"

	"github.com/iotexproject/iotex-proto/golang/iotexrpc"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
	"google.golang.org/protobuf/proto"
)

// An oversized Actions message must be rejected before any signature recovery
// runs: every action costs a full secp256k1 recovery, inline in the pubsub
// validation goroutine.
func TestValidateMessageBoundsActionCount(t *testing.T) {
	r := require.New(t)

	verified := 0
	d, err := NewDispatcher(DefaultConfig, func(proto.Message) (string, error) {
		verified++
		return "sender", nil
	})
	r.NoError(err)
	dp := d.(*IotxDispatcher)

	oversized := &iotextypes.Actions{
		Actions: make([]*iotextypes.Action, maxActionsPerMessage+1),
	}
	ignore, err := dp.ValidateMessage(oversized)
	r.True(ignore)
	r.ErrorIs(err, ErrMsgTooLarge)
	r.Zero(verified, "no action may be verified before the count is bounded")

	// a message at the limit is still processed normally
	atLimit := &iotextypes.Actions{
		Actions: make([]*iotextypes.Action, maxActionsPerMessage),
	}
	_, err = dp.ValidateMessage(atLimit)
	r.NoError(err)
	r.Equal(maxActionsPerMessage, verified)
}

// An ActionSync request must not turn one small unicast into an unbounded
// number of pool lookups and reflected sends on the single misc worker.
func TestDispatchMsgBoundsActionSyncHashes(t *testing.T) {
	r := require.New(t)

	d, err := NewDispatcher(DefaultConfig, func(proto.Message) (string, error) { return "", nil })
	r.NoError(err)
	dp := d.(*IotxDispatcher)
	sub := &counterSubscriber{}
	dp.AddSubscriber(defaultChainID, sub)

	hashes := func(n int) [][]byte {
		hs := make([][]byte, n)
		for i := range hs {
			hs[i] = make([]byte, 32)
			hs[i][0] = byte(i)
		}
		return hs
	}
	peerInfo := &peer.AddrInfo{}

	dp.dispatchMsg(&message{
		ctx:      context.Background(),
		chainID:  defaultChainID,
		msg:      &iotexrpc.ActionSync{Hashes: hashes(maxActionSyncHashes + 1)},
		peerInfo: peerInfo,
	})
	r.Zero(sub.actionReq.Load(), "an oversized request must be dropped whole")

	dp.dispatchMsg(&message{
		ctx:      context.Background(),
		chainID:  defaultChainID,
		msg:      &iotexrpc.ActionSync{Hashes: hashes(maxActionSyncHashes)},
		peerInfo: peerInfo,
	})
	r.EqualValues(maxActionSyncHashes, sub.actionReq.Load())
}

// A block-request slot must be released on every path that does not enqueue.
// Otherwise a peer whose requests are dropped leaks a slot per drop and is
// locked out of block sync for good after blockSyncLimit drops.
func TestQueueReleasesBlockRequestSlotOnDrop(t *testing.T) {
	r := require.New(t)

	// blockSync queue of size 1 so the second request is dropped
	m := newMsgQueueMgr(msgQueueConfig{blockSyncSize: 1, blockSyncLimit: 2}, func(*message) {})
	sub := &dummySubscriber{}
	msg := func() *message {
		return &message{msgType: iotexrpc.MessageType_BLOCK_REQUEST, peer: "honest"}
	}

	r.True(m.Queue(msg(), sub))  // enqueued, holds one slot
	r.False(m.Queue(msg(), sub)) // queue full -> dropped, slot must be released
	r.False(m.Queue(msg(), sub)) // still dropped, still released
	r.Equal(1, m.blockRequestPeers.counts["honest"], "only the queued request holds a slot")

	// drain as consume() would, then the peer must still be servable
	<-m.queues[blockSyncQ]
	m.blockRequestPeers.decrement("honest")
	r.True(m.Queue(msg(), sub))
}

// A subscriber-filtered block request must release its slot too.
func TestQueueReleasesBlockRequestSlotOnFilter(t *testing.T) {
	r := require.New(t)

	m := newMsgQueueMgr(msgQueueConfig{blockSyncSize: 10, blockSyncLimit: 2}, func(*message) {})
	msg := &message{msgType: iotexrpc.MessageType_BLOCK_REQUEST, peer: "honest"}

	for range 5 {
		r.False(m.Queue(msg, &filterAllSubscriber{}))
	}
	r.NotContains(m.blockRequestPeers.counts, "honest")
}

// decrement must drop zeroed keys, or the map keeps an entry for every peer
// that ever sent a block request.
func TestQueueLimitDropsZeroedKeys(t *testing.T) {
	r := require.New(t)

	q := &queueLimit{counts: map[string]int{}, limit: 2}
	r.True(q.increment("p"))
	r.True(q.increment("p"))
	r.Equal(2, q.counts["p"])
	q.decrement("p")
	q.decrement("p")
	r.Empty(q.counts)
	// decrementing an absent peer must not resurrect the key
	q.decrement("gone")
	r.Empty(q.counts)
}

// An honest catch-up burst must be served: blockSyncer.sync() sends a whole
// window of consecutive interval requests at once, so the per-peer throttle has
// to let a burst through rather than drop all but the first.
func TestFilterServesHonestSyncBurst(t *testing.T) {
	r := require.New(t)

	d := &IotxDispatcher{
		syncRateLimiter: NewRateLimiter(syncRequestLimiterSize, rate.Limit(syncRequestRefillPerSecond), syncRequestBurst),
	}
	for i := 0; i < syncRequestBurst; i++ {
		r.True(d.filter(&message{msgType: iotexrpc.MessageType_BLOCK_REQUEST, peer: "honest"}),
			"request %d within the burst must be served", i)
	}
}

// A peer that keeps asking beyond its burst+refill is throttled, and a
// non-BLOCK_REQUEST message is never throttled.
func TestFilterThrottlesSustainedBlockRequests(t *testing.T) {
	r := require.New(t)

	d := &IotxDispatcher{
		syncRateLimiter: NewRateLimiter(syncRequestLimiterSize, rate.Limit(syncRequestRefillPerSecond), syncRequestBurst),
	}
	// drain the burst
	for i := 0; i < syncRequestBurst; i++ {
		d.filter(&message{msgType: iotexrpc.MessageType_BLOCK_REQUEST, peer: "spammer"})
	}
	// the next immediate request is dropped
	r.False(d.filter(&message{msgType: iotexrpc.MessageType_BLOCK_REQUEST, peer: "spammer"}))
	// a different peer is unaffected (per-peer bucket)
	r.True(d.filter(&message{msgType: iotexrpc.MessageType_BLOCK_REQUEST, peer: "other"}))
	// non-block-request traffic is never throttled here
	r.True(d.filter(&message{msgType: iotexrpc.MessageType_ACTION, peer: "spammer"}))
}

type filterAllSubscriber struct{ dummySubscriber }

func (f *filterAllSubscriber) Filter(iotexrpc.MessageType, proto.Message, int) bool { return false }

func TestPendingQueueByteBudget(t *testing.T) {
	for _, tc := range []struct {
		typ   iotexrpc.MessageType
		queue string
	}{{iotexrpc.MessageType_BLOCK, blockQ}, {iotexrpc.MessageType_CONSENSUS, consensusQ}} {
		t.Run(tc.queue, func(t *testing.T) {
			handled := make(chan struct{}, 10)
			m := newMsgQueueMgr(msgQueueConfig{blockChanSize: 1000, consensusSize: 1000}, func(*message) { handled <- struct{}{} })
			pb := &iotextypes.ConsensusMessage{Endorsement: &iotextypes.Endorsement{Signature: make([]byte, maxQueueBytes/2)}}
			msg := &message{ctx: context.Background(), msgType: tc.typ, msg: pb}
			sub := &dummySubscriber{}
			require.True(t, m.Queue(msg, sub))
			require.False(t, m.Queue(msg, sub), "byte limit applies before count limit")
			require.Equal(t, proto.Size(pb), m.pendingBytes[m.queues[tc.queue]])
			require.NoError(t, m.Start(context.Background()))
			<-handled
			require.True(t, m.Queue(msg, sub), "dequeue releases byte reservation")
			<-handled
			require.NoError(t, m.Stop(context.Background()))
			require.Zero(t, m.pendingBytes[m.queues[tc.queue]])
		})
	}
}

func TestQueueByteReservationReleasedOnCountDrop(t *testing.T) {
	m := newMsgQueueMgr(msgQueueConfig{blockChanSize: 1}, func(*message) {})
	msg := &message{ctx: context.Background(), msgType: iotexrpc.MessageType_BLOCK, msg: &iotextypes.Block{Header: &iotextypes.BlockHeader{Signature: []byte("signature")}}}
	sub := &dummySubscriber{}
	require.True(t, m.Queue(msg, sub))
	for range 3 {
		require.False(t, m.Queue(msg, sub))
	}
	require.Equal(t, proto.Size(msg.msg), m.pendingBytes[m.queues[blockQ]])
}

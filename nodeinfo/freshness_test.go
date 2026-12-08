// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package nodeinfo

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/iotexproject/iotex-core/v2/test/mock/mock_nodeinfo"
)

func freshNodeInfo(t *testing.T, sk crypto.PrivateKey, height uint64, ts time.Time) *iotextypes.NodeInfo {
	msg := &iotextypes.NodeInfo{Info: &iotextypes.NodeInfoCore{
		Version:   "v2.5.3",
		Height:    height,
		Timestamp: timestamppb.New(ts),
		Address:   sk.PublicKey().Address().String(),
	}}
	h := hashNodeInfo(msg.Info)
	sig, err := sk.Sign(h[:])
	require.NoError(t, err)
	msg.Signature = sig
	return msg
}

func newFreshnessManager(t *testing.T) *InfoManager {
	ctrl := gomock.NewController(t)
	sk, err := crypto.GenerateKey()
	require.NoError(t, err)
	return NewInfoManager(&DefaultConfig, mock_nodeinfo.NewMocktransmitter(ctrl), mock_nodeinfo.NewMockchain(ctrl), 2500*time.Millisecond, sk)
}

// A signed node info is accepted only near the local time.
func TestHandleNodeInfoFreshnessWindow(t *testing.T) {
	sk, err := crypto.GenerateKey()
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		offset time.Duration
		stored bool
	}{
		{"current", 0, true},
		{"delayed", -_maxNodeInfoAge + time.Minute, true},
		{"sender clock ahead", _maxNodeInfoSkew - time.Minute, true},
		{"a day old", -24 * time.Hour, false},
		{"just past the window", -_maxNodeInfoAge - time.Minute, false},
		{"too far ahead", _maxNodeInfoSkew + time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dm := newFreshnessManager(t)
			dm.HandleNodeInfo(context.Background(), "peer", freshNodeInfo(t, sk, 100, time.Now().Add(tc.offset)))
			_, ok := dm.nodeMap.Get("peer")
			require.Equal(t, tc.stored, ok)
		})
	}
}

// An info from a day ago is not used to estimate the peer's height.
func TestHandleNodeInfoDayOldNotUsedForMayHaveBlock(t *testing.T) {
	sk, err := crypto.GenerateKey()
	require.NoError(t, err)
	dm := newFreshnessManager(t)
	// Recorded a day ago at height 1; a day of 2.5 s blocks is 34,560 blocks.
	dm.HandleNodeInfo(context.Background(), "peer", freshNodeInfo(t, sk, 1, time.Now().Add(-24*time.Hour)))
	require.False(t, dm.MayHaveBlock("peer", 30_000))
}

// Within the window, an info older than the one already stored for the
// peer does not replace it.
func TestHandleNodeInfoKeepsNewest(t *testing.T) {
	sk, err := crypto.GenerateKey()
	require.NoError(t, err)
	dm := newFreshnessManager(t)
	now := time.Now()
	dm.HandleNodeInfo(context.Background(), "peer", freshNodeInfo(t, sk, 300, now.Add(-time.Minute)))
	dm.HandleNodeInfo(context.Background(), "peer", freshNodeInfo(t, sk, 100, now.Add(-5*time.Minute)))
	got, ok := dm.nodeMap.Get("peer")
	require.True(t, ok)
	require.EqualValues(t, 300, got.(Info).Height)
	// the same timestamp (one per producer key) and newer ones are taken
	dm.HandleNodeInfo(context.Background(), "peer", freshNodeInfo(t, sk, 301, now.Add(-time.Minute)))
	got, _ = dm.nodeMap.Get("peer")
	require.EqualValues(t, 301, got.(Info).Height)
	dm.HandleNodeInfo(context.Background(), "peer", freshNodeInfo(t, sk, 302, now))
	got, _ = dm.nodeMap.Get("peer")
	require.EqualValues(t, 302, got.(Info).Height)
}

// A stored info stops counting once it is older than the window, so an
// estimate does not keep growing for a peer that stopped reporting.
func TestMayHaveBlockIgnoresStaleInfo(t *testing.T) {
	sk, err := crypto.GenerateKey()
	require.NoError(t, err)
	dm := newFreshnessManager(t)
	// 2.5 s blocks: 9 minutes project 216 blocks, 11 minutes 264
	dm.HandleNodeInfo(context.Background(), "peer", freshNodeInfo(t, sk, 100, time.Now()))
	got, ok := dm.nodeMap.Get("peer")
	require.True(t, ok)
	info := got.(Info)
	info.Timestamp = time.Now().Add(-9 * time.Minute)
	dm.nodeMap.Add("peer", info)
	require.True(t, dm.MayHaveBlock("peer", 300))
	info.Timestamp = time.Now().Add(-11 * time.Minute)
	dm.nodeMap.Add("peer", info)
	require.False(t, dm.MayHaveBlock("peer", 300))
	require.False(t, dm.MayHaveBlock("peer", 200))
}

// Concurrent infos from one peer leave the latest one stored.
func TestHandleNodeInfoConcurrentKeepsLatest(t *testing.T) {
	sk, err := crypto.GenerateKey()
	require.NoError(t, err)
	const senders = 16
	now := time.Now()
	msgs := make([]*iotextypes.NodeInfo, senders)
	for i := range msgs {
		msgs[i] = freshNodeInfo(t, sk, uint64(i), now.Add(time.Duration(i-senders)*time.Second))
	}
	for round := 0; round < 200; round++ {
		dm := newFreshnessManager(t)
		var start, done sync.WaitGroup
		start.Add(1)
		for i := range msgs {
			done.Add(1)
			go func(m *iotextypes.NodeInfo) {
				defer done.Done()
				start.Wait()
				dm.HandleNodeInfo(context.Background(), "peer", m)
			}(msgs[i])
		}
		start.Done()
		done.Wait()
		got, ok := dm.nodeMap.Get("peer")
		require.True(t, ok)
		require.EqualValues(t, senders-1, got.(Info).Height, "round %d", round)
	}
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package dispatcher

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type deliverySubscriber struct {
	dummySubscriber
	delivered chan bool
}

func (s *deliverySubscriber) HandleBlock(ctx context.Context, _ string, _ *iotextypes.Block) error {
	s.delivered <- IsBlockBroadcast(ctx)
	return errors.New(strings.Repeat("payload", 300000))
}

func TestBlockDeliveryTransportAndBoundedLogging(t *testing.T) {
	core, logs := observer.New(zap.DebugLevel)
	restore := zap.ReplaceGlobals(zap.New(core))
	defer restore()
	d, err := NewDispatcher(DefaultConfig, dummyVerificationFunc)
	require.NoError(t, err)
	s := &deliverySubscriber{delivered: make(chan bool, 2)}
	d.AddSubscriber(defaultChainID, s)
	ctx := context.Background()
	require.NoError(t, d.Start(ctx))
	// Even a caller carrying a broadcast context cannot mark HandleTell as gossip.
	d.HandleTell(WithBlockBroadcast(ctx), defaultChainID, peer.AddrInfo{ID: "peer"}, &iotextypes.Block{})
	d.HandleBroadcast(ctx, defaultChainID, "peer", &iotextypes.Block{})
	for _, want := range []bool{false, true} {
		select {
		case got := <-s.delivered:
			require.Equal(t, want, got)
		case <-time.After(5 * time.Second):
			t.Fatal("missing block delivery")
		}
	}
	require.NoError(t, d.Stop(ctx))
	entries := logs.FilterMessage("Fail to handle the block.").All()
	require.Len(t, entries, 2)
	for i, entry := range entries {
		require.Equal(t, []zapcore.Level{zap.DebugLevel, zap.ErrorLevel}[i], entry.Level)
		require.LessOrEqual(t, len(entry.ContextMap()["error"].(string)), 256)
	}
}

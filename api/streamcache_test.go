// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"context"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/api/logfilter"
	apitypes "github.com/iotexproject/iotex-core/v2/api/types"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
)

func TestGRPCBlockListenersShareResponse(t *testing.T) {
	const subscribers = 8
	got := make(chan *iotexapi.StreamBlocksResponse, subscribers)
	listeners := make([]apitypes.Responder, subscribers)
	for i := range listeners {
		listeners[i] = NewGRPCBlockListener(func(in interface{}) (int, error) {
			got <- in.(*iotexapi.StreamBlocksResponse)
			return 0, nil
		}, make(chan error, 1))
		t.Cleanup(listeners[i].Exit)
	}
	var previous *iotexapi.StreamBlocksResponse
	for _, blk := range []*block.Block{
		buildBlockWithLogs(t, &action.Log{Data: []byte("first")}),
		buildBlockWithLogs(t, &action.Log{Data: []byte("second")}),
	} {
		// Concurrent cache misses must still publish just one shared response.
		errs := make(chan error, subscribers)
		for _, listener := range listeners {
			go func(l apitypes.Responder) { errs <- l.Respond("", blk) }(listener)
		}
		var first *iotexapi.StreamBlocksResponse
		for range listeners {
			require.NoError(t, <-errs)
			select {
			case response := <-got:
				if first == nil {
					first = response
				} else {
					require.Same(t, first, response)
				}
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for streamed block")
			}
		}
		require.Equal(t, blk.ConvertToBlockPb(), first.Block.Block)
		require.Equal(t, blk.Receipts[0].ConvertToReceiptPb(), first.Block.Receipts[0])
		if previous != nil {
			require.NotSame(t, previous, first)
			require.Equal(t, []byte("first"), previous.Block.Receipts[0].Logs[0].Data)
		}
		previous = first
	}
}

func TestGRPCLogListenersShareLogs(t *testing.T) {
	topic := hash.Hash256b([]byte("shared"))
	blk := buildBlockWithLogs(t,
		&action.Log{Address: "first", Topics: action.Topics{topic}, Data: []byte("first")},
		&action.Log{Address: "second", Topics: action.Topics{topic}, Data: []byte("second")},
	)
	all := make(chan *iotexapi.StreamLogsResponse, 2)
	filtered := make(chan *iotexapi.StreamLogsResponse, 1)
	errs := make(chan error, 2)
	for _, sub := range []struct {
		filter *logfilter.LogFilter
		got    chan *iotexapi.StreamLogsResponse
	}{
		{matchAllFilter(), all},
		{logfilter.NewLogFilter(&iotexapi.LogsFilter{Address: []string{"second"}}), filtered},
	} {
		got := sub.got
		listener := NewGRPCLogListener(sub.filter, func(in interface{}) (int, error) {
			got <- in.(*iotexapi.StreamLogsResponse)
			return 0, nil
		}, make(chan error, 1))
		t.Cleanup(listener.Exit)
		go func() { errs <- listener.Respond("", blk) }()
	}
	for i := 0; i < 2; i++ {
		require.NoError(t, <-errs)
	}
	receive := func(ch <-chan *iotexapi.StreamLogsResponse) *iotexapi.StreamLogsResponse {
		select {
		case response := <-ch:
			return response
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for streamed log")
			return nil
		}
	}
	first, second := receive(all), receive(all)
	require.Equal(t, []byte("first"), first.Log.Data)
	require.Equal(t, []byte("second"), second.Log.Data)
	require.Same(t, second.Log, receive(filtered).Log)
	// WebSocket block items use these same entries and protobuf conversions.
	shared, _ := _streamLogs.get(blk)
	require.Same(t, second.Log, shared[1].pb)
	require.Same(t, blk.Receipts[0].Logs()[1], shared[1].log)
	blkHash := blk.HashBlock()
	require.Equal(t, blkHash[:], second.Log.BlkHash)

	// Replacing the single slot must not mutate logs still queued by a subscriber.
	next := buildBlockWithLogs(t, &action.Log{Data: []byte("next")})
	nextLogs, _ := _streamLogs.get(next)
	require.Len(t, nextLogs, 1)
	require.NotSame(t, first.Log, nextLogs[0].pb)
	emptyLogs, _ := _streamLogs.get(buildBlockWithLogs(t))
	require.Empty(t, emptyLogs)
	require.Equal(t, []byte("first"), first.Log.Data)
	require.Equal(t, blkHash[:], first.Log.BlkHash)
}

func TestStreamConcurrencyBounds(t *testing.T) {
	require.Equal(t, 16, streamSendQueueSize)
	require.Equal(t, 1000, DefaultConfig.ListenerLimit)

	// Inspect the actual HTTP/2 settings advertised by NewGRPCServer without
	// binding a socket or depending on gRPC's private server option fields.
	server := NewGRPCServer(nil, nil, 1, 100)
	listener := bufconn.Listen(1024 * 1024)
	done := make(chan error, 1)
	go func() { done <- server.svr.Serve(listener) }()
	t.Cleanup(func() {
		server.svr.Stop()
		require.NoError(t, listener.Close())
		err := <-done
		if err != nil {
			require.ErrorIs(t, err, grpc.ErrServerStopped)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	conn, err := listener.DialContext(ctx)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(time.Second)))
	_, err = conn.Write([]byte(http2.ClientPreface))
	require.NoError(t, err)
	framer := http2.NewFramer(conn, conn)
	require.NoError(t, framer.WriteSettings())
	frame, err := framer.ReadFrame()
	require.NoError(t, err)
	settings, ok := frame.(*http2.SettingsFrame)
	require.True(t, ok, "first server frame should contain HTTP/2 settings")
	streams, ok := settings.Value(http2.SettingMaxConcurrentStreams)
	require.True(t, ok)
	require.EqualValues(t, 100, streams)
}

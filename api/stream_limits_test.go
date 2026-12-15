package api

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/iotexproject/iotex-core/v2/action"
)

func streamLimitServer(t *testing.T) (*gRPCHandler, *chainListener, []iotexapi.APIServiceClient, []*grpc.ClientConn) {
	t.Helper()
	cl := NewChainListener(10000).(*chainListener)
	core := NewMockCoreService(gomock.NewController(t))
	core.EXPECT().ChainListener().Return(cl).AnyTimes()
	handler := &gRPCHandler{coreService: core}
	listener := bufconn.Listen(64 << 10)
	server := grpc.NewServer(grpc.MaxConcurrentStreams(100))
	iotexapi.RegisterAPIServiceServer(server, handler)
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	var clients []iotexapi.APIServiceClient
	var connections []*grpc.ClientConn
	for i := 0; i < 4; i++ {
		conn, err := grpc.NewClient("passthrough:///stream-test", grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }), grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithInitialWindowSize(65536), grpc.WithInitialConnWindowSize(65536),
			grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(8<<20)))
		require.NoError(t, err)
		t.Cleanup(func() { conn.Close() })
		clients = append(clients, iotexapi.NewAPIServiceClient(conn))
		connections = append(connections, conn)
	}
	return handler, cl, clients, connections
}

func waitStreamCount(t *testing.T, cl *chainListener, n int) {
	t.Helper()
	require.Eventually(t, func() bool { return cl.streamMap.Count() == n }, 10*time.Second, 10*time.Millisecond)
}

func TestGRPCCombinedStreamLimitAcrossConnections(t *testing.T) {
	handler, cl, clients, connections := streamLimitServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for i := 0; i < maxActiveStreams; i++ {
		client := clients[i%len(clients)]
		if i%2 == 0 {
			_, err := client.StreamBlocks(ctx, &iotexapi.StreamBlocksRequest{})
			require.NoError(t, err)
		} else {
			_, err := client.StreamLogs(ctx, &iotexapi.StreamLogsRequest{Filter: &iotexapi.LogsFilter{}})
			require.NoError(t, err)
		}
	}
	waitStreamCount(t, cl, maxActiveStreams)
	for _, client := range clients {
		stream, err := client.StreamBlocks(ctx, &iotexapi.StreamBlocksRequest{})
		require.NoError(t, err)
		_, err = stream.Recv()
		require.Equal(t, codes.ResourceExhausted, status.Code(err))
		logs, err := client.StreamLogs(ctx, &iotexapi.StreamLogsRequest{Filter: &iotexapi.LogsFilter{}})
		require.NoError(t, err)
		_, err = logs.Recv()
		require.Equal(t, codes.ResourceExhausted, status.Code(err))
	}
	require.EqualValues(t, maxActiveStreams, handler.activeStreams.Load())
	for _, conn := range connections {
		require.NoError(t, conn.Close())
	}
	waitStreamCount(t, cl, 0)
	require.Eventually(t, func() bool { return handler.activeStreams.Load() == 0 }, time.Second, time.Millisecond)
}

func TestGRPCStalledReadersSendDeadline(t *testing.T) {
	handler, cl, clients, _ := streamLimitServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, client := range clients {
		_, err := client.StreamBlocks(ctx, &iotexapi.StreamBlocksRequest{})
		require.NoError(t, err)
		_, err = client.StreamLogs(ctx, &iotexapi.StreamLogsRequest{Filter: &iotexapi.LogsFilter{}})
		require.NoError(t, err)
	}
	waitStreamCount(t, cl, len(clients)*2)
	// Each response exceeds HTTP/2's window. No client calls Recv. Two
	// responses ensure Send blocks even if the first is buffered by transport.
	blk := buildBlockWithLogs(t, &action.Log{Data: make([]byte, 2<<20)})
	require.NoError(t, cl.ReceiveBlock(blk))
	require.NoError(t, cl.ReceiveBlock(blk))
	// No further blocks arrive: eviction must come from the send deadline,
	// independently of overflowing the sixteen-block queue.
	waitStreamCount(t, cl, 0)
	require.Eventually(t, func() bool { return handler.activeStreams.Load() == 0 }, 10*time.Second, 10*time.Millisecond)
}

func TestGRPCFastLogReaderReceivesHeavyBlock(t *testing.T) {
	handler, cl, clients, _ := streamLimitServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream, err := clients[0].StreamLogs(ctx, &iotexapi.StreamLogsRequest{Filter: &iotexapi.LogsFilter{}})
	require.NoError(t, err)
	waitStreamCount(t, cl, 1)
	logs := make([]*action.Log, maxQueuedLogsPerSubscriber+1)
	for i := range logs {
		logs[i] = &action.Log{Data: make([]byte, 1024), Index: uint32(i)}
	}
	require.NoError(t, cl.ReceiveBlock(buildBlockWithLogs(t, logs...)))
	for i := range logs {
		response, err := stream.Recv()
		require.NoError(t, err)
		require.Equal(t, uint32(i), response.Log.Index)
		require.Equal(t, logs[i].Data, response.Log.Data)
	}
	require.Equal(t, 1, cl.streamMap.Count())
	require.EqualValues(t, 1, handler.activeStreams.Load())
	cancel()
	waitStreamCount(t, cl, 0)
	require.Eventually(t, func() bool { return handler.activeStreams.Load() == 0 }, time.Second, time.Millisecond)
}

func TestGRPCStalledLogReaderBacklogEvicted(t *testing.T) {
	handler, cl, clients, _ := streamLimitServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream, err := clients[0].StreamLogs(ctx, &iotexapi.StreamLogsRequest{Filter: &iotexapi.LogsFilter{}})
	require.NoError(t, err)
	waitStreamCount(t, cl, 1)
	// Without Recv, this block exceeds the transport window and leaves logs
	// pending. Each block fits the item budget on its own; together they do not.
	logs := make([]*action.Log, maxQueuedLogsPerSubscriber)
	for i := range logs {
		logs[i] = &action.Log{Data: make([]byte, 4096)}
	}
	require.NoError(t, cl.ReceiveBlock(buildBlockWithLogs(t, logs[:len(logs)/2]...)))
	require.Equal(t, 1, cl.streamMap.Count())
	require.NoError(t, cl.ReceiveBlock(buildBlockWithLogs(t, logs...)))
	// Overflow evicts synchronously, without waiting for the send deadline.
	require.Zero(t, cl.streamMap.Count())
	for {
		_, err = stream.Recv()
		if err != nil {
			break
		}
	}
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Eventually(t, func() bool { return handler.activeStreams.Load() == 0 }, time.Second, time.Millisecond)
}

func TestStreamSenderWeb3LogsHaveNoItemCap(t *testing.T) {
	entered, release := make(chan struct{}, 1), make(chan struct{})
	errChan := make(chan error, 1)
	s := newStreamSender("web3Logs", func(interface{}) (int, error) {
		entered <- struct{}{}
		<-release
		return 0, nil
	}, errChan)
	defer func() {
		s.fail(nil)
		close(release)
		<-s.done
	}()
	// Exercise both an empty sender and a sender with in-flight logs: neither
	// should apply the gRPC item cap to WebSocket subscriptions.
	require.NoError(t, s.enqueue(make([]interface{}, maxQueuedLogsPerSubscriber+1)...))
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("writer did not start")
	}
	require.NoError(t, s.enqueue(make([]interface{}, maxQueuedLogsPerSubscriber+1)...))
	select {
	case err := <-errChan:
		t.Fatalf("WebSocket subscriber evicted: %v", err)
	default:
	}
}

func TestStreamSenderLogBudgetIncludesInflight(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	s := newStreamSender("logs", func(interface{}) (int, error) {
		close(entered)
		<-release
		return 0, nil
	}, make(chan error, 1))
	defer close(release)
	require.NoError(t, s.enqueue("inflight"))
	<-entered
	require.NoError(t, s.enqueue(make([]interface{}, maxQueuedLogsPerSubscriber-1)...))
	s.mu.Lock()
	pending := s.pending
	s.mu.Unlock()
	require.Equal(t, maxQueuedLogsPerSubscriber, pending)
	require.ErrorIs(t, s.enqueue("overflow"), errSlowStreamConsumer)
	require.Empty(t, s.queue, "failure must promptly release queued references")
}

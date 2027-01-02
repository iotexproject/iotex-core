package batch

import (
	"math/big"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

var (
	peerAddr1, _ = peer.AddrInfoFromP2pAddr(multiaddr.StringCast(`/ip4/127.0.0.1/tcp/31954/p2p/12D3KooWJwW7pUpTkxPTMv84RPLPMQVEAjZ6fvJuX4oZrvW5DAGQ`))
	peerAddr2, _ = peer.AddrInfoFromP2pAddr(multiaddr.StringCast(`/ip4/127.0.0.1/tcp/32954/p2p/12D3KooWJwW8pUpTkxPTMv84RPLPMQVEAjZ6fvJuX4oZrvW5DAGQ`))

	tx1, _ = action.SignedTransfer(identityset.Address(28).String(),
		identityset.PrivateKey(28), 3, big.NewInt(10), []byte{}, testutil.TestGasLimit,
		big.NewInt(testutil.TestGasPriceInt64))
	txProto1 = tx1.Proto()
	tx2, _   = action.SignedExecution(identityset.Address(29).String(),
		identityset.PrivateKey(29), 1, big.NewInt(0), testutil.TestGasLimit,
		big.NewInt(testutil.TestGasPriceInt64), []byte{})
	txProto2  = tx2.Proto()
	_messages = []*Message{
		// broadcast Messages
		{
			// MsgType: iotexrpc.MessageType_ACTIONS,
			ChainID: 1,
			Data:    txProto1,
			Target:  nil,
		},
		{
			ChainID: 3,
			Target:  nil,
			Data:    &iotextypes.Action{},
		},
		{
			// MsgType: iotexrpc.MessageType_ACTIONS,
			ChainID: 2,
			Data:    txProto2,
			Target:  nil,
		},
		{
			ChainID: 4,
			Target:  nil,
			Data:    &iotextypes.Action{},
		},
		// unicast Messages
		{
			// MsgType: iotexrpc.MessageType_ACTIONS,
			ChainID: 1,
			Data:    txProto1,
			Target:  peerAddr1,
		},
		{
			// MsgType: iotexrpc.MessageType_ACTIONS,
			ChainID: 2,
			Data:    txProto2,
			Target:  peerAddr1,
		},
	}
)

func TestBatchManager(t *testing.T) {
	require := require.New(t)

	var msgsCount int32 = 0
	callback := func(msg *Message) error {
		atomic.AddInt32(&msgsCount, 1)
		return nil
	}

	manager := NewManager(callback)
	manager.Start()
	defer manager.Stop()

	t.Run("msgWithSizelimit", func(t *testing.T) {
		manager.Put(_messages[0], WithSizeLimit(2))
		manager.Put(_messages[0], WithSizeLimit(2))
		manager.Put(_messages[0], WithSizeLimit(2))
		err := testutil.WaitUntil(50*time.Millisecond, 3*time.Second, func() (bool, error) {
			return atomic.LoadInt32(&msgsCount) == 2, nil
		})
		require.NoError(err)

		manager.Put(_messages[2], WithSizeLimit(2))
		manager.Put(_messages[1], WithSizeLimit(2))
		manager.Put(_messages[2], WithSizeLimit(2))
		manager.Put(_messages[1], WithSizeLimit(2))
		err = testutil.WaitUntil(50*time.Millisecond, 3*time.Second, func() (bool, error) {
			return atomic.LoadInt32(&msgsCount) == 4, nil
		})
		require.NoError(err)

		manager.Put(_messages[5], WithSizeLimit(1))
		err = testutil.WaitUntil(50*time.Millisecond, 3*time.Second, func() (bool, error) {
			return atomic.LoadInt32(&msgsCount) == 5, nil
		})
		require.NoError(err)
		require.Equal(4, len(manager.writerMap))
	})

	msgsCount = 0
	manager.writerMap = make(map[batchID]*batchWriter)

	t.Run("msgWithInterval", func(t *testing.T) {
		manager.Put(_messages[0], WithInterval(50*time.Millisecond))
		time.Sleep(60 * time.Millisecond)
		err := testutil.WaitUntil(50*time.Millisecond, 1*time.Second, func() (bool, error) {
			return atomic.LoadInt32(&msgsCount) == 1, nil
		})
		require.NoError(err)

		manager.Put(_messages[2], WithInterval(50*time.Millisecond))
		manager.Put(_messages[3], WithInterval(50*time.Millisecond))
		time.Sleep(60 * time.Millisecond)
		err = testutil.WaitUntil(50*time.Millisecond, 1*time.Second, func() (bool, error) {
			return atomic.LoadInt32(&msgsCount) == 3, nil
		})
		require.NoError(err)
	})

	msgsCount = 0
	manager.writerMap = make(map[batchID]*batchWriter)

	t.Run("writerTimeout", func(t *testing.T) {
		manager.Put(_messages[0], WithInterval(1*time.Minute))
		manager.Put(_messages[1], WithInterval(1*time.Minute))
		manager.Put(_messages[2], WithInterval(1*time.Minute))
		manager.Put(_messages[3], WithInterval(1*time.Minute))
		require.Equal(4, len(manager.writerMap))
		err := testutil.WaitUntil(50*time.Millisecond, 1*time.Second, func() (bool, error) {
			queuedItems := 0
			for _, writer := range manager.writerMap {
				queuedItems += len(writer.msgBuffer)
			}

			return queuedItems == 0, nil
		})
		require.NoError(err)
		manager.cleanupLoop()
		manager.cleanupLoop()
		err = testutil.WaitUntil(50*time.Millisecond, 1*time.Second, func() (bool, error) {
			return atomic.LoadInt32(&msgsCount) == 4, nil
		})
		require.NoError(err)
		require.Equal(0, len(manager.writerMap))
	})
}

func TestBatchManagerOptionIsolation(t *testing.T) {
	require := require.New(t)
	manager := NewManager(func(*Message) error { return nil })

	msgWithOptions := &Message{
		ChainID: 1,
		Data:    txProto1,
	}
	msgWithDefaults := &Message{
		ChainID: 2,
		Data:    txProto2,
	}

	require.NoError(manager.Put(msgWithOptions, WithSizeLimit(2), WithInterval(time.Second)))
	require.NoError(manager.Put(msgWithDefaults))

	configuredID, err := msgWithOptions.batchID()
	require.NoError(err)
	defaultID, err := msgWithDefaults.batchID()
	require.NoError(err)

	configuredWriter := manager.writerMap[configuredID]
	defaultWriter := manager.writerMap[defaultID]
	require.NotNil(configuredWriter)
	require.NotNil(defaultWriter)
	t.Cleanup(func() {
		configuredWriter.Close()
		defaultWriter.Close()
	})

	require.Equal(uint64(2), configuredWriter.cfg.sizeLimit)
	require.Equal(time.Second, configuredWriter.cfg.msgInterval)
	require.Equal(uint64(1000), defaultWriter.cfg.sizeLimit)
	require.Equal(100*time.Millisecond, defaultWriter.cfg.msgInterval)
}

func TestBatchDataCorrectness(t *testing.T) {
	require := require.New(t)

	var (
		msgsCount    int32 = 0
		expectedData       = iotextypes.Actions{Actions: []*iotextypes.Action{txProto1, txProto1}}
	)
	callback := func(msg *Message) error {
		atomic.AddInt32(&msgsCount, 1)
		binary1, _ := proto.Marshal(&expectedData)
		binary2, _ := proto.Marshal(msg.Data)
		require.Equal(binary1, binary2)
		return nil
	}

	manager := NewManager(callback)
	manager.Start()
	defer manager.Stop()

	manager.Put(_messages[0], WithSizeLimit(2))
	manager.Put(_messages[0], WithSizeLimit(2))
	err := testutil.WaitUntil(50*time.Millisecond, 3*time.Second, func() (bool, error) {
		return atomic.LoadInt32(&msgsCount) == 1, nil
	})
	require.NoError(err)
}

func TestBatchWriter(t *testing.T) {
	require := require.New(t)

	manager := &Manager{
		assembleQueue: make(chan *batch, _bufferLength),
	}

	var batchesCount int32 = 0
	go func() {
		for range manager.assembleQueue {
			atomic.AddInt32(&batchesCount, 1)
		}
	}()

	isBatchNil := func(writer *batchWriter) bool {
		writer.mu.Lock()
		ret := writer.curBatch == nil
		writer.mu.Unlock()
		return ret
	}

	t.Run("msgWithSizelimit", func(t *testing.T) {
		writer := newBatchWriter(
			&writerConfig{
				expiredThreshold: 10,
				sizeLimit:        2,
				msgInterval:      10 * time.Minute,
			},
			manager,
		)

		// wait until writer is ready
		err := testutil.WaitUntil(10*time.Millisecond, 10*time.Second, func() (bool, error) {
			return writer.IsReady(), nil
		})
		require.NoError(err)

		writer.Put(_messages[0])
		writer.Put(_messages[1])
		err = testutil.WaitUntil(50*time.Millisecond, 1*time.Second, func() (bool, error) {
			return atomic.LoadInt32(&batchesCount) == 1, nil
		})
		require.NoError(err)
		require.True(isBatchNil(writer))

		writer.Put(_messages[5])
		err = testutil.WaitUntil(50*time.Millisecond, 1*time.Second, func() (bool, error) {
			return atomic.LoadInt32(&batchesCount) == 1, nil
		})
		require.NoError(err)
		require.False(isBatchNil(writer))

		writer.Put(_messages[3])
		err = testutil.WaitUntil(50*time.Millisecond, 1*time.Second, func() (bool, error) {
			return atomic.LoadInt32(&batchesCount) == 2, nil
		})
		require.NoError(err)
		require.True(isBatchNil(writer))

		writer.Put(_messages[3])
		err = testutil.WaitUntil(50*time.Millisecond, 1*time.Second, func() (bool, error) {
			return atomic.LoadInt32(&batchesCount) == 2, nil
		})
		require.NoError(err)
		require.False(isBatchNil(writer))
		writer.Close()
		require.Error(writer.Put(_messages[3]))
		err = testutil.WaitUntil(50*time.Millisecond, 1*time.Second, func() (bool, error) {
			return atomic.LoadInt32(&batchesCount) == 3, nil
		})
		require.NoError(err)
		require.Nil(writer.curBatch)
	})

	batchesCount = 0

	t.Run("msgWithInterval", func(t *testing.T) {
		writer := newBatchWriter(
			&writerConfig{
				expiredThreshold: 10,
				sizeLimit:        100,
				msgInterval:      50 * time.Millisecond,
			},
			manager,
		)

		// wait until writer is ready
		err := testutil.WaitUntil(10*time.Millisecond, 10*time.Second, func() (bool, error) {
			return writer.IsReady(), nil
		})
		require.NoError(err)

		writer.Put(_messages[0])
		time.Sleep(60 * time.Millisecond)
		err = testutil.WaitUntil(50*time.Millisecond, 1*time.Second, func() (bool, error) {
			return atomic.LoadInt32(&batchesCount) == 1, nil
		})
		require.NoError(err)
		require.True(isBatchNil(writer))

		writer.Put(_messages[2])
		writer.Put(_messages[3])
		time.Sleep(60 * time.Millisecond)
		err = testutil.WaitUntil(50*time.Millisecond, 1*time.Second, func() (bool, error) {
			return atomic.LoadInt32(&batchesCount) == 2, nil
		})
		require.NoError(err)
		require.True(isBatchNil(writer))

		writer.Put(_messages[4])
		writer.Close()
		require.Error(writer.Put(_messages[4]))
		time.Sleep(60 * time.Millisecond)
		require.Error(writer.Put(_messages[4]))
		err = testutil.WaitUntil(50*time.Millisecond, 1*time.Second, func() (bool, error) {
			return atomic.LoadInt32(&batchesCount) == 3, nil
		})
		require.NoError(err)
		require.True(isBatchNil(writer))
	})
}

func TestBatch(t *testing.T) {
	require := require.New(t)

	readyChan := make(chan struct{}, 1)
	var isReady int32 = 0
	go func() {
		for range readyChan {
			atomic.AddInt32(&isReady, 1)
			return
		}
	}()
	batch := &batch{
		msgs:      make([]*Message, 0),
		sizeLimit: 4,
		ready:     readyChan,
	}

	batch.Add(_messages[0])
	batch.Add(_messages[1])
	require.Equal(2, batch.Size())
	require.False(batch.Full())

	batch.Add(_messages[2])
	batch.Add(_messages[3])
	require.Equal(4, batch.Size())
	require.True(batch.Full())

	batch.Flush()
	err := testutil.WaitUntil(50*time.Millisecond, 1*time.Second, func() (bool, error) {
		return atomic.LoadInt32(&isReady) == 1, nil
	})
	require.NoError(err)
}

func TestMessageBatchID(t *testing.T) {
	require := require.New(t)

	hashSet := make(map[batchID]struct{})
	for _, msg := range _messages {
		id, err := msg.batchID()
		require.NoError(err)
		hashSet[id] = struct{}{}
	}
	require.Less(0, len(_messages))
	require.Equal(len(_messages), len(hashSet))
}

func BenchmarkBatchManager(b *testing.B) {
	var (
		numMsgsForTest = 1000
		msgSize        = 500
	)

	var msgsCount int32 = 0
	callback := func(msg *Message) error {
		atomic.AddInt32(&msgsCount, 1)
		return nil
	}

	manager := NewManager(callback)
	manager.Start()
	defer manager.Stop()

	b.Run("packedMsgs", func(b *testing.B) {
		// generate Messages
		messages := make([]*Message, 0, numMsgsForTest)
		chainIDRange := 2
		for i, chainID := 0, 0; i < numMsgsForTest; i++ {
			messages = append(messages, &Message{
				ChainID: uint32(chainID),
				Data:    txProto1,
			})
			chainID = (chainID + 1) % chainIDRange
		}

		b.ResetTimer()
		for n := 0; n < b.N; n++ {
			manager.writerMap = make(map[batchID]*batchWriter) // reset batch factory manually
			for i := range messages {
				manager.Put(messages[i], WithSizeLimit(10000))
			}
		}
		b.StopTimer()
	})

	runtime.GC()

	b.Run("multipleBatchWriters", func(b *testing.B) {
		// generate Messages
		messages := make([]*Message, 0, numMsgsForTest)
		for i := 0; i < numMsgsForTest; i++ {
			messages = append(messages, &Message{
				ChainID: uint32(i),
				Data:    txProto1,
			})
		}

		b.ResetTimer()
		for n := 0; n < b.N; n++ {
			manager.writerMap = make(map[batchID]*batchWriter) // reset batch factory manually
			for i := range messages {
				manager.Put(messages[i], WithSizeLimit(uint64(msgSize)))
			}
		}
		b.StopTimer()
	})
}

// receiveBatchMessages also verifies that shutdown drains every accepted message.
func receiveBatchMessages(t *testing.T, queue <-chan *batch, want int) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	got := 0
	for got < want {
		select {
		case b := <-queue:
			got += b.Size()
		case <-timer.C:
			t.Fatalf("batch processing stalled: received %d of %d messages", got, want)
		}
	}
	require.Equal(t, want, got)
}

func TestBatchWriterConcurrentPutClose(t *testing.T) {
	for round := 0; round < 50; round++ {
		manager := NewManager(nil)
		writer := newBatchWriter(&writerConfig{
			sizeLimit: 8, msgInterval: time.Microsecond,
		}, manager)
		// Include messages accepted before Close starts racing with Put.
		require.NoError(t, writer.Put(_messages[0]))
		var accepted int32 = 1
		var workers sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < 8; i++ {
			workers.Add(1)
			go func() {
				defer workers.Done()
				<-start
				for j := 0; j < 100; j++ {
					if writer.Put(_messages[0]) == nil {
						atomic.AddInt32(&accepted, 1)
					}
				}
			}()
		}
		for i := 0; i < 2; i++ {
			workers.Add(1)
			go func() {
				defer workers.Done()
				<-start
				writer.Close()
			}()
		}
		close(start)
		finished := make(chan struct{})
		go func() { workers.Wait(); close(finished) }()
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent Put and Close stalled")
		}
		require.Error(t, writer.Put(_messages[0]))
		receiveBatchMessages(t, manager.assembleQueue, int(atomic.LoadInt32(&accepted)))
	}
}

func TestBatchWriterFullWithTimer(t *testing.T) {
	const count = 400
	manager := NewManager(nil)
	writer := newBatchWriter(&writerConfig{
		sizeLimit: 2, msgInterval: time.Nanosecond,
	}, manager)
	defer writer.Close()
	// All messages fit in the input and assembly queues even if processing pauses.
	for i := 0; i < count; i++ {
		require.NoError(t, writer.Put(_messages[0]))
	}
	writer.Close()
	receiveBatchMessages(t, manager.assembleQueue, count)
}

func TestBatchManagerConcurrentWriterCreation(t *testing.T) {
	const count = 32
	manager := NewManager(nil)
	entered := make(chan struct{}, count)
	release := make(chan struct{})
	results := make(chan error, count)
	for i := 0; i < count; i++ {
		go func() {
			// Separate messages avoid concurrent writes to the cached batch ID.
			results <- manager.Put(&Message{ChainID: 1, Data: txProto1}, func(cfg *writerConfig) {
				cfg.msgInterval = time.Hour
				cfg.sizeLimit = count + 1
				entered <- struct{}{}
				<-release
			})
		}()
	}
	for i := 0; i < count; i++ {
		<-entered
	}
	close(release)
	for i := 0; i < count; i++ {
		require.NoError(t, <-results)
	}
	require.Len(t, manager.writerMap, 1)
	for _, writer := range manager.writerMap {
		writer.Close()
	}
	// An overwritten writer would retain messages until its one-hour timer fires.
	receiveBatchMessages(t, manager.assembleQueue, count)
}

func TestBatchManagerConcurrentPutCleanup(t *testing.T) {
	const count = 200
	manager := NewManager(nil)
	start := make(chan struct{})
	cleaned := make(chan struct{})
	go func() {
		defer close(cleaned)
		<-start
		for i := 0; i < count; i++ {
			manager.cleanupLoop()
			runtime.Gosched()
		}
	}()
	close(start)
	for i := 0; i < count; i++ {
		require.NoError(t, manager.Put(&Message{ChainID: 1, Data: txProto1}, WithInterval(time.Hour)))
		runtime.Gosched()
	}
	<-cleaned
	for _, writer := range manager.writerMap {
		writer.Close()
	}
	receiveBatchMessages(t, manager.assembleQueue, count)
}

func TestManagerStopBeforeStartAndClosesWriters(t *testing.T) {
	t.Run("stop before start does not panic", func(t *testing.T) {
		m := NewManager(func(*Message) error { return nil })
		require.NoError(t, m.Stop())
		require.NoError(t, m.Stop())
	})

	t.Run("stop closes and removes all writers", func(t *testing.T) {
		m := NewManager(func(*Message) error { return nil })
		require.NoError(t, m.Start())
		require.NoError(t, m.Put(&Message{ChainID: 1, Data: txProto1}, WithInterval(time.Hour)))
		require.NoError(t, m.Put(&Message{ChainID: 2, Data: txProto2}, WithInterval(time.Hour)))

		m.mu.RLock()
		writers := make([]*batchWriter, 0, len(m.writerMap))
		for _, w := range m.writerMap {
			writers = append(writers, w)
		}
		m.mu.RUnlock()
		require.Len(t, writers, 2)

		require.NoError(t, m.Stop())
		require.NoError(t, m.Stop())

		m.mu.RLock()
		require.Empty(t, m.writerMap)
		m.mu.RUnlock()
		for _, w := range writers {
			require.Error(t, w.Put(_messages[0]))
		}
	})

	t.Run("put after stop returns error and spawns no writers", func(t *testing.T) {
		m := NewManager(func(*Message) error { return nil })
		require.NoError(t, m.Start())
		require.NoError(t, m.Stop())

		err := m.Put(&Message{ChainID: 1, Data: txProto1}, WithInterval(time.Hour))
		require.ErrorContains(t, err, "manager is stopped")

		m.mu.RLock()
		require.Empty(t, m.writerMap)
		m.mu.RUnlock()
	})

	t.Run("concurrent put and stop leaves no writers", func(t *testing.T) {
		for round := 0; round < 20; round++ {
			m := NewManager(func(*Message) error { return nil })
			require.NoError(t, m.Start())

			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := 0; i < 8; i++ {
				chainID := uint32(i + 1)
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					for j := 0; j < 20; j++ {
						_ = m.Put(&Message{ChainID: chainID, Data: txProto1}, WithInterval(time.Hour))
					}
				}()
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				runtime.Gosched()
				require.NoError(t, m.Stop())
			}()

			close(start)
			wg.Wait()

			require.ErrorContains(t, m.Put(&Message{ChainID: 99, Data: txProto1}), "manager is stopped")
			m.mu.RLock()
			require.Empty(t, m.writerMap)
			m.mu.RUnlock()
		}
	})
}

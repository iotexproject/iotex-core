// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"encoding/json"
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/api/logfilter"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func waitWeb3Writer(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("writer did not finish")
	}
}

func TestWeb3LogsLazyFiltering(t *testing.T) {
	a, b := hash.Hash256b([]byte("a")), hash.Hash256b([]byte("b"))
	addr := identityset.Address(1).String()
	logs := []*action.Log{
		{Address: addr, Topics: action.Topics{a, b}, Data: []byte("match"), BlockHeight: 1},
		{Address: identityset.Address(2).String(), Topics: action.Topics{a, b}},
		{Address: addr, Topics: action.Topics{b, a}},
		{Address: addr, Topics: action.Topics{a}},
	}
	blk := buildBlockWithLogs(t, logs...)
	for _, tc := range []struct {
		name   string
		filter *iotexapi.LogsFilter
		want   []*action.Log
	}{
		{"all", &iotexapi.LogsFilter{}, logs},
		{"address and positional topics", &iotexapi.LogsFilter{Address: []string{addr}, Topics: []*iotexapi.Topics{{Topic: [][]byte{a[:], b[:]}}, {Topic: [][]byte{b[:]}}}}, logs[:1]},
		{"wildcard", &iotexapi.LogsFilter{Address: []string{addr}, Topics: []*iotexapi.Topics{nil, {Topic: [][]byte{b[:]}}}}, logs[:1]},
		{"no address match", &iotexapi.LogsFilter{Address: []string{"absent"}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := make(chan *streamResponse, len(logs))
			ll := newWeb3LogListener(logfilter.NewLogFilter(tc.filter), func(in interface{}) (int, error) { got <- in.(*streamResponse); return 0, nil })
			defer ll.Exit()
			require.NoError(t, ll.Respond("subscription", blk))
			require.Eventually(t, func() bool { ll.sender.mu.Lock(); defer ll.sender.mu.Unlock(); return ll.sender.pending == 0 }, time.Second, time.Millisecond)
			ll.Exit()
			waitWeb3Writer(t, ll.sender.done)
			require.Len(t, got, len(tc.want))
			for _, log := range tc.want {
				response := <-got
				require.Equal(t, "subscription", response.id)
				result := response.result.(*getLogsResult)
				require.Same(t, log, result.log)
				require.Equal(t, blk.HashBlock(), result.blockHash)
				actual, err := json.Marshal(response)
				require.NoError(t, err)
				expected, err := json.Marshal(&streamResponse{id: "subscription", result: &getLogsResult{blockHash: blk.HashBlock(), log: log}})
				require.NoError(t, err)
				require.JSONEq(t, string(expected), string(actual))
			}
		})
	}
}

func TestWeb3LogsFanOutBound(t *testing.T) {
	const subscribers, logCount = 1000, 4096
	logs := make([]*action.Log, logCount)
	for i := range logs {
		logs[i] = &action.Log{Data: make([]byte, 128)}
	}
	blk := buildBlockWithLogs(t, logs...)
	cl := NewChainListener(subscribers).(*chainListener)
	release := make(chan struct{})
	entered := make(chan struct{}, subscribers)
	listeners := make([]*web3LogListener, subscribers)
	defer func() {
		for _, ll := range listeners {
			if ll != nil {
				ll.Exit()
			}
		}
		close(release)
		for _, ll := range listeners {
			if ll != nil {
				waitWeb3Writer(t, ll.sender.done)
			}
		}
	}()
	for i := range listeners {
		listeners[i] = newWeb3LogListener(matchAllFilter(), func(interface{}) (int, error) { entered <- struct{}{}; <-release; return 0, nil })
		_, err := cl.AddResponder(listeners[i])
		require.NoError(t, err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	require.NoError(t, cl.ReceiveBlock(blk))
	elapsed := time.Since(start)
	for range listeners {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("writer did not start")
		}
	}
	runtime.ReadMemStats(&after)
	require.Less(t, elapsed, time.Second)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(32<<20), "fan-out must not expand subscribers x logs")
	t.Logf("fan-out: %s, allocated %d bytes", elapsed, after.TotalAlloc-before.TotalAlloc)
	// Every queued block references precisely the same cache backing array.
	shared, _ := _streamLogs.get(blk)
	for _, ll := range listeners {
		require.NoError(t, ll.Respond("queued", blk))
		group := <-ll.sender.queue
		require.Len(t, group, 1)
		require.Same(t, &shared[0], &group[0].(*web3LogBlock).logs[0])
		ll.sender.queue <- group
	}
	for i := 1; i < streamSendQueueSize; i++ {
		require.NoError(t, cl.ReceiveBlock(blk))
	}
	require.Equal(t, subscribers, cl.streamMap.Count())
	require.NoError(t, cl.ReceiveBlock(blk))
	require.Zero(t, cl.streamMap.Count())
	for _, ll := range listeners {
		require.Empty(t, ll.sender.queue)
	}
}

func TestWeb3LogsStopMidBlock(t *testing.T) {
	logs := make([]*action.Log, 4096)
	for i := range logs {
		logs[i] = &action.Log{}
	}
	blk := buildBlockWithLogs(t, logs...)
	for _, writeError := range []bool{false, true} {
		t.Run(map[bool]string{false: "exit", true: "write error"}[writeError], func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			ll := newWeb3LogListener(matchAllFilter(), func(interface{}) (int, error) {
				if calls.Add(1) == 1 {
					close(entered)
				}
				<-release
				if writeError {
					return 0, errorSend
				}
				return 0, nil
			})
			defer ll.Exit()
			require.NoError(t, ll.Respond("id", blk))
			waitWeb3Writer(t, entered)
			require.NoError(t, ll.Respond("queued", blk))
			if !writeError {
				ll.Exit()
			}
			close(release)
			waitWeb3Writer(t, ll.sender.done)
			require.EqualValues(t, 1, calls.Load())
			require.Empty(t, ll.sender.queue)
			require.ErrorIs(t, ll.Respond("id", blk), errSlowStreamConsumer)
			if writeError {
				require.ErrorIs(t, <-ll.sender.errChan, errorSend)
			}
		})
	}
}

// Block the writer with a sentinel so every tested block stays in the queue.
func blockedWeb3Listener(t *testing.T, filter *logfilter.LogFilter, handler streamHandler) (*web3LogListener, chan struct{}) {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	ll := newWeb3LogListener(filter, func(in interface{}) (int, error) {
		if in == nil {
			close(entered)
			<-release
			return 0, nil
		}
		return handler(in)
	})
	require.NoError(t, ll.sender.enqueue(nil))
	waitWeb3Writer(t, entered)
	return ll, release
}

func TestWeb3LogsSparseRetention(t *testing.T) {
	ll, release := blockedWeb3Listener(t, logfilter.NewLogFilter(&iotexapi.LogsFilter{Address: []string{"match"}}),
		func(interface{}) (int, error) { return 0, nil })
	defer func() { ll.Exit(); close(release); waitWeb3Writer(t, ll.sender.done) }()
	for n := 0; n < 16; n++ {
		logs := make([]*action.Log, 1024)
		for i := range logs {
			logs[i] = &action.Log{Address: "other", Data: make([]byte, 1024)}
		}
		logs[1023].Address = "match"
		blk := buildBlockWithLogs(t, logs...)
		require.NoError(t, ll.Respond("id", blk))
	}
	require.Len(t, ll.sender.queue, 16)
	for n := 0; n < 16; n++ {
		group := <-ll.sender.queue
		payload := group[0].(*web3LogBlock)
		require.True(t, payload.matched)
		require.Len(t, payload.logs, 1)
		require.Equal(t, 1, cap(payload.logs))
		require.Equal(t, "match", payload.logs[0].log.Address)
		require.Len(t, payload.logs[0].log.Data, 1024)
		if n == 15 {
			shared := _streamLogs.index.entries
			require.NotSame(t, &shared[1023], &payload.logs[0])
			require.Same(t, shared[1023].log, payload.logs[0].log)
			require.Same(t, shared[1023].pb, payload.logs[0].pb)
			require.Same(t, &shared[1023].log.Data[0], &payload.logs[0].log.Data[0])
		}
	}
}

func TestWeb3LogsIndexedScale(t *testing.T) {
	for _, lastMatch := range []bool{false, true} {
		name := "no-match"
		if lastMatch {
			name = "last-match"
		}
		t.Run(name, func(t *testing.T) {
			const subscribers, count = 1000, 8192
			topic := hash.Hash256b([]byte("topic"))
			addr := identityset.Address(0).String()
			logs := make([]*action.Log, count)
			for i := range logs {
				logs[i] = &action.Log{Address: identityset.Address(1).String()}
			}
			logs[0].Address = addr
			logs[1].Topics = action.Topics{topic}
			if lastMatch {
				logs[count-1] = &action.Log{Address: addr, Topics: action.Topics{topic}, Data: []byte("last")}
			}
			blk := buildBlockWithLogs(t, logs...)
			filter := logfilter.NewLogFilter(&iotexapi.LogsFilter{Address: []string{addr}, Topics: []*iotexapi.Topics{{Topic: [][]byte{topic[:]}}}})
			listeners := make([]*web3LogListener, subscribers)
			releases := make([]chan struct{}, subscribers)
			got := make(chan []byte, subscribers*2)
			defer func() {
				for i, ll := range listeners {
					if ll != nil {
						ll.Exit()
						if releases[i] != nil {
							close(releases[i])
						}
						waitWeb3Writer(t, ll.sender.done)
					}
				}
			}()
			for i := range listeners {
				listeners[i], releases[i] = blockedWeb3Listener(t, filter, func(in interface{}) (int, error) {
					data, err := json.Marshal(in)
					if err != nil {
						return 0, err
					}
					got <- data
					return 0, nil
				})
			}
			// Include the once-per-block index construction in dispatch timing.
			start := time.Now()
			for _, ll := range listeners {
				require.NoError(t, ll.Respond("id", blk))
			}
			elapsed := time.Since(start)
			require.Less(t, elapsed, 50*time.Millisecond)
			t.Logf("dispatch to %d blocked writers: %s", subscribers, elapsed)
			for _, ll := range listeners {
				want := 0
				if lastMatch {
					want = 1
				}
				require.Len(t, ll.sender.queue, want)
			}
			for i := range releases {
				close(releases[i])
				releases[i] = nil
			}
			require.Eventually(t, func() bool {
				for _, ll := range listeners {
					ll.sender.mu.Lock()
					pending := ll.sender.pending
					ll.sender.mu.Unlock()
					if pending != 0 {
						return false
					}
				}
				return true
			}, 5*time.Second, time.Millisecond)
			if !lastMatch {
				require.Empty(t, got)
				return
			}
			require.Len(t, got, subscribers)
			expected, err := json.Marshal(&streamResponse{id: "id", result: &getLogsResult{blockHash: blk.HashBlock(), log: logs[count-1]}})
			require.NoError(t, err)
			for range listeners {
				require.Equal(t, expected, <-got)
			}
		})
	}
}

func TestStreamLogIndexMatches(t *testing.T) {
	a, b := hash.Hash256b([]byte("a")), hash.Hash256b([]byte("b"))
	logs := []*action.Log{
		{Address: "A", Topics: action.Topics{a, b}},
		{Address: "B", Topics: action.Topics{b}},
		{Address: "A"},
		{Address: "B", Topics: action.Topics{a, a}},
		{Address: "A", Topics: action.Topics{b, b}},
	}
	var cache streamLogsCache
	idx, _ := cache.getIndex(buildBlockWithLogs(t, logs...))
	for _, pb := range []*iotexapi.LogsFilter{
		{},
		{Address: []string{"absent"}},
		{Address: []string{"absent", "B", "A", "B"}},
		{Topics: []*iotexapi.Topics{nil}},
		{Topics: []*iotexapi.Topics{nil, {}}},
		{Topics: []*iotexapi.Topics{nil, nil, nil, nil, nil}},
		{Topics: []*iotexapi.Topics{{Topic: [][]byte{b[:], a[:], b[:]}}}},
		{Topics: []*iotexapi.Topics{{Topic: [][]byte{a[:]}}, {Topic: [][]byte{a[:]}}}},
		{Address: []string{"A"}, Topics: []*iotexapi.Topics{nil, {Topic: [][]byte{a[:]}}}},
	} {
		filter := logfilter.NewLogFilter(pb)
		var want []int
		for i, entry := range idx.entries {
			if filter.MatchesLog(entry.pb) {
				want = append(want, i)
			}
		}
		got, shared := idx.matchIndices(filter, 65)
		if shared {
			for i := range idx.entries {
				got = append(got, i)
			}
		}
		require.Equal(t, want, got, "%+v", pb)
	}
}

func TestWeb3LogsSparseDenseDelivery(t *testing.T) {
	for _, matchCount := range []int{1, 64, 65, 128} {
		t.Run(fmt.Sprint(matchCount), func(t *testing.T) {
			logs := make([]*action.Log, 256)
			var want []*action.Log
			for i := range logs {
				logs[i] = &action.Log{Address: identityset.Address(2).String(), Data: []byte{byte(i)}}
				if i%2 == 1 && len(want) < matchCount {
					logs[i].Address = identityset.Address(len(want) % 2).String()
					want = append(want, logs[i])
				}
			}
			blk := buildBlockWithLogs(t, logs...)
			got := make(chan []byte, len(logs))
			filter := logfilter.NewLogFilter(&iotexapi.LogsFilter{Address: []string{identityset.Address(1).String(), identityset.Address(0).String()}})
			ll, release := blockedWeb3Listener(t, filter, func(in interface{}) (int, error) {
				data, err := json.Marshal(in)
				if err == nil {
					got <- data
				}
				return 0, err
			})
			defer func() {
				ll.Exit()
				if release != nil {
					close(release)
				}
				waitWeb3Writer(t, ll.sender.done)
			}()
			require.NoError(t, ll.Respond("id", blk))
			group := <-ll.sender.queue
			payload := group[0].(*web3LogBlock)
			sparse := matchCount <= 64
			require.Equal(t, sparse, payload.matched)
			if sparse {
				require.Len(t, payload.logs, matchCount)
				require.Equal(t, matchCount, cap(payload.logs))
			} else {
				shared, _ := _streamLogs.get(blk)
				require.Same(t, &shared[0], &payload.logs[0])
			}
			ll.sender.queue <- group
			close(release)
			release = nil
			require.Eventually(t, func() bool { ll.sender.mu.Lock(); defer ll.sender.mu.Unlock(); return ll.sender.pending == 0 }, time.Second, time.Millisecond)
			require.Len(t, got, len(want))
			for _, log := range want {
				expected, err := json.Marshal(&streamResponse{id: "id", result: &getLogsResult{blockHash: blk.HashBlock(), log: log}})
				require.NoError(t, err)
				require.Equal(t, expected, <-got)
			}
		})
	}
}

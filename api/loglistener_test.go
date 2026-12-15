// Copyright (c) 2024 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package api

import (
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/bloom"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/api/logfilter"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// buildBlockWithLogs builds a block whose single receipt carries the given logs.
func buildBlockWithLogs(t *testing.T, logs ...*action.Log) *block.Block {
	receipt := &action.Receipt{BlockHeight: 1}
	receipt.AddLogs(logs...)
	builder := block.NewTestingBuilder().
		SetHeight(1).
		SetVersion(111).
		SetTimeStamp(time.Now()).
		SetReceipts([]*action.Receipt{receipt})
	blk, err := builder.SignAndBuild(identityset.PrivateKey(0))
	require.NoError(t, err)
	return &blk
}

// matchAllFilter returns a filter with empty address+topics, which matches every log.
func matchAllFilter() *logfilter.LogFilter {
	return logfilter.NewLogFilter(&iotexapi.LogsFilter{Address: []string{}, Topics: []*iotexapi.Topics{}})
}

// nonMatchingFilter restricts to an address that is not present in the test logs.
func nonMatchingFilter() *logfilter.LogFilter {
	return logfilter.NewLogFilter(&iotexapi.LogsFilter{Address: []string{"io1nomatchaddressxxxxxxxxxxxxxxxxxxxxxxxx"}})
}

func TestGRPCLogListener(t *testing.T) {
	logObj := &action.Log{
		Address:     identityset.Address(1).String(),
		Topics:      action.Topics{hash.Hash256b([]byte("topic"))},
		BlockHeight: 1,
	}
	blk := buildBlockWithLogs(t, logObj)

	t.Run("match and stream", func(t *testing.T) {
		r := require.New(t)
		errChan := make(chan error, 10)
		got := make(chan *iotexapi.StreamLogsResponse, 1)
		handler := func(in interface{}) (int, error) {
			got <- in.(*iotexapi.StreamLogsResponse)
			return 0, nil
		}
		ll := NewGRPCLogListener(matchAllFilter(), handler, errChan)
		t.Cleanup(ll.Exit)
		r.NoError(ll.Respond("", blk))
		select {
		case resp := <-got:
			// the block hash is injected into the streamed log
			blkHash := blk.HashBlock()
			r.Equal(blkHash[:], resp.Log.BlkHash)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for streamed log")
		}
	})

	t.Run("no match short-circuits without streaming", func(t *testing.T) {
		r := require.New(t)
		errChan := make(chan error, 10)
		called := make(chan struct{}, 1)
		handler := func(in interface{}) (int, error) {
			called <- struct{}{}
			return 0, nil
		}
		ll := NewGRPCLogListener(nonMatchingFilter(), handler, errChan)
		t.Cleanup(ll.Exit)
		r.NoError(ll.Respond("", blk))
		r.Never(func() bool { return len(called) > 0 }, 50*time.Millisecond, time.Millisecond)
	})

	t.Run("stream error is propagated to errChan", func(t *testing.T) {
		r := require.New(t)
		errChan := make(chan error, 10)
		sendErr := errorSend
		handler := func(in interface{}) (int, error) {
			return 0, sendErr
		}
		ll := NewGRPCLogListener(matchAllFilter(), handler, errChan)
		t.Cleanup(ll.Exit)
		r.NoError(ll.Respond("", blk))
		select {
		case err := <-errChan:
			r.Equal(sendErr, err)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for stream error")
		}
	})

	t.Run("exit sends nil to errChan", func(t *testing.T) {
		r := require.New(t)
		errChan := make(chan error, 10)
		ll := NewGRPCLogListener(matchAllFilter(), nil, errChan)
		ll.Exit()
		r.NoError(<-errChan)
	})
}

func TestWeb3LogListener(t *testing.T) {
	r := require.New(t)
	logObj := &action.Log{
		Address:     identityset.Address(1).String(),
		Topics:      action.Topics{hash.Hash256b([]byte("topic"))},
		BlockHeight: 1,
	}
	blk := buildBlockWithLogs(t, logObj)

	t.Run("match and stream", func(t *testing.T) {
		got := make(chan interface{}, 1)
		handler := func(in interface{}) (int, error) {
			got <- in
			return 0, nil
		}
		ll := NewWeb3LogListener(matchAllFilter(), handler)
		t.Cleanup(ll.Exit)
		r.NoError(ll.Respond("id", blk))
		select {
		case in := <-got:
			resp, ok := in.(*streamResponse)
			r.True(ok)
			r.Equal("id", resp.id)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for streamed log")
		}
	})

	t.Run("no match short-circuits", func(t *testing.T) {
		called := make(chan struct{}, 1)
		handler := func(in interface{}) (int, error) {
			called <- struct{}{}
			return 0, nil
		}
		ll := NewWeb3LogListener(nonMatchingFilter(), handler)
		t.Cleanup(ll.Exit)
		r.NoError(ll.Respond("id", blk))
		r.Never(func() bool { return len(called) > 0 }, 50*time.Millisecond, time.Millisecond)
	})

	t.Run("stream error ends the subscription", func(t *testing.T) {
		handler := func(in interface{}) (int, error) {
			return 0, errorSend
		}
		ll := NewWeb3LogListener(matchAllFilter(), handler)
		r.NoError(ll.Respond("id", blk))
		r.Eventually(func() bool {
			return errors.Is(ll.Respond("id", blk), errSlowStreamConsumer)
		}, time.Second, 10*time.Millisecond)
	})

	t.Run("exit is safe without a write", func(t *testing.T) {
		ll := NewWeb3LogListener(matchAllFilter(), nil)
		r.NotPanics(func() { ll.Exit() })
	})
}

// bloomOf returns a 2048-bit legacy bloom whose every byte is fill: 0x00 is an
// empty bloom, 0xff one in which every key "exists"
func bloomOf(t *testing.T, fill byte) bloom.BloomFilter {
	bf, err := bloom.NewBloomFilterLegacy(2048, 3)
	require.NoError(t, err)
	buf := make([]byte, 256)
	for i := range buf {
		buf[i] = fill
	}
	require.NoError(t, bf.FromBytes(buf))
	return bf
}

// buildBlockWithHeaderBloom builds a block with the header logs bloom set to
// hdrBloom whatever the receipts say
func buildBlockWithHeaderBloom(t *testing.T, hdrBloom bloom.BloomFilter, logs ...*action.Log) *block.Block {
	receipt := &action.Receipt{BlockHeight: 1}
	receipt.AddLogs(logs...)
	blk, err := block.NewBuilder(block.NewRunnableActionsBuilder().Build()).
		SetHeight(1).
		SetVersion(1).
		SetTimestamp(time.Now()).
		SetReceipts([]*action.Receipt{receipt}).
		SetLogsBloom(hdrBloom).
		SignAndBuild(identityset.PrivateKey(0))
	require.NoError(t, err)
	return &blk
}

func topicFilter(topics ...hash.Hash256) *logfilter.LogFilter {
	ts := make([][]byte, 0, len(topics))
	for _, tp := range topics {
		ts = append(ts, append([]byte(nil), tp[:]...))
	}
	return logfilter.NewLogFilter(&iotexapi.LogsFilter{Topics: []*iotexapi.Topics{{Topic: ts}}})
}

// TestLogListenersIgnoreHeaderBloom checks that the header logs
// bloom is set by the producer and not validated, so the listeners must not
// trust it to pre-filter.
func TestLogListenersIgnoreHeaderBloom(t *testing.T) {
	matching := hash.Hash256b([]byte("transfer"))
	other := hash.Hash256b([]byte("approval"))
	logObj := &action.Log{
		Address:     identityset.Address(1).String(),
		Topics:      action.Topics{matching},
		BlockHeight: 1,
	}

	type listener struct {
		name string
		new  func(*logfilter.LogFilter, chan int) func(*block.Block) error
	}
	listeners := []listener{
		{"grpc", func(f *logfilter.LogFilter, got chan int) func(*block.Block) error {
			ll := NewGRPCLogListener(f, func(in interface{}) (int, error) {
				got <- 1
				return 0, nil
			}, make(chan error, 10))
			t.Cleanup(ll.Exit)
			return func(b *block.Block) error { return ll.Respond("", b) }
		}},
		{"web3", func(f *logfilter.LogFilter, got chan int) func(*block.Block) error {
			ll := NewWeb3LogListener(f, func(in interface{}) (int, error) {
				got <- 1
				return 0, nil
			})
			t.Cleanup(ll.Exit)
			return func(b *block.Block) error { return ll.Respond("id", b) }
		}},
	}
	for _, l := range listeners {
		t.Run(l.name+"/empty header bloom still delivers the matching log", func(t *testing.T) {
			r := require.New(t)
			blk := buildBlockWithHeaderBloom(t, bloomOf(t, 0x00), logObj)
			r.False(blk.LogsBloomfilter().Exist(matching[:]), "the mismatched header claims the topic is absent")
			got := make(chan int, 4)
			respond := l.new(topicFilter(matching), got)
			r.NoError(respond(blk))
			select {
			case <-got:
			case <-time.After(time.Second):
				t.Fatal("matching log was dropped because of the mismatched header bloom")
			}
		})
		t.Run(l.name+"/full header bloom does not push a non-matching log", func(t *testing.T) {
			r := require.New(t)
			blk := buildBlockWithHeaderBloom(t, bloomOf(t, 0xff), logObj)
			r.True(blk.LogsBloomfilter().Exist(other[:]), "the mismatched header claims every topic is present")
			got := make(chan int, 4)
			respond := l.new(topicFilter(other), got)
			r.NoError(respond(blk))
			r.Never(func() bool { return len(got) > 0 }, 50*time.Millisecond, time.Millisecond)
		})
		t.Run(l.name+"/block without logs pushes nothing", func(t *testing.T) {
			r := require.New(t)
			for _, hdr := range []bloom.BloomFilter{nil, bloomOf(t, 0x00), bloomOf(t, 0xff)} {
				blk := buildBlockWithHeaderBloom(t, hdr)
				got := make(chan int, 4)
				r.NoError(l.new(topicFilter(matching), got)(blk))
				r.NoError(l.new(matchAllFilter(), got)(blk))
				r.Never(func() bool { return len(got) > 0 }, 20*time.Millisecond, time.Millisecond)
			}
		})
	}
}

// TestReceiptsBloomCache checks that the receipts bloom is derived once per
// block, however many subscribers are handed the block
func TestReceiptsBloomCache(t *testing.T) {
	r := require.New(t)
	tp := hash.Hash256b([]byte("transfer"))
	blk1 := buildBlockWithHeaderBloom(t, nil, &action.Log{Topics: action.Topics{tp}})
	blk2 := buildBlockWithHeaderBloom(t, nil)
	bf1 := _receiptsBloom.get(blk1)
	r.True(bf1.Exist(tp[:]))
	for i := 0; i < 3; i++ {
		r.Same(bf1, _receiptsBloom.get(blk1))
	}
	bf2 := _receiptsBloom.get(blk2)
	r.False(bf2.Exist(tp[:]))
	r.NotSame(bf1, bf2)
}

func TestWeb3LogListenerBloomFalsePositivesDoNotFillQueue(t *testing.T) {
	r := require.New(t)
	address := identityset.Address(1).String()
	topic := hash.Hash256b([]byte("matching"))
	filter := logfilter.NewLogFilter(&iotexapi.LogsFilter{
		Address: []string{address},
		Topics:  []*iotexapi.Topics{{Topic: [][]byte{topic[:]}}},
	})
	matching := &action.Log{Address: address, Topics: action.Topics{topic}}
	release := make(chan struct{})
	entered := make(chan struct{})
	got := make(chan *streamResponse, 2)
	ll := newWeb3LogListener(filter, func(in interface{}) (int, error) {
		resp := in.(*streamResponse)
		if resp.id == "seed" {
			close(entered)
		}
		<-release
		got <- resp
		return 0, nil
	})
	t.Cleanup(func() {
		ll.Exit()
		select {
		case <-release:
		default:
			close(release)
		}
		<-ll.sender.done
	})

	// Hold the writer in its handler so queue usage is deterministic.
	r.NoError(ll.Respond("seed", buildBlockWithLogs(t, matching)))
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("writer did not start")
	}
	for i := 0; i < 32; i++ {
		blk := buildBlockWithLogs(t,
			&action.Log{Address: address, Topics: action.Topics{hash.Hash256b([]byte("other"))}},
			&action.Log{Address: identityset.Address(2).String(), Topics: action.Topics{topic}},
		)
		r.True(filter.ExistInBloomFilter(_receiptsBloom.get(blk)))
		for _, log := range blk.Receipts[0].Logs() {
			r.False(filter.MatchesLog(log.ConvertToLogPb()))
		}
		r.NoError(ll.Respond("nonmatching", blk))
	}
	r.Empty(ll.sender.queue, "non-matching blocks must consume no queue slots")
	blk := buildBlockWithLogs(t, matching)
	r.NoError(ll.Respond("matching", blk))
	r.Len(ll.sender.queue, 1)
	close(release)
	for _, id := range []string{"seed", "matching"} {
		select {
		case resp := <-got:
			r.Equal(id, resp.id)
			result := resp.result.(*getLogsResult)
			r.Same(matching, result.log)
			if id == "matching" {
				r.Equal(blk.HashBlock(), result.blockHash)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for matching log")
		}
	}
	select {
	case <-ll.sender.closed:
		t.Fatal("subscription was dropped")
	default:
	}
}

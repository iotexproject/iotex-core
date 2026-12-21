// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"context"
	"math"
	"math/rand"
	"strconv"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pubsubpb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	p2plib "github.com/iotexproject/go-p2p"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotexrpc"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/iotexproject/iotex-proto/golang/testingpb"

	"github.com/iotexproject/iotex-core/v2/testutil"
)

const trafficSeriesPerMetric = int(numTrafficProtocols) * int(numTrafficCategories) * int(numTrafficDirections)

type trafficSnapshot [numTrafficProtocols][numTrafficCategories][numTrafficDirections][2]float64

func counterValue(c prometheus.Counter) float64 {
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		panic(err)
	}
	return m.GetCounter().GetValue()
}

func takeTraffic() trafficSnapshot {
	var s trafficSnapshot
	for p := range numTrafficProtocols {
		for c := range numTrafficCategories {
			for d := range numTrafficDirections {
				s[p][c][d][0] = counterValue(_trafficCounters[p][c][d].messages)
				s[p][c][d][1] = counterValue(_trafficCounters[p][c][d].bytes)
			}
		}
	}
	return s
}

// delta returns the messages and bytes added since s for one series.
func (s trafficSnapshot) delta(p trafficProtocol, c trafficCategory, d trafficDirection) (float64, float64) {
	now := takeTraffic()
	return now[p][c][d][0] - s[p][c][d][0], now[p][c][d][1] - s[p][c][d][1]
}

// requireTrafficSeries checks that both vectors hold exactly the fixed series
// and nothing else.
func requireTrafficSeries(t *testing.T) {
	t.Helper()
	allowed := func(names []string, v string) bool {
		for _, n := range names {
			if n == v {
				return true
			}
		}
		return false
	}
	for _, c := range []prometheus.Collector{_p2pTrafficMessages, _p2pTrafficBytes} {
		series := collectMetrics(t, c)
		require.Len(t, series, trafficSeriesPerMetric)
		for _, m := range series {
			l := metricLabels(m)
			require.Len(t, l, 3)
			require.True(t, allowed(trafficProtocolNames[:], l["protocol"]), l)
			require.True(t, allowed(trafficCategoryNames[:], l["category"]), l)
			require.True(t, allowed(trafficDirectionNames[:], l["direction"]), l)
		}
	}
}

func TestMessageTrafficCategory(t *testing.T) {
	r := require.New(t)
	want := map[iotexrpc.MessageType]trafficCategory{
		iotexrpc.MessageType_UNKNOWN:           trafficOther,
		iotexrpc.MessageType_ACTION:            trafficAction,
		iotexrpc.MessageType_BLOCK:             trafficBlock,
		iotexrpc.MessageType_CONSENSUS:         trafficConsensus,
		iotexrpc.MessageType_BLOCK_REQUEST:     trafficBlock,
		iotexrpc.MessageType_NODE_INFO_REQUEST: trafficOther,
		iotexrpc.MessageType_NODE_INFO:         trafficOther,
		iotexrpc.MessageType_ACTIONS:           trafficAction,
		iotexrpc.MessageType_ACTION_HASH:       trafficAction,
		iotexrpc.MessageType_ACTION_REQUEST:    trafficAction,
		iotexrpc.MessageType_TEST:              trafficOther,
		iotexrpc.MessageType_BUNDLE:            trafficAction,
	}
	// every defined type is classified on purpose
	r.Len(want, len(iotexrpc.MessageType_name))
	for mt, c := range want {
		r.Equal(c, messageTrafficCategory(mt), mt.String())
	}
	for _, v := range []int32{-1, 10, 10000, 10003, math.MaxInt32, math.MinInt32} {
		r.Equal(trafficOther, messageTrafficCategory(iotexrpc.MessageType(v)), v)
	}
}

// The series are created up front and never change in number, whatever the
// message types: 1000 distinct random types on every protocol and direction.
func TestTrafficMetricsFixedSeries(t *testing.T) {
	requireTrafficSeries(t)
	before := takeTraffic()
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 1000; i++ {
		mt := iotexrpc.MessageType(rng.Int31() - math.MaxInt32/2)
		for p := range numTrafficProtocols {
			for d := range numTrafficDirections {
				recordTraffic(p, d, mt, i)
			}
		}
	}
	requireTrafficSeries(t)
	n, _ := before.delta(trafficUnicast, trafficOther, trafficIn)
	require.GreaterOrEqual(t, n, float64(990)) // a few random types may be defined ones
}

func TestRecordTrafficNoAllocs(t *testing.T) {
	allocs := testing.AllocsPerRun(1000, func() {
		recordTraffic(trafficBroadcast, trafficIn, iotexrpc.MessageType_CONSENSUS, 1234)
		recordTraffic(trafficUnicast, trafficOut, iotexrpc.MessageType(99999), 1)
	})
	require.Zero(t, allocs)
}

// Counters only go up: a non-positive size still counts the message but adds
// no bytes, and never panics (prometheus panics on a negative Add).
func TestRecordTrafficNonPositiveSize(t *testing.T) {
	r := require.New(t)
	before := takeTraffic()
	r.NotPanics(func() {
		recordTraffic(trafficUnicast, trafficIn, iotexrpc.MessageType_BLOCK, 0)
		recordTraffic(trafficUnicast, trafficIn, iotexrpc.MessageType_BLOCK, -1)
		recordTraffic(trafficUnicast, trafficIn, iotexrpc.MessageType_BLOCK, math.MinInt)
	})
	n, b := before.delta(trafficUnicast, trafficBlock, trafficIn)
	r.Equal(float64(3), n)
	r.Zero(b)
	// large sizes add exactly
	before = takeTraffic()
	recordTraffic(trafficUnicast, trafficIn, iotexrpc.MessageType_BLOCK, math.MaxInt32)
	recordTraffic(trafficUnicast, trafficIn, iotexrpc.MessageType_BLOCK, math.MaxInt32)
	_, b = before.delta(trafficUnicast, trafficBlock, trafficIn)
	r.Equal(float64(2*math.MaxInt32), b)
}

// A registration failure must not panic or stop counting.
func TestRegisterTrafficMetricsFailure(t *testing.T) {
	r := require.New(t)
	// already registered in init
	r.NotPanics(func() { registerTrafficMetrics(prometheus.DefaultRegisterer) })
	// a conflicting collector under the same name
	reg := prometheus.NewRegistry()
	r.NoError(reg.Register(prometheus.NewCounter(prometheus.CounterOpts{Name: "iotex_p2p_traffic_bytes_total", Help: "x"})))
	r.NotPanics(func() { registerTrafficMetrics(reg) })
	before := takeTraffic()
	recordTraffic(trafficBroadcast, trafficOut, iotexrpc.MessageType_ACTION, 10)
	n, b := before.delta(trafficBroadcast, trafficAction, trafficOut)
	r.Equal(float64(1), n)
	r.Equal(float64(10), b)
}

// Inbound broadcasts are counted before validation, so rejected and garbage
// payloads count too, all under fixed labels; the topic, publisher and
// message type chosen by the remote never become label values.
func TestBroadcastInboundTrafficHostile(t *testing.T) {
	r := require.New(t)
	a := NewAgent(DefaultConfig, 1, hash.ZeroHash256, func(proto.Message) (bool, error) {
		return false, nil
	}, nil, nil).(*agent)
	requireTrafficSeries(t)
	before := takeTraffic()
	var wantBytes int
	const n = 1000
	for i := 0; i < n; i++ {
		var data []byte
		if i%2 == 0 {
			// undefined type, wrong chain: rejected after decoding
			var err error
			data, err = proto.Marshal(&iotexrpc.BroadcastMsg{ChainId: 2, MsgType: iotexrpc.MessageType(20000 + i), MsgBody: []byte{byte(i)}})
			r.NoError(err)
		} else {
			// not a protobuf message
			data = []byte{0xff, 0xff, byte(i), byte(i >> 8)}
		}
		wantBytes += len(data)
		msg := &pubsub.Message{Message: &pubsubpb.Message{
			From:  []byte(ingressPeer(t)),
			Data:  data,
			Topic: proto.String("topic-" + strconv.Itoa(i)),
		}}
		r.Equal(pubsub.ValidationReject, a.validateBroadcast(context.Background(), ingressPeer(t), msg, "", nil))
	}
	requireTrafficSeries(t)
	msgs, bytes := before.delta(trafficBroadcast, trafficOther, trafficIn)
	r.Equal(float64(n), msgs)
	r.Equal(float64(wantBytes), bytes)
	// a nil embedded message neither panics nor adds bytes
	before = takeTraffic()
	r.Equal(pubsub.ValidationReject, a.validateBroadcast(context.Background(), ingressPeer(t), &pubsub.Message{}, "", nil))
	msgs, bytes = before.delta(trafficBroadcast, trafficOther, trafficIn)
	r.Equal(float64(1), msgs)
	r.Zero(bytes)
}

// A valid inbound broadcast is counted under its category, and this node's
// own messages, which pubsub also validates, are not counted as inbound.
func TestBroadcastInboundTrafficCategory(t *testing.T) {
	r := require.New(t)
	a := NewAgent(DefaultConfig, 1, hash.ZeroHash256, func(proto.Message) (bool, error) {
		return false, nil
	}, nil, nil).(*agent)
	body, err := proto.Marshal(&iotextypes.ConsensusMessage{Height: 1})
	r.NoError(err)
	data, err := proto.Marshal(&iotexrpc.BroadcastMsg{ChainId: 1, MsgType: iotexrpc.MessageType_CONSENSUS, MsgBody: body, Timestamp: timestamppb.Now()})
	r.NoError(err)
	remote, self := ingressPeer(t), ingressPeer(t)
	msg := &pubsub.Message{Message: &pubsubpb.Message{From: []byte(remote), Data: data}}

	before := takeTraffic()
	r.Equal(pubsub.ValidationAccept, a.validateBroadcast(context.Background(), remote, msg, self.String(), isConsensusTopicMsgType))
	msgs, bytes := before.delta(trafficBroadcast, trafficConsensus, trafficIn)
	r.Equal(float64(1), msgs)
	r.Equal(float64(len(data)), bytes)

	before = takeTraffic()
	msg.From = []byte(self)
	r.Equal(pubsub.ValidationAccept, a.validateBroadcast(context.Background(), self, msg, self.String(), isConsensusTopicMsgType))
	r.Equal(before, takeTraffic())
}

// Inbound unicasts are counted on every path, including the ones that drop
// the message before decoding it.
func TestUnicastInboundTrafficHostile(t *testing.T) {
	r := require.New(t)
	cfg := DefaultConfig
	cfg.EnableRateLimit = false
	a := NewAgent(cfg, 1, hash.ZeroHash256, nil, nil, func(context.Context, uint32, peer.AddrInfo, proto.Message) {}).(*agent)
	blocked := ingressPeer(t)
	a.BlockPeer(blocked.String())
	requireTrafficSeries(t)
	before := takeTraffic()
	var wantBytes int
	const n = 1000
	for i := 0; i < n; i++ {
		data, err := proto.Marshal(&iotexrpc.UnicastMsg{ChainId: 1, MsgType: iotexrpc.MessageType(20000 + i), MsgBody: []byte{1}})
		r.NoError(err)
		if i%3 == 0 {
			data = []byte{0xff, byte(i)}
		}
		from := ingressPeer(t)
		if i%3 == 1 {
			from = blocked
		}
		wantBytes += len(data)
		r.Error(a.handleUnicastInbound(context.Background(), peer.AddrInfo{ID: from}, data))
	}
	requireTrafficSeries(t)
	msgs, bytes := before.delta(trafficUnicast, trafficOther, trafficIn)
	r.Equal(float64(n), msgs)
	r.Equal(float64(wantBytes), bytes)
}

// Outbound messages are counted once each, by category, and this node's own
// broadcasts do not come back as inbound.
func TestOutboundTraffic(t *testing.T) {
	r := require.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	const chainID = 7
	a := NewAgent(Config{
		Host:              "127.0.0.1",
		Port:              testutil.RandomPort(),
		ReconnectInterval: 150 * time.Second,
		MasterKey:         "traffic-out",
		MaxMessageSize:    p2plib.DefaultConfig.MaxMessageSize,
	}, chainID, hash.ZeroHash256, func(proto.Message) (bool, error) {
		return false, nil
	}, func(context.Context, uint32, string, proto.Message) {},
		func(context.Context, uint32, peer.AddrInfo, proto.Message) {})
	r.NoError(a.Start(ctx))
	t.Cleanup(func() { r.NoError(a.Stop(ctx)) })

	before := takeTraffic()
	for _, m := range []proto.Message{
		&iotextypes.ConsensusMessage{Height: 1},
		&iotextypes.Block{},
		&iotextypes.Action{},
		&testingpb.TestPayload{MsgBody: []byte("x")},
	} {
		r.NoError(a.BroadcastOutbound(ctx, m))
	}
	for _, c := range []trafficCategory{trafficConsensus, trafficBlock, trafficAction, trafficOther} {
		msgs, bytes := before.delta(trafficBroadcast, c, trafficOut)
		r.Equal(float64(1), msgs, trafficCategoryNames[c])
		r.Positive(bytes)
	}

	receiver, err := p2plib.NewHost(ctx, p2plib.HostName("127.0.0.1"),
		p2plib.Port(testutil.RandomPort()), p2plib.MasterKey("traffic-out-receiver"),
		p2plib.SecureIO(), p2plib.DHTProtocolID(chainID))
	r.NoError(err)
	t.Cleanup(func() { r.NoError(receiver.Close()) })
	r.NoError(receiver.AddUnicastPubSub(_unicastTopic+a.(*agent).topicSuffix, func(context.Context, peer.AddrInfo, []byte) error {
		return nil
	}))
	r.NoError(a.UnicastOutbound(ctx, receiver.Info(), &iotexrpc.BlockSync{Start: 1, End: 2}))
	msgs, bytes := before.delta(trafficUnicast, trafficBlock, trafficOut)
	r.Equal(float64(1), msgs)
	r.Positive(bytes)

	// give pubsub time to deliver the local broadcasts, then check that none
	// of them was counted as inbound
	time.Sleep(200 * time.Millisecond)
	for c := range numTrafficCategories {
		msgs, _ := before.delta(trafficBroadcast, c, trafficIn)
		r.Zero(msgs, trafficCategoryNames[c])
	}
}

// partiallyDecodable returns an envelope that sets msgType and then fails to
// decode: a truncated length-delimited field follows the valid fields.
func partiallyDecodable(t *testing.T, valid proto.Message) []byte {
	data, err := proto.Marshal(valid)
	require.NoError(t, err)
	data = protowire.AppendTag(data, 15, protowire.BytesType)
	data = protowire.AppendVarint(data, 100) // 100 bytes announced, none follow
	return data
}

// An envelope that fails to decode is "other", even if the decoder had
// already filled in a known type before failing.
func TestBroadcastInboundTrafficPartialDecode(t *testing.T) {
	r := require.New(t)
	a := NewAgent(DefaultConfig, 1, hash.ZeroHash256, func(proto.Message) (bool, error) {
		return false, nil
	}, nil, nil).(*agent)
	data := partiallyDecodable(t, &iotexrpc.BroadcastMsg{ChainId: 1, MsgType: iotexrpc.MessageType_CONSENSUS})
	var partial iotexrpc.BroadcastMsg
	r.Error(proto.Unmarshal(data, &partial))
	r.Equal(iotexrpc.MessageType_CONSENSUS, partial.MsgType, "the decoder fills the type before failing")

	before := takeTraffic()
	msg := &pubsub.Message{Message: &pubsubpb.Message{From: []byte(ingressPeer(t)), Data: data}}
	r.Equal(pubsub.ValidationReject, a.validateBroadcast(context.Background(), ingressPeer(t), msg, "", nil))
	msgs, bytes := before.delta(trafficBroadcast, trafficOther, trafficIn)
	r.Equal(float64(1), msgs)
	r.Equal(float64(len(data)), bytes)
	msgs, _ = before.delta(trafficBroadcast, trafficConsensus, trafficIn)
	r.Zero(msgs)
}

func TestUnicastInboundTrafficPartialDecode(t *testing.T) {
	r := require.New(t)
	cfg := DefaultConfig
	cfg.EnableRateLimit = false
	a := NewAgent(cfg, 1, hash.ZeroHash256, nil, nil, func(context.Context, uint32, peer.AddrInfo, proto.Message) {}).(*agent)
	data := partiallyDecodable(t, &iotexrpc.UnicastMsg{ChainId: 1, MsgType: iotexrpc.MessageType_BLOCK})
	var partial iotexrpc.UnicastMsg
	r.Error(proto.Unmarshal(data, &partial))
	r.Equal(iotexrpc.MessageType_BLOCK, partial.MsgType, "the decoder fills the type before failing")

	before := takeTraffic()
	r.Error(a.handleUnicastInbound(context.Background(), peer.AddrInfo{ID: ingressPeer(t)}, data))
	msgs, bytes := before.delta(trafficUnicast, trafficOther, trafficIn)
	r.Equal(float64(1), msgs)
	r.Equal(float64(len(data)), bytes)
	msgs, _ = before.delta(trafficUnicast, trafficBlock, trafficIn)
	r.Zero(msgs)
}

// A nil message (libp2p never passes one) is rejected without a second
// panic in the metering defer; this node's own message rejected before the
// self check is not counted as inbound.
func TestBroadcastInboundTrafficEdgeCases(t *testing.T) {
	r := require.New(t)
	a := NewAgent(DefaultConfig, 1, hash.ZeroHash256, func(proto.Message) (bool, error) {
		return false, nil
	}, nil, nil).(*agent)
	before := takeTraffic()
	r.NotPanics(func() {
		r.Equal(pubsub.ValidationReject, a.validateBroadcast(context.Background(), ingressPeer(t), nil, "", nil))
	})
	msgs, bytes := before.delta(trafficBroadcast, trafficOther, trafficIn)
	r.Equal(float64(1), msgs)
	r.Zero(bytes)

	self := ingressPeer(t)
	data, err := proto.Marshal(&iotexrpc.BroadcastMsg{ChainId: 2, MsgType: iotexrpc.MessageType_CONSENSUS})
	r.NoError(err)
	msg := &pubsub.Message{Message: &pubsubpb.Message{From: []byte(self), Data: data}}
	before = takeTraffic()
	r.Equal(pubsub.ValidationReject, a.validateBroadcast(context.Background(), self, msg, self.String(), nil))
	r.Equal(before, takeTraffic())
}

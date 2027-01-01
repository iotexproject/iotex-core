// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"github.com/iotexproject/iotex-proto/golang/iotexrpc"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

// Traffic metrics count the p2p messages this node sends and receives, and
// their envelope bytes, by protocol, category and direction. Every label value
// is a constant below and every series is created at init, so the series
// count is fixed (2 x 4 x 2 per metric) whatever remote peers send.
//
// Bytes are the length of the marshaled iotexrpc envelope that the agent hands
// to or receives from go-p2p. They exclude the pubsub/libp2p framing and the
// copies GossipSub itself forwards or gossips, so they are the
// application-level input to the mesh, not the wire bandwidth.

type (
	trafficProtocol  int
	trafficCategory  int
	trafficDirection int
)

const (
	trafficBroadcast trafficProtocol = iota
	trafficUnicast
	numTrafficProtocols
)

const (
	trafficConsensus trafficCategory = iota
	trafficBlock
	trafficAction
	// trafficOther holds every other type, including undefined values and
	// messages dropped before their type was decoded.
	trafficOther
	numTrafficCategories
)

const (
	trafficIn trafficDirection = iota
	trafficOut
	numTrafficDirections
)

var (
	trafficProtocolNames  = [numTrafficProtocols]string{"broadcast", "unicast"}
	trafficCategoryNames  = [numTrafficCategories]string{"consensus", "block", "action", "other"}
	trafficDirectionNames = [numTrafficDirections]string{"in", "out"}

	_p2pTrafficMessages = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "iotex_p2p_traffic_messages_total",
			Help: "P2P messages by protocol (broadcast/unicast), category (consensus/block/action/other) and direction (in/out). Inbound messages are counted before validation, so this includes messages the node then rejects; the category is the declared type of a fully decoded envelope, other otherwise",
		},
		[]string{"protocol", "category", "direction"},
	)
	_p2pTrafficBytes = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "iotex_p2p_traffic_bytes_total",
			Help: "Envelope bytes of P2P messages by protocol, category and direction, excluding libp2p framing and GossipSub forwarding. Inbound bytes are counted before validation, so this includes messages the node then rejects",
		},
		[]string{"protocol", "category", "direction"},
	)

	// _trafficCounters holds every series, resolved once so that counting
	// needs no label lookup: an array index and an atomic add.
	_trafficCounters [numTrafficProtocols][numTrafficCategories][numTrafficDirections]struct {
		messages, bytes prometheus.Counter
	}
)

func init() {
	for p := range numTrafficProtocols {
		for c := range numTrafficCategories {
			for d := range numTrafficDirections {
				labels := []string{trafficProtocolNames[p], trafficCategoryNames[c], trafficDirectionNames[d]}
				_trafficCounters[p][c][d].messages = _p2pTrafficMessages.WithLabelValues(labels...)
				_trafficCounters[p][c][d].bytes = _p2pTrafficBytes.WithLabelValues(labels...)
			}
		}
	}
	registerTrafficMetrics(prometheus.DefaultRegisterer)
}

// registerTrafficMetrics registers the traffic metrics. A failure only costs
// the export: counting keeps working, and sending or receiving never depends on it.
func registerTrafficMetrics(reg prometheus.Registerer) {
	for _, c := range []prometheus.Collector{_p2pTrafficMessages, _p2pTrafficBytes} {
		if err := reg.Register(c); err != nil {
			log.L().Warn("failed to register p2p traffic metrics", zap.Error(err))
		}
	}
}

// messageTrafficCategory maps a message type to its category. The type may
// come straight from a remote payload; anything not listed is "other".
func messageTrafficCategory(t iotexrpc.MessageType) trafficCategory {
	switch t {
	case iotexrpc.MessageType_CONSENSUS:
		return trafficConsensus
	case iotexrpc.MessageType_BLOCK, iotexrpc.MessageType_BLOCK_REQUEST:
		return trafficBlock
	case iotexrpc.MessageType_ACTION, iotexrpc.MessageType_ACTIONS, iotexrpc.MessageType_ACTION_HASH,
		iotexrpc.MessageType_ACTION_REQUEST, iotexrpc.MessageType_BUNDLE:
		return trafficAction
	default:
		return trafficOther
	}
}

// recordTraffic counts one message of the given envelope size.
func recordTraffic(p trafficProtocol, d trafficDirection, t iotexrpc.MessageType, size int) {
	c := &_trafficCounters[p][messageTrafficCategory(t)][d]
	c.messages.Inc()
	if size > 0 {
		c.bytes.Add(float64(size))
	}
}

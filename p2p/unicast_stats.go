// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"sync/atomic"

	"github.com/iotexproject/go-p2p"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"github.com/iotexproject/iotex-core/v2/pkg/log"
)

// _unicastDropReasons are the label values of iotex_p2p_unicast_inbound_dropped_total,
// one per counter of p2p.UnicastStats. The set is fixed.
var _unicastDropReasons = [...]struct {
	reason string
	value  func(p2p.UnicastStats) uint64
}{
	// a read slot limit was reached and the stream was reset
	{"read_global", func(s p2p.UnicastStats) uint64 { return s.ReadRejectedGlobal }},
	{"read_peer", func(s p2p.UnicastStats) uint64 { return s.ReadRejectedPeer }},
	{"read_ip", func(s p2p.UnicastStats) uint64 { return s.ReadRejectedIP }},
	{"read_subnet", func(s p2p.UnicastStats) uint64 { return s.ReadRejectedSubnet }},
	{"read_no_ip", func(s p2p.UnicastStats) uint64 { return s.ReadRejectedNoIP }},
	// the message was not read within the read timeout
	{"read_timeout", func(s p2p.UnicastStats) uint64 { return s.ReadTimeouts }},
	// the message was read but dropped before its callback ran: the handler
	// queue (message count or bytes, total or per peer) was full, or the
	// host was closing
	{"handler_dropped", func(s p2p.UnicastStats) uint64 { return s.HandlerDropped }},
}

var (
	_unicastDroppedDesc = prometheus.NewDesc(
		"iotex_p2p_unicast_inbound_dropped_total",
		"Inbound unicast messages go-p2p dropped before they reached the agent, by reason: "+
			"read_global, read_peer, read_ip, read_subnet, read_no_ip (a concurrent read limit was reached and the stream reset), "+
			"read_timeout (not read within the read timeout), "+
			"handler_dropped (read, but the handler queue was full by message count or bytes, total or per peer, or the host was closing). "+
			"Only the go-p2p reasons listed are covered. Exported while the agent runs; drops while it stops may not be scraped",
		[]string{"reason"}, nil,
	)
	// _unicastStatsHost is the host of the running agent, read on each scrape.
	// It is set once Start can no longer fail and cleared after Stop closed
	// the host.
	_unicastStatsHost atomic.Pointer[p2p.Host]
)

// unicastStatsCollector exports the go-p2p unicast drop counters of the
// running agent. go-p2p keeps them in atomics, so a scrape takes no lock on
// the unicast path.
type unicastStatsCollector struct {
	stats func() (p2p.UnicastStats, bool)
}

func (c unicastStatsCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- _unicastDroppedDesc
}

func (c unicastStatsCollector) Collect(ch chan<- prometheus.Metric) {
	s, ok := c.stats()
	if !ok {
		return
	}
	for _, r := range _unicastDropReasons {
		ch <- prometheus.MustNewConstMetric(_unicastDroppedDesc, prometheus.CounterValue, float64(r.value(s)), r.reason)
	}
}

func runningHostUnicastStats() (p2p.UnicastStats, bool) {
	h := _unicastStatsHost.Load()
	if h == nil {
		return p2p.UnicastStats{}, false
	}
	return h.UnicastStats(), true
}

func init() {
	// a failure only costs the export
	if err := prometheus.Register(unicastStatsCollector{stats: runningHostUnicastStats}); err != nil {
		log.L().Warn("failed to register p2p unicast stats", zap.Error(err))
	}
}

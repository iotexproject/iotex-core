package block

import (
	"bytes"

	"github.com/iotexproject/go-pkgs/bloom"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
)

// CalculateLogsBloom returns the header logs bloom a producer derives from the
// receipts of the block at height: nil before Aleutian, and from Aleutian on
// the legacy 2048-bit, 3-hash bloom of every log topic. Block production uses
// it to fill the header, so a re-derived value equals the header of an honest
// block bit for bit.
func CalculateLogsBloom(g *genesis.Blockchain, height uint64, receipts []*action.Receipt) bloom.BloomFilter {
	if !g.IsAleutian(height) {
		return nil
	}
	return ReceiptsLogsBloom(receipts)
}

// ReceiptsLogsBloom returns the legacy 2048-bit, 3-hash bloom of every log
// topic in receipts, regardless of height
func ReceiptsLogsBloom(receipts []*action.Receipt) bloom.BloomFilter {
	// block-level bloom filter used legacy implementation
	bf, _ := bloom.NewBloomFilterLegacy(2048, 3)
	for _, receipt := range receipts {
		if receipt == nil {
			continue
		}
		for _, l := range receipt.Logs() {
			if l == nil {
				continue
			}
			for _, topic := range l.Topics {
				bf.Add(topic[:])
			}
		}
	}
	return bf
}

// LogsBloomMatches reports whether the header's logs bloom equals expected: both
// absent, or both present with the same bits. It only reads the header.
func (h *Header) LogsBloomMatches(expected bloom.BloomFilter) bool {
	if h.logsBloom == nil || expected == nil {
		return h.logsBloom == nil && expected == nil
	}
	return h.logsBloom.Size() == expected.Size() &&
		h.logsBloom.NumHash() == expected.NumHash() &&
		bytes.Equal(h.logsBloom.Bytes(), expected.Bytes())
}

package blockchain

import (
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/bloom"
	"github.com/iotexproject/go-pkgs/hash"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func mismatchCount(t *testing.T) float64 {
	var m dto.Metric
	require.NoError(t, _logsBloomMismatchMtc.Write(&m))
	return m.GetCounter().GetValue()
}

func TestMonitorLogsBloom(t *testing.T) {
	g := genesis.TestDefault().Blockchain
	g.AleutianBlockHeight = 10
	topic := hash.Hash256b([]byte("topic"))
	receipts := []*action.Receipt{(&action.Receipt{}).AddLogs(&action.Log{Topics: action.Topics{topic}})}
	empty, _ := bloom.NewBloomFilterLegacy(2048, 3)
	tsf, err := action.SignedTransfer(identityset.Address(1).String(), identityset.PrivateKey(0), 1, nil, nil, 10000, nil)
	require.NoError(t, err)

	build := func(height uint64, rs []*action.Receipt, bf bloom.BloomFilter, acts ...*action.SealedEnvelope) *block.Block {
		blk, err := block.NewBuilder(block.NewRunnableActionsBuilder().AddActions(acts...).Build()).
			SetHeight(height).
			SetTimestamp(time.Now()).
			SetReceipts(rs).
			SetLogsBloom(bf).
			SignAndBuild(identityset.PrivateKey(0))
		require.NoError(t, err)
		return &blk
	}
	for _, c := range []struct {
		name  string
		blk   *block.Block
		match bool
	}{
		{"honest post-Aleutian with log", build(10, receipts, block.CalculateLogsBloom(&g, 10, receipts)), true},
		{"honest post-Aleutian without log", build(11, nil, block.CalculateLogsBloom(&g, 11, nil)), true},
		{"honest pre-Aleutian", build(9, receipts, nil), true},
		{"empty bloom over a log", build(10, receipts, empty), false},
		{"bloom left out post-Aleutian", build(10, receipts, nil), false},
		{"bloom set pre-Aleutian", build(9, receipts, block.CalculateLogsBloom(&g, 10, receipts)), false},
		// no receipts produced on this node for a block with actions: not judged
		{"receipts unavailable", build(10, nil, empty, tsf), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := mismatchCount(t)
			require.Equal(t, c.match, monitorLogsBloom(&g, c.blk))
			want := before
			if !c.match {
				want++
			}
			require.Equal(t, want, mismatchCount(t))
		})
	}
	require.NotPanics(t, func() { require.True(t, monitorLogsBloom(&g, nil)) })
}

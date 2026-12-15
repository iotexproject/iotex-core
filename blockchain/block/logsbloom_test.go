package block

import (
	"testing"

	"github.com/iotexproject/go-pkgs/bloom"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
)

// legacyLogsBloom is the derivation block production used before it moved here
func legacyLogsBloom(height, aleutian uint64, receipts []*action.Receipt) bloom.BloomFilter {
	if height < aleutian {
		return nil
	}
	bf, _ := bloom.NewBloomFilterLegacy(2048, 3)
	for _, receipt := range receipts {
		for _, l := range receipt.Logs() {
			for _, topic := range l.Topics {
				bf.Add(topic[:])
			}
		}
	}
	return bf
}

func TestCalculateLogsBloom(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault().Blockchain
	g.AleutianBlockHeight = 10
	t1, t2, t3 := hash.Hash256b([]byte("a")), hash.Hash256b([]byte("b")), hash.Hash256b([]byte("c"))
	withLogs := []*action.Receipt{
		(&action.Receipt{}).AddLogs(&action.Log{Topics: action.Topics{t1, t2}}),
		{},
		(&action.Receipt{}).AddLogs(&action.Log{Topics: action.Topics{t3}}, &action.Log{}),
	}
	for _, receipts := range [][]*action.Receipt{nil, {}, {{}}, withLogs} {
		for _, h := range []uint64{1, 9, 10, 11} {
			want := legacyLogsBloom(h, g.AleutianBlockHeight, receipts)
			got := CalculateLogsBloom(&g, h, receipts)
			if want == nil {
				r.Nil(got)
				continue
			}
			r.Equal(want.Bytes(), got.Bytes())
			r.Equal(want.Size(), got.Size())
			r.Equal(want.NumHash(), got.NumHash())
		}
	}
	bf := CalculateLogsBloom(&g, 10, withLogs)
	for _, tp := range []hash.Hash256{t1, t2, t3} {
		r.True(bf.Exist(tp[:]))
	}
	// nil entries are skipped, not dereferenced
	r.NotPanics(func() {
		CalculateLogsBloom(&g, 10, []*action.Receipt{nil, (&action.Receipt{}).AddLogs(nil)})
	})
}

func TestLogsBloomMatches(t *testing.T) {
	r := require.New(t)
	empty, _ := bloom.NewBloomFilterLegacy(2048, 3)
	one, _ := bloom.NewBloomFilterLegacy(2048, 3)
	one.Add([]byte("x"))
	full, _ := bloom.NewBloomFilterLegacy(2048, 3)
	buf := make([]byte, 256)
	for i := range buf {
		buf[i] = 0xff
	}
	r.NoError(full.FromBytes(buf))
	other, err := bloom.NewBloomFilter(2048, 3)
	r.NoError(err)

	for _, c := range []struct {
		hdr, exp bloom.BloomFilter
		match    bool
	}{
		{nil, nil, true},
		{nil, empty, false},
		{empty, nil, false},
		{empty, empty, true},
		{one, one, true},
		{empty, one, false},
		{full, one, false},
		{one, full, false},
		{empty, other, false}, // a different bloom implementation
	} {
		h := &Header{logsBloom: c.hdr}
		r.Equal(c.match, h.LogsBloomMatches(c.exp))
	}
}

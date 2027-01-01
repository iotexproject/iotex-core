package contractstaking

import (
	"sort"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/contractstaking"
)

type historyIndexer struct {
	staking.ContractStakingIndexer
	cssr *contractstaking.ContractStakingStateReader
}

func newHistoryIndexer(indexer staking.ContractStakingIndexer, sr protocol.StateReader) *historyIndexer {
	return &historyIndexer{
		ContractStakingIndexer: indexer,
		cssr:                   contractstaking.NewStateReader(sr),
	}
}

func (h *historyIndexer) BucketTypes(height uint64) ([]*staking.ContractStakingBucketType, error) {
	if height < h.StartHeight() {
		return []*staking.ContractStakingBucketType{}, nil
	}
	ids, bts, err := h.cssr.BucketTypes(h.ContractAddress())
	if err != nil {
		return nil, err
	}
	type entry struct {
		id uint64
		bt *staking.ContractStakingBucketType
	}
	active := make([]entry, 0, len(bts))
	for i, bt := range bts {
		if bt == nil || bt.ActivatedAt == maxBlockNumber {
			continue
		}
		active = append(active, entry{id: ids[i], bt: bt})
	}
	sort.Slice(active, func(i, j int) bool {
		return active[i].id < active[j].id
	})
	res := make([]*staking.ContractStakingBucketType, len(active))
	for i, e := range active {
		res[i] = e.bt
	}
	return res, nil
}

func (h *historyIndexer) IndexerAt(sr protocol.StateReader) staking.ContractStakingIndexer {
	return newHistoryIndexer(h.ContractStakingIndexer.IndexerAt(sr), sr)
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package contractstaking

import (
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/contractstaking"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

func TestHistoryIndexerBucketTypes(t *testing.T) {
	r := require.New(t)
	contractAddr := identityset.Address(5)

	live, err := NewContractStakingIndexer(db.NewMemKVStore(), Config{
		ContractAddress:      contractAddr.String(),
		ContractDeployHeight: 10,
		CalculateVoteWeight:  func(v *Bucket) *big.Int { return v.StakedAmount },
		BlocksToDuration:     func(start, end, view uint64) time.Duration { return time.Duration(end-start) * time.Second },
	})
	r.NoError(err)

	rawTypes := []struct {
		id uint64
		bt *contractstaking.BucketType
	}{
		{3, &contractstaking.BucketType{Amount: big.NewInt(300), Duration: 30, ActivatedAt: 12}},
		{2, &contractstaking.BucketType{Amount: big.NewInt(200), Duration: 20, ActivatedAt: maxBlockNumber}}, // deactivated
		{1, &contractstaking.BucketType{Amount: big.NewInt(100), Duration: 10, ActivatedAt: 10}},
	}
	var keys, values [][]byte
	for _, item := range rawTypes {
		b, err := item.bt.Serialize()
		r.NoError(err)
		keys = append(keys, byteutil.Uint64ToBytes(item.id))
		values = append(values, b)
	}

	ctrl := gomock.NewController(t)
	sr := mock_chainmanager.NewMockStateReader(ctrl)
	sr.EXPECT().States(gomock.Any(), gomock.Any()).DoAndReturn(func(...protocol.StateOption) (uint64, state.Iterator, error) {
		iter, err := state.NewIterator(keys, values)
		return 20, iter, err
	}).AnyTimes()

	histIdx := live.IndexerAt(sr)
	histWithBT, ok := histIdx.(staking.ContractStakingIndexerWithBucketType)
	r.True(ok)

	// Height before contract deployment returns empty list.
	bts, err := histWithBT.BucketTypes(5)
	r.NoError(err)
	r.Empty(bts)

	// Height >= deploy height returns active bucket types sorted by ID (skipping deactivated).
	bts, err = histWithBT.BucketTypes(20)
	r.NoError(err)
	r.Len(bts, 2)
	r.Equal(big.NewInt(100), bts[0].Amount)
	r.EqualValues(10, bts[0].Duration)
	r.Equal(big.NewInt(300), bts[1].Amount)
	r.EqualValues(30, bts[1].Duration)

	// Calling IndexerAt on a historyIndexer preserves ContractStakingIndexerWithBucketType.
	nested := histIdx.IndexerAt(sr)
	_, ok = nested.(staking.ContractStakingIndexerWithBucketType)
	r.True(ok)
}

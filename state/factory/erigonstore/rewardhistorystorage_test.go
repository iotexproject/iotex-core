package erigonstore

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/pkg/enc"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/systemcontracts"
)

func TestRewardHistoryHeightKeyLength(t *testing.T) {
	storage := newRewardHistoryStorage(nil, 10, func(key []byte) ([]byte, []byte) { return nil, key })
	for _, length := range []int{0, 1, 7, 9, 16} {
		t.Run(fmt.Sprint(length), func(t *testing.T) {
			require.Error(t, storage.Load(make([]byte, length), nil))
		})
	}
}

func TestRewardHistoryHeight(t *testing.T) {
	contract := &testStorageContract{get: &systemcontracts.GetResult{}}
	storage := newRewardHistoryStorage(contract, 10, func(key []byte) ([]byte, []byte) { return nil, key })
	key := make([]byte, 8)
	enc.MachineEndian.PutUint64(key, 10)
	require.NoError(t, storage.Load(key, nil))
	contract.get.KeyExists = true
	require.ErrorIs(t, storage.Load(key, nil), state.ErrStateNotExist)
	enc.MachineEndian.PutUint64(key, 11)
	contract.get.KeyExists = false
	require.ErrorIs(t, storage.Load(key, nil), state.ErrStateNotExist)
}

package erigonstore

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/systemcontracts"
)

type testStorageContract struct {
	systemcontracts.StorageContract
	list *systemcontracts.ListResult
	get  *systemcontracts.GetResult
}

func (c *testStorageContract) Address() common.Address { return common.Address{} }

func (c *testStorageContract) Count() (*big.Int, error) {
	return big.NewInt(int64(len(c.list.KeyList))), nil
}

func (c *testStorageContract) List(uint64, uint64) (*systemcontracts.ListResult, error) {
	return c.list, nil
}

func (c *testStorageContract) Get([]byte) (*systemcontracts.GetResult, error) {
	return c.get, nil
}

func TestObjectStorageListOrder(t *testing.T) {
	keys := [][]byte{{0xff}, {'a', 0}, {}, {'a'}, {0}}
	values := make([]systemcontracts.GenericValue, len(keys))
	for i := range values {
		values[i].PrimaryData = []byte{byte(i)}
	}
	contract := &testStorageContract{list: &systemcontracts.ListResult{KeyList: keys, Values: values}}
	storage := newContractObjectStorage(contract)
	iter, err := storage.List()
	require.NoError(t, err)
	require.Equal(t, len(keys), iter.Size())
	for _, i := range []int{2, 4, 3, 1, 0} {
		var got testValue
		key, err := iter.Next(&got)
		require.NoError(t, err)
		require.Equal(t, keys[i], key)
		require.Equal(t, values[i].PrimaryData, got.data)
	}
	_, err = iter.Next(&testValue{})
	require.ErrorIs(t, err, state.ErrOutOfBoundary)
}

func TestObjectStorageListLengths(t *testing.T) {
	storage := newContractObjectStorage(&testStorageContract{list: &systemcontracts.ListResult{KeyList: [][]byte{{1}}}})
	_, err := storage.List()
	require.Error(t, err)
}

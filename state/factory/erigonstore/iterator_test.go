package erigonstore

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/systemcontracts"
)

type testValue struct{ data []byte }

func (v *testValue) Decode(value systemcontracts.GenericValue) error {
	v.data = value.PrimaryData
	return nil
}

func (v *testValue) Encode() (systemcontracts.GenericValue, error) {
	return systemcontracts.GenericValue{PrimaryData: v.data}, nil
}

func TestGenericValueIteratorLengths(t *testing.T) {
	keys := [][]byte{[]byte("a")}
	values := []systemcontracts.GenericValue{{PrimaryData: []byte("value")}}
	for _, exists := range [][]bool{{}, {true, false}} {
		_, err := NewGenericValueObjectIterator(keys, values, exists)
		require.Error(t, err)
	}
	_, err := NewGenericValueObjectIterator(keys, nil, nil)
	require.Error(t, err)
	for _, exists := range [][]bool{nil, {true}, {false}} {
		iter, err := NewGenericValueObjectIterator(keys, values, exists)
		require.NoError(t, err)
		var value testValue
		key, err := iter.Next(&value)
		require.Equal(t, keys[0], key)
		if exists != nil && !exists[0] {
			require.ErrorIs(t, err, state.ErrNilValue)
		} else {
			require.NoError(t, err)
			require.Equal(t, values[0].PrimaryData, value.data)
		}
		_, err = iter.Next(&value)
		require.ErrorIs(t, err, state.ErrOutOfBoundary)
	}
	iter, err := NewGenericValueObjectIterator(nil, nil, []bool{})
	require.NoError(t, err)
	require.Zero(t, iter.Size())
	_, err = iter.Next(&testValue{})
	require.ErrorIs(t, err, state.ErrOutOfBoundary)
}

package erigonstore

import (
	"bytes"
	"math/big"
	"sort"

	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/systemcontracts"
)

type (
	// ObjectStorage defines an interface of object storage
	ObjectStorage interface {
		Store(key []byte, obj any) error
		Load(key []byte, obj any) error
		Delete(key []byte) error
		List() (state.Iterator, error)
		Batch(keys [][]byte) (state.Iterator, error)
	}

	contractObjectStorage struct {
		contract systemcontracts.StorageContract
	}
)

func newContractObjectStorage(contract systemcontracts.StorageContract) *contractObjectStorage {
	return &contractObjectStorage{
		contract: contract,
	}
}

func (cos *contractObjectStorage) Store(key []byte, obj any) error {
	gvc, ok := obj.(systemcontracts.GenericValueContainer)
	if !ok {
		return errors.New("object does not implement GenericValueContainer")
	}
	value, err := gvc.Encode()
	if err != nil {
		return err
	}
	return cos.contract.Put(key, value)
}

func (cos *contractObjectStorage) Load(key []byte, obj any) error {
	gvc, ok := obj.(systemcontracts.GenericValueContainer)
	if !ok {
		return errors.New("object does not implement GenericValueContainer")
	}
	value, err := cos.contract.Get(key)
	if err != nil {
		return err
	}
	if !value.KeyExists {
		return errors.Wrapf(state.ErrStateNotExist, "key: %x", key)
	}
	return gvc.Decode(value.Value)
}

func (cos *contractObjectStorage) Delete(key []byte) error {
	exist, err := cos.contract.Remove(key)
	if err != nil {
		return errors.Wrapf(err, "failed to remove data for key %x", key)
	}
	if !exist {
		return errors.Wrapf(state.ErrStateNotExist, "key: %x", key)
	}
	return nil
}

func (cos *contractObjectStorage) List() (state.Iterator, error) {
	count, err := cos.contract.Count()
	if err != nil {
		return nil, err
	}
	retval, err := cos.contract.List(0, count.Uint64())
	if err != nil {
		return nil, err
	}

	iter, err := NewGenericValueObjectIterator(retval.KeyList, retval.Values, nil)
	if err != nil {
		return nil, err
	}
	order := make([]int, len(retval.KeyList))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(i, j int) bool {
		return bytes.Compare(retval.KeyList[order[i]], retval.KeyList[order[j]]) < 0
	})
	iter.keys = make([][]byte, len(order))
	iter.values = make([]systemcontracts.GenericValue, len(order))
	for i, index := range order {
		iter.keys[i] = retval.KeyList[index]
		iter.values[i] = retval.Values[index]
	}
	return iter, nil
}

func (cos *contractObjectStorage) Batch(keys [][]byte) (state.Iterator, error) {
	retval, err := cos.contract.BatchGet(keys)
	if err != nil {
		return nil, err
	}

	return NewGenericValueObjectIterator(keys, retval.Values, retval.ExistsFlags)
}

func (cos *contractObjectStorage) Count() (*big.Int, error) {
	return cos.contract.Count()
}

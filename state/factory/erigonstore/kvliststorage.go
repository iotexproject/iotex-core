package erigonstore

import (
	"bytes"

	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/systemcontracts"
)

type kvListContainer interface {
	Encodes() ([][]byte, []systemcontracts.GenericValue, error)
	Decodes(keys [][]byte, values []systemcontracts.GenericValue) error
}

type kvListStorage struct {
	contract systemcontracts.StorageContract
}

func newKVListStorage(contract systemcontracts.StorageContract) *kvListStorage {
	return &kvListStorage{
		contract: contract,
	}
}

func (cos *kvListStorage) Store(prefix []byte, obj any) error {
	ct, ok := obj.(kvListContainer)
	if !ok {
		return errors.Errorf("object of type %T does not supported", obj)
	}
	cnt, err := cos.contract.Count()
	if err != nil {
		return err
	}
	retval, err := cos.contract.ListKeys(0, cnt.Uint64())
	if err != nil {
		return err
	}
	keys, values, err := ct.Encodes()
	if err != nil {
		return err
	}
	// An empty value at the prefix records an empty list.
	if len(keys) == 0 {
		keys = [][]byte{nil}
		values = []systemcontracts.GenericValue{{}}
	}
	newKeys := make(map[string]struct{})
	for i, k := range keys {
		nk := append(bytes.Clone(prefix), k...)
		if err := cos.contract.Put(nk, values[i]); err != nil {
			return err
		}
		newKeys[string(nk)] = struct{}{}
	}
	// remove keys not in the new list
	for _, k := range retval.KeyList {
		if len(k) >= len(prefix) && bytes.Equal(k[:len(prefix)], prefix) {
			if _, exists := newKeys[string(k)]; !exists {
				if _, err := cos.contract.Remove(k); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (cos *kvListStorage) Load(prefix []byte, obj any) error {
	ct, ok := obj.(kvListContainer)
	if !ok {
		return errors.Errorf("object of type %T does not supported", obj)
	}
	cnt, err := cos.contract.Count()
	if err != nil {
		return err
	}
	retval, err := cos.contract.List(0, cnt.Uint64())
	if err != nil {
		return err
	}
	var (
		keys   [][]byte
		values []systemcontracts.GenericValue
	)
	found := false
	prefixLen := len(prefix)
	for i, k := range retval.KeyList {
		if len(k) >= prefixLen && bytes.Equal(k[:prefixLen], prefix) {
			found = true
			v := retval.Values[i]
			if len(k) == prefixLen && len(v.PrimaryData) == 0 && len(v.SecondaryData) == 0 && len(v.AuxiliaryData) == 0 {
				continue
			}
			keys = append(keys, k[prefixLen:])
			values = append(values, retval.Values[i])
		}
	}
	if !found {
		return errors.Wrapf(state.ErrStateNotExist, "prefix: %x", prefix)
	}
	return ct.Decodes(keys, values)
}

func (cos *kvListStorage) Delete(prefix []byte) error {
	cnt, err := cos.contract.Count()
	if err != nil {
		return err
	}
	retval, err := cos.contract.ListKeys(0, cnt.Uint64())
	if err != nil {
		return err
	}
	prefixLen := len(prefix)
	for _, k := range retval.KeyList {
		if len(k) >= prefixLen && bytes.Equal(k[:prefixLen], prefix) {
			if _, err := cos.contract.Remove(k); err != nil {
				return err
			}
		}
	}
	return nil
}

func (cos *kvListStorage) List() (state.Iterator, error) {
	return nil, errors.New("not implemented")
}

func (cos *kvListStorage) Batch(keys [][]byte) (state.Iterator, error) {
	return nil, errors.New("not implemented")
}

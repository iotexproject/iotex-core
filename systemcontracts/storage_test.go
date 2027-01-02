// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package systemcontracts

import (
	"math"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

type captureBackend struct {
	lastHandle *ethereum.CallMsg
	lastCall   *ethereum.CallMsg
	callResp   []byte
}

func (b *captureBackend) Call(msg *ethereum.CallMsg) ([]byte, error) {
	b.lastCall = msg
	return b.callResp, nil
}

func (b *captureBackend) Handle(msg *ethereum.CallMsg) error {
	b.lastHandle = msg
	return nil
}

func TestGenericStorageClearUsesOwner(t *testing.T) {
	r := require.New(t)
	owner := common.HexToAddress("0x1111111111111111111111111111111111111111")
	contractAddr := common.HexToAddress("0x2222222222222222222222222222222222222222")
	backend := &captureBackend{}

	g, err := NewGenericStorageContract(contractAddr, backend, owner)
	r.NoError(err)

	r.NoError(g.Clear())
	r.NotNil(backend.lastHandle)
	r.Equal(owner, backend.lastHandle.From, "Clear must send tx from owner, not zero address")
	r.Equal(&contractAddr, backend.lastHandle.To)
}

func TestNamespaceStorageWrapperListUint64Max(t *testing.T) {
	r := require.New(t)
	owner := common.HexToAddress("0x1111111111111111111111111111111111111111")
	contractAddr := common.HexToAddress("0x3333333333333333333333333333333333333333")
	backend := &captureBackend{}

	wrapper, err := NewNamespaceStorageContractWrapper(contractAddr, backend, owner, "test-ns")
	r.NoError(err)

	nsABI, err := getNamespaceStorageABI()
	r.NoError(err)

	// Prepare empty packed responses so List and ListKeys unpack cleanly.
	listResp, err := nsABI.Methods["list"].Outputs.Pack([][]byte{}, []NamespaceGenericValue{}, big.NewInt(0))
	r.NoError(err)
	backend.callResp = listResp

	_, err = wrapper.List(math.MaxUint64, math.MaxUint64)
	r.NoError(err)
	r.NotNil(backend.lastCall)
	args, err := nsABI.Methods["list"].Inputs.Unpack(backend.lastCall.Data[4:])
	r.NoError(err)
	r.Equal(new(big.Int).SetUint64(math.MaxUint64), args[1].(*big.Int))
	r.Equal(new(big.Int).SetUint64(math.MaxUint64), args[2].(*big.Int))

	listKeysResp, err := nsABI.Methods["listKeys"].Outputs.Pack([][]byte{}, big.NewInt(0))
	r.NoError(err)
	backend.callResp = listKeysResp

	_, err = wrapper.ListKeys(math.MaxUint64, math.MaxUint64)
	r.NoError(err)
	r.NotNil(backend.lastCall)
	args, err = nsABI.Methods["listKeys"].Inputs.Unpack(backend.lastCall.Data[4:])
	r.NoError(err)
	r.Equal(new(big.Int).SetUint64(math.MaxUint64), args[1].(*big.Int))
	r.Equal(new(big.Int).SetUint64(math.MaxUint64), args[2].(*big.Int))
}

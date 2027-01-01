// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"context"
	"math/big"
	"testing"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/pkg/util/byteutil"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/state/factory"
)

func TestExportContractsHeightKey(t *testing.T) {
	ctx := context.Background()

	newContractAddr := func(b byte) address.Address {
		var h [20]byte
		h[19] = b
		addr, err := address.FromBytes(h[:])
		require.NoError(t, err)
		return addr
	}

	seedContract := func(t *testing.T, dao db.KVStore, addr address.Address, code []byte) {
		t.Helper()
		codeHash := hash.Hash256b(code)
		acct := &state.Account{
			Balance:  big.NewInt(0),
			CodeHash: codeHash[:],
		}
		addrHash := hash.BytesToHash160(addr.Bytes())
		require.NoError(t, dao.Put(factory.AccountKVNamespace, addrHash[:], mustSerialize(acct)))
		require.NoError(t, dao.Put(evm.CodeKVNameSpace, codeHash[:], code))
	}

	t.Run("writes CurrentHeightKey when all contracts succeed", func(t *testing.T) {
		r := require.New(t)
		srcDAO := db.NewMemKVStore()
		outDAO := db.NewMemKVStore()
		r.NoError(srcDAO.Start(ctx))
		defer srcDAO.Stop(ctx)
		r.NoError(outDAO.Start(ctx))
		defer outDAO.Stop(ctx)

		const height = uint64(42)
		r.NoError(srcDAO.Put(factory.AccountKVNamespace, []byte(factory.CurrentHeightKey), byteutil.Uint64ToBytes(height)))

		addr1 := newContractAddr(1)
		seedContract(t, srcDAO, addr1, []byte{0x60, 0x00})

		reader, err := newRawStateReader(srcDAO)
		r.NoError(err)

		_, _, err = exportContracts(reader, outDAO, []address.Address{addr1})
		r.NoError(err)

		gotHeight, err := outDAO.Get(factory.AccountKVNamespace, []byte(factory.CurrentHeightKey))
		r.NoError(err)
		r.Equal(height, byteutil.BytesToUint64(gotHeight))
	})

	t.Run("omits CurrentHeightKey and returns error if any contract fails", func(t *testing.T) {
		r := require.New(t)
		srcDAO := db.NewMemKVStore()
		outDAO := db.NewMemKVStore()
		r.NoError(srcDAO.Start(ctx))
		defer srcDAO.Stop(ctx)
		r.NoError(outDAO.Start(ctx))
		defer outDAO.Stop(ctx)

		const height = uint64(99)
		r.NoError(srcDAO.Put(factory.AccountKVNamespace, []byte(factory.CurrentHeightKey), byteutil.Uint64ToBytes(height)))

		goodAddr := newContractAddr(1)
		missingAddr := newContractAddr(2)
		seedContract(t, srcDAO, goodAddr, []byte{0x60, 0x01})

		reader, err := newRawStateReader(srcDAO)
		r.NoError(err)

		_, _, err = exportContracts(reader, outDAO, []address.Address{goodAddr, missingAddr})
		r.Error(err)
		r.Contains(err.Error(), missingAddr.String())

		_, err = outDAO.Get(factory.AccountKVNamespace, []byte(factory.CurrentHeightKey))
		r.Error(err)
	})
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package erigonstore

import (
	"context"
	"math/big"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/systemcontracts"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

type singleListValue []byte

func (v *singleListValue) Encodes() ([][]byte, []systemcontracts.GenericValue, error) {
	return [][]byte{nil}, []systemcontracts.GenericValue{{PrimaryData: *v}}, nil
}

func (v *singleListValue) Decodes(keys [][]byte, values []systemcontracts.GenericValue) error {
	if len(keys) != 1 || len(keys[0]) != 0 || len(values) != 1 {
		return state.ErrStateNotExist
	}
	*v = values[0].PrimaryData
	return nil
}

func TestCandidateListRoundTrip(t *testing.T) {
	r := require.New(t)
	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
	ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{})
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{})
	ctx = protocol.WithFeatureCtx(ctx)
	edb := NewErigonDB(t.TempDir())
	r.NoError(edb.Start(ctx))
	defer edb.Stop(ctx)
	store, err := edb.NewErigonStore(ctx, 0)
	r.NoError(err)
	r.NoError(store.CreateGenesisStates(ctx))
	r.NoError(store.FinalizeTx(ctx))
	r.NoError(store.Commit(ctx, 0))

	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "state.db")
	bolt := db.NewBoltDB(cfg)
	r.NoError(bolt.Start(ctx))
	defer func() { r.NoError(bolt.Stop(ctx)) }()

	key := []byte("candidates")
	ns := state.SystemNamespace
	populated := state.CandidateList{&state.Candidate{
		Address: identityset.Address(1).String(), Votes: big.NewInt(1),
		RewardAddress: identityset.Address(2).String(),
	}}
	lists := []state.CandidateList{{}, populated, {}, populated}
	for i, list := range lists {
		height := uint64(i + 1)
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: height})
		ctx = protocol.WithFeatureCtx(ctx)
		store, err = edb.NewErigonStore(ctx, height)
		r.NoError(err)
		r.NoError(store.PutObject(ns, key, &list))
		r.NoError(store.FinalizeTx(ctx))
		r.NoError(store.Commit(ctx, 0))
		data, err := list.Serialize()
		r.NoError(err)
		r.NoError(bolt.Put(ns, key, data))

		reader, err := edb.NewErigonStoreDryrun(ctx, height+1)
		r.NoError(err)
		got := populated
		var want state.CandidateList
		err = reader.GetObject(ns, key, &got)
		reader.Close()
		r.NoError(err)
		data, err = bolt.Get(ns, key)
		r.NoError(err)
		r.NoError(want.Deserialize(data))
		r.Equal(want, got)
	}
	store, err = edb.NewErigonStore(ctx, 5)
	r.NoError(err)
	defer store.Close()
	var got state.CandidateList
	r.ErrorIs(store.GetObject(ns, []byte("missing"), &got), state.ErrStateNotExist)
	empty := state.CandidateList{}
	r.NoError(store.PutObject(ns, key, &empty))
	r.NoError(store.DeleteObject(ns, key, &got))
	r.ErrorIs(store.GetObject(ns, key, &got), state.ErrStateNotExist)
	storage, err := GetObjectStorageRegistry().ObjectStorage(ns, &got, store.backend)
	r.NoError(err)
	wantSingle := singleListValue{1, 2, 3}
	r.NoError(storage.Store(key, &wantSingle))
	var gotSingle singleListValue
	r.NoError(storage.Load(key, &gotSingle))
	r.Equal(wantSingle, gotSingle)
}

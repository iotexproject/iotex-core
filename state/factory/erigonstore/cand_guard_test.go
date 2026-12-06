// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package erigonstore

import (
	"bytes"
	"context"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/state"
)

// TestCandidateGuardErigon covers explicit registration and persisted tags 14 through 17.
func TestCandidateGuardErigon(t *testing.T) {
	r := require.New(t)
	ctx := genesis.WithGenesisContext(context.Background(), genesis.TestDefault())
	ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{})
	at := func(h uint64) context.Context {
		return protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: h}))
	}
	edb := NewErigonDB(t.TempDir())
	r.NoError(edb.Start(ctx))
	t.Cleanup(func() { edb.Stop(ctx) })
	s, err := edb.NewErigonStore(at(0), 0)
	r.NoError(err)
	r.NoError(s.CreateGenesisStates(at(0)))
	r.NoError(s.FinalizeTx(at(0)))
	r.NoError(s.Commit(at(0), 0))

	type entry struct {
		key   []byte
		value any
		fresh func() any
	}
	entries := []entry{
		{append([]byte{14}, make([]byte, 20)...), &staking.CandidateGuardRecord{Guard: candguard.Guard{RootAlgID: pqcrypto.AlgSLHDSA192s, RootPubKey: bytes.Repeat([]byte{1}, 48), Generation: 1}}, func() any { return new(staking.CandidateGuardRecord) }},
		{append([]byte{15}, make([]byte, 52)...), &staking.StoredSubtreeCert{StoredSubtreeCert: candguard.StoredSubtreeCert{Certificate: []byte{1, 2, 3}}}, func() any { return new(staking.StoredSubtreeCert) }},
		{append([]byte{16}, make([]byte, 20)...), &staking.ConsensusCursorRecord{ConsensusCursor: candguard.ConsensusCursor{HighestSubtreeSeq: 1, CertID: [32]byte{1}, HasFinalizedLeaf: true}}, func() any { return new(staking.ConsensusCursorRecord) }},
		{append([]byte{17}, make([]byte, 8)...), &staking.StoredEpochCheckpoint{StoredEpochCheckpoint: candguard.StoredEpochCheckpoint{Checkpoint: []byte{4, 5, 6}}}, func() any { return new(staking.StoredEpochCheckpoint) }},
		{append([]byte{18}, make([]byte, 8)...), &staking.EpochCommitteeRecord{Epoch: 1, StartHeight: 1, EndHeight: 360, Members: []staking.EpochCommitteeMember{{CandidateID: [20]byte{9}, OperatorAddr: [20]byte{8}, RewardAddr: [20]byte{7}}}}, func() any { return new(staking.EpochCommitteeRecord) }},
	}
	for _, e := range entries {
		index, ok := GetObjectStorageRegistry().matchContractIndex(state.StakingNamespace, e.value)
		r.True(ok)
		r.Equal(BucketPoolContractIndex, index)
		_, explicit := GetObjectStorageRegistry().contracts[state.StakingNamespace][reflect.TypeOf(e.value)]
		r.True(explicit, "must register explicitly")
	}

	s, err = edb.NewErigonStore(at(1), 1)
	r.NoError(err)
	for _, e := range entries {
		r.NoError(s.PutObject(state.StakingNamespace, e.key, e.value))
	}
	r.NoError(s.FinalizeTx(at(1)))
	r.NoError(s.Commit(at(1), 0))

	// Rollback must restore all four registered objects together.
	s, err = edb.NewErigonStore(at(2), 2)
	r.NoError(err)
	snapshot := s.Snapshot()
	for _, e := range entries {
		r.NoError(s.DeleteObject(state.StakingNamespace, e.key, e.fresh()))
	}
	r.NoError(s.RevertSnapshot(snapshot))
	for _, e := range entries {
		got := e.fresh()
		r.NoError(s.GetObject(state.StakingNamespace, e.key, got))
		r.Equal(e.value, got)
	}
	changed := &staking.CandidateGuardRecord{Guard: entries[0].value.(*staking.CandidateGuardRecord).Guard}
	changed.Nonce = 1
	r.NoError(s.PutObject(state.StakingNamespace, entries[0].key, changed))
	r.NoError(s.FinalizeTx(at(2)))
	r.NoError(s.Commit(at(2), 0))
	latest, err := edb.NewErigonStoreDryrun(at(3), 3)
	r.NoError(err)
	got := new(staking.CandidateGuardRecord)
	r.NoError(latest.GetObject(state.StakingNamespace, entries[0].key, got))
	r.Equal(uint64(1), got.Nonce)
	latest.Close()
	// Historical reads remain pinned to the previous canonical record.
	read, err := edb.NewErigonStoreDryrun(at(2), 2)
	r.NoError(err)
	defer read.Close()
	for _, e := range entries {
		got := e.fresh()
		r.NoError(read.GetObject(state.StakingNamespace, e.key, got))
		r.Equal(e.value, got)
	}
}

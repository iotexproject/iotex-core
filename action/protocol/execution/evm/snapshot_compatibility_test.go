// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// A retained snapshot's maps and account become the live objects after revert.
// Subsequent mutations therefore remain visible when reverting to that ID again.
func TestRetainedSnapshotObjects(t *testing.T) {
	sm, err := initMockStateManager(gomock.NewController(t))
	require.NoError(t, err)
	s, err := NewStateDBAdapter(sm, 1, hash.ZeroHash256,
		FixSnapshotOrderOption(), FixRevertSnapshotOption(), EnableCancunEVMOption())
	require.NoError(t, err)
	addr := common.Address{1}
	key := common.Hash{2}
	value := common.Hash{3}
	s.SetCode(addr, []byte{1}, tracing.CodeChangeUnspecified)
	sn := s.Snapshot()
	s.SetTransientState(addr, key, value)
	s.AddSlotToAccessList(addr, key)
	s.AddBalance(addr, uint256.NewInt(10), 0)
	s.RevertToSnapshot(sn)
	require.Equal(t, common.Hash{}, s.GetTransientState(addr, key))
	require.False(t, s.AddressInAccessList(addr))
	require.True(t, s.GetBalance(addr).IsZero())

	s.SetTransientState(addr, key, value)
	s.AddSlotToAccessList(addr, key)
	s.AddBalance(addr, uint256.NewInt(7), 0)
	s.SetCode(addr, []byte{2}, tracing.CodeChangeUnspecified)
	s.AddPreimage(key, []byte{4})
	s.CreateAccount(common.Address{5})
	s.RevertToSnapshot(sn)
	require.Equal(t, value, s.GetTransientState(addr, key))
	addressPresent, slotPresent := s.SlotInAccessList(addr, key)
	require.True(t, addressPresent)
	require.True(t, slotPresent)
	require.Equal(t, uint256.NewInt(7), s.GetBalance(addr))
	require.Equal(t, []byte{2}, s.GetCode(addr))
	require.Equal(t, []byte{4}, []byte(s.preimages[key]))
	_, created := s.createdAccount[common.Address{5}]
	require.True(t, created)
}

// Committed-value caches are shared across snapshots, including reads after
// the snapshot and the existing option for recording absent storage keys.
func TestSnapshotSharedStorageCaches(t *testing.T) {
	sm, err := initMockStateManager(gomock.NewController(t))
	require.NoError(t, err)
	s, err := NewStateDBAdapter(sm, 1, hash.ZeroHash256,
		FixSnapshotOrderOption(), CorrectPrestateForAbsentKeysOption())
	require.NoError(t, err)
	addr := common.Address{1}
	key := common.Hash{2}
	value := common.Hash{3}
	s.SetState(addr, key, value)
	require.NoError(t, s.CommitContracts())
	sn := s.Snapshot()
	require.Equal(t, value, s.GetCommittedState(addr, key))
	absent := common.Hash{4}
	require.Equal(t, common.Hash{}, s.GetCommittedState(addr, absent))
	s.RevertToSnapshot(sn)
	c := s.cachedContract[addr].(*contract)
	require.Equal(t, value[:], c.committed[hash.Hash256(key)])
	_, recorded := c.missing[hash.Hash256(absent)]
	require.True(t, recorded)
}

// An async snapshot updates the account root even for a read-only contract.
func TestAsyncSnapshotAccountRoot(t *testing.T) {
	sm, err := initMockStateManager(gomock.NewController(t))
	require.NoError(t, err)
	s, err := NewStateDBAdapter(sm, 1, hash.ZeroHash256,
		FixSnapshotOrderOption(), AsyncContractTrieOption())
	require.NoError(t, err)
	addr := common.Address{1}
	c, err := s.getContract(addr)
	require.NoError(t, err)
	require.Equal(t, hash.ZeroHash256, c.SelfState().Root)
	s.Snapshot()
	require.NotEqual(t, hash.ZeroHash256, c.SelfState().Root)
	require.False(t, c.Dirty())
}

// Loading a contract into a retained snapshot must still initialize its async
// root on the next snapshot, even after reverting to the retained snapshot again.
func TestAsyncSnapshotAccountRootAfterDoubleRevert(t *testing.T) {
	sm, err := initMockStateManager(gomock.NewController(t))
	require.NoError(t, err)
	s, err := NewStateDBAdapter(sm, 1, hash.ZeroHash256,
		FixSnapshotOrderOption(), FixRevertSnapshotOption(), AsyncContractTrieOption())
	require.NoError(t, err)
	sn := s.Snapshot()
	s.RevertToSnapshot(sn)
	addr := common.Address{1}
	c, err := s.getContract(addr)
	require.NoError(t, err)
	require.Equal(t, hash.ZeroHash256, c.SelfState().Root)
	s.RevertToSnapshot(sn)
	c = s.cachedContract[addr]
	require.Equal(t, hash.ZeroHash256, c.SelfState().Root)
	next := s.Snapshot()
	require.NotEqual(t, hash.ZeroHash256, c.SelfState().Root)
	require.Equal(t, c.SelfState().Root, snapshotContract(s.contractSnapshot[next], addr).SelfState().Root)
	require.False(t, c.Dirty())
}

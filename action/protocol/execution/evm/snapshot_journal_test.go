// Copyright (c) 2026 IoTeX Foundation
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"encoding/binary"
	"runtime"
	"testing"
	"time"

	libcommon "github.com/erigontech/erigon-lib/common"
	erigonstate "github.com/erigontech/erigon/core/state"
	"github.com/erigontech/erigon/core/types/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-core/v2/db/trie"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func snapshotTestAdapter(t *testing.T, erigon, async bool) *StateDBAdapter {
	t.Helper()
	sm, err := initMockStateManager(gomock.NewController(t))
	require.NoError(t, err)
	opts := []StateDBAdapterOption{FixSnapshotOrderOption(), FixRevertSnapshotOption(), EnableCancunEVMOption()}
	if async {
		opts = append(opts, AsyncContractTrieOption())
	}
	s, err := NewStateDBAdapter(sm, 1, hash.ZeroHash256, opts...)
	require.NoError(t, err)
	if erigon {
		NewErigonStateDBAdapter(s, erigonstate.New(emptySnapshotReader{}))
	}
	return s
}

// Exercise retained revisions on both sides of a branch, including revisions
// taken after a revert and slots that did not exist before the first write.
func TestSnapshotJournalBranches(t *testing.T) {
	for _, erigon := range []bool{false, true} {
		for _, async := range []bool{false, true} {
			t.Run(snapshotMode(erigon, async), func(t *testing.T) {
				s := snapshotTestAdapter(t, erigon, async)
				addr, key := common.Address{1}, common.Hash{2}
				s.SetCode(addr, []byte{1})
				a := s.Snapshot()
				s.SetTransientState(addr, key, common.Hash{3})
				s.AddSlotToAccessList(addr, key)
				s.AddBalance(addr, uint256.NewInt(3), 0)
				s.Snapshot()
				s.RevertToSnapshot(a)
				require.Empty(t, s.transientStorage)
				require.Empty(t, s.accessList.addresses)
				s.SetTransientState(addr, key, common.Hash{4})
				s.AddAddressToAccessList(addr)
				s.AddBalance(addr, uint256.NewInt(4), 0)
				c := s.Snapshot()
				s.SetTransientState(addr, key, common.Hash{5})
				s.AddSlotToAccessList(addr, key)
				s.AddBalance(addr, uint256.NewInt(5), 0)
				s.RevertToSnapshot(c)
				require.Equal(t, common.Hash{4}, s.GetTransientState(addr, key))
				_, slot := s.SlotInAccessList(addr, key)
				require.False(t, slot)
				require.Equal(t, uint256.NewInt(4), s.GetBalance(addr))
				s.RevertToSnapshot(a)
				require.Equal(t, common.Hash{5}, s.GetTransientState(addr, key))
				_, slot = s.SlotInAccessList(addr, key)
				require.True(t, slot)
				require.Equal(t, uint256.NewInt(9), s.GetBalance(addr))
			})
		}
	}
}

func snapshotMode(erigon, async bool) string {
	if erigon {
		if async {
			return "erigon/async"
		}
		return "erigon/sync"
	}
	if async {
		return "native/async"
	}
	return "native/sync"
}

func TestSnapshotJournalAllocationAndLatency(t *testing.T) {
	for _, erigon := range []bool{false, true} {
		t.Run(snapshotMode(erigon, true), func(t *testing.T) {
			s := snapshotTestAdapter(t, erigon, true)
			for i := 0; i < 32; i++ {
				addr := common.Address{byte(i + 1)}
				s.SetCode(addr, []byte{1, 2, 3})
				for k := 0; k < 32; k++ {
					s.AddSlotToAccessList(addr, common.Hash{byte(k)})
				}
			}
			base := s.Snapshot() // Warm up contracts, including async empty roots.
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			start := time.Now()
			var inner int
			for i := 0; i < 2000; i++ {
				key := common.Hash{}
				binary.BigEndian.PutUint64(key[:8], uint64(i))
				s.SetTransientState(common.Address{1}, key, common.Hash{1})
				for j := 0; j < 10; j++ {
					sn := s.Snapshot()
					if i == 999 && j == 9 {
						inner = sn
					}
				}
			}
			s.RevertToSnapshot(inner)
			key := common.Hash{}
			binary.BigEndian.PutUint64(key[:8], 1999)
			require.Equal(t, common.Hash{}, s.GetTransientState(common.Address{1}, key))
			s.RevertToSnapshot(base)
			require.Empty(t, s.transientStorage)
			require.Len(t, s.cachedContract, 32)
			require.Len(t, s.accessList.addresses, 32)
			elapsed := time.Since(start)
			runtime.ReadMemStats(&after)
			allocated := after.TotalAlloc - before.TotalAlloc
			t.Logf("20,000 snapshots, 2,000 transient writes, nested reverts: %s, %.2f MiB", elapsed, float64(allocated)/(1<<20))
			require.Less(t, allocated, uint64(100_000_000))
			require.Less(t, elapsed, 2*time.Second)
		})
	}
}

func TestSnapshotCopiesOnlyChangedContracts(t *testing.T) {
	s := snapshotTestAdapter(t, false, true)
	a, b := common.Address{1}, common.Address{2}
	s.SetCode(a, []byte{1})
	s.SetCode(b, []byte{2})
	first := s.Snapshot()
	second := s.Snapshot()
	require.Same(t, s.contractSnapshot[first][a], s.contractSnapshot[second][a])
	s.SetState(a, common.Hash{1}, common.Hash{2})
	c := s.cachedContract[a].(*contract)
	require.True(t, c.triePending)
	third := s.Snapshot()
	require.False(t, c.triePending)
	require.NotSame(t, s.contractSnapshot[first][a], s.contractSnapshot[third][a])
	require.Same(t, s.contractSnapshot[first][b], s.contractSnapshot[third][b])
	s.RevertToSnapshot(first)
	require.Equal(t, common.Hash{}, s.GetState(a, common.Hash{1}))
}

// All contracts in these tests start absent in the Erigon backing store.
type emptySnapshotReader struct{}

func (emptySnapshotReader) ReadAccountData(libcommon.Address) (*accounts.Account, error) {
	return nil, nil
}
func (emptySnapshotReader) ReadAccountStorage(libcommon.Address, uint64, *libcommon.Hash) ([]byte, error) {
	return nil, nil
}
func (emptySnapshotReader) ReadAccountCode(libcommon.Address, uint64, libcommon.Hash) ([]byte, error) {
	return nil, nil
}
func (emptySnapshotReader) ReadAccountCodeSize(libcommon.Address, uint64, libcommon.Hash) (int, error) {
	return 0, nil
}
func (emptySnapshotReader) ReadAccountIncarnation(libcommon.Address) (uint64, error) { return 0, nil }

// RootHash flushes async trie writes. Code and account metadata changes must
// not cause another flush when the storage trie has no pending mutations.
type snapshotFlushCounter struct {
	trie.Trie
	calls int
}

func (c *snapshotFlushCounter) RootHash() ([]byte, error) {
	c.calls++
	return c.Trie.RootHash()
}
func TestSnapshotFlushesOnlyPendingTries(t *testing.T) {
	for _, erigon := range []bool{false, true} {
		t.Run(snapshotMode(erigon, true), func(t *testing.T) {
			s := snapshotTestAdapter(t, erigon, true)
			a, b := common.Address{1}, common.Address{2}
			var counters []*snapshotFlushCounter
			for _, addr := range []common.Address{a, b} {
				raw, err := s.getContract(addr)
				require.NoError(t, err)
				if adapter, ok := raw.(*contractAdapter); ok {
					raw = adapter.Contract
				}
				c := raw.(*contract)
				counter := &snapshotFlushCounter{Trie: c.trie}
				c.trie = counter
				counters = append(counters, counter)
			}
			s.Snapshot()
			require.Equal(t, 1, counters[0].calls)
			require.Equal(t, 1, counters[1].calls)
			s.SetCode(a, []byte{1})
			s.AddBalance(b, uint256.NewInt(1), 0)
			s.Snapshot()
			s.Snapshot()
			require.Equal(t, 1, counters[0].calls)
			require.Equal(t, 1, counters[1].calls)
			s.SetState(a, common.Hash{1}, common.Hash{2})
			require.Equal(t, 1, counters[0].calls) // no early flush
			s.Snapshot()
			require.Equal(t, 2, counters[0].calls)
			require.Equal(t, 1, counters[1].calls)
			s.SetState(a, common.Hash{1}, common.Hash{3})
			require.NoError(t, s.CommitContracts())
			require.Equal(t, 3, counters[0].calls)
			s.Snapshot()
			require.Equal(t, 3, counters[0].calls)
			require.Equal(t, 1, counters[1].calls)
		})
	}
}

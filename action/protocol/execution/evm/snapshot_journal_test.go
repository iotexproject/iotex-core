// Copyright (c) 2026 IoTeX Foundation
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"testing"
	"time"

	libcommon "github.com/erigontech/erigon-lib/common"
	erigonstate "github.com/erigontech/erigon/core/state"
	"github.com/erigontech/erigon/core/types/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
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
				s.SetCode(addr, []byte{1}, tracing.CodeChangeUnspecified)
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
				s.SetCode(addr, []byte{1, 2, 3}, tracing.CodeChangeUnspecified)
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
	s.SetCode(a, []byte{1}, tracing.CodeChangeUnspecified)
	s.SetCode(b, []byte{2}, tracing.CodeChangeUnspecified)
	first := s.Snapshot()
	second := s.Snapshot()
	require.Same(t, snapshotContract(s.contractSnapshot[first], a), snapshotContract(s.contractSnapshot[second], a))
	s.SetState(a, common.Hash{1}, common.Hash{2})
	c := s.cachedContract[a].(*contract)
	require.True(t, c.triePending)
	third := s.Snapshot()
	require.False(t, c.triePending)
	require.NotSame(t, snapshotContract(s.contractSnapshot[first], a), snapshotContract(s.contractSnapshot[third], a))
	require.Same(t, snapshotContract(s.contractSnapshot[first], b), snapshotContract(s.contractSnapshot[third], b))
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
			s.SetCode(a, []byte{1}, tracing.CodeChangeUnspecified)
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

// Resolve a contract in a revision without materializing its entire cache.
func snapshotContract(revision *journalRevision, addr common.Address) Contract {
	for m := revision.head; m != nil; m = m.parent {
		if m.kind == contractMutation && m.addr == addr {
			return m.afterContract
		}
	}
	return nil
}

// Warm writes must allocate independently of the number of unchanged contracts,
// accounts, and preimages retained by the adapter.
func TestSnapshotJournalWarmWriteAllocation(t *testing.T) {
	measure := func(contracts, snapshots int) uint64 {
		s := snapshotTestAdapter(t, false, true)
		for i := 0; i < contracts; i++ {
			var addr common.Address
			binary.BigEndian.PutUint64(addr[:8], uint64(i+1))
			s.SetState(addr, common.Hash{1}, common.Hash{1})
			s.CreateAccount(addr)
			s.SelfDestruct(addr)
			s.AddPreimage(common.BytesToHash(addr[:]), []byte{1})
		}
		s.Snapshot()
		var addr common.Address
		binary.BigEndian.PutUint64(addr[:8], 1)
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for i := 0; i < snapshots; i++ {
			var value common.Hash
			binary.BigEndian.PutUint64(value[:8], uint64(i+2))
			s.SetState(addr, common.Hash{1}, value)
			s.Snapshot()
		}
		runtime.ReadMemStats(&after)
		runtime.KeepAlive(s)
		return after.TotalAlloc - before.TotalAlloc
	}
	small := measure(16, 512)
	large := measure(512, 512)
	double := measure(512, 1024)
	t.Logf("warm SetState + Snapshot bytes: 16x512=%d, 512x512=%d, 512x1024=%d", small, large, double)
	// Whole-map copies of any of the four caches exceed this allowance.
	require.Less(t, large, 2*small+uint64(1<<20))
	require.Less(t, double, 3*large)
	require.Less(t, double, uint64(24<<20))
}

func TestSnapshotJournalNestedContractAndAccountReverts(t *testing.T) {
	for _, fixed := range []bool{false, true} {
		for _, retained := range []bool{false, true} {
			t.Run(fmt.Sprintf("fixed=%t/retained=%t", fixed, retained), func(t *testing.T) {
				sm, err := initMockStateManager(gomock.NewController(t))
				require.NoError(t, err)
				opts := []StateDBAdapterOption{EnableCancunEVMOption()}
				if fixed {
					opts = append(opts, FixSnapshotOrderOption())
				}
				if retained {
					opts = append(opts, FixRevertSnapshotOption())
				}
				s, err := NewStateDBAdapter(sm, 1, hash.ZeroHash256, opts...)
				require.NoError(t, err)
				a, b, c, key := common.Address{1}, common.Address{2}, common.Address{3}, common.Hash{1}
				write := func(addr common.Address, v byte) {
					s.SetCode(addr, []byte{v}, tracing.CodeChangeUnspecified)
					s.SetState(addr, key, common.Hash{v})
					s.CreateAccount(addr)
					s.AddPreimage(common.Hash{v}, []byte{v})
				}
				check := func(addr common.Address, v byte) {
					require.Equal(t, []byte{v}, s.GetCode(addr))
					require.Equal(t, common.Hash{v}, s.GetState(addr, key))
				}
				write(a, 1)
				first := s.Snapshot()
				write(a, 2)
				write(b, 3)
				s.SelfDestruct(a)
				second := s.Snapshot()
				write(a, 4)
				write(c, 5)
				s.SelfDestruct(b)
				s.AddPreimage(common.Hash{1}, []byte{99}) // first value wins
				s.RevertToSnapshot(second)
				check(a, 2)
				check(b, 3)
				require.NotContains(t, s.cachedContract, c)
				require.Equal(t, createdAccount{a: {}, b: {}}, s.createdAccount)
				require.Equal(t, deleteAccount{a: {}}, s.selfDestructed)
				require.Equal(t, preimageMap{{1}: {1}, {2}: {2}, {3}: {3}}, s.preimages)
				// Branch from the reverted state and take a further snapshot.
				write(a, 6)
				write(c, 7)
				s.SelfDestruct(c)
				branch := s.Snapshot()
				write(a, 8)
				root := s.cachedContract[a].SelfState().Root
				s.RevertToSnapshot(branch)
				check(a, 6)
				check(c, 7)
				if retained || !fixed {
					// The earlier reverted revision remains live, including writes
					// after the branch snapshot, until another revert detaches it.
					s.RevertToSnapshot(second)
					require.Equal(t, []byte{8}, s.GetCode(a))
					require.Equal(t, root, s.cachedContract[a].SelfState().Root)
					require.Equal(t, []byte{7}, s.GetCode(c))
					// The retained account root stays live, while the backing
					// state manager has reverted its later trie node writes.
					require.Contains(t, s.selfDestructed, c)
					if retained {
						require.Contains(t, s.createdAccount, c)
					} else {
						require.Nil(t, s.createdAccount)
					}
					// LoadRoot fails for the live root whose nodes were undone;
					// preimages retain the preceding successful revert's contents.
					require.NotContains(t, s.preimages, common.Hash{8})
					require.Equal(t, []byte{7}, []byte(s.preimages[common.Hash{7}]))
				}
				s.RevertToSnapshot(first)
				check(a, 1)
				require.Len(t, s.cachedContract, 1)
				require.Equal(t, createdAccount{a: {}}, s.createdAccount)
				require.Empty(t, s.selfDestructed)
				require.Equal(t, preimageMap{{1}: {1}}, s.preimages)
				require.NoError(t, s.Error())
			})
		}
	}
}

// Record the boundary between contract root flushing and the backing snapshot.
type snapshotOrderManager struct {
	protocol.StateManager
	events *[]int
}

func (s snapshotOrderManager) Snapshot() int {
	*s.events = append(*s.events, 0)
	return s.StateManager.Snapshot()
}

type snapshotOrderTrie struct {
	trie.Trie
	events *[]int
	addr   int
}

func (s snapshotOrderTrie) RootHash() ([]byte, error) {
	*s.events = append(*s.events, s.addr)
	return s.Trie.RootHash()
}

func TestSnapshotJournalFlushOrder(t *testing.T) {
	for _, fixed := range []bool{false, true} {
		for _, unsorted := range []bool{false, true} {
			t.Run(fmt.Sprintf("fixed=%t/unsorted=%t", fixed, unsorted), func(t *testing.T) {
				sm, err := initMockStateManager(gomock.NewController(t))
				require.NoError(t, err)
				var events []int
				opts := []StateDBAdapterOption{AsyncContractTrieOption()}
				if fixed {
					opts = append(opts, FixSnapshotOrderOption())
				}
				if unsorted {
					opts = append(opts, DisableSortCachedContractsOption())
				}
				s, err := NewStateDBAdapter(snapshotOrderManager{sm, &events}, 1, hash.ZeroHash256, opts...)
				require.NoError(t, err)
				for _, i := range []byte{3, 2, 1} {
					raw, err := s.getContract(common.Address{i})
					require.NoError(t, err)
					c := raw.(*contract)
					c.trie = snapshotOrderTrie{c.trie, &events, int(i)}
				}
				s.Snapshot()
				events = nil
				s.SetState(common.Address{3}, common.Hash{1}, common.Hash{1})
				s.SetState(common.Address{1}, common.Hash{1}, common.Hash{1})
				s.Snapshot()
				if fixed {
					require.Equal(t, 0, events[len(events)-1])
					events = events[:len(events)-1]
				} else {
					require.Equal(t, 0, events[0])
					events = events[1:]
				}
				if unsorted {
					require.ElementsMatch(t, []int{1, 3}, events)
				} else {
					require.Equal(t, []int{1, 3}, events)
				}
			})
		}
	}
}

func TestSnapshotJournalLegacyUnsortedFlushOrder(t *testing.T) {
	// Load A, B, C into cachedContract in order (1, 2, 3), then dirty them in
	// reverse order (3, 2, 1). Legacy unsorted mode must traverse cachedContract
	// (cyclic rotations of 1, 2, 3), never contractChanges (rotations of 3, 2, 1).
	validLegacyOrder := map[[3]int]bool{
		{1, 2, 3}: true,
		{2, 3, 1}: true,
		{3, 1, 2}: true,
	}
	for range 200 {
		sm, err := initMockStateManager(gomock.NewController(t))
		require.NoError(t, err)
		var events []int
		s, err := NewStateDBAdapter(snapshotOrderManager{sm, &events}, 1, hash.ZeroHash256,
			AsyncContractTrieOption(), DisableSortCachedContractsOption())
		require.NoError(t, err)
		for _, i := range []byte{1, 2, 3} {
			raw, err := s.getContract(common.Address{i})
			require.NoError(t, err)
			c := raw.(*contract)
			c.trie = snapshotOrderTrie{c.trie, &events, int(i)}
		}
		s.Snapshot()
		events = nil
		for _, i := range []byte{3, 2, 1} {
			s.SetState(common.Address{i}, common.Hash{1}, common.Hash{i})
		}
		s.Snapshot()
		require.Len(t, events, 4)
		require.Equal(t, 0, events[0])
		got := [3]int{events[1], events[2], events[3]}
		require.True(t, validLegacyOrder[got], "unexpected legacy flush order %v (expected rotation of [1 2 3])", got)
	}
}

// Multiple snapshot map copies can separate D and E in the final flush order.
// Replaying contract mutations into one persistent map loses this legacy history.
func TestSnapshotJournalLegacyMultiSnapshotRevertOrders(t *testing.T) {
	orders := make(map[[5]int]bool)
	for range 1000 {
		sm, err := initMockStateManager(gomock.NewController(t))
		require.NoError(t, err)
		var events []int
		s, err := NewStateDBAdapter(snapshotOrderManager{sm, &events}, 1, hash.ZeroHash256,
			DisableSortCachedContractsOption(), AsyncContractTrieOption())
		require.NoError(t, err)
		load := func(i byte) {
			raw, err := s.getContract(common.Address{i})
			require.NoError(t, err)
			c := raw.(*contract)
			c.trie = snapshotOrderTrie{c.trie, &events, int(i)}
		}
		load(1)
		load(2)
		load(3)
		s.Snapshot()
		load(4)
		s.Snapshot()
		load(5)
		last := s.Snapshot()
		s.RevertToSnapshot(last)
		for i := byte(1); i <= 5; i++ {
			s.SetState(common.Address{i}, common.Hash{1}, common.Hash{i})
		}
		events = nil
		s.Snapshot()
		require.NoError(t, s.Error())
		require.Len(t, events, 6)
		require.Equal(t, 0, events[0])
		require.ElementsMatch(t, []int{1, 2, 3, 4, 5}, events[1:])
		orders[[5]int(events[1:])] = true
		require.Empty(t, s.contractSnapshot)
		require.Nil(t, s.contractJournal.head)
		require.Nil(t, s.contractJournal.live)
	}
	require.True(t, orders[[5]int{1, 2, 3, 5, 4}], "missing legacy flush order [1 2 3 5 4]")
	require.Greater(t, len(orders), 30, "legacy snapshot map copies must preserve flush-order diversity")
	t.Logf("distinct legacy flush orders over 1000 runs: %d", len(orders))
}

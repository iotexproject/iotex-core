// Copyright (c) 2026 IoTeX Foundation
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-core/v2/db/trie"
	"github.com/stretchr/testify/require"
)

type revertCountingTrie struct {
	trie.Trie
	loads int
}

func (c *revertCountingTrie) SetRootHash(root []byte) error {
	c.loads++
	return c.Trie.SetRootHash(root)
}

func TestRevertSnapshotFastNested(t *testing.T) {
	for _, async := range []bool{false, true} {
		t.Run(fmt.Sprintf("async=%t", async), func(t *testing.T) {
			s := snapshotTestAdapter(t, false, async)
			a, b, untouched, added := common.Address{1}, common.Address{2}, common.Address{3}, common.Address{4}
			key := common.Hash{1}
			for _, addr := range []common.Address{a, b, untouched} {
				s.SetState(addr, key, common.Hash{10})
				s.SetCode(addr, []byte{10}, tracing.CodeChangeUnspecified)
			}
			outer := s.Snapshot()
			roots := make(map[common.Address]hash.Hash256)
			for _, addr := range []common.Address{a, b, untouched} {
				roots[addr] = s.cachedContract[addr].SelfState().Root
			}
			clean := s.cachedContract[untouched]
			counter := &revertCountingTrie{Trie: clean.(*contract).trie}
			clean.(*contract).trie = counter
			s.SetState(a, key, common.Hash{20})
			s.SetCode(a, []byte{20}, tracing.CodeChangeUnspecified)
			inner := s.Snapshot()
			innerRoot := s.cachedContract[a].SelfState().Root
			s.SetState(a, key, common.Hash{30})
			s.SetCode(a, []byte{30}, tracing.CodeChangeUnspecified)
			s.SetState(b, key, common.Hash{30})
			s.SetCode(b, []byte{30}, tracing.CodeChangeUnspecified)
			s.SetState(added, key, common.Hash{40})
			s.RevertToSnapshot(inner)
			require.NotContains(t, s.cachedContract, added)
			for _, addr := range []common.Address{a, b, untouched} {
				value, root := byte(10), roots[addr]
				if addr == a {
					value, root = 20, innerRoot
				}
				require.Equal(t, common.Hash{value}, s.GetState(addr, key))
				require.Equal(t, []byte{value}, s.GetCode(addr))
				require.Equal(t, root, s.cachedContract[addr].SelfState().Root)
			}
			s.RevertToSnapshot(outer)
			for _, addr := range []common.Address{a, b, untouched} {
				require.Equal(t, common.Hash{10}, s.GetState(addr, key))
				require.Equal(t, []byte{10}, s.GetCode(addr))
				require.Equal(t, roots[addr], s.cachedContract[addr].SelfState().Root)
			}
			require.Same(t, clean, s.cachedContract[untouched])
			require.Zero(t, counter.loads)
			require.Contains(t, s.revertedSnapshots, outer)
			require.NotContains(t, s.revertedSnapshots, inner)
			require.NotContains(t, s.contractSnapshot, inner)
			require.NotContains(t, s.preimageSnapshot, inner)
			// The state manager reuses deleted IDs. The new revision must get
			// the fast path, even if the old revision was reverted.
			reused := s.Snapshot()
			require.Equal(t, inner, reused)
			s.RevertToSnapshot(reused)
			require.Same(t, clean, s.cachedContract[untouched])
			require.Zero(t, counter.loads)
			s.clear()
			require.Empty(t, s.revertedSnapshots)
		})
	}
}

func TestRevertSnapshotFastScale(t *testing.T) {
	const contracts, reverts = 500, 2000
	for _, async := range []bool{false, true} {
		for _, mutations := range []int{0, 1} {
			t.Run(fmt.Sprintf("async=%t/mutations=%d", async, mutations), func(t *testing.T) {
				s := snapshotTestAdapter(t, false, async)
				addrs := make([]common.Address, contracts)
				counters := make([]*revertCountingTrie, contracts)
				key, initial := common.Hash{1}, common.Hash{2}
				for i := range addrs {
					binary.BigEndian.PutUint64(addrs[i][12:], uint64(i+1))
					s.SetState(addrs[i], key, initial)
					s.SetCode(addrs[i], []byte{2}, tracing.CodeChangeUnspecified)
					c := s.cachedContract[addrs[i]].(*contract)
					counters[i] = &revertCountingTrie{Trie: c.trie}
					c.trie = counters[i]
				}
				s.Snapshot()
				roots := make([]hash.Hash256, contracts)
				originals := make([]Contract, contracts)
				for i, addr := range addrs {
					roots[i] = s.cachedContract[addr].SelfState().Root
					originals[i] = s.cachedContract[addr]
				}
				var elapsed time.Duration
				for i := 0; i < reverts; i++ {
					sn := s.Snapshot()
					if mutations != 0 {
						s.SetState(addrs[0], key, common.Hash{3})
						s.SetCode(addrs[0], []byte{3}, tracing.CodeChangeUnspecified)
					}
					start := time.Now()
					s.RevertToSnapshot(sn)
					elapsed += time.Since(start)
					require.Equal(t, initial, s.GetState(addrs[0], key))
					require.Equal(t, []byte{2}, s.GetCode(addrs[0]))
					require.Equal(t, roots[0], s.cachedContract[addrs[0]].SelfState().Root)
				}
				t.Logf("%d reverts, %d cached contracts: %s", reverts, contracts, elapsed)
				// Keep the timing ceiling generous for shared CI. Exact operation
				// counts and object identity enforce the complexity independently.
				require.Less(t, elapsed, 2*time.Second)
				for i, addr := range addrs {
					if i == 0 && mutations != 0 {
						require.Equal(t, reverts, counters[i].loads)
					} else {
						require.Zero(t, counters[i].loads)
						require.Same(t, originals[i], s.cachedContract[addr])
					}
					require.Equal(t, initial, s.GetState(addr, key))
					require.Equal(t, []byte{2}, s.GetCode(addr))
					require.Equal(t, roots[i], s.cachedContract[addr].SelfState().Root)
				}
			})
		}
	}
}

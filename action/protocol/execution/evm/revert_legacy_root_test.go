// Copyright (c) 2026 IoTeX Foundation
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"fmt"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// In legacy snapshot order, async trie nodes are flushed after the backing
// snapshot. Even without subsequent contract changes, reverting removes those
// nodes and LoadRoot fails. That failure deliberately precedes preimage restore.
func TestRevertSnapshotUnmodifiedLegacyAsyncRoot(t *testing.T) {
	for _, unsorted := range []bool{false, true} {
		t.Run(fmt.Sprintf("unsorted=%t", unsorted), func(t *testing.T) {
			sm, err := initMockStateManager(gomock.NewController(t))
			require.NoError(t, err)
			opts := []StateDBAdapterOption{AsyncContractTrieOption()}
			if unsorted {
				opts = append(opts, DisableSortCachedContractsOption())
			}
			s, err := NewStateDBAdapter(sm, 1, hash.ZeroHash256, opts...)
			require.NoError(t, err)
			addr, key := common.Address{1}, common.Hash{2}
			s.SetState(addr, key, common.Hash{3})
			sn := s.Snapshot()
			require.Empty(t, s.contractChanges)
			s.AddPreimage(key, []byte{4})
			s.RevertToSnapshot(sn)
			// Skipping LoadRoot for this untouched contract changes the result:
			// the revert then proceeds to erase this preimage.
			require.Equal(t, []byte{4}, []byte(s.preimages[key]))
			require.Error(t, s.cachedContract[addr].LoadRoot())
		})
	}
}

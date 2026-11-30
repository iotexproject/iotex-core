package evm

import (
	"testing"

	libcommon "github.com/erigontech/erigon-lib/common"
	erigonstate "github.com/erigontech/erigon/core/state"
	"github.com/erigontech/erigon/core/types/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

type emptyAccountReader struct {
	erigonstate.StateReader
}

func (emptyAccountReader) ReadAccountData(libcommon.Address) (*accounts.Account, error) {
	return nil, nil
}

func (emptyAccountReader) ReadAccountIncarnation(libcommon.Address) (uint64, error) {
	return 0, nil
}

func TestErigonSelfDestruct6780Interface(t *testing.T) {
	sm, err := initMockStateManager(gomock.NewController(t))
	require.NoError(t, err)
	base, err := NewStateDBAdapter(sm, 1, hash.ZeroHash256, EnableCancunEVMOption())
	require.NoError(t, err)
	intra := erigonstate.New(emptyAccountReader{})
	adapter := NewErigonStateDBAdapter(base, intra)
	var statedb vm.StateDB = adapter
	statedb.CreateAccount(_c1)
	intra.SetBalance(libcommon.Address(_c1), uint256.NewInt(25))
	_, removed := statedb.SelfDestruct6780(_c1)
	require.True(t, removed)
	require.True(t, base.HasSelfDestructed(_c1))
	require.True(t, intra.GetBalance(libcommon.Address(_c1)).IsZero())
	require.NoError(t, intra.Error())
}

func TestErigonPreparePreservesSnapshot(t *testing.T) {
	for _, rules := range []params.Rules{{}, {IsBerlin: true}, {IsBerlin: true, IsShanghai: true, IsPrague: true}} {
		sm, err := initMockStateManager(gomock.NewController(t))
		require.NoError(t, err)
		base, err := NewStateDBAdapter(sm, 1, hash.ZeroHash256, EnableCancunEVMOption())
		require.NoError(t, err)
		intra := erigonstate.New(emptyAccountReader{})
		adapter := NewErigonStateDBAdapter(base, intra)
		sender, coinbase, dest, precompile, listed, earlier := common.Address{1}, common.Address{2}, common.Address{3}, common.Address{4}, common.Address{5}, libcommon.Address{6}
		slot := common.Hash{1}
		snapshot := intra.Snapshot()
		intra.AddSlotToAccessList(earlier, libcommon.Hash(slot))
		adapter.Prepare(rules, sender, coinbase, &dest, []common.Address{precompile}, types.AccessList{{Address: listed, StorageKeys: []common.Hash{slot}}})
		for _, addr := range []common.Address{sender, dest, precompile, listed} {
			require.Equal(t, rules.IsBerlin, intra.AddressInAccessList(libcommon.Address(addr)))
		}
		require.Equal(t, rules.IsShanghai, intra.AddressInAccessList(libcommon.Address(coinbase)))
		_, warm := intra.SlotInAccessList(libcommon.Address(listed), libcommon.Hash(slot))
		require.Equal(t, rules.IsBerlin, warm)
		require.NotPanics(t, func() { intra.RevertToSnapshot(snapshot) })
		require.False(t, intra.AddressInAccessList(earlier))
		require.False(t, intra.AddressInAccessList(libcommon.Address(sender)))
	}
}

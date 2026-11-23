package evm

import (
	"testing"

	libcommon "github.com/erigontech/erigon-lib/common"
	erigonstate "github.com/erigontech/erigon/core/state"
	"github.com/erigontech/erigon/core/types/accounts"
	"github.com/ethereum/go-ethereum/core/vm"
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

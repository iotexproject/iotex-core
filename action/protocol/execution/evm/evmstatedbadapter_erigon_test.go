package evm

import (
	"fmt"
	"testing"
	"time"

	libcommon "github.com/erigontech/erigon-lib/common"
	"github.com/erigontech/erigon-lib/crypto"
	erigonstate "github.com/erigontech/erigon/core/state"
	"github.com/erigontech/erigon/core/types/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/systemcontracts"
)

type emptyAccountReader struct {
	erigonstate.StateReader
}

func (emptyAccountReader) ReadAccountData(libcommon.Address) (*accounts.Account, error) {
	return nil, nil
}

func (emptyAccountReader) ReadAccountStorage(libcommon.Address, uint64, *libcommon.Hash) ([]byte, error) {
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
	require.True(t, statedb.IsNewContract(_c1))
	statedb.SelfDestruct(_c1)
	require.True(t, base.HasSelfDestructed(_c1))
	require.True(t, intra.GetBalance(libcommon.Address(_c1)).IsZero())
	require.NoError(t, intra.Error())
}

// Exercise the adapter, including its delegated contract code/storage writes.
func TestErigonSystemContractMutations(t *testing.T) {
	creator := hash.Hash160b([]byte("system_contract_creator"))
	for i := 0; i <= systemcontracts.ErigonSystemContractCount; i++ {
		addr := crypto.CreateAddress(libcommon.Address(creator), uint64(i))
		protected := i < systemcontracts.ErigonSystemContractCount
		for _, operation := range []string{"CreateAccount", "SelfDestruct", "SelfDestruct6780", "SetCode", "SetState"} {
			t.Run(fmt.Sprintf("%d/%s", i, operation), func(t *testing.T) {
				sm, err := initMockStateManager(gomock.NewController(t))
				require.NoError(t, err)
				base, err := NewStateDBAdapter(sm, 1, hash.ZeroHash256, EnableCancunEVMOption())
				require.NoError(t, err)
				intra := erigonstate.New(emptyAccountReader{})
				adapter := NewErigonStateDBAdapter(base, intra)
				evmAddr := common.Address(addr)
				if operation != "CreateAccount" {
					base.CreateAccount(evmAddr)
				}
				intra.CreateAccount(addr, true)
				code := []byte{0x60, 0x01, 0x00}
				key := libcommon.Hash{31: 1}
				value := uint256.NewInt(42)
				intra.SetCode(addr, code)
				intra.SetState(addr, &key, *value)
				incarnation := intra.GetIncarnation(addr)
				codeHash := intra.GetCodeHash(addr)
				newCode := []byte{0x60, 0x02, 0x00}
				newValue := common.Hash{31: 99}

				switch operation {
				case "CreateAccount":
					require.False(t, base.Exist(evmAddr))
					adapter.CreateAccount(evmAddr)
					require.True(t, base.Exist(evmAddr))
				case "SelfDestruct":
					adapter.SelfDestruct(evmAddr)
					require.True(t, base.HasSelfDestructed(evmAddr))
				case "SelfDestruct6780":
					require.True(t, adapter.IsNewContract(evmAddr))
					adapter.SelfDestruct(evmAddr)
					require.True(t, base.HasSelfDestructed(evmAddr))
				case "SetCode":
					adapter.SetCode(evmAddr, newCode, tracing.CodeChangeUnspecified)
					require.Equal(t, newCode, base.GetCode(evmAddr))
				case "SetState":
					adapter.SetState(evmAddr, common.Hash(key), newValue)
					require.Equal(t, newValue, base.GetState(evmAddr, common.Hash(key)))
				}
				var got uint256.Int
				intra.GetState(addr, &key, &got)
				if protected {
					require.Equal(t, code, intra.GetCode(addr))
					require.Equal(t, codeHash, intra.GetCodeHash(addr))
					require.Equal(t, value, &got)
					require.Equal(t, incarnation, intra.GetIncarnation(addr))
					require.False(t, intra.HasSelfdestructed(addr))
				} else {
					switch operation {
					case "CreateAccount":
						require.Empty(t, intra.GetCode(addr))
						require.True(t, got.IsZero())
						// The empty reader reports no persisted incarnation.
						require.Equal(t, uint64(1), intra.GetIncarnation(addr))
					case "SelfDestruct", "SelfDestruct6780":
						require.True(t, intra.HasSelfdestructed(addr))
					case "SetCode":
						require.Equal(t, newCode, intra.GetCode(addr))
						require.Equal(t, uint64(1), intra.GetIncarnation(addr))
					case "SetState":
						require.Equal(t, uint256.NewInt(99), &got)
					}
				}
				require.NoError(t, intra.Error())
				require.NoError(t, base.Error())
			})
		}
	}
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

func TestErigonSnapshotNestedAndRepeatedRevert(t *testing.T) {
	r := require.New(t)
	sm, err := initMockStateManager(gomock.NewController(t))
	r.NoError(err)
	base, err := NewStateDBAdapter(
		sm,
		10,
		hash.Hash256{0x42},
		EnableCancunEVMOption(),
		FixRevertSnapshotOption(),
		EnableHegotaPQOption(),
	)
	r.NoError(err)
	intra := erigonstate.New(emptyAccountReader{})
	adapter := NewErigonStateDBAdapter(base, intra)

	eoa1 := common.HexToAddress("0x1111111111111111111111111111111111111111")
	eoa2 := common.HexToAddress("0x2222222222222222222222222222222222222222")
	impl := common.HexToAddress("0x3333333333333333333333333333333333333333")
	delegation := types.AddressToEIP7851Delegation(impl)
	slot := common.HexToHash("0x01")
	val1 := common.HexToHash("0xaa")
	val2 := common.HexToHash("0xbb")

	// Outer snapshot
	sn0 := adapter.Snapshot()
	adapter.AddBalance(eoa1, uint256.NewInt(100), tracing.BalanceChangeUnspecified)
	adapter.SetNonce(eoa1, 1, tracing.NonceChangeUnspecified)
	adapter.SetCode(eoa1, delegation, tracing.CodeChangeUnspecified)
	adapter.SetState(eoa1, slot, val1)
	adapter.SetTransientState(eoa1, slot, val1)
	r.Equal(uint64(1), intra.GetIncarnation(libcommon.Address(eoa1)))

	// Inner snapshot: mutate eoa2 + eoa1, then revert to sn1
	sn1 := adapter.Snapshot()
	adapter.SetCode(eoa2, delegation, tracing.CodeChangeUnspecified)
	adapter.SetState(eoa1, slot, val2)
	adapter.SetTransientState(eoa1, slot, val2)
	adapter.CreateAccount(impl)
	adapter.SelfDestruct(impl)
	r.Equal(uint64(1), intra.GetIncarnation(libcommon.Address(eoa2)))
	r.True(adapter.HasSelfDestructed(impl))

	adapter.RevertToSnapshot(sn1)
	r.Equal(uint64(1), intra.GetIncarnation(libcommon.Address(eoa1)))
	r.Equal(uint64(0), intra.GetIncarnation(libcommon.Address(eoa2)))
	r.Equal(val1, adapter.GetState(eoa1, slot))
	r.Equal(val1, adapter.GetTransientState(eoa1, slot))
	r.False(adapter.HasSelfDestructed(impl))

	// Mutate eoa2 again and revert to the SAME retained snapshot sn1 a second time
	adapter.SetCode(eoa2, delegation, tracing.CodeChangeUnspecified)
	r.Equal(uint64(1), intra.GetIncarnation(libcommon.Address(eoa2)))
	adapter.RevertToSnapshot(sn1)
	r.Equal(uint64(0), intra.GetIncarnation(libcommon.Address(eoa2)))

	// Revert all the way back to sn0
	adapter.RevertToSnapshot(sn0)
	r.Equal(uint64(0), intra.GetIncarnation(libcommon.Address(eoa1)))
	r.Empty(adapter.GetCode(eoa1))
	r.True(adapter.GetBalance(eoa1).IsZero())
	r.Equal(uint64(0), adapter.GetNonce(eoa1))
	r.Equal(common.Hash{}, adapter.GetState(eoa1, slot))
	r.Equal(common.Hash{}, adapter.GetTransientState(eoa1, slot))
	r.NoError(adapter.CommitContracts())
}

func TestErigonSnapshotRevertLinearScale(t *testing.T) {
	const (
		keptSnaps   = 3000
		revertSnaps = 3000
	)
	for _, hegotaPQ := range []bool{false, true} {
		t.Run(fmt.Sprintf("hegotaPQ=%t", hegotaPQ), func(t *testing.T) {
			r := require.New(t)
			sm, err := initMockStateManager(gomock.NewController(t))
			r.NoError(err)
			opts := []StateDBAdapterOption{EnableCancunEVMOption(), FixRevertSnapshotOption()}
			if hegotaPQ {
				opts = append(opts, EnableHegotaPQOption())
			}
			base, err := NewStateDBAdapter(sm, 10, hash.Hash256{0x43}, opts...)
			r.NoError(err)
			intra := erigonstate.New(emptyAccountReader{})
			adapter := NewErigonStateDBAdapter(base, intra)

			start := time.Now()
			for i := 0; i < keptSnaps; i++ {
				adapter.Snapshot()
			}
			for i := 0; i < revertSnaps; i++ {
				sn := adapter.Snapshot()
				adapter.RevertToSnapshot(sn)
			}
			elapsed := time.Since(start)
			t.Logf("hegotaPQ=%t: %d kept + %d snapshot/revert cycles took %s", hegotaPQ, keptSnaps, revertSnaps, elapsed)
			r.Less(elapsed, 2*time.Second, "snapshot/revert must stay linear, not quadratic")
			if !hegotaPQ {
				r.Empty(adapter.incarnationSnaps, "pre-Atlantic must not accumulate incarnation snapshots")
			}
		})
	}
}

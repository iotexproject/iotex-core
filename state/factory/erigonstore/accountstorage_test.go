package erigonstore

import (
	"context"
	"math/big"
	"testing"

	erigonComm "github.com/erigontech/erigon-lib/common"
	erigonstate "github.com/erigontech/erigon/core/state"
	"github.com/erigontech/erigon/core/types/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/account/accountpb"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
)

func TestAccountStorageCodeHashRoundTrip(t *testing.T) {
	ctx := context.Background()
	edb := NewErigonDB(t.TempDir())
	require.NoError(t, edb.Start(ctx))
	t.Cleanup(func() { edb.Stop(ctx) })
	ctx = genesis.WithGenesisContext(ctx, genesis.TestDefault())
	ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{})
	ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: 0})
	ctx = protocol.WithFeatureCtx(ctx)
	store, err := edb.NewErigonStore(ctx, 0)
	require.NoError(t, err)
	defer store.Close()
	require.NoError(t, store.CreateGenesisStates(ctx))

	for i, tt := range []struct {
		name       string
		codeHash   []byte
		isContract bool
	}{
		{name: "EOA"},
		{name: "empty runtime contract", codeHash: crypto.Keccak256(nil), isContract: true},
		{name: "contract metadata", codeHash: crypto.Keccak256([]byte{1}), isContract: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			key := erigonComm.Address{19: byte(i + 1)}.Bytes()
			var account state.Account
			account.FromProto(&accountpb.Account{Balance: "25", CodeHash: tt.codeHash})
			storage, err := store.NewObjectStorage(state.AccountKVNamespace, &account)
			require.NoError(t, err)
			require.NoError(t, storage.Store(key, &account))
			var got state.Account
			require.NoError(t, storage.Load(key, &got))
			require.Equal(t, tt.codeHash, got.CodeHash)
			require.Equal(t, tt.isContract, got.IsContract())
		})
	}
}

func TestAccountStorageNativeFields(t *testing.T) {
	emptyHash := erigonComm.Hash(crypto.Keccak256Hash(nil))
	codeHash := erigonComm.Hash(crypto.Keccak256Hash([]byte{1}))
	for _, tt := range []struct {
		name        string
		native      bool
		metadata    bool
		accountType accountpb.AccountType
		codeHash    erigonComm.Hash
		nonce       uint64
		wantNonce   uint64
		isContract  bool
	}{
		{name: "absent"},
		{name: "native only", native: true},
		{name: "metadata only", metadata: true, accountType: accountpb.AccountType_ZERO_NONCE},
		{name: "metadata only default", metadata: true},
		{name: "empty code", native: true, metadata: true, codeHash: emptyHash, nonce: 3, wantNonce: 2},
		{name: "zero code hash", native: true, metadata: true},
		{name: "zero nonce type", native: true, metadata: true, accountType: accountpb.AccountType_ZERO_NONCE, codeHash: emptyHash, nonce: 3, wantNonce: 3},
		{name: "contract code", native: true, metadata: true, codeHash: codeHash, nonce: 1, isContract: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			addr := erigonComm.Address{19: 1}
			reader := &testStateReader{accounts: make(map[erigonComm.Address]*accounts.Account)}
			if tt.native {
				reader.accounts[addr] = &accounts.Account{Initialised: true, Nonce: tt.nonce, Balance: *uint256.NewInt(25), CodeHash: tt.codeHash}
			}
			intra := erigonstate.New(reader)
			backend := &contractBackend{intraBlockState: intra}
			contractAddr := common.Address{19: 2}
			storage, err := newAccountStorage(contractAddr, backend)
			require.NoError(t, err)
			metadata := &accountpb.Account{Type: tt.accountType, IsCandidate: true, VotingWeight: []byte{7}, Root: []byte{1}, Balance: "99", Nonce: 9}
			if tt.metadata {
				data, err := proto.Marshal(metadata)
				require.NoError(t, err)
				require.LessOrEqual(t, len(data), 31)
				intra.CreateAccount(erigonComm.Address(contractAddr), true)
				indexSlot := erigonComm.Hash(keyIndexSlotAccConcat(addr.Bytes()))
				intra.SetState(erigonComm.Address(contractAddr), &indexSlot, *uint256.NewInt(1))
				valueSlot := erigonComm.Hash(common.BigToHash(valueHeadSlotAcc(big.NewInt(0))))
				var word [32]byte
				copy(word[:], data)
				word[31] = byte(len(data) * 2)
				intra.SetState(erigonComm.Address(contractAddr), &valueSlot, *new(uint256.Int).SetBytes(word[:]))
			}
			var got state.Account
			err = storage.Load(addr.Bytes(), &got)
			if !tt.metadata {
				require.ErrorIs(t, err, state.ErrStateNotExist)
				return
			}
			require.NoError(t, err)
			metadata.Nonce = tt.wantNonce
			metadata.Balance = "0"
			metadata.CodeHash = nil
			if tt.native {
				metadata.Balance = "25"
			}
			if tt.isContract {
				metadata.CodeHash = tt.codeHash.Bytes()
			}
			var want state.Account
			want.FromProto(metadata)
			require.Equal(t, want, got)
			require.Equal(t, tt.isContract, got.IsContract())
			require.NoError(t, intra.Error())
		})
	}
}

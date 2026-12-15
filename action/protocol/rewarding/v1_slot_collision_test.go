// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rewarding

import (
	"context"
	"math/big"
	"testing"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/enc"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// putV1SlotAccount stores an ordinary Account at the address a V1 rewarding
// read of key resolves to, Hash160b(keyPrefix || key).
func putV1SlotAccount(t *testing.T, sm protocol.StateManager, p *Protocol, key []byte) address.Address {
	t.Helper()
	r := require.New(t)
	slot := hash.Hash160b(append(append([]byte{}, p.keyPrefix...), key...))
	addr, err := address.FromBytes(slot[:])
	r.NoError(err)
	acct, err := state.NewAccount()
	r.NoError(err)
	r.NoError(acct.AddBalance(big.NewInt(1)))
	r.NoError(accountutil.StoreAccount(sm, addr, acct))
	return addr
}

func requireSlotAccountIntact(t *testing.T, sm protocol.StateManager, addr address.Address) {
	t.Helper()
	acct, err := accountutil.Recorded(sm, addr)
	require.NoError(t, err)
	require.Zero(t, acct.Balance.Cmp(big.NewInt(1)), "the slot account must be left untouched")
}

func rewardAccountKey(addr address.Address) []byte {
	return append(append([]byte{}, _adminKey...), addr.Bytes()...)
}

func historyKey(prefix []byte, index uint64) []byte {
	var b [8]byte
	enc.MachineEndian.PutUint64(b[:], index)
	return append(append([]byte{}, prefix...), b[:]...)
}

// preGreenland returns ctx with V1 storage in force, for checking that the
// pre-Greenland read path is unchanged.
func preGreenland(t *testing.T, ctx context.Context) context.Context {
	g := genesis.MustExtractGenesisContext(ctx)
	g.GreenlandBlockHeight = 1_000_000_000
	ctx = protocol.WithFeatureCtx(genesis.WithGenesisContext(ctx, g))
	require.False(t, useV2Storage(ctx))
	return ctx
}

func TestRewardAccountIgnoresV1SlotAccount(t *testing.T) {
	r := require.New(t)
	ctx, sm, p, _, _ := newVoterRewardCtx(t, true)
	r.True(useV2Storage(ctx))

	addr := identityset.Address(27) // a reward address with no reward account yet
	slotAcct := putV1SlotAccount(t, sm, p, rewardAccountKey(addr))
	_, err := p.stateV1(sm, rewardAccountKey(addr), &rewardAccount{})
	r.ErrorIs(err, errMalformedRewardAccount, "fixture must sit on the V1 reward account slot")

	bal, _, err := p.UnclaimedBalance(ctx, sm, addr)
	r.NoError(err)
	r.Zero(bal.Sign())

	r.NoError(p.grantToAccount(ctx, sm, addr, big.NewInt(5)))
	bal, _, err = p.UnclaimedBalance(ctx, sm, addr)
	r.NoError(err)
	r.Equal(big.NewInt(5), bal)
	requireSlotAccountIntact(t, sm, slotAcct)

	r.NoError(p.claimFromAccount(ctx, sm, addr, big.NewInt(3)))
	bal, _, err = p.UnclaimedBalance(ctx, sm, addr)
	r.NoError(err)
	r.Equal(big.NewInt(2), bal)
	requireSlotAccountIntact(t, sm, slotAcct)

	t.Run("claim with no reward account still fails", func(t *testing.T) {
		other := identityset.Address(26)
		putV1SlotAccount(t, sm, p, rewardAccountKey(other))
		require.ErrorIs(t, p.claimFromAccount(ctx, sm, other, big.NewInt(1)), state.ErrStateNotExist)
	})
}

func TestRewardAccountLegacyV1StillMigrates(t *testing.T) {
	r := require.New(t)
	ctx, sm, p, _, _ := newVoterRewardCtx(t, true)
	addr := identityset.Address(25)
	key := rewardAccountKey(addr)
	r.NoError(p.putStateV1(sm, key, &rewardAccount{balance: big.NewInt(7)}))

	bal, _, err := p.UnclaimedBalance(ctx, sm, addr)
	r.NoError(err)
	r.Equal(big.NewInt(7), bal)

	r.NoError(p.grantToAccount(ctx, sm, addr, big.NewInt(5)))
	bal, _, err = p.UnclaimedBalance(ctx, sm, addr)
	r.NoError(err)
	r.Equal(big.NewInt(12), bal)
	_, err = p.stateV1(sm, key, &rewardAccount{})
	r.ErrorIs(err, state.ErrStateNotExist, "a real legacy account is still migrated out of V1")
}

func TestRewardAccountPreGreenlandUnchanged(t *testing.T) {
	r := require.New(t)
	ctx, sm, p, _, _ := newVoterRewardCtx(t, true)
	ctx = preGreenland(t, ctx)
	addr := identityset.Address(24)
	putV1SlotAccount(t, sm, p, rewardAccountKey(addr))
	// Pre-Greenland V1 is the only store, and its outcome is committed history.
	r.ErrorIs(p.grantToAccount(ctx, sm, addr, big.NewInt(5)), errMalformedRewardAccount)
}

func TestRewardHistoryIgnoresV1SlotAccount(t *testing.T) {
	ctx, sm, p, _, _ := newVoterRewardCtx(t, true)
	for _, tc := range []struct {
		name   string
		prefix []byte
		index  uint64
	}{
		{"block", _blockRewardHistoryKeyPrefix, 12345},
		{"epoch", _epochRewardHistoryKeyPrefix, 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			slotAcct := putV1SlotAccount(t, sm, p, historyKey(tc.prefix, tc.index))
			_, err := p.stateV1(sm, historyKey(tc.prefix, tc.index), &rewardHistory{})
			r.NoError(err, "fixture must sit on the V1 history slot")

			r.NoError(p.assertNoRewardYet(ctx, sm, tc.prefix, tc.index),
				"an Account at the V1 slot is not a reward history sentinel")

			r.NoError(p.updateRewardHistory(ctx, sm, tc.prefix, tc.index))
			err = p.assertNoRewardYet(ctx, sm, tc.prefix, tc.index)
			r.ErrorContains(err, "reward history already exists")
			r.True(epochRewardErrorIsSettleable(err))
			requireSlotAccountIntact(t, sm, slotAcct)
		})
	}
}

func TestRewardHistoryPreGreenlandUnchanged(t *testing.T) {
	r := require.New(t)
	ctx, sm, p, _, _ := newVoterRewardCtx(t, true)
	ctx = preGreenland(t, ctx)
	r.NoError(p.assertNoRewardYet(ctx, sm, _epochRewardHistoryKeyPrefix, 7))
	r.NoError(p.updateRewardHistory(ctx, sm, _epochRewardHistoryKeyPrefix, 7))
	r.ErrorContains(p.assertNoRewardYet(ctx, sm, _epochRewardHistoryKeyPrefix, 7), "reward history already exists")
}

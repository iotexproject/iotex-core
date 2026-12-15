// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package staking

import (
	"context"
	"math"
	"math/big"
	"os"
	"os/exec"
	"testing"

	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/contractstaking"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil/testdb"
)

// TestMintUnregisteredDelegate covers the mint-only check: a
// contract bucket event that creates a bucket delegated to an unregistered,
// non-zero address, or moves a bucket to one, fails while a block is built,
// and is handled as before otherwise.
func TestMintUnregisteredDelegate(t *testing.T) {
	require := require.New(t)
	ctrl := gomock.NewController(t)
	sm := testdb.NewMockStateManager(ctrl)
	sm.EXPECT().Height().Return(uint64(100), nil).AnyTimes()
	require.NoError(sm.WriteView(_protocolID, testCreateViewData(t)))
	handler, err := newNFTBucketEventHandler(context.Background(), sm, func(*contractstaking.Bucket, uint64) *big.Int {
		return big.NewInt(100)
	})
	require.NoError(err)

	var (
		contract     = identityset.Address(11)
		registered   = identityset.Address(1) // cand1 in testCreateViewData
		registered2  = identityset.Address(2) // cand2
		unregistered = identityset.Address(7)
		mint         = WithMintUnregisteredDelegateCheck(context.Background())
		plain        = context.Background()
	)
	// as the event decoders do; FromString(address.ZeroAddress) fails on testnet
	zero, err := address.FromBytes(make([]byte, 20))
	require.NoError(err)
	newBucket := func(delegate address.Address) *contractstaking.Bucket {
		return &contractstaking.Bucket{
			Candidate:      delegate,
			Owner:          identityset.Address(5),
			StakedAmount:   big.NewInt(100),
			StakedDuration: 10,
			CreatedAt:      1000,
			UnlockedAt:     math.MaxUint64,
			UnstakedAt:     math.MaxUint64,
		}
	}
	votes := func(cand address.Address) *big.Int {
		csm, err := NewCandidateStateManagerWithContext(context.Background(), sm)
		require.NoError(err)
		c := csm.GetByIdentifier(cand)
		require.NotNil(c)
		return c.Votes
	}
	isMintErr := func(err error) bool {
		return errors.Is(err, ErrMintUnregisteredDelegate)
	}

	// new buckets
	require.NoError(handler.PutBucket(mint, contract, 1, newBucket(registered)))
	require.Equal(0, big.NewInt(1100).Cmp(votes(registered)))
	require.True(isMintErr(handler.PutBucket(mint, contract, 2, newBucket(unregistered))))
	require.NoError(handler.PutBucket(mint, contract, 3, newBucket(zero)))
	// outside block production the event is handled as before
	require.NoError(handler.PutBucket(plain, contract, 2, newBucket(unregistered)))

	// a bucket that keeps its unregistered delegate (unlock, unstake,
	// transfer, merge, expand) is not checked
	bkt, err := handler.DeductBucket(contract, 2)
	require.NoError(err)
	bkt.UnlockedAt = 1200
	require.NoError(handler.PutBucket(mint, contract, 2, bkt))

	// moving a bucket to an unregistered delegate fails, to a registered or
	// the zero one it does not
	bkt, err = handler.DeductBucket(contract, 1)
	require.NoError(err)
	bkt.Candidate = unregistered
	require.True(isMintErr(handler.PutBucket(mint, contract, 1, bkt)))
	bkt.Candidate = registered2
	require.NoError(handler.PutBucket(mint, contract, 1, bkt))
	require.Equal(0, big.NewInt(1000).Cmp(votes(registered)))
	require.Equal(0, big.NewInt(1100).Cmp(votes(registered2)))
	bkt, err = handler.DeductBucket(contract, 1)
	require.NoError(err)
	bkt.Candidate = zero
	require.NoError(handler.PutBucket(mint, contract, 1, bkt))
	// and a bucket on the zero address moved to an unregistered one fails
	bkt, err = handler.DeductBucket(contract, 3)
	require.NoError(err)
	bkt.Candidate = unregistered
	require.True(isMintErr(handler.PutBucket(mint, contract, 3, bkt)))
}

// TestMintUnregisteredDelegateTestnetPrefix runs TestMintUnregisteredDelegate
// in a process with IOTEX_NETWORK_TYPE=testnet, where addresses print with
// the "it" prefix, so the zero address must still be recognised.
func TestMintUnregisteredDelegateTestnetPrefix(t *testing.T) {
	if os.Getenv("IOTEX_NETWORK_TYPE") != "" {
		t.Skip("already running with a network type")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestMintUnregisteredDelegate$", "-test.count=1")
	cmd.Env = append(os.Environ(), "IOTEX_NETWORK_TYPE=testnet")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
}

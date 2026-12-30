// Copyright (c) 2026 IoTeX Foundation
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package contractstaking

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func buildTestContractStakingLogs(t *testing.T, contractAddr string, owner, delegate common.Address, tokenID uint64, amount *big.Int, duration uint64, height uint64) []*action.Log {
	t.Helper()
	r := require.New(t)

	transferEvt := _stakingInterface.Events["Transfer"]
	stakedEvt := _stakingInterface.Events["Staked"]

	stakedData, err := stakedEvt.Inputs.NonIndexed().Pack(delegate, amount, new(big.Int).SetUint64(duration))
	r.NoError(err)

	zeroTopic := hash.BytesToHash256(common.Hash{}.Bytes())
	ownerTopic := hash.BytesToHash256(common.BytesToHash(owner.Bytes()).Bytes())
	tokenTopic := hash.BytesToHash256(common.BigToHash(new(big.Int).SetUint64(tokenID)).Bytes())

	return []*action.Log{
		{
			Address: contractAddr,
			Topics: []hash.Hash256{
				hash.BytesToHash256(transferEvt.ID.Bytes()),
				zeroTopic,
				ownerTopic,
				tokenTopic,
			},
			BlockHeight: height,
			Index:       0,
		},
		{
			Address: contractAddr,
			Topics: []hash.Hash256{
				hash.BytesToHash256(stakedEvt.ID.Bytes()),
				tokenTopic,
			},
			Data:        stakedData,
			BlockHeight: height,
			Index:       1,
		},
	}
}

func TestContractStakingEventProcessorPartialFailedFrameTx(t *testing.T) {
	contractAddr := identityset.Address(0)
	ownerAddr := identityset.Address(1)
	delegateAddr := identityset.Address(2)
	ownerEth := common.BytesToAddress(ownerAddr.Bytes())
	delegateEth := common.BytesToAddress(delegateAddr.Bytes())

	g := genesis.TestDefault()
	g.AtlanticBlockHeight = 100

	newCtx := func(height uint64) context.Context {
		blkCtx := protocol.BlockCtx{
			BlockHeight:    height,
			BlockTimeStamp: time.Unix(1_700_000_000, 0),
		}
		ctx := genesis.WithGenesisContext(context.Background(), g)
		ctx = protocol.WithBlockCtx(ctx, blkCtx)
		return protocol.WithFeatureCtx(ctx)
	}

	makePartialFrameReceipt := func(height uint64) *action.Receipt {
		rcpt := &action.Receipt{
			Status:      uint64(iotextypes.ReceiptStatus_Failure),
			BlockHeight: height,
			FrameReceipts: []*action.FrameReceipt{
				{Status: 1, GasUsed: 50_000},
				{Status: 1, GasUsed: 80_000},
				{Status: 0, GasUsed: 20_000},
			},
		}
		rcpt.AddLogs(buildTestContractStakingLogs(t, contractAddr.String(), ownerEth, delegateEth, 77, big.NewInt(2000), 14, height)...)
		return rcpt
	}

	t.Run("post-Atlantic partial FrameTx failure processes committed logs", func(t *testing.T) {
		r := require.New(t)
		ctx := newCtx(g.AtlanticBlockHeight)
		r.True(protocol.MustGetFeatureCtx(ctx).EnableHegotaPQ)

		cache := newContractStakingCache()
		dirty := newContractStakingDirty(newWrappedCache(cache))
		r.NoError(dirty.PutBucketType(contractAddr, &BucketType{
			Amount:      big.NewInt(2000),
			Duration:    14,
			ActivatedAt: 1,
		}))
		ep := newContractStakingEventProcessor(contractAddr, dirty)

		r.NoError(ep.ProcessReceipts(ctx, makePartialFrameReceipt(g.AtlanticBlockHeight)))
		_, delta := dirty.Finalize()
		info, ok := delta.BucketInfo(77)
		r.True(ok, "committed Frame 1 Staked log must be indexed even when Frame 2 reverted")
		r.Equal(ownerAddr.String(), info.Owner.String())
		r.Equal(delegateAddr.String(), info.Delegate.String())
	})

	t.Run("pre-Atlantic failed receipt is skipped", func(t *testing.T) {
		r := require.New(t)
		ctx := newCtx(g.AtlanticBlockHeight - 1)
		r.False(protocol.MustGetFeatureCtx(ctx).EnableHegotaPQ)

		cache := newContractStakingCache()
		dirty := newContractStakingDirty(newWrappedCache(cache))
		r.NoError(dirty.PutBucketType(contractAddr, &BucketType{
			Amount:      big.NewInt(2000),
			Duration:    14,
			ActivatedAt: 1,
		}))
		ep := newContractStakingEventProcessor(contractAddr, dirty)

		r.NoError(ep.ProcessReceipts(ctx, makePartialFrameReceipt(g.AtlanticBlockHeight-1)))
		_, delta := dirty.Finalize()
		_, ok := delta.BucketInfo(77)
		r.False(ok, "pre-Atlantic failed receipts must be skipped")
	})

	t.Run("post-Atlantic non-FrameTx failed receipt is skipped", func(t *testing.T) {
		r := require.New(t)
		ctx := newCtx(g.AtlanticBlockHeight)
		r.True(protocol.MustGetFeatureCtx(ctx).EnableHegotaPQ)

		rcpt := &action.Receipt{
			Status:      uint64(iotextypes.ReceiptStatus_Failure),
			BlockHeight: g.AtlanticBlockHeight,
		}
		rcpt.AddLogs(buildTestContractStakingLogs(t, contractAddr.String(), ownerEth, delegateEth, 78, big.NewInt(2000), 14, g.AtlanticBlockHeight)...)

		cache := newContractStakingCache()
		dirty := newContractStakingDirty(newWrappedCache(cache))
		r.NoError(dirty.PutBucketType(contractAddr, &BucketType{
			Amount:      big.NewInt(2000),
			Duration:    14,
			ActivatedAt: 1,
		}))
		ep := newContractStakingEventProcessor(contractAddr, dirty)

		r.NoError(ep.ProcessReceipts(ctx, rcpt))
		_, delta := dirty.Finalize()
		_, ok := delta.BucketInfo(78)
		r.False(ok, "non-FrameTx failed receipts must remain skipped post-Atlantic")
	})
}

// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package itx

import (
	"context"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/chainservice"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/pkg/probe"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

func TestNewServerFrameTxRelayWithoutEvaluator(t *testing.T) {
	r := require.New(t)
	cfg, cleanup := newConfig(t)
	defer cleanup()
	cfg.ActPool.Store = nil
	reader := mock_chainmanager.NewMockStateReader(gomock.NewController(t))
	reader.EXPECT().Height().Return(uint64(0), nil).AnyTimes()
	custom, err := actpool.NewActPool(cfg.Genesis, reader, cfg.ActPool)
	r.NoError(err)
	srv, err := NewServer(cfg, func(b *chainservice.Builder) { b.SetActionPool(custom) })
	r.NoError(err)
	ctx := context.Background()
	r.NoError(srv.Start(ctx))
	defer func() { r.NoError(srv.Stop(ctx)) }()
	cs := srv.rootChainService
	r.Same(custom, cs.ActionPool())
	sender := common.BytesToAddress(identityset.Address(1).Bytes())
	pb := makeCustomGossipFrameTxPB(t, cfg.Chain.ID, sender, 1, 50_000, 1_000_000, 1, nil)
	validator := newFrameTxGossipValidator(cfg.Chain.ID, cfg.Chain.EVMNetworkID, cs.ValidateFrameTxBroadcast)
	validator.getVersion = cs.FrameTxBroadcastState
	validator.validateAt = cs.ValidateFrameTxBroadcastAt
	r.False(validator.shouldIgnore("relay", pb))
	gas, err := cs.ValidateFrameTxBroadcastAt(nil, chainservice.FrameTxBroadcastVersion{})
	r.NoError(err)
	r.Zero(gas)
}

func TestStop(t *testing.T) {
	require := require.New(t)
	cfg, cleanupPath := newConfig(t)
	defer cleanupPath()
	svr, err := NewServer(cfg)
	require.NoError(err)
	ctx := context.Background()
	err = svr.Start(ctx)
	require.NoError(err)
	err = testutil.WaitUntil(100*time.Millisecond, 3*time.Second, func() (bool, error) {
		err = svr.Stop(ctx)
		return err == nil, err
	})
	require.NoError(err)
}

func TestNewSubChainService(t *testing.T) {
	require := require.New(t)
	cfg, cleanupPath := newConfig(t)
	defer cleanupPath()
	svr, err := NewServer(cfg)
	require.NoError(err)
	err = svr.NewSubChainService(cfg)
	require.NoError(err)
	cs := svr.ChainService(1)
	require.NotNil(cs)
	ctx := context.Background()
	require.NoError(cs.Start(ctx))
	err = testutil.WaitUntil(100*time.Millisecond, 3*time.Second, func() (bool, error) {
		err = svr.StopChainService(ctx, 1)
		return err == nil, err
	})
	require.NoError(err)
}

func TestStartServer(t *testing.T) {
	require := require.New(t)
	cfg, cleanupPath := newConfig(t)
	defer cleanupPath()
	svr, err := NewServer(cfg)
	require.NoError(err)
	probeSvr := probe.New(cfg.System.HTTPStatsPort)
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(probeSvr.Start(ctx))
	go func() {
		testutil.WaitUntil(100*time.Millisecond, 3*time.Second, func() (bool, error) {
			cancel()
			return true, nil
		})
	}()
	StartServer(ctx, svr, probeSvr, cfg)
}

func newConfig(t *testing.T) (config.Config, func()) {
	require := require.New(t)
	dbPath, err := testutil.PathOfTempFile("chain.db")
	require.NoError(err)
	triePath, err := testutil.PathOfTempFile("trie.db")
	require.NoError(err)
	indexPath, err := testutil.PathOfTempFile("indxer.db")
	require.NoError(err)
	blobPath, err := testutil.PathOfTempFile("blob.db")
	require.NoError(err)
	contractIndexPath, err := testutil.PathOfTempFile("contractindxer.db")
	require.NoError(err)
	testActionStorePath := t.TempDir()
	cfg := config.Default
	cfg.Genesis = genesis.TestDefault()
	cfg.API.GRPCPort = testutil.RandomPort()
	cfg.API.HTTPPort = testutil.RandomPort()
	cfg.API.WebSocketPort = testutil.RandomPort()
	cfg.Chain.ChainDBPath = dbPath
	cfg.Chain.TrieDBPath = triePath
	cfg.Chain.BlobStoreDBPath = blobPath
	cfg.Chain.TrieDBPatchFile = ""
	cfg.Chain.BlobStoreDBPath = blobPath
	cfg.Chain.ContractStakingIndexDBPath = contractIndexPath
	if cfg.ActPool.Store != nil {
		cfg.ActPool.Store.Datadir = testActionStorePath
	}
	return cfg, func() {
		testutil.CleanupPath(dbPath)
		testutil.CleanupPath(triePath)
		testutil.CleanupPath(indexPath)
		testutil.CleanupPath(blobPath)
		testutil.CleanupPath(contractIndexPath)
		testutil.CleanupPath(blobPath)
		testutil.CleanupPath(testActionStorePath)
	}
}

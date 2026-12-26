// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"context"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/iotex-address/address"
	"github.com/mohae/deepcopy"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/subnet"
	"github.com/iotexproject/iotex-core/v2/server/itx"
)

type chainSpec struct {
	Name          string
	DirName       string
	NativeChainID uint32
	EVMChainID    uint32
	HTTPPort      int
	GRPCPort      int
	P2PPort       int
}

type runningChain struct {
	spec   chainSpec
	server *itx.Server
	rpcURL string
	client *subnet.RPCClient
}

func normalizeGenesisHeights(g *genesis.Blockchain) {
	heights := []*uint64{
		&g.PacificBlockHeight,
		&g.AleutianBlockHeight,
		&g.BeringBlockHeight,
		&g.CookBlockHeight,
		&g.DardanellesBlockHeight,
		&g.DaytonaBlockHeight,
		&g.EasterBlockHeight,
		&g.FbkMigrationBlockHeight,
		&g.FairbankBlockHeight,
		&g.GreenlandBlockHeight,
		&g.HawaiiBlockHeight,
		&g.IcelandBlockHeight,
		&g.JutlandBlockHeight,
		&g.KamchatkaBlockHeight,
		&g.LordHoweBlockHeight,
		&g.MidwayBlockHeight,
		&g.NewfoundlandBlockHeight,
		&g.OkhotskBlockHeight,
		&g.PalauBlockHeight,
		&g.QuebecBlockHeight,
		&g.RedseaBlockHeight,
		&g.SumatraBlockHeight,
		&g.TsunamiBlockHeight,
		&g.UpernavikBlockHeight,
		&g.VanuatuBlockHeight,
		&g.WakeBlockHeight,
		&g.XinguBlockHeight,
		&g.XinguBetaBlockHeight,
		&g.YapBlockHeight,
		&g.YapBetaBlockHeight,
		&g.ZanzibarBlockHeight,
		&g.ZanzibarBetaBlockHeight,
		&g.ZanzibarGammaBlockHeight,
		&g.AtlanticBlockHeight,
		&g.ToBeEnabledBlockHeight,
	}
	for i := len(heights) - 2; i >= 0; i-- {
		if *(heights[i]) > *(heights[i+1]) {
			*(heights[i]) = *(heights[i+1])
		}
	}
}

func startPersistentChain(
	ctx context.Context,
	dataDir string,
	spec chainSpec,
	fundedAddrs map[common.Address]*big.Int,
	blockInterval time.Duration,
) (*runningChain, error) {
	chainDir := filepath.Join(dataDir, spec.DirName)
	dbDir := filepath.Join(chainDir, "db")
	actDir := filepath.Join(chainDir, "actpool")
	for _, d := range []string{dbDir, actDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("mkdir %s: %w", d, err)
		}
	}

	cfg := config.Default
	cfg.Genesis = genesis.TestDefault()
	cfg = deepcopy.Copy(cfg).(config.Config)

	cfg.Chain.ID = spec.NativeChainID
	cfg.Chain.EVMNetworkID = spec.EVMChainID
	cfg.Chain.TrieDBPatchFile = ""
	cfg.Chain.EnableAsyncIndexWrite = false

	cfg.Chain.TrieDBPath = filepath.Join(dbDir, "trie.db")
	cfg.Chain.ChainDBPath = filepath.Join(dbDir, "chain.db")
	cfg.Chain.IndexDBPath = filepath.Join(dbDir, "index.db")
	cfg.Chain.StakingIndexDBPath = filepath.Join(dbDir, "stakingindex.db")
	cfg.Chain.ContractStakingIndexDBPath = filepath.Join(dbDir, "contractindex.db")
	cfg.Chain.BloomfilterIndexDBPath = filepath.Join(dbDir, "bloomfilter.db")
	cfg.Chain.CandidateIndexDBPath = filepath.Join(dbDir, "candidate.db")
	cfg.Chain.BlobStoreDBPath = filepath.Join(dbDir, "blob.db")
	// Leave HistoryIndexPath empty so StateDB uses the standard trie backend
	// (the deprecated erigon archive path skips storage writes on codeless precompile addresses).
	cfg.Chain.HistoryIndexPath = ""
	cfg.DB.DbPath = filepath.Join(dbDir, "state.db")
	cfg.System.SystemLogDBPath = filepath.Join(dbDir, "systemlog.db")
	cfg.Consensus.RollDPoS.ConsensusDBPath = filepath.Join(dbDir, "consensus.db")
	if cfg.ActPool.Store != nil {
		cfg.ActPool.Store.Datadir = actDir
	}

	// Disable per-server stats/admin ports so 3 chains + our API server on :8080 never collide.
	cfg.System.HTTPStatsPort = 0
	cfg.System.HTTPAdminPort = 0

	cfg.Network.Port = spec.P2PPort
	cfg.Network.BootstrapNodes = nil
	cfg.API.GRPCPort = spec.GRPCPort
	cfg.API.HTTPPort = spec.HTTPPort
	cfg.API.WebSocketPort = 0
	cfg.Plugins[config.GatewayPlugin] = true
	cfg.ActPool.MinGasPriceStr = "0"
	cfg.ActPool.MaxGasLimitPerPool = 500_000_000
	cfg.Consensus.Scheme = config.StandaloneScheme

	cfg.Genesis.BlockInterval = blockInterval
	cfg.Genesis.ActionGasLimit = 50_000_000
	cfg.Genesis.BunkerNetBlockGasLimit = 200_000_000
	cfg.Genesis.AtlanticBlockHeight = 1
	cfg.Genesis.BunkerNetBlockHeight = 1

	// Strictly clear TestDefault's 4B dummy allocations and zero out protocol inflation
	// so BunkerNet Hub's total genesis ledger equals exactly 21,000,000 BPQ.
	cfg.Genesis.InitBalanceMap = make(map[string]string)
	cfg.Genesis.Rewarding.InitBalanceStr = "0"
	cfg.Genesis.Rewarding.BlockRewardStr = "0"
	cfg.Genesis.Rewarding.EpochRewardStr = "0"
	cfg.Genesis.Rewarding.FoundationBonusStr = "0"
	cfg.Genesis.Rewarding.WakeBlockRewardStr = "0"

	for ethAddr, bal := range fundedAddrs {
		ioAddr, err := address.FromBytes(ethAddr.Bytes())
		if err != nil {
			return nil, fmt.Errorf("convert address %s: %w", ethAddr.Hex(), err)
		}
		cfg.Genesis.InitBalanceMap[ioAddr.String()] = bal.String()
	}
	normalizeGenesisHeights(&cfg.Genesis.Blockchain)
	// Ensure Atlantic and BunkerNet remain active from height 1 after normalization.
	cfg.Genesis.AtlanticBlockHeight = 1
	cfg.Genesis.BunkerNetBlockHeight = 1

	svr, err := itx.NewServer(cfg)
	if err != nil {
		return nil, fmt.Errorf("new itx server %s: %w", spec.Name, err)
	}
	startCtx := genesis.WithGenesisContext(context.Background(), cfg.Genesis)
	startCtx = protocol.WithFeatureCtx(protocol.WithBlockCtx(startCtx, protocol.BlockCtx{}))
	if err := svr.Start(startCtx); err != nil {
		return nil, fmt.Errorf("start %s: %w", spec.Name, err)
	}

	rpcURL := fmt.Sprintf("http://127.0.0.1:%d", spec.HTTPPort)
	var cli *subnet.RPCClient
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			_ = svr.Stop(context.Background())
			return nil, ctx.Err()
		}
		dialCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		c, err := subnet.DialRPC(dialCtx, rpcURL)
		if err == nil {
			blk, berr := c.Eth.BlockNumber(dialCtx)
			cancel()
			if berr == nil && blk >= 1 {
				cli = c
				break
			}
			c.Close()
		} else {
			cancel()
		}
		time.Sleep(300 * time.Millisecond)
	}
	if cli == nil {
		_ = svr.Stop(context.Background())
		return nil, fmt.Errorf("%s failed to mine block 1 on %s within 45s", spec.Name, rpcURL)
	}

	return &runningChain{
		spec:   spec,
		server: svr,
		rpcURL: rpcURL,
		client: cli,
	}, nil
}

func (c *runningChain) Stop() {
	if c == nil {
		return
	}
	if c.client != nil {
		c.client.Close()
	}
	if c.server != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = c.server.Stop(stopCtx)
	}
}

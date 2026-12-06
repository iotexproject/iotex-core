// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package runner

import (
	"context"
	"fmt"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/multiformats/go-multiaddr"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/server/itx"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

// ConfigureClusterLogging routes cluster logs to stderr (or an optional redirect
// file) so stdout remains clean for structured JSON and text reports.
func ConfigureClusterLogging(verbose bool, redirectFile string) {
	lvl := zap.WarnLevel
	if verbose {
		lvl = zap.InfoLevel
	}
	encCfg := zap.NewDevelopmentEncoderConfig()
	encCfg.EncodeLevel = zapcore.CapitalColorLevelEncoder
	cores := []zapcore.Core{
		zapcore.NewCore(zapcore.NewConsoleEncoder(encCfg), zapcore.AddSync(os.Stderr), lvl),
	}
	if redirectFile != "" {
		if f, err := os.OpenFile(redirectFile, os.O_WRONLY|os.O_CREATE|os.O_SYNC|os.O_APPEND, 0o600); err == nil {
			cores = append(cores, zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(f), lvl))
		}
	}
	logger := zap.New(zapcore.NewTee(cores...))
	zap.RedirectStdLog(logger)
	zap.ReplaceGlobals(logger)
}

// InprocCluster manages an in-process multi-node itx.Server cluster with strict PQ-TLS.
type InprocCluster struct {
	Servers   []*itx.Server
	Configs   []config.Config
	Endpoints []string
	DataDir   string
	keepDB    bool
}

// StartInprocCluster starts n real itx.Server nodes with EnablePQTLS=true,
// StrictPQTLS=true, QConStageABlockHeight=2, and BunkerNetBlockHeight=2.
func StartInprocCluster(ctx context.Context, n int, blockInterval time.Duration, keepDB bool) (*InprocCluster, error) {
	if n < 1 {
		return nil, fmt.Errorf("inproc-cluster requires at least 1 node, got %d", n)
	}
	baseDir, err := os.MkdirTemp("", "pqai-loadtest-cluster-")
	if err != nil {
		return nil, fmt.Errorf("create cluster temp dir: %w", err)
	}

	numDelegates := 24
	if n < 4 || blockInterval < 900*time.Millisecond {
		numDelegates = n
		if numDelegates < 4 {
			numDelegates = 4
		}
		if maxIDs := identityset.Size(); numDelegates > maxIDs {
			numDelegates = maxIDs
		}
	}
	nodeKeys := make([][]crypto.PrivateKey, n)
	for i := 0; i < numDelegates; i++ {
		nodeKeys[i%n] = append(nodeKeys[i%n], identityset.PrivateKey(i))
	}
	for i := 0; i < n; i++ {
		if len(nodeKeys[i]) == 0 {
			k, kerr := crypto.GenerateKey()
			if kerr != nil {
				return nil, kerr
			}
			nodeKeys[i] = []crypto.PrivateKey{k}
		}
	}

	buildBaseGenesis := func() genesis.Genesis {
		g := genesis.TestDefault()
		g.Timestamp = time.Now().Unix()
		g.BlockInterval = blockInterval
		g.NumDelegates = uint64(numDelegates)
		g.NumCandidateDelegates = uint64(numDelegates)
		subEpochs := uint64(1)
		if numDelegates < 8 {
			subEpochs = 3
		}
		g.NumSubEpochs = subEpochs
		g.DardanellesNumSubEpochs = subEpochs
		g.WakeNumSubEpochs = subEpochs
		g.TimeBasedRotation = true
		g.PollMode = "lifeLong"
		g.EnableGravityChainVoting = false
		g.DelegateProfileContractAddress = ""
		g.AutoDepositContractAddress = ""
		g.EpochsPerRewardEra = 2

		// Activate all PQAI features at height 2 while preserving monotonic fork order.
		g.VanuatuBlockHeight = 1
		g.WakeBlockHeight = 1
		g.XinguBlockHeight = 1
		g.XinguBetaBlockHeight = 1
		g.YapBlockHeight = 1
		g.YapBetaBlockHeight = 1
		g.ZanzibarBlockHeight = 1
		g.ZanzibarBetaBlockHeight = 1
		g.ZanzibarGammaBlockHeight = 1
		g.ToBeEnabledBlockHeight = 2
		g.BunkerNetBlockHeight = 2
		testutil.NormalizeGenesisHeights(&g.Blockchain)
		g.QConStageABlockHeight = 2
		g.BunkerNetBlockHeight = 2
		g.ToBeEnabledBlockHeight = 2

		g.InitBalanceMap = make(map[string]string, 40)
		g.Delegates = make([]genesis.Delegate, 0, numDelegates)
		g.BootstrapCandidates = make([]genesis.BootstrapCandidate, 0, numDelegates)
		balance := unit.ConvertIotxToRau(100_000_000).String()
		selfStakeStr := unit.ConvertIotxToRau(1_200_000).String()
		for i := 0; i < 35; i++ {
			addr := identityset.Address(i).String()
			g.InitBalanceMap[addr] = balance
			if i < numDelegates {
				g.Delegates = append(g.Delegates, genesis.Delegate{
					OperatorAddrStr: addr,
					RewardAddrStr:   addr,
					VotesStr:        selfStakeStr,
				})
				g.BootstrapCandidates = append(g.BootstrapCandidates, genesis.BootstrapCandidate{
					OwnerAddress:      addr,
					OperatorAddress:   addr,
					RewardAddress:     addr,
					Name:              fmt.Sprintf("boot%02d", i),
					SelfStakingTokens: selfStakeStr,
				})
			}
		}
		return g
	}

	baseGen := buildBaseGenesis()
	block.SetGenesisHash(&baseGen)

	acceptTTL := blockInterval * 40 / 100
	propTTL := blockInterval * 20 / 100
	lockTTL := blockInterval * 20 / 100
	commitTTL := blockInterval - acceptTTL - propTTL - lockTTL
	unmatchedInt := max(blockInterval/4, 100*time.Millisecond)
	mintTimeout := max(blockInterval/5, 80*time.Millisecond)
	// Keep toleratedOvertime strictly below acceptTTL so consensus never enters a round
	// with negative remaining AcceptBlockTTL (which causes a zero-delay spin loop).
	overtime := min(acceptTTL/4, 150*time.Millisecond)

	makeNodeConfig := func(i int, bootstrap []string) config.Config {
		nodeDir := filepath.Join(baseDir, fmt.Sprintf("node-%d", i))
		_ = os.MkdirAll(nodeDir, 0o755)
		cfg := config.Default
		cfg.Plugins = maps.Clone(config.Default.Plugins)
		if cfg.Plugins == nil {
			cfg.Plugins = make(map[int]interface{})
		}
		cfg.Plugins[config.GatewayPlugin] = true
		cfg.Genesis = baseGen
		cfg.Genesis.InitBalanceMap = maps.Clone(baseGen.InitBalanceMap)
		cfg.Genesis.Delegates = append([]genesis.Delegate(nil), baseGen.Delegates...)
		cfg.Genesis.BootstrapCandidates = append([]genesis.BootstrapCandidate(nil), baseGen.BootstrapCandidates...)

		cfg.Chain.ID = bunkernet.BunkerNetNativeChainID
		cfg.Chain.EVMNetworkID = uint32(bunkernet.BunkerNetEVMChainID)
		cfg.Chain.EnableAsyncIndexWrite = false
		cfg.Chain.ChainDBPath = filepath.Join(nodeDir, "chain.db")
		cfg.Chain.TrieDBPatchFile = ""
		cfg.Chain.TrieDBPath = filepath.Join(nodeDir, "trie.db")
		cfg.Chain.IndexDBPath = filepath.Join(nodeDir, "index.db")
		cfg.Chain.StakingIndexDBPath = filepath.Join(nodeDir, "staking.index.db")
		cfg.Chain.ContractStakingIndexDBPath = filepath.Join(nodeDir, "contractstaking.index.db")
		cfg.Chain.BloomfilterIndexDBPath = filepath.Join(nodeDir, "bloomfilter.index.db")
		cfg.Chain.CandidateIndexDBPath = filepath.Join(nodeDir, "candidate.index.db")
		cfg.Chain.BlobStoreDBPath = filepath.Join(nodeDir, "blob.db")
		cfg.Chain.MintTimeout = mintTimeout

		pks := make([]string, len(nodeKeys[i]))
		for kIdx, k := range nodeKeys[i] {
			pks[kIdx] = k.HexString()
		}
		cfg.Chain.ProducerPrivKey = strings.Join(pks, ",")

		cfg.ActPool.MinGasPriceStr = big.NewInt(0).String()
		cfg.ActPool.MaxNumActsPerPool = 20000
		cfg.ActPool.MaxGasLimitPerPool = 2_000_000_000
		cfg.ActPool.MaxNumActsPerAcct = 2000
		cfg.ActPool.Store.Datadir = filepath.Join(nodeDir, "actpool.cache")

		cfg.System.HTTPAdminPort = 0
		cfg.System.HTTPStatsPort = 0
		cfg.System.SystemLogDBPath = filepath.Join(nodeDir, "systemlog.db")

		cfg.API.GRPCPort = testutil.RandomPort()
		cfg.API.HTTPPort = 0
		cfg.API.WebSocketPort = 0

		cfg.Network.Host = "127.0.0.1"
		cfg.Network.Port = testutil.RandomPort()
		cfg.Network.BootstrapNodes = bootstrap
		masterKey, _ := crypto.GenerateKey()
		cfg.Network.MasterKey = masterKey.HexString()
		cfg.Network.ReconnectInterval = time.Second
		cfg.Network.EnablePQTLS = true
		cfg.Network.StrictPQTLS = true
		cfg.Network.PQIdentityKeyFile = filepath.Join(nodeDir, "pq_identity.key")

		cfg.Consensus.Scheme = config.RollDPoSScheme
		cfg.Consensus.RollDPoS.ConsensusDBPath = filepath.Join(nodeDir, "consensus.db")
		cfg.Consensus.RollDPoS.Delay = 6 * time.Second
		cfg.Consensus.RollDPoS.ToleratedOvertime = overtime
		cfg.Consensus.RollDPoS.FSM.EventChanSize = 100000
		cfg.Consensus.RollDPoS.FSM.UnmatchedEventTTL = max(blockInterval*2, time.Second)
		cfg.Consensus.RollDPoS.FSM.UnmatchedEventInterval = unmatchedInt
		cfg.Consensus.RollDPoS.FSM.AcceptBlockTTL = acceptTTL
		cfg.Consensus.RollDPoS.FSM.AcceptProposalEndorsementTTL = propTTL
		cfg.Consensus.RollDPoS.FSM.AcceptLockEndorsementTTL = lockTTL
		cfg.Consensus.RollDPoS.FSM.CommitTTL = commitTTL

		cfg.DardanellesUpgrade.BlockInterval = blockInterval
		cfg.DardanellesUpgrade.Delay = 6 * time.Second
		cfg.DardanellesUpgrade.UnmatchedEventTTL = max(blockInterval*2, time.Second)
		cfg.DardanellesUpgrade.UnmatchedEventInterval = unmatchedInt
		cfg.DardanellesUpgrade.AcceptBlockTTL = acceptTTL
		cfg.DardanellesUpgrade.AcceptProposalEndorsementTTL = propTTL
		cfg.DardanellesUpgrade.AcceptLockEndorsementTTL = lockTTL
		cfg.DardanellesUpgrade.CommitTTL = commitTTL

		cfg.WakeUpgrade.BlockInterval = blockInterval
		cfg.WakeUpgrade.UnmatchedEventTTL = max(blockInterval*2, time.Second)
		cfg.WakeUpgrade.UnmatchedEventInterval = unmatchedInt
		cfg.WakeUpgrade.AcceptBlockTTL = acceptTTL
		cfg.WakeUpgrade.AcceptProposalEndorsementTTL = propTTL
		cfg.WakeUpgrade.AcceptLockEndorsementTTL = lockTTL
		cfg.WakeUpgrade.CommitTTL = commitTTL

		return cfg
	}

	cluster := &InprocCluster{
		Servers:   make([]*itx.Server, n),
		Configs:   make([]config.Config, n),
		Endpoints: make([]string, n),
		DataDir:   baseDir,
		keepDB:    keepDB,
	}

	// Start node 0 first to obtain its real P2P multiaddr for strict PQ-TLS bootstrapping.
	cfg0 := makeNodeConfig(0, nil)
	svr0, err := itx.NewServer(cfg0)
	if err != nil {
		_ = cluster.Stop(context.Background())
		return nil, fmt.Errorf("create server 0: %w", err)
	}
	if err := svr0.Start(ctx); err != nil {
		_ = cluster.Stop(context.Background())
		return nil, fmt.Errorf("start server 0: %w", err)
	}
	cluster.Servers[0] = svr0
	cluster.Configs[0] = cfg0
	cluster.Endpoints[0] = fmt.Sprintf("127.0.0.1:%d", cfg0.API.GRPCPort)

	var bootstrap []string
	if n > 1 {
		addrs0, err := svr0.P2PAgent().Self()
		if err != nil {
			_ = cluster.Stop(context.Background())
			return nil, fmt.Errorf("query server 0 self multiaddr: %w", err)
		}
		if addr := pickLoopbackMultiaddr(addrs0); addr != "" {
			bootstrap = []string{addr}
		}
	}

	if n > 1 {
		// Create servers sequentially because api.NewGRPCServer configures global grpc_prometheus state.
		for i := 1; i < n; i++ {
			cfgi := makeNodeConfig(i, bootstrap)
			svri, err := itx.NewServer(cfgi)
			if err != nil {
				_ = cluster.Stop(context.Background())
				return nil, fmt.Errorf("create server %d: %w", i, err)
			}
			cluster.Servers[i] = svri
			cluster.Configs[i] = cfgi
			cluster.Endpoints[i] = fmt.Sprintf("127.0.0.1:%d", cfgi.API.GRPCPort)
		}
		var startWG sync.WaitGroup
		startErrs := make([]error, n)
		for i := 1; i < n; i++ {
			startWG.Add(1)
			go func(idx int) {
				defer startWG.Done()
				if err := cluster.Servers[idx].Start(ctx); err != nil {
					startErrs[idx] = fmt.Errorf("start server %d: %w", idx, err)
				}
			}(i)
		}
		startWG.Wait()
		for i := 1; i < n; i++ {
			if startErrs[i] != nil {
				_ = cluster.Stop(context.Background())
				return nil, startErrs[i]
			}
		}
	}

	// Wait for P2P PQ-TLS peers and block height >= 3 (all PQAI forks active).
	if n > 1 {
		if err := testutil.WaitUntil(100*time.Millisecond, 30*time.Second, func() (bool, error) {
			peers0, perr := cluster.Servers[0].P2PAgent().ConnectedPeers()
			return perr == nil && len(peers0) >= n-1, nil
		}); err != nil {
			_ = cluster.Stop(context.Background())
			return nil, fmt.Errorf("wait for strict PQ-TLS P2P mesh: %w", err)
		}
	}

	if err := testutil.WaitUntil(100*time.Millisecond, 30*time.Second, func() (bool, error) {
		for _, svr := range cluster.Servers {
			cs := svr.ChainService(bunkernet.BunkerNetNativeChainID)
			if cs == nil || cs.Blockchain().TipHeight() < 3 {
				return false, nil
			}
		}
		return true, nil
	}); err != nil {
		_ = cluster.Stop(context.Background())
		return nil, fmt.Errorf("wait for initial blocks >= 3: %w", err)
	}

	return cluster, nil
}

// Stop shuts down all servers and removes temporary DB directories unless keepDB is set.
func (c *InprocCluster) Stop(ctx context.Context) error {
	var firstErr error
	for i := len(c.Servers) - 1; i >= 0; i-- {
		if c.Servers[i] != nil {
			if err := c.Servers[i].Stop(ctx); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if !c.keepDB && c.DataDir != "" {
		_ = os.RemoveAll(c.DataDir)
	}
	return firstErr
}

func pickLoopbackMultiaddr(addrs []multiaddr.Multiaddr) string {
	for _, a := range addrs {
		s := a.String()
		if strings.Contains(s, "/127.0.0.1/") {
			return s
		}
	}
	for _, a := range addrs {
		s := a.String()
		if !strings.Contains(s, "0.0.0.0") {
			return s
		}
	}
	if len(addrs) > 0 {
		return addrs[0].String()
	}
	return ""
}

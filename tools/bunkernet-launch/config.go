// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"crypto/rand"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	mrand "math/rand"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-address/address"
	libp2pcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/pkg/errors"
	"gopkg.in/yaml.v2"

	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/consensus/consensusfsm"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
)

const (
	defaultBlockInterval  = 2500 * time.Millisecond
	defaultQConDualHeight = uint64(math.MaxUint64)
	defaultQConPureHeight = uint64(math.MaxUint64)
	defaultInitialIOTX    = 100_000_000
	defaultMinGasPrice    = unit.Qev
)

// NetworkOptions configures BunkerNet (ChainID=4691) network generation.
type NetworkOptions struct {
	OutDir           string
	Validators       int
	BlockInterval    time.Duration
	BaseP2PPort      int
	BaseGRPCPort     int
	BaseHTTPPort     int
	BaseWSPort       int
	QConDualHeight   uint64
	QConPureHeight   uint64
	GenesisTimestamp int64
	MinGasPrice      int64
}

// ValidatorInfo describes a generated validator node.
type ValidatorInfo struct {
	Index               int    `json:"index"`
	OperatorIoAddr      string `json:"operatorIoAddr"`
	OperatorEthAddr     string `json:"operatorEthAddr"`
	PrivKeyHex          string `json:"privKeyHex"`
	P2PPort             int    `json:"p2pPort"`
	GRPCPort            int    `json:"grpcPort"`
	HTTPPort            int    `json:"httpPort"`
	WSPort              int    `json:"wsPort"`
	PQIdentityKeyFile   string `json:"pqIdentityKeyFile"`
	PQIdentityPubKeyHex string `json:"pqIdentityPubKeyHex"`
	ConfigPath          string `json:"configPath"`
	DataDir             string `json:"dataDir"`
}

// AccountInfo describes a pre-funded devnet account in genesis.
type AccountInfo struct {
	Name               string `json:"name"`
	IoAddr             string `json:"ioAddr"`
	EthAddr            string `json:"ethAddr"`
	PrivKeyHex         string `json:"privKeyHex"`
	InitialBalanceIOTX int64  `json:"initialBalanceIotx"`
}

// Manifest records the generated BunkerNet network topology and test accounts.
type Manifest struct {
	ChainID          uint32          `json:"chainId"`
	EVMChainID       uint32          `json:"evmChainId"`
	GenesisHash      string          `json:"genesisHash"`
	GenesisPath      string          `json:"genesisPath"`
	BlockInterval    string          `json:"blockInterval"`
	BunkerNetHeight  uint64          `json:"bunkerNetHeight"`
	QConStageAHeight uint64          `json:"qConStageAHeight"`
	QConDualHeight   uint64          `json:"qConDualHeight"`
	QConPureHeight   uint64          `json:"qConPureHeight"`
	BootstrapNode    string          `json:"bootstrapNode"`
	Validators       []ValidatorInfo `json:"validators"`
	FaucetAccounts   []AccountInfo   `json:"faucetAccounts"`
}

// GenerateNetwork creates a complete BunkerNet (ChainID=4691) network configuration
// under opts.OutDir, including genesis.yaml, per-validator config.yaml files,
// fresh 0600 SLH-DSA-SHA2-192s pq_identity.key files, and manifest.json.
func GenerateNetwork(opts NetworkOptions) (*Manifest, []config.Config, error) {
	if opts.OutDir == "" {
		return nil, nil, errors.New("out-dir must not be empty")
	}
	if opts.Validators < 1 {
		return nil, nil, errors.Errorf("validators must be >= 1, got %d", opts.Validators)
	}
	if opts.BlockInterval == 0 {
		opts.BlockInterval = defaultBlockInterval
	}
	if opts.BlockInterval < 200*time.Millisecond {
		return nil, nil, errors.Errorf("block-interval must be >= 200ms, got %s", opts.BlockInterval)
	}
	if opts.QConDualHeight == 0 {
		opts.QConDualHeight = defaultQConDualHeight
	}
	if opts.QConPureHeight == 0 {
		opts.QConPureHeight = defaultQConPureHeight
	}
	if opts.QConDualHeight != math.MaxUint64 || opts.QConPureHeight != math.MaxUint64 {
		return nil, nil, errors.New("QConDual/QConPure activation requires provisioned QCon keystores and a 24-delegate committee; keep default MaxUint64 for unprovisioned devnets")
	}
	if opts.GenesisTimestamp == 0 {
		opts.GenesisTimestamp = time.Now().Unix()
	}
	if opts.MinGasPrice == 0 {
		opts.MinGasPrice = defaultMinGasPrice
	}

	absOutDir, err := filepath.Abs(opts.OutDir)
	if err != nil {
		return nil, nil, errors.Wrap(err, "resolve out-dir")
	}
	for _, marker := range []string{"manifest.json", "genesis.yaml", "validator-0"} {
		if _, err := os.Stat(filepath.Join(absOutDir, marker)); err == nil {
			return nil, nil, errors.Errorf(
				"output directory %s already contains BunkerNet network state (%s); refusing to overwrite existing credentials",
				absOutDir, marker,
			)
		}
	}
	if err := os.MkdirAll(absOutDir, 0o755); err != nil {
		return nil, nil, errors.Wrap(err, "create out-dir")
	}

	// Generate validator secp256k1 keys.
	valKeys := make([]crypto.PrivateKey, opts.Validators)
	for i := 0; i < opts.Validators; i++ {
		sk, err := crypto.GenerateKey()
		if err != nil {
			return nil, nil, errors.Wrapf(err, "generate validator %d key", i)
		}
		valKeys[i] = sk
	}

	// Generate funded devnet accounts for Arena seeding, relayer, and smoke tests.
	accountNames := []string{"supplier", "shield", "sword", "attacker", "relayer"}
	accounts := make([]AccountInfo, 0, len(accountNames))
	for _, name := range accountNames {
		sk, err := crypto.GenerateKey()
		if err != nil {
			return nil, nil, errors.Wrapf(err, "generate %s key", name)
		}
		ioAddr := sk.PublicKey().Address()
		accounts = append(accounts, AccountInfo{
			Name:               name,
			IoAddr:             ioAddr.String(),
			EthAddr:            common.BytesToAddress(ioAddr.Bytes()).Hex(),
			PrivKeyHex:         sk.HexString(),
			InitialBalanceIOTX: defaultInitialIOTX,
		})
	}

	genCfg := buildBunkerNetGenesis(opts, valKeys, accounts)
	genesisPath := filepath.Join(absOutDir, "genesis.yaml")
	if err := writeYAMLFile(genesisPath, genCfg, 0o644); err != nil {
		return nil, nil, errors.Wrap(err, "write genesis.yaml")
	}
	loadedGenesis, err := genesis.New(genesisPath)
	if err != nil {
		return nil, nil, errors.Wrap(err, "validate written genesis.yaml")
	}
	genHash := loadedGenesis.Hash()

	// Pre-allocate ports cleanly without collisions.
	p2pPorts := make([]int, opts.Validators)
	grpcPorts := make([]int, opts.Validators)
	httpPorts := make([]int, opts.Validators)
	wsPorts := make([]int, opts.Validators)
	for i := 0; i < opts.Validators; i++ {
		if opts.BaseP2PPort > 0 {
			p2pPorts[i] = opts.BaseP2PPort + i
		} else {
			p, err := freeTCPPort()
			if err != nil {
				return nil, nil, err
			}
			p2pPorts[i] = p
		}
		if opts.BaseGRPCPort > 0 {
			if i == 0 {
				grpcPorts[i] = opts.BaseGRPCPort
			}
		}
		if opts.BaseHTTPPort > 0 {
			if i == 0 {
				httpPorts[i] = opts.BaseHTTPPort
			}
		} else if i == 0 {
			p, err := freeTCPPort()
			if err != nil {
				return nil, nil, err
			}
			httpPorts[i] = p
		}
		if opts.BaseWSPort > 0 && i == 0 {
			wsPorts[i] = opts.BaseWSPort
		}
	}

	bootMasterKey := valKeys[0].HexString()
	bootPeerID, err := peerIDFromMasterKey(bootMasterKey)
	if err != nil {
		return nil, nil, errors.Wrap(err, "derive bootstrap peer ID")
	}
	bootstrapAddr := fmt.Sprintf("/ip4/127.0.0.1/tcp/%d/p2p/%s", p2pPorts[0], bootPeerID.String())

	configs := make([]config.Config, opts.Validators)
	valInfos := make([]ValidatorInfo, opts.Validators)
	for i := 0; i < opts.Validators; i++ {
		nodeDir := filepath.Join(absOutDir, fmt.Sprintf("validator-%d", i))
		dataDir := filepath.Join(nodeDir, "data")
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			return nil, nil, errors.Wrapf(err, "create validator-%d data dir", i)
		}

		pqKeyPath := filepath.Join(nodeDir, "pq_identity.key")
		pqPubHex, err := writeFreshPQIdentityKey(pqKeyPath)
		if err != nil {
			return nil, nil, errors.Wrapf(err, "validator-%d pq identity key", i)
		}

		cfg := buildValidatorConfig(opts, loadedGenesis, valKeys[i], i, dataDir, pqKeyPath, bootstrapAddr, p2pPorts[i], grpcPorts[i], httpPorts[i], wsPorts[i])
		cfgPath := filepath.Join(nodeDir, "config.yaml")
		if err := writeYAMLFile(cfgPath, toNodeConfigFile(cfg), 0o600); err != nil {
			return nil, nil, errors.Wrapf(err, "write validator-%d config.yaml", i)
		}
		if err := os.Chmod(cfgPath, 0o600); err != nil {
			return nil, nil, errors.Wrapf(err, "chmod validator-%d config.yaml", i)
		}
		// Validate round-trip with config.New and assign loaded genesis.
		validated, err := config.New([]string{cfgPath}, []string{"gateway"})
		if err != nil {
			return nil, nil, errors.Wrapf(err, "validate validator-%d config.yaml", i)
		}
		validated.Genesis = loadedGenesis
		if err := config.ValidateForkHeights(validated); err != nil {
			return nil, nil, errors.Wrapf(err, "validate validator-%d fork heights", i)
		}
		validated.Chain.MintTimeout = scaledMintTimeout(validated.Consensus.RollDPoS.FSM.AcceptBlockTTL)
		configs[i] = validated

		opAddr := valKeys[i].PublicKey().Address()
		valInfos[i] = ValidatorInfo{
			Index:               i,
			OperatorIoAddr:      opAddr.String(),
			OperatorEthAddr:     common.BytesToAddress(opAddr.Bytes()).Hex(),
			PrivKeyHex:          valKeys[i].HexString(),
			P2PPort:             p2pPorts[i],
			GRPCPort:            grpcPorts[i],
			HTTPPort:            httpPorts[i],
			WSPort:              wsPorts[i],
			PQIdentityKeyFile:   pqKeyPath,
			PQIdentityPubKeyHex: pqPubHex,
			ConfigPath:          cfgPath,
			DataDir:             dataDir,
		}
	}

	manifest := &Manifest{
		ChainID:          genesis.BunkerNetNativeChainID,
		EVMChainID:       genesis.BunkerNetEVMChainID,
		GenesisHash:      "0x" + hex.EncodeToString(genHash[:]),
		GenesisPath:      genesisPath,
		BlockInterval:    opts.BlockInterval.String(),
		BunkerNetHeight:  loadedGenesis.BunkerNetBlockHeight,
		QConStageAHeight: loadedGenesis.QConStageABlockHeight,
		QConDualHeight:   loadedGenesis.QConDualBlockHeight,
		QConPureHeight:   loadedGenesis.QConPureBlockHeight,
		BootstrapNode:    bootstrapAddr,
		Validators:       valInfos,
		FaucetAccounts:   accounts,
	}
	manifestPath := filepath.Join(absOutDir, "manifest.json")
	rawManifest, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, nil, errors.Wrap(err, "marshal manifest.json")
	}
	if err := os.WriteFile(manifestPath, append(rawManifest, '\n'), 0o600); err != nil {
		return nil, nil, errors.Wrap(err, "write manifest.json")
	}
	if err := os.Chmod(manifestPath, 0o600); err != nil {
		return nil, nil, errors.Wrap(err, "chmod manifest.json")
	}
	return manifest, configs, nil
}

// EnsureOrLoadNetwork loads an existing initialized BunkerNet data directory
// cleanly without overwriting validator/PQ identities, or generates a fresh one.
func EnsureOrLoadNetwork(opts NetworkOptions) (*Manifest, []config.Config, error) {
	if opts.OutDir == "" {
		return nil, nil, errors.New("out-dir must not be empty")
	}
	absOutDir, err := filepath.Abs(opts.OutDir)
	if err != nil {
		return nil, nil, errors.Wrap(err, "resolve out-dir")
	}
	manifestPath := filepath.Join(absOutDir, "manifest.json")
	genesisPath := filepath.Join(absOutDir, "genesis.yaml")
	val0Dir := filepath.Join(absOutDir, "validator-0")

	_, mErr := os.Stat(manifestPath)
	_, gErr := os.Stat(genesisPath)
	_, vErr := os.Stat(val0Dir)
	hasManifest := mErr == nil
	hasGenesis := gErr == nil
	hasVal0 := vErr == nil

	if hasManifest && hasGenesis {
		manifest, cfgs, err := LoadNetwork(absOutDir)
		if err != nil {
			return nil, nil, err
		}
		if opts.Validators > 0 && len(manifest.Validators) != opts.Validators {
			return nil, nil, errors.Errorf(
				"existing network in %s has %d validators, requested %d; use a fresh --data-dir",
				absOutDir, len(manifest.Validators), opts.Validators,
			)
		}
		return manifest, cfgs, nil
	}
	if hasManifest || hasGenesis || hasVal0 {
		return nil, nil, errors.Errorf(
			"directory %s already contains partial BunkerNet state; refusing to overwrite existing credentials",
			absOutDir,
		)
	}
	return GenerateNetwork(opts)
}

// LoadNetwork reloads an already-generated BunkerNet network directory while
// preserving existing genesis, validator secp256k1 keys, PQ identities, and DBs.
func LoadNetwork(outDir string) (*Manifest, []config.Config, error) {
	absOutDir, err := filepath.Abs(outDir)
	if err != nil {
		return nil, nil, errors.Wrap(err, "resolve out-dir")
	}
	manifestPath := filepath.Join(absOutDir, "manifest.json")
	rawManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, nil, errors.Wrap(err, "read manifest.json")
	}
	if err := os.Chmod(manifestPath, 0o600); err != nil {
		return nil, nil, errors.Wrap(err, "chmod manifest.json")
	}
	var manifest Manifest
	if err := json.Unmarshal(rawManifest, &manifest); err != nil {
		return nil, nil, errors.Wrap(err, "parse manifest.json")
	}
	if len(manifest.Validators) == 0 {
		return nil, nil, errors.New("manifest.json contains no validators")
	}

	genesisPath := filepath.Join(absOutDir, "genesis.yaml")
	loadedGenesis, err := genesis.New(genesisPath)
	if err != nil {
		return nil, nil, errors.Wrap(err, "load genesis.yaml")
	}

	cfgs := make([]config.Config, len(manifest.Validators))
	for i, val := range manifest.Validators {
		cfgPath := val.ConfigPath
		if cfgPath == "" {
			cfgPath = filepath.Join(absOutDir, fmt.Sprintf("validator-%d", i), "config.yaml")
		}
		if err := os.Chmod(cfgPath, 0o600); err != nil {
			return nil, nil, errors.Wrapf(err, "chmod validator-%d config.yaml", i)
		}
		if val.PQIdentityKeyFile != "" {
			if err := os.Chmod(val.PQIdentityKeyFile, 0o600); err != nil {
				return nil, nil, errors.Wrapf(err, "chmod validator-%d pq_identity.key", i)
			}
		}
		validated, err := config.New([]string{cfgPath}, []string{"gateway"})
		if err != nil {
			return nil, nil, errors.Wrapf(err, "load validator-%d config.yaml", i)
		}
		validated.Genesis = loadedGenesis
		if err := config.ValidateForkHeights(validated); err != nil {
			return nil, nil, errors.Wrapf(err, "validate validator-%d fork heights", i)
		}
		validated.Chain.MintTimeout = scaledMintTimeout(validated.Consensus.RollDPoS.FSM.AcceptBlockTTL)
		cfgs[i] = validated
	}
	return &manifest, cfgs, nil
}

func buildBunkerNetGenesis(opts NetworkOptions, valKeys []crypto.PrivateKey, accounts []AccountInfo) genesis.Genesis {
	g := genesis.TestDefault()
	g.Timestamp = opts.GenesisTimestamp
	g.BlockGasLimit = 100_000_000
	g.TsunamiBlockGasLimit = 100_000_000
	g.WakeBlockGasLimit = 100_000_000
	g.ActionGasLimit = 80_000_000
	g.BlockInterval = opts.BlockInterval
	g.NumSubEpochs = 1
	g.DardanellesNumSubEpochs = 2
	g.WakeNumSubEpochs = 4
	g.NumDelegates = uint64(len(valKeys))
	g.NumCandidateDelegates = uint64(len(valKeys))
	g.TimeBasedRotation = true

	// Activate all modern EVM & BunkerNet features from block 1, disabling KZG/blobs from block 1.
	g.PacificBlockHeight = 1
	g.AleutianBlockHeight = 1
	g.BeringBlockHeight = 1
	g.CookBlockHeight = 1
	g.DardanellesBlockHeight = 1
	g.DaytonaBlockHeight = 1
	g.EasterBlockHeight = 1
	g.FbkMigrationBlockHeight = 1
	g.FairbankBlockHeight = 1
	g.GreenlandBlockHeight = 1
	g.HawaiiBlockHeight = 1
	g.IcelandBlockHeight = 1
	g.JutlandBlockHeight = 1
	g.KamchatkaBlockHeight = 1
	g.LordHoweBlockHeight = 1
	g.MidwayBlockHeight = 1
	g.NewfoundlandBlockHeight = 1
	g.OkhotskBlockHeight = 1
	g.PalauBlockHeight = 1
	g.QuebecBlockHeight = 1
	g.RedseaBlockHeight = 1
	g.SumatraBlockHeight = 1
	g.TsunamiBlockHeight = 1
	g.UpernavikBlockHeight = 1
	g.VanuatuBlockHeight = 1
	g.WakeBlockHeight = 1
	g.XinguBlockHeight = 1
	g.XinguBetaBlockHeight = 1
	g.YapBlockHeight = 1
	g.YapBetaBlockHeight = 1
	g.ZanzibarBlockHeight = math.MaxUint64
	g.ZanzibarBetaBlockHeight = math.MaxUint64
	g.ZanzibarGammaBlockHeight = math.MaxUint64
	g.PersistStakingPatchBlock = math.MaxUint64
	g.FixAliasForNonStopHeight = math.MaxUint64

	// BunkerNet & IIP-66 schedule.
	g.ToBeEnabledBlockHeight = 1
	g.BunkerNetBlockHeight = 1
	g.QConStageABlockHeight = 1
	g.QConDualBlockHeight = opts.QConDualHeight
	g.QConPureBlockHeight = opts.QConPureHeight

	g.PollMode = "lifeLong"
	g.EnableGravityChainVoting = false
	g.Delegates = nil
	g.InitBalanceMap = map[string]string{}

	balanceStr := unit.ConvertIotxToRau(defaultInitialIOTX).String()
	for _, sk := range valKeys {
		addr := sk.PublicKey().Address().String()
		g.InitBalanceMap[addr] = balanceStr
		g.Delegates = append(g.Delegates, genesis.Delegate{
			OperatorAddrStr: addr,
			RewardAddrStr:   addr,
			VotesStr:        balanceStr,
		})
	}
	for _, acc := range accounts {
		g.InitBalanceMap[acc.IoAddr] = balanceStr
	}
	return g
}

func buildValidatorConfig(
	opts NetworkOptions,
	g genesis.Genesis,
	valKey crypto.PrivateKey,
	index int,
	dataDir, pqKeyPath, bootstrapAddr string,
	p2pPort, grpcPort, httpPort, wsPort int,
) config.Config {
	cfg := config.Default
	cfg.Genesis = g
	cfg.Plugins[config.GatewayPlugin] = true

	cfg.Chain.ID = genesis.BunkerNetNativeChainID
	cfg.Chain.EVMNetworkID = genesis.BunkerNetEVMChainID
	cfg.Chain.ProducerPrivKey = valKey.HexString()
	cfg.Chain.EnableAsyncIndexWrite = false
	cfg.Chain.EnableStakingIndexer = false
	cfg.Chain.TrieDBPatchFile = ""
	cfg.Chain.ChainDBPath = filepath.Join(dataDir, "chain.db")
	cfg.Chain.TrieDBPath = filepath.Join(dataDir, "trie.db")
	cfg.Chain.IndexDBPath = filepath.Join(dataDir, "index.db")
	cfg.Chain.BloomfilterIndexDBPath = filepath.Join(dataDir, "bloomfilter.index.db")
	cfg.Chain.CandidateIndexDBPath = filepath.Join(dataDir, "candidate.index.db")
	cfg.Chain.StakingIndexDBPath = filepath.Join(dataDir, "staking.index.db")
	cfg.Chain.ContractStakingIndexDBPath = filepath.Join(dataDir, "contractstaking.index.db")
	cfg.Chain.BlobStoreDBPath = filepath.Join(dataDir, "blob.db")
	cfg.Chain.GravityChainDB.DbPath = filepath.Join(dataDir, "poll.db")
	cfg.Chain.StakingPatchDir = dataDir

	cfg.ActPool.MinGasPriceStr = fmt.Sprintf("%d", opts.MinGasPrice)
	cfg.ActPool.MaxGasLimitPerPool = 500_000_000
	cfg.ActPool.Store = &actpool.StoreConfig{
		Datadir: filepath.Join(dataDir, "actpool.cache"),
	}

	cfg.Network.Host = "127.0.0.1"
	cfg.Network.Port = p2pPort
	cfg.Network.MasterKey = valKey.HexString()
	cfg.Network.EnablePQTLS = true
	cfg.Network.StrictPQTLS = true
	cfg.Network.PQIdentityKeyFile = pqKeyPath
	cfg.Network.ReconnectInterval = 2 * time.Second
	if index == 0 {
		cfg.Network.BootstrapNodes = []string{}
	} else {
		cfg.Network.BootstrapNodes = []string{bootstrapAddr}
	}

	cfg.Consensus.Scheme = config.RollDPoSScheme
	cfg.Consensus.RollDPoS.ConsensusDBPath = filepath.Join(dataDir, "consensus.db")
	cfg.Consensus.RollDPoS.EnforceRoundLock = true
	cfg.Consensus.RollDPoS.QConAutoSynchronize = true
	cfg.Consensus.RollDPoS.QConKeyFiles = []string{}

	scaleFSMTimings(&cfg, opts.BlockInterval)

	cfg.API.GRPCPort = grpcPort
	cfg.API.HTTPPort = httpPort
	cfg.API.WebSocketPort = wsPort
	cfg.API.GasStation.DefaultGas = uint64(opts.MinGasPrice)

	cfg.System.Active = true
	cfg.System.HTTPStatsPort = 0
	cfg.System.HTTPAdminPort = 0
	cfg.System.SystemLogDBPath = filepath.Join(dataDir, "systemlog.db")

	cfg.Log.Zap = nil
	cfg.Log.StderrRedirectFile = nil
	cfg.Log.RedirectStdLog = false
	cfg.SubLogs = map[string]log.GlobalConfig{}

	return cfg
}

func scaledMintTimeout(acceptBlockTTL time.Duration) time.Duration {
	t := acceptBlockTTL * 55 / 100
	if t < 200*time.Millisecond {
		t = 200 * time.Millisecond
	}
	if t > 2*time.Second {
		t = 2 * time.Second
	}
	return t
}

func scaleFSMTimings(cfg *config.Config, interval time.Duration) {
	acceptBlock := interval * 40 / 100
	acceptProposal := interval * 28 / 100
	acceptLock := interval * 16 / 100
	commit := interval - acceptBlock - acceptProposal - acceptLock
	unmatched := max(200*time.Millisecond, interval*60/100)
	unmatchedTick := max(25*time.Millisecond, min(100*time.Millisecond, interval/10))
	overtime := max(150*time.Millisecond, interval/2)
	delay := max(200*time.Millisecond, interval)

	cfg.Chain.MintTimeout = scaledMintTimeout(acceptBlock)
	cfg.Consensus.RollDPoS.ToleratedOvertime = overtime
	cfg.Consensus.RollDPoS.Delay = delay
	cfg.Consensus.RollDPoS.FSM = consensusfsm.ConsensusTiming{
		EventChanSize:                10000,
		UnmatchedEventTTL:            unmatched,
		UnmatchedEventInterval:       unmatchedTick,
		AcceptBlockTTL:               acceptBlock,
		AcceptProposalEndorsementTTL: acceptProposal,
		AcceptLockEndorsementTTL:     acceptLock,
		CommitTTL:                    commit,
	}
	cfg.DardanellesUpgrade = consensusfsm.DardanellesUpgrade{
		UnmatchedEventTTL:            unmatched,
		UnmatchedEventInterval:       unmatchedTick,
		AcceptBlockTTL:               acceptBlock,
		AcceptProposalEndorsementTTL: acceptProposal,
		AcceptLockEndorsementTTL:     acceptLock,
		CommitTTL:                    commit,
		BlockInterval:                interval,
		Delay:                        delay,
	}
	cfg.WakeUpgrade = consensusfsm.WakeUpgrade{
		UnmatchedEventTTL:            unmatched,
		UnmatchedEventInterval:       unmatchedTick,
		AcceptBlockTTL:               acceptBlock,
		AcceptProposalEndorsementTTL: acceptProposal,
		AcceptLockEndorsementTTL:     acceptLock,
		CommitTTL:                    commit,
		BlockInterval:                interval,
	}
}

// nodeConfigFile avoids serializing Config.Plugins (whose struct tag in config/config.go
// is misspelled `ymal:"plugins"`) and omits Genesis since genesis.yaml is stored separately.
type nodeConfigFile struct {
	Network            any `yaml:"network"`
	Chain              any `yaml:"chain"`
	ActPool            any `yaml:"actPool"`
	Consensus          any `yaml:"consensus"`
	DardanellesUpgrade any `yaml:"dardanellesUpgrade"`
	WakeUpgrade        any `yaml:"wakeUpgrade"`
	BlockSync          any `yaml:"blockSync"`
	Dispatcher         any `yaml:"dispatcher"`
	API                any `yaml:"api"`
	System             any `yaml:"system"`
	DB                 any `yaml:"db"`
	Indexer            any `yaml:"indexer"`
	Log                any `yaml:"log"`
}

func toNodeConfigFile(cfg config.Config) nodeConfigFile {
	return nodeConfigFile{
		Network:            cfg.Network,
		Chain:              cfg.Chain,
		ActPool:            cfg.ActPool,
		Consensus:          cfg.Consensus,
		DardanellesUpgrade: cfg.DardanellesUpgrade,
		WakeUpgrade:        cfg.WakeUpgrade,
		BlockSync:          cfg.BlockSync,
		Dispatcher:         cfg.Dispatcher,
		API:                cfg.API,
		System:             cfg.System,
		DB:                 cfg.DB,
		Indexer:            cfg.Indexer,
		Log:                cfg.Log,
	}
}

func writeYAMLFile(path string, v any, mode os.FileMode) error {
	raw, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, mode)
}

func writeFreshPQIdentityKey(path string) (string, error) {
	seedLen := signer.SeedSize(pqcrypto.AlgSLHDSA192s)
	seeds := make([]byte, seedLen)
	if _, err := rand.Read(seeds); err != nil {
		return "", err
	}
	defer clear(seeds)

	sk, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, seeds)
	if err != nil {
		return "", err
	}
	pubHex := hex.EncodeToString(sk.PublicKey().Bytes())

	encoded := hex.EncodeToString(seeds) + "\n"
	if err := os.WriteFile(path, []byte(encoded), 0o600); err != nil {
		return "", err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return "", err
	}
	return pubHex, nil
}

// peerIDFromMasterKey mirrors go-p2p's deterministic Ed25519 identity derivation.
func peerIDFromMasterKey(masterKey string) (peer.ID, error) {
	sum := sha1.Sum([]byte(masterKey))
	seedBytes := sum[12:]
	seedBytes[0] = 0
	seed := int64(binary.BigEndian.Uint64(seedBytes))
	r := mrand.New(mrand.NewSource(seed))
	_, pub, err := libp2pcrypto.GenerateKeyPairWithReader(libp2pcrypto.Ed25519, 2048, r)
	if err != nil {
		return "", err
	}
	return peer.IDFromPublicKey(pub)
}

func freeTCPPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// Unused helper check to ensure address package is exercised if needed.
func mustIoAddrFromHex(hexAddr string) address.Address {
	a, err := address.FromHex(strings.TrimSpace(hexAddr))
	if err != nil {
		panic(err)
	}
	return a
}

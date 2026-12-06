// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	mrand "math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	libp2pcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/pkg/errors"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"gopkg.in/yaml.v2"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
)

const (
	numValidators  = 24
	numInjectors   = 48
	chainID        = uint32(1)
	evmNetworkID   = uint32(4689)
	baseP2PPort    = 24000
	baseGRPCPort   = 25000
	baseWeb3Port   = 26000
	baseWSPort     = 27000
	baseStatsPort  = 28000
	selfStakeRau   = "2000000000000000000000000"
	initBalanceRau = "100000000000000000000000000"
	scoreThreshold = "1000000000000000000000000"
	gasPriceRau    = 1000000000000 // 1 Qev
)

type validatorAccount struct {
	Index           int
	Name            string
	PrivKey         crypto.PrivateKey
	Addr            address.Address
	CandID          [20]byte
	PeerID          string
	Host            string
	P2PPort         int
	GRPCPort        int
	Web3Port        int
	WSPort          int
	StatsPort       int
	Dir             string
	ConfigPath      string
	PQTLSKeyPath    string
	QConKeyPath     string
	CandGuardKeyDir string
	ConsensusDBPath string
	LogPath         string

	RootSK    *signer.PrivateKey
	SubRootSK *signer.PrivateKey
	QConCert  []byte

	SSHUser          string
	SSHHost          string
	SSHKey           string
	KnownHostsPath   string
	StrictKnownHosts bool
	RemoteConfigPath string
	RemoteDataDir    string
	ServiceName      string

	mu            sync.Mutex
	stopped       bool
	remoteStarted bool
	cmd           *exec.Cmd
	done          chan struct{}
	conn          *grpc.ClientConn
	client        iotexapi.APIServiceClient
}

type injectorAccount struct {
	Index   int
	PrivKey crypto.PrivateKey
	Addr    address.Address
}

type remoteHostEntry struct {
	Index       int    `json:"index"`
	Host        string `json:"host"`
	P2PPort     int    `json:"p2pPort"`
	GRPCPort    int    `json:"grpcPort"`
	Web3Port    int    `json:"web3Port"`
	SSHUser     string `json:"sshUser,omitempty"`
	SSHHost     string `json:"sshHost,omitempty"`
	SSHKey      string `json:"sshKey,omitempty"`
	ConfigPath  string `json:"configPath,omitempty"`
	DataDir     string `json:"dataDir,omitempty"`
	ServiceName string `json:"serviceName,omitempty"`
}

type cluster struct {
	repoRoot         string
	workDir          string
	serverBin        string
	ioctlBin         string
	genesisPath      string
	genesisCfg       genesis.Genesis
	genesisHash      [32]byte
	remoteMode       bool
	sshKnownHosts    string
	strictKnownHosts bool
	sshPinMu         sync.Mutex
	sshPinned        map[string]bool
	receiptRR        atomic.Uint64

	stageAHeight uint64
	dualHeight   uint64
	pureHeight   uint64

	validators []*validatorAccount
	injectors  []*injectorAccount
}

func resolveSSHConfig(workDir, sshKnownHosts string) (string, bool, error) {
	if sshKnownHosts != "" {
		absPath, err := filepath.Abs(sshKnownHosts)
		if err != nil {
			return "", false, errors.Wrap(err, "resolve --ssh-known-hosts")
		}
		info, err := os.Stat(absPath)
		if err != nil {
			return "", false, errors.Wrapf(err, "stat --ssh-known-hosts %s", absPath)
		}
		if info.IsDir() {
			return "", false, fmt.Errorf("--ssh-known-hosts %s is a directory", absPath)
		}
		return absPath, true, nil
	}
	kh := filepath.Join(workDir, "known_hosts")
	f, err := os.OpenFile(kh, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return "", false, errors.Wrapf(err, "create known_hosts %s", kh)
	}
	if err := f.Close(); err != nil {
		return "", false, err
	}
	if err := os.Chmod(kh, 0o600); err != nil {
		return "", false, err
	}
	return kh, false, nil
}

func newCluster(repoRoot, workDir, serverBin, ioctlBin, hostsFile, sshKnownHosts string, stageA, dual, pure uint64) (*cluster, error) {
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(workDir, 0o700); err != nil {
		return nil, err
	}
	khPath, strictKH, err := resolveSSHConfig(workDir, sshKnownHosts)
	if err != nil {
		return nil, err
	}
	c := &cluster{
		repoRoot:         repoRoot,
		workDir:          workDir,
		serverBin:        serverBin,
		ioctlBin:         ioctlBin,
		genesisPath:      filepath.Join(workDir, "genesis.yaml"),
		sshKnownHosts:    khPath,
		strictKnownHosts: strictKH,
		sshPinned:        make(map[string]bool),
		stageAHeight:     stageA,
		dualHeight:       dual,
		pureHeight:       pure,
	}

	var remoteHosts map[int]remoteHostEntry
	if hostsFile != "" {
		entries, err := loadRemoteHosts(hostsFile)
		if err != nil {
			return nil, err
		}
		if len(entries) != numValidators {
			return nil, fmt.Errorf("hosts file must contain %d entries, got %d", numValidators, len(entries))
		}
		c.remoteMode = true
		remoteHosts = make(map[int]remoteHostEntry, numValidators)
		for _, e := range entries {
			remoteHosts[e.Index] = e
		}
	}

	c.validators = make([]*validatorAccount, numValidators)
	for i := 0; i < numValidators; i++ {
		sk, err := crypto.GenerateKey()
		if err != nil {
			return nil, err
		}
		addr := sk.PublicKey().Address()
		var cid [20]byte
		copy(cid[:], addr.Bytes())
		pid, err := peerIDFromMasterKey(sk.HexString())
		if err != nil {
			return nil, err
		}
		vdir := filepath.Join(workDir, fmt.Sprintf("val-%02d", i))
		if err := os.MkdirAll(vdir, 0o700); err != nil {
			return nil, err
		}
		if err := os.Chmod(vdir, 0o700); err != nil {
			return nil, err
		}
		candGuardDir := filepath.Join(vdir, "candguard-keys")
		if err := os.MkdirAll(candGuardDir, 0o700); err != nil {
			return nil, err
		}
		if err := os.Chmod(candGuardDir, 0o700); err != nil {
			return nil, err
		}
		v := &validatorAccount{
			Index:            i,
			Name:             fmt.Sprintf("val%02d", i),
			PrivKey:          sk,
			Addr:             addr,
			CandID:           cid,
			PeerID:           pid,
			Host:             "127.0.0.1",
			P2PPort:          baseP2PPort + i,
			GRPCPort:         baseGRPCPort + i,
			Web3Port:         baseWeb3Port + i,
			WSPort:           baseWSPort + i,
			StatsPort:        baseStatsPort + i,
			Dir:              vdir,
			ConfigPath:       filepath.Join(vdir, "config.yaml"),
			PQTLSKeyPath:     filepath.Join(vdir, "pq-p2p-key.hex"),
			QConKeyPath:      filepath.Join(vdir, "qcon-key.json"),
			CandGuardKeyDir:  candGuardDir,
			ConsensusDBPath:  filepath.Join(vdir, "consensus.db"),
			LogPath:          filepath.Join(vdir, "server.log"),
			KnownHostsPath:   c.sshKnownHosts,
			StrictKnownHosts: c.strictKnownHosts,
			ServiceName:      "iotex-server",
		}
		if rh, ok := remoteHosts[i]; ok {
			v.Host = rh.Host
			if rh.P2PPort > 0 {
				v.P2PPort = rh.P2PPort
			}
			if rh.GRPCPort > 0 {
				v.GRPCPort = rh.GRPCPort
			}
			if rh.Web3Port > 0 {
				v.Web3Port = rh.Web3Port
			}
			v.SSHUser = rh.SSHUser
			v.SSHHost = rh.SSHHost
			v.SSHKey = rh.SSHKey
			if rh.ConfigPath != "" {
				v.RemoteConfigPath = rh.ConfigPath
			} else {
				v.RemoteConfigPath = "/opt/iotex/config.yaml"
			}
			if rh.DataDir != "" {
				v.RemoteDataDir = rh.DataDir
			} else {
				v.RemoteDataDir = "/opt/iotex/data"
			}
			v.ConsensusDBPath = filepath.Join(v.RemoteDataDir, "consensus.db")
			if rh.ServiceName != "" {
				v.ServiceName = rh.ServiceName
			}
		}
		if err := generatePQTLSIdentityFile(v.PQTLSKeyPath); err != nil {
			return nil, err
		}
		c.validators[i] = v
	}

	c.injectors = make([]*injectorAccount, numInjectors)
	for i := 0; i < numInjectors; i++ {
		sk, err := crypto.GenerateKey()
		if err != nil {
			return nil, err
		}
		c.injectors[i] = &injectorAccount{
			Index:   i,
			PrivKey: sk,
			Addr:    sk.PublicKey().Address(),
		}
	}

	return c, nil
}

func loadRemoteHosts(path string) ([]remoteHostEntry, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []remoteHostEntry
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func ensureBinaries(ctx context.Context, repoRoot, serverBin, ioctlBin, workDir string) (string, string, error) {
	if serverBin == "" {
		serverBin = filepath.Join(workDir, "bin", "iotex-server")
		if err := os.MkdirAll(filepath.Dir(serverBin), 0o755); err != nil {
			return "", "", err
		}
		fmt.Printf("Building iotex-server -> %s ...\n", serverBin)
		cmd := exec.CommandContext(ctx, "go", "build", "-o", serverBin, "./server")
		cmd.Dir = repoRoot
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return "", "", errors.Wrap(err, "build iotex-server")
		}
	}
	if ioctlBin == "" {
		ioctlBin = filepath.Join(workDir, "bin", "ioctl")
		if err := os.MkdirAll(filepath.Dir(ioctlBin), 0o755); err != nil {
			return "", "", err
		}
		fmt.Printf("Building ioctl -> %s ...\n", ioctlBin)
		cmd := exec.CommandContext(ctx, "go", "build", "-o", ioctlBin, "./tools/ioctl")
		cmd.Dir = repoRoot
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return "", "", errors.Wrap(err, "build ioctl")
		}
	}
	return serverBin, ioctlBin, nil
}

func peerIDFromMasterKey(masterKey string) (string, error) {
	sum := sha1.Sum([]byte(masterKey))
	seedBytes := sum[12:]
	seedBytes[0] = 0
	seed := int64(binary.BigEndian.Uint64(seedBytes))
	r := mrand.New(mrand.NewSource(seed))
	_, pub, err := libp2pcrypto.GenerateKeyPairWithReader(libp2pcrypto.Ed25519, 2048, r)
	if err != nil {
		return "", err
	}
	id, err := peer.IDFromPublicKey(pub)
	if err != nil {
		return "", err
	}
	return id.String(), nil
}

func writePrivateFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return os.Chmod(path, 0o600)
}

func generatePQTLSIdentityFile(path string) error {
	seedLen := signer.SeedSize(pqcrypto.AlgSLHDSA192s)
	seeds := make([]byte, seedLen)
	defer clear(seeds)
	if _, err := io.ReadFull(rand.Reader, seeds); err != nil {
		return err
	}
	return writePrivateFile(path, []byte(hex.EncodeToString(seeds)+"\n"))
}

func (c *cluster) writeGenesisAndConfigs() error {
	initBalances := make(map[string]string, numValidators+numInjectors)
	bootCands := make([]map[string]any, numValidators)
	for i, v := range c.validators {
		addrStr := v.Addr.String()
		initBalances[addrStr] = initBalanceRau
		bootCands[i] = map[string]any{
			"ownerAddress":      addrStr,
			"operatorAddress":   addrStr,
			"rewardAddress":     addrStr,
			"name":              v.Name,
			"selfStakingTokens": selfStakeRau,
		}
	}
	for _, inj := range c.injectors {
		initBalances[inj.Addr.String()] = initBalanceRau
	}

	genTS := time.Now().Add(4*time.Minute + 5*time.Second).Unix()
	genMap := map[string]any{
		"blockchain": map[string]any{
			"timestamp":                genTS,
			"blockInterval":            "3s",
			"numSubEpochs":             1,
			"dardanellesNumSubEpochs":  1,
			"wakeNumSubEpochs":         1,
			"numDelegates":             numValidators,
			"numCandidateDelegates":    numValidators,
			"timeBasedRotation":        true,
			"pacificHeight":            1,
			"aleutianHeight":           1,
			"beringHeight":             1,
			"cookHeight":               1,
			"dardanellesHeight":        1,
			"daytonaBlockHeight":       1,
			"easterHeight":             1,
			"fbkMigrationHeight":       1,
			"fairbankHeight":           1,
			"greenlandHeight":          1,
			"hawaiiHeight":             1,
			"icelandHeight":            1,
			"jutlandHeight":            1,
			"kamchatkaHeight":          1,
			"lordHoweHeight":           1,
			"midwayHeight":             1,
			"newfoundlandHeight":       1,
			"okhotskHeight":            1,
			"palauHeight":              1,
			"quebecHeight":             1,
			"redseaHeight":             1,
			"sumatraHeight":            1,
			"tsunamiHeight":            1,
			"upernavikHeight":          1,
			"vanuatuHeight":            1,
			"wakeHeight":               1,
			"xinguHeight":              1,
			"xinguBetaHeight":          1,
			"yapHeight":                1,
			"yapBetaHeight":            1,
			"zanzibarHeight":           1,
			"zanzibarBetaHeight":       1,
			"zanzibarGammaHeight":      1,
			"bunkerNetHeight":          1,
			"toBeEnabledHeight":        c.stageAHeight,
			"qConStageAHeight":         c.stageAHeight,
			"qConDualHeight":           c.dualHeight,
			"qConPureHeight":           c.pureHeight,
			"persistStakingPatchBlock": ^uint64(0),
			"fixAliasForNonStopHeight": ^uint64(0),
		},
		"account": map[string]any{
			"initBalances": initBalances,
		},
		"poll": map[string]any{
			"pollMode":                 "native",
			"enableGravityChainVoting": false,
			"scoreThreshold":           scoreThreshold,
			"voteThreshold":            "100000000000000000000",
			"selfStakingThreshold":     "1200000000000000000000000",
		},
		"rewarding": map[string]any{
			"epochsPerRewardEra": 2,
		},
		"staking": map[string]any{
			"bootstrapCandidates": bootCands,
		},
	}

	genYAML, err := yaml.Marshal(genMap)
	if err != nil {
		return err
	}
	if err := writePrivateFile(c.genesisPath, genYAML); err != nil {
		return err
	}
	gCfg, err := genesis.New(c.genesisPath)
	if err != nil {
		return errors.Wrap(err, "validate generated genesis.yaml")
	}
	c.genesisCfg = gCfg
	c.genesisHash = gCfg.Hash()

	for _, v := range c.validators {
		if err := c.writeValidatorConfig(v, false, v.Index > 0); err != nil {
			return err
		}
	}
	return nil
}

func (c *cluster) writeValidatorConfig(v *validatorAccount, withQConKey bool, connectOthers bool) error {
	var boot []string
	if connectOthers {
		addBoot := func(idx int) {
			if idx == v.Index || idx < 0 || idx >= numValidators {
				return
			}
			bv := c.validators[idx]
			addr := fmt.Sprintf("/ip4/%s/tcp/%d/p2p/%s", bv.Host, bv.P2PPort, bv.PeerID)
			for _, existing := range boot {
				if existing == addr {
					return
				}
			}
			boot = append(boot, addr)
		}
		if withQConKey {
			// Connect across 3 cross-wave hubs so every validator maintains a
			// connected mesh across wave restarts while leaving 20+ peers for blocksync.
			for _, target := range []int{
				(v.Index + 6) % numValidators,
				(v.Index + 12) % numValidators,
				(v.Index + 18) % numValidators,
			} {
				addBoot(target)
			}
		} else if v.Index > 0 {
			addBoot(0)
			if v.Index >= 3 {
				addBoot(1)
				addBoot(2)
				addBoot(v.Index - 3)
			}
		}
	}
	qconKeyFile := ""
	if withQConKey {
		qconKeyFile = v.QConKeyPath
		if c.remoteMode {
			qconKeyFile = filepath.Join(filepath.Dir(v.RemoteConfigPath), "qcon-key.json")
		}
	}
	dataDir := v.Dir
	pqTLSKeyFile := v.PQTLSKeyPath
	consensusDBFile := v.ConsensusDBPath
	if c.remoteMode {
		dataDir = v.RemoteDataDir
		pqTLSKeyFile = filepath.Join(filepath.Dir(v.RemoteConfigPath), "pq-p2p-key.hex")
	}
	fsmTiming := map[string]any{
		"eventChanSize":                100000,
		"unmatchedEventTTL":            "4s",
		"unmatchedEventInterval":       "50ms",
		"acceptBlockTTL":               "1700ms",
		"acceptProposalEndorsementTTL": "450ms",
		"acceptLockEndorsementTTL":     "400ms",
		"commitTTL":                    "450ms",
	}
	cfgMap := map[string]any{
		"network": map[string]any{
			"host":              v.Host,
			"port":              v.P2PPort,
			"externalHost":      v.Host,
			"externalPort":      v.P2PPort,
			"bootstrapNodes":    boot,
			"masterKey":         v.PrivKey.HexString(),
			"maxPeers":          40,
			"reconnectInterval": "10s",
			"enableRateLimit":   false,
			"enablePQTLS":       true,
			"strictPQTLS":       true,
			"pqIdentityKeyFile": pqTLSKeyFile,
		},
		"chain": map[string]any{
			"id":                         chainID,
			"evmNetworkID":               evmNetworkID,
			"producerPrivKey":            v.PrivKey.HexString(),
			"enableAsyncIndexWrite":      false,
			"chainDBPath":                filepath.Join(dataDir, "chain.db"),
			"trieDBPath":                 filepath.Join(dataDir, "trie.db"),
			"trieDBPatchFile":            "",
			"indexDBPath":                filepath.Join(dataDir, "index.db"),
			"bloomfilterIndexDBPath":     filepath.Join(dataDir, "bloomfilter.index.db"),
			"candidateIndexDBPath":       filepath.Join(dataDir, "candidate.index.db"),
			"stakingIndexDBPath":         filepath.Join(dataDir, "staking.index.db"),
			"sgdIndexDBPath":             filepath.Join(dataDir, "sgd.index.db"),
			"contractStakingIndexDBPath": filepath.Join(dataDir, "contractstaking.index.db"),
			"blobStoreDBPath":            filepath.Join(dataDir, "blob.db"),
			"stakingPatchDir":            dataDir,
		},
		"actPool": map[string]any{
			"minGasPrice": fmt.Sprintf("%d", gasPriceRau),
			"store": map[string]any{
				"datadir": filepath.Join(dataDir, "actpool.cache"),
			},
		},
		"consensus": map[string]any{
			"scheme": "ROLLDPOS",
			"rollDPoS": map[string]any{
				"consensusDBPath":     consensusDBFile,
				"qConKeyFile":         qconKeyFile,
				"qConAutoSynchronize": false,
				"toleratedOvertime":   "750ms",
				"delay":               "3s",
				"fsm":                 fsmTiming,
			},
		},
		"dardanellesUpgrade": map[string]any{
			"blockInterval":                "3s",
			"delay":                        "3s",
			"unmatchedEventTTL":            "4s",
			"unmatchedEventInterval":       "50ms",
			"acceptBlockTTL":               "1700ms",
			"acceptProposalEndorsementTTL": "450ms",
			"acceptLockEndorsementTTL":     "400ms",
			"commitTTL":                    "450ms",
		},
		"wakeUpgrade": map[string]any{
			"blockInterval":                "3s",
			"unmatchedEventTTL":            "4s",
			"unmatchedEventInterval":       "50ms",
			"acceptBlockTTL":               "1700ms",
			"acceptProposalEndorsementTTL": "450ms",
			"acceptLockEndorsementTTL":     "400ms",
			"commitTTL":                    "450ms",
		},
		"api": map[string]any{
			"port":            v.GRPCPort,
			"web3port":        v.Web3Port,
			"webSocketPort":   v.WSPort,
			"readyDuration":   "500ms",
			"rangeQueryLimit": 2000,
		},
		"system": map[string]any{
			"active":          true,
			"httpStatsPort":   v.StatsPort,
			"httpAdminPort":   0,
			"systemLogDBPath": filepath.Join(dataDir, "systemlog.db"),
		},
		"log": map[string]any{
			"zap": map[string]any{
				"level":    "warn",
				"encoding": "console",
			},
		},
		"subLogs": map[string]any{
			"consensus": map[string]any{
				"zap": map[string]any{
					"level":    "info",
					"encoding": "console",
				},
			},
		},
	}

	raw, err := yaml.Marshal(cfgMap)
	if err != nil {
		return err
	}
	return writePrivateFile(v.ConfigPath, raw)
}

func (v *validatorAccount) sshTarget() string {
	if v.SSHUser != "" {
		return v.SSHUser + "@" + v.SSHHost
	}
	return v.SSHHost
}

func (v *validatorAccount) sshArgs() []string {
	mode := "accept-new"
	if v.StrictKnownHosts {
		mode = "yes"
	}
	args := []string{
		"-o", "StrictHostKeyChecking=" + mode,
	}
	if v.KnownHostsPath != "" {
		args = append(args, "-o", "UserKnownHostsFile="+v.KnownHostsPath)
	}
	if v.SSHKey != "" {
		args = append(args, "-i", v.SSHKey)
	}
	return args
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (c *cluster) ensureSSHHostPinned(ctx context.Context, v *validatorAccount) error {
	if v.StrictKnownHosts || v.SSHHost == "" {
		return nil
	}
	target := v.sshTarget()
	c.sshPinMu.Lock()
	defer c.sshPinMu.Unlock()
	if c.sshPinned[target] {
		return nil
	}
	pinCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	args := append(v.sshArgs(), target, "true")
	cmd := exec.CommandContext(pinCtx, "ssh", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("pin ssh host key for val-%02d (%s): %v (%s)", v.Index, target, err, strings.TrimSpace(string(out)))
	}
	if v.KnownHostsPath != "" {
		_ = os.Chmod(v.KnownHostsPath, 0o600)
	}
	c.sshPinned[target] = true
	return nil
}

func (c *cluster) startValidator(ctx context.Context, v *validatorAccount) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.remoteMode {
		if v.SSHHost == "" {
			return fmt.Errorf("validator %d has no sshHost configured for lifecycle control", v.Index)
		}
		if err := c.ensureSSHHostPinned(ctx, v); err != nil {
			return err
		}
		v.mu.Lock()
		v.remoteStarted = true
		v.mu.Unlock()
		sshCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		args := append(v.sshArgs(), v.sshTarget(), "sudo systemctl start "+v.ServiceName)
		cmd := exec.CommandContext(sshCtx, "ssh", args...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("remote start val-%02d: %v (%s)", v.Index, err, strings.TrimSpace(string(out)))
		}
		v.mu.Lock()
		v.stopped = false
		v.mu.Unlock()
		return nil
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	if c.isValidatorAliveLocked(v) {
		return fmt.Errorf("validator %d already running", v.Index)
	}
	v.cmd = nil
	v.done = nil
	f, err := os.OpenFile(v.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	cmd := exec.Command(c.serverBin,
		"-genesis-path", c.genesisPath,
		"-config-path", v.ConfigPath,
		"-plugin", "gateway",
	)
	configureChildProcess(cmd)
	cmd.Stdout = f
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		_ = f.Close()
		return errors.Wrapf(err, "start val-%02d", v.Index)
	}
	done := make(chan struct{})
	v.stopped = false
	v.cmd = cmd
	v.done = done
	go func(c *exec.Cmd, logFile *os.File, ch chan struct{}) {
		_ = c.Wait()
		_ = logFile.Close()
		close(ch)
	}(cmd, f, done)
	return nil
}

func (c *cluster) stopValidator(ctx context.Context, v *validatorAccount, kill bool) error {
	v.mu.Lock()
	v.stopped = true
	if c.remoteMode {
		wasStarted := v.remoteStarted
		if v.conn != nil {
			_ = v.conn.Close()
			v.conn = nil
			v.client = nil
		}
		v.mu.Unlock()
		if !wasStarted {
			return nil
		}
		if v.SSHHost == "" {
			return fmt.Errorf("validator %d has no sshHost configured", v.Index)
		}
		sig := "stop"
		if kill {
			sig = "kill -s SIGKILL"
		}
		sshCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		args := append(v.sshArgs(), v.sshTarget(), "sudo systemctl "+sig+" "+v.ServiceName)
		cmd := exec.CommandContext(sshCtx, "ssh", args...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("remote stop val-%02d: %v (%s)", v.Index, err, strings.TrimSpace(string(out)))
		}
		return nil
	}

	cmd := v.cmd
	done := v.done
	if cmd == nil || cmd.Process == nil {
		v.mu.Unlock()
		return nil
	}
	if v.conn != nil {
		_ = v.conn.Close()
		v.conn = nil
		v.client = nil
	}
	pid := cmd.Process.Pid
	v.cmd = nil
	v.done = nil
	v.mu.Unlock()

	if kill {
		signalProcessGroup(pid, syscall.SIGKILL)
	} else {
		signalProcessGroup(pid, syscall.SIGTERM)
	}
	waitGrace := 12 * time.Second
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl) - 2*time.Second; rem > 0 && rem < waitGrace {
			waitGrace = rem
		} else if rem <= 0 {
			waitGrace = time.Second
		}
	}
	if done != nil {
		timer := time.NewTimer(waitGrace)
		select {
		case <-done:
			timer.Stop()
			return nil
		case <-timer.C:
		}
		signalProcessGroup(pid, syscall.SIGKILL)
		killTimer := time.NewTimer(3 * time.Second)
		select {
		case <-done:
		case <-killTimer.C:
		}
		killTimer.Stop()
		return nil
	}
	deadline := time.Now().Add(waitGrace)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	signalProcessGroup(pid, syscall.SIGKILL)
	time.Sleep(200 * time.Millisecond)
	return nil
}

// StopAll stops all validator processes or remote services within a bounded timeout.
func (c *cluster) StopAll() {
	stopCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for _, v := range c.validators {
		if v == nil {
			continue
		}
		wg.Add(1)
		go func(val *validatorAccount) {
			defer wg.Done()
			_ = c.stopValidator(stopCtx, val, false)
		}(v)
	}
	wg.Wait()
}

func (c *cluster) stopAll() {
	c.StopAll()
}

func (c *cluster) scpToRemote(ctx context.Context, v *validatorAccount, localPath, remotePath string) error {
	if v.SSHHost == "" {
		return fmt.Errorf("validator %d has no sshHost configured for scp", v.Index)
	}
	if err := os.Chmod(localPath, 0o600); err != nil {
		return fmt.Errorf("chmod local %s: %w", localPath, err)
	}
	if err := c.ensureSSHHostPinned(ctx, v); err != nil {
		return err
	}
	remoteDir := filepath.Dir(remotePath)
	remoteTmp := fmt.Sprintf("%s/.%s.tmp.%d.%d", remoteDir, filepath.Base(remotePath), os.Getpid(), time.Now().UnixNano())
	prepCmd := fmt.Sprintf("umask 077 && mkdir -p %s && chmod 700 %s && install -m 600 /dev/null %s",
		shellQuote(remoteDir), shellQuote(remoteDir), shellQuote(remoteTmp))
	prepCtx, prepCancel := context.WithTimeout(ctx, 15*time.Second)
	prepOut, err := exec.CommandContext(prepCtx, "ssh", append(v.sshArgs(), v.sshTarget(), prepCmd)...).CombinedOutput()
	prepCancel()
	if err != nil {
		return fmt.Errorf("prepare remote path val-%02d:%s: %v (%s)", v.Index, remotePath, err, strings.TrimSpace(string(prepOut)))
	}

	scpCtx, scpCancel := context.WithTimeout(ctx, 30*time.Second)
	scpArgs := append(v.sshArgs(), "-p", localPath, v.sshTarget()+":"+remoteTmp)
	scpOut, err := exec.CommandContext(scpCtx, "scp", scpArgs...).CombinedOutput()
	scpCancel()
	if err != nil {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = exec.CommandContext(cleanCtx, "ssh", append(v.sshArgs(), v.sshTarget(), "rm -f "+shellQuote(remoteTmp))...).Run()
		cleanCancel()
		return fmt.Errorf("scp %s -> val-%02d:%s: %v (%s)", localPath, v.Index, remotePath, err, strings.TrimSpace(string(scpOut)))
	}

	finCmd := fmt.Sprintf("chmod 600 %s && mv -f %s %s", shellQuote(remoteTmp), shellQuote(remoteTmp), shellQuote(remotePath))
	finCtx, finCancel := context.WithTimeout(ctx, 15*time.Second)
	finOut, err := exec.CommandContext(finCtx, "ssh", append(v.sshArgs(), v.sshTarget(), finCmd)...).CombinedOutput()
	finCancel()
	if err != nil {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = exec.CommandContext(cleanCtx, "ssh", append(v.sshArgs(), v.sshTarget(), "rm -f "+shellQuote(remoteTmp))...).Run()
		cleanCancel()
		return fmt.Errorf("finalize remote permissions val-%02d:%s: %v (%s)", v.Index, remotePath, err, strings.TrimSpace(string(finOut)))
	}
	return nil
}

func (c *cluster) deployAndStartRemoteAll(ctx context.Context) error {
	if !c.strictKnownHosts {
		for _, val := range c.validators {
			if err := c.ensureSSHHostPinned(ctx, val); err != nil {
				return err
			}
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, numValidators)
	for _, val := range c.validators {
		wg.Add(1)
		go func(v *validatorAccount) {
			defer wg.Done()
			remoteBase := filepath.Dir(v.RemoteConfigPath)
			if err := c.scpToRemote(ctx, v, c.genesisPath, filepath.Join(remoteBase, "genesis.yaml")); err != nil {
				errs <- err
				return
			}
			if err := c.scpToRemote(ctx, v, v.ConfigPath, v.RemoteConfigPath); err != nil {
				errs <- err
				return
			}
			if err := c.scpToRemote(ctx, v, v.PQTLSKeyPath, filepath.Join(remoteBase, "pq-p2p-key.hex")); err != nil {
				errs <- err
				return
			}
		}(val)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			return err
		}
	}
	return c.startAllWaves(ctx)
}

func (c *cluster) startAllLocal(ctx context.Context) error {
	if c.remoteMode {
		return nil
	}
	return c.startAllWaves(ctx)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *cluster) startAllWaves(ctx context.Context) error {
	// Start bootnode val-00 first, wait briefly for port bind, then start val-01..23.
	if err := c.startValidator(ctx, c.validators[0]); err != nil {
		return err
	}
	if err := c.waitForGRPCPort(ctx, c.validators[0], 30*time.Second); err != nil {
		return err
	}
	for i := 1; i <= 2; i++ {
		if err := c.startValidator(ctx, c.validators[i]); err != nil {
			return err
		}
	}
	for i := 1; i <= 2; i++ {
		if err := c.waitForGRPCPort(ctx, c.validators[i], 30*time.Second); err != nil {
			return err
		}
	}
	for waveStart := 3; waveStart < numValidators; waveStart += 3 {
		waveEnd := waveStart + 3
		if waveEnd > numValidators {
			waveEnd = numValidators
		}
		for i := waveStart; i < waveEnd; i++ {
			if err := c.startValidator(ctx, c.validators[i]); err != nil {
				return err
			}
			if err := sleepContext(ctx, 1000*time.Millisecond); err != nil {
				return err
			}
		}
		var wg sync.WaitGroup
		errs := make(chan error, waveEnd-waveStart)
		for i := waveStart; i < waveEnd; i++ {
			wg.Add(1)
			go func(val *validatorAccount) {
				defer wg.Done()
				if err := c.waitForGRPCPort(ctx, val, 45*time.Second); err != nil {
					errs <- err
				}
			}(c.validators[i])
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				return err
			}
		}
		if err := sleepContext(ctx, 2500*time.Millisecond); err != nil {
			return err
		}
	}
	return nil
}

func (v *validatorAccount) endpoint() string {
	return fmt.Sprintf("127.0.0.1:%d", v.GRPCPort)
}

func (v *validatorAccount) remoteEndpoint() string {
	return fmt.Sprintf("%s:%d", v.Host, v.GRPCPort)
}

func (c *cluster) grpcClient(v *validatorAccount) (iotexapi.APIServiceClient, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.client != nil {
		return v.client, nil
	}
	target := v.remoteEndpoint()
	conn, err := grpc.NewClient(target,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(64<<20)),
	)
	if err != nil {
		return nil, err
	}
	v.conn = conn
	v.client = iotexapi.NewAPIServiceClient(conn)
	return v.client, nil
}

func (c *cluster) waitForGRPCPort(ctx context.Context, v *validatorAccount, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		cli, err := c.grpcClient(v)
		if err == nil {
			callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			_, err = cli.GetChainMeta(callCtx, &iotexapi.GetChainMetaRequest{})
			cancel()
			if err == nil {
				return nil
			}
		}
		if err := sleepContext(ctx, 250*time.Millisecond); err != nil {
			return err
		}
	}
	return fmt.Errorf("timeout waiting for val-%02d gRPC (%s)", v.Index, v.remoteEndpoint())
}

func (c *cluster) getHeight(ctx context.Context, v *validatorAccount) (uint64, error) {
	cli, err := c.grpcClient(v)
	if err != nil {
		return 0, err
	}
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	resp, err := cli.GetChainMeta(callCtx, &iotexapi.GetChainMetaRequest{})
	if err != nil {
		return 0, err
	}
	return resp.GetChainMeta().GetHeight(), nil
}

func (c *cluster) waitForAllHeight(ctx context.Context, target uint64, timeout time.Duration, skip map[int]bool) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		minH := ^uint64(0)
		allReady := true
		for _, v := range c.validators {
			if skip[v.Index] {
				continue
			}
			h, err := c.getHeight(ctx, v)
			if err != nil {
				allReady = false
				break
			}
			if h < target {
				allReady = false
			}
			if h < minH {
				minH = h
			}
		}
		if allReady {
			return nil
		}
		if err := sleepContext(ctx, 500*time.Millisecond); err != nil {
			return err
		}
	}
	return fmt.Errorf("timeout waiting for cluster to reach height %d", target)
}

func (c *cluster) waitForAnyHeight(ctx context.Context, target uint64, timeout time.Duration, skip map[int]bool) (uint64, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		var maxH uint64
		for _, v := range c.validators {
			if skip[v.Index] {
				continue
			}
			h, err := c.getHeight(ctx, v)
			if err == nil && h > maxH {
				maxH = h
			}
		}
		if maxH >= target {
			return maxH, nil
		}
		if err := sleepContext(ctx, 400*time.Millisecond); err != nil {
			return 0, err
		}
	}
	return 0, fmt.Errorf("timeout waiting for any validator to reach height %d", target)
}

func (c *cluster) accountNonce(ctx context.Context, v *validatorAccount, addr string) (uint64, error) {
	cli, err := c.grpcClient(v)
	if err != nil {
		return 0, err
	}
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	resp, err := cli.GetAccount(callCtx, &iotexapi.GetAccountRequest{Address: addr})
	if err != nil {
		return 0, err
	}
	return resp.GetAccountMeta().GetPendingNonce(), nil
}

func (c *cluster) sendEnvelope(ctx context.Context, v *validatorAccount, elp action.Envelope, sk crypto.PrivateKey) (string, error) {
	selp, err := action.Sign(elp, sk)
	if err != nil {
		return "", err
	}
	cli, err := c.grpcClient(v)
	if err != nil {
		return "", err
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resp, err := cli.SendAction(callCtx, &iotexapi.SendActionRequest{Action: selp.Proto()})
	if err != nil {
		return "", err
	}
	return resp.GetActionHash(), nil
}

func (c *cluster) isValidatorAliveLocked(v *validatorAccount) bool {
	if v == nil || v.stopped {
		return false
	}
	if c.remoteMode {
		return true
	}
	if v.cmd == nil || v.cmd.Process == nil {
		return false
	}
	if v.done != nil {
		select {
		case <-v.done:
			return false
		default:
		}
	}
	return true
}

func (c *cluster) isValidatorRunning(v *validatorAccount) bool {
	if v == nil {
		return false
	}
	v.mu.Lock()
	running := c.isValidatorAliveLocked(v)
	v.mu.Unlock()
	return running
}

func (c *cluster) waitReceiptSuccess(ctx context.Context, v *validatorAccount, actionHash string, timeout time.Duration) (*iotextypes.Receipt, error) {
	cli, err := c.grpcClient(v)
	if err != nil {
		return nil, err
	}
	lookupCtx, lookupCancel := context.WithTimeout(ctx, timeout)
	defer lookupCancel()
	for lookupCtx.Err() == nil {
		callCtx, cancel := context.WithTimeout(lookupCtx, 3*time.Second)
		resp, err := cli.GetReceiptByAction(callCtx, &iotexapi.GetReceiptByActionRequest{ActionHash: actionHash})
		cancel()
		if err == nil && resp.GetReceiptInfo() != nil && resp.GetReceiptInfo().GetReceipt() != nil {
			r := resp.GetReceiptInfo().GetReceipt()
			if r.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
				return r, fmt.Errorf("action %s failed receipt status=%d revert=%s", actionHash, r.GetStatus(), r.GetExecutionRevertMsg())
			}
			return r, nil
		}
		if err := sleepContext(lookupCtx, 300*time.Millisecond); err != nil {
			break
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, fmt.Errorf("timeout waiting for receipt %s", actionHash)
}

func (c *cluster) waitReceiptAcrossHealthy(ctx context.Context, preferred *validatorAccount, actionHash string, timeout time.Duration) (*iotextypes.Receipt, error) {
	if len(c.validators) == 0 {
		return nil, fmt.Errorf("no validators configured")
	}
	lookupCtx, lookupCancel := context.WithTimeout(ctx, timeout)
	defer lookupCancel()
	for lookupCtx.Err() == nil {
		candidates := make([]*validatorAccount, 0, len(c.validators))
		if preferred != nil && c.isValidatorRunning(preferred) {
			candidates = append(candidates, preferred)
		}
		start := int(c.receiptRR.Add(1)-1) % len(c.validators)
		for i := 0; i < len(c.validators); i++ {
			cand := c.validators[(start+i)%len(c.validators)]
			if cand == preferred || !c.isValidatorRunning(cand) {
				continue
			}
			candidates = append(candidates, cand)
		}
		if len(candidates) == 0 {
			for i := 0; i < len(c.validators); i++ {
				if cand := c.validators[(start+i)%len(c.validators)]; cand != nil {
					candidates = append(candidates, cand)
				}
			}
		}
		for _, cand := range candidates {
			if lookupCtx.Err() != nil {
				break
			}
			cli, err := c.grpcClient(cand)
			if err != nil {
				continue
			}
			callCtx, cancel := context.WithTimeout(lookupCtx, 2*time.Second)
			resp, err := cli.GetReceiptByAction(callCtx, &iotexapi.GetReceiptByActionRequest{ActionHash: actionHash})
			cancel()
			if err == nil && resp.GetReceiptInfo() != nil && resp.GetReceiptInfo().GetReceipt() != nil {
				r := resp.GetReceiptInfo().GetReceipt()
				if r.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
					return r, fmt.Errorf("action %s failed receipt status=%d revert=%s", actionHash, r.GetStatus(), r.GetExecutionRevertMsg())
				}
				return r, nil
			}
		}
		if lookupCtx.Err() != nil {
			break
		}
		if err := sleepContext(lookupCtx, 300*time.Millisecond); err != nil {
			break
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, fmt.Errorf("timeout waiting for receipt %s", actionHash)
}

func (c *cluster) blockHashAt(ctx context.Context, v *validatorAccount, height uint64) ([32]byte, error) {
	cli, err := c.grpcClient(v)
	if err != nil {
		return [32]byte{}, err
	}
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	resp, err := cli.GetBlockMetas(callCtx, &iotexapi.GetBlockMetasRequest{
		Lookup: &iotexapi.GetBlockMetasRequest_ByIndex{
			ByIndex: &iotexapi.GetBlockMetasByIndexRequest{
				Start: height,
				Count: 1,
			},
		},
	})
	if err != nil {
		return [32]byte{}, err
	}
	metas := resp.GetBlkMetas()
	if len(metas) == 0 {
		return [32]byte{}, fmt.Errorf("no block meta at height %d", height)
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(metas[0].GetHash(), "0x"))
	if err != nil || len(raw) != 32 {
		return [32]byte{}, fmt.Errorf("invalid block hash %q", metas[0].GetHash())
	}
	var out [32]byte
	copy(out[:], raw)
	return out, nil
}

func (c *cluster) getRawBlocks(ctx context.Context, v *validatorAccount, start, count uint64) ([]*iotextypes.Block, error) {
	cli, err := c.grpcClient(v)
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := cli.GetRawBlocks(callCtx, &iotexapi.GetRawBlocksRequest{
		StartHeight:  start,
		Count:        count,
		WithReceipts: false,
	})
	if err != nil {
		return nil, err
	}
	infos := resp.GetBlocks()
	blks := make([]*iotextypes.Block, 0, len(infos))
	for _, info := range infos {
		blks = append(blks, info.GetBlock())
	}
	return blks, nil
}

func (c *cluster) runIoctlJSON(ctx context.Context, args ...string) ([]byte, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, c.ioctlBin, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("ioctl %v failed: %v (%s)", args, err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func fileContains(path string, substrs ...string) (bool, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, "", err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var matches []string
	for sc.Scan() {
		line := sc.Text()
		for _, sub := range substrs {
			if strings.Contains(line, sub) {
				matches = append(matches, line)
				break
			}
		}
	}
	if err := sc.Err(); err != nil {
		return false, "", err
	}
	if len(matches) > 0 {
		return true, strings.Join(matches, "\n"), nil
	}
	return false, "", nil
}

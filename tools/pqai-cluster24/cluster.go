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
	RemoteConfigPath string
	RemoteDataDir    string
	ServiceName      string

	mu      sync.Mutex
	stopped bool
	cmd     *exec.Cmd
	conn    *grpc.ClientConn
	client  iotexapi.APIServiceClient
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
	repoRoot    string
	workDir     string
	serverBin   string
	ioctlBin    string
	genesisPath string
	genesisCfg  genesis.Genesis
	genesisHash [32]byte
	remoteMode  bool

	stageAHeight uint64
	dualHeight   uint64
	pureHeight   uint64

	validators []*validatorAccount
	injectors  []*injectorAccount
}

func newCluster(repoRoot, workDir, serverBin, ioctlBin, hostsFile string, stageA, dual, pure uint64) (*cluster, error) {
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return nil, err
	}
	c := &cluster{
		repoRoot:     repoRoot,
		workDir:      workDir,
		serverBin:    serverBin,
		ioctlBin:     ioctlBin,
		genesisPath:  filepath.Join(workDir, "genesis.yaml"),
		stageAHeight: stageA,
		dualHeight:   dual,
		pureHeight:   pure,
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
		if err := os.MkdirAll(vdir, 0o755); err != nil {
			return nil, err
		}
		v := &validatorAccount{
			Index:           i,
			Name:            fmt.Sprintf("val%02d", i),
			PrivKey:         sk,
			Addr:            addr,
			CandID:          cid,
			PeerID:          pid,
			Host:            "127.0.0.1",
			P2PPort:         baseP2PPort + i,
			GRPCPort:        baseGRPCPort + i,
			Web3Port:        baseWeb3Port + i,
			WSPort:          baseWSPort + i,
			StatsPort:       baseStatsPort + i,
			Dir:             vdir,
			ConfigPath:      filepath.Join(vdir, "config.yaml"),
			PQTLSKeyPath:    filepath.Join(vdir, "pq-p2p-key.hex"),
			QConKeyPath:     filepath.Join(vdir, "qcon-key.json"),
			CandGuardKeyDir: filepath.Join(vdir, "candguard-keys"),
			ConsensusDBPath: filepath.Join(vdir, "consensus.db"),
			LogPath:         filepath.Join(vdir, "server.log"),
			ServiceName:     "iotex-server",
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

func ensureBinaries(repoRoot, serverBin, ioctlBin, workDir string) (string, string, error) {
	if serverBin == "" {
		serverBin = filepath.Join(workDir, "bin", "iotex-server")
		if err := os.MkdirAll(filepath.Dir(serverBin), 0o755); err != nil {
			return "", "", err
		}
		fmt.Printf("Building iotex-server -> %s ...\n", serverBin)
		cmd := exec.Command("go", "build", "-o", serverBin, "./server")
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
		cmd := exec.Command("go", "build", "-o", ioctlBin, "./tools/ioctl")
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

func generatePQTLSIdentityFile(path string) error {
	seedLen := signer.SeedSize(pqcrypto.AlgSLHDSA192s)
	seeds := make([]byte, seedLen)
	defer clear(seeds)
	if _, err := io.ReadFull(rand.Reader, seeds); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(hex.EncodeToString(seeds)+"\n"), 0o600)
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
	if err := os.WriteFile(c.genesisPath, genYAML, 0o644); err != nil {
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
	return os.WriteFile(v.ConfigPath, raw, 0o644)
}

func (v *validatorAccount) sshTarget() string {
	if v.SSHUser != "" {
		return v.SSHUser + "@" + v.SSHHost
	}
	return v.SSHHost
}

func (v *validatorAccount) sshArgs() []string {
	args := []string{"-o", "StrictHostKeyChecking=no"}
	if v.SSHKey != "" {
		args = append(args, "-i", v.SSHKey)
	}
	return args
}

func (c *cluster) startValidator(v *validatorAccount) error {
	if c.remoteMode {
		if v.SSHHost == "" {
			return fmt.Errorf("validator %d has no sshHost configured for lifecycle control", v.Index)
		}
		args := append(v.sshArgs(), v.sshTarget(), "sudo systemctl start "+v.ServiceName)
		cmd := exec.Command("ssh", args...)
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
	if v.cmd != nil && v.cmd.Process != nil {
		return fmt.Errorf("validator %d already running", v.Index)
	}
	f, err := os.OpenFile(v.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	cmd := exec.Command(c.serverBin,
		"-genesis-path", c.genesisPath,
		"-config-path", v.ConfigPath,
		"-plugin", "gateway",
	)
	cmd.Stdout = f
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		_ = f.Close()
		return errors.Wrapf(err, "start val-%02d", v.Index)
	}
	v.stopped = false
	v.cmd = cmd
	go func(c *exec.Cmd, logFile *os.File) {
		_ = c.Wait()
		_ = logFile.Close()
	}(cmd, f)
	return nil
}

func (c *cluster) stopValidator(v *validatorAccount, kill bool) error {
	v.mu.Lock()
	v.stopped = true
	if c.remoteMode {
		if v.conn != nil {
			_ = v.conn.Close()
			v.conn = nil
			v.client = nil
		}
		v.mu.Unlock()
		if v.SSHHost == "" {
			return fmt.Errorf("validator %d has no sshHost configured", v.Index)
		}
		sig := "stop"
		if kill {
			sig = "kill -s SIGKILL"
		}
		args := append(v.sshArgs(), v.sshTarget(), "sudo systemctl "+sig+" "+v.ServiceName)
		cmd := exec.Command("ssh", args...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("remote stop val-%02d: %v (%s)", v.Index, err, strings.TrimSpace(string(out)))
		}
		return nil
	}

	cmd := v.cmd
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
	v.mu.Unlock()

	if kill {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	} else {
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	time.Sleep(200 * time.Millisecond)
	return nil
}

func (c *cluster) stopAll() {
	var wg sync.WaitGroup
	for _, v := range c.validators {
		wg.Add(1)
		go func(val *validatorAccount) {
			defer wg.Done()
			_ = c.stopValidator(val, false)
		}(v)
	}
	wg.Wait()
}

func (c *cluster) scpToRemote(v *validatorAccount, localPath, remotePath string) error {
	if v.SSHHost == "" {
		return fmt.Errorf("validator %d has no sshHost configured for scp", v.Index)
	}
	args := append(v.sshArgs(), localPath, v.sshTarget()+":"+remotePath)
	cmd := exec.Command("scp", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("scp %s -> val-%02d:%s: %v (%s)", localPath, v.Index, remotePath, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (c *cluster) deployAndStartRemoteAll() error {
	var wg sync.WaitGroup
	errs := make(chan error, numValidators)
	for _, val := range c.validators {
		wg.Add(1)
		go func(v *validatorAccount) {
			defer wg.Done()
			remoteBase := filepath.Dir(v.RemoteConfigPath)
			if err := c.scpToRemote(v, c.genesisPath, filepath.Join(remoteBase, "genesis.yaml")); err != nil {
				errs <- err
				return
			}
			if err := c.scpToRemote(v, v.ConfigPath, v.RemoteConfigPath); err != nil {
				errs <- err
				return
			}
			if err := c.scpToRemote(v, v.PQTLSKeyPath, filepath.Join(remoteBase, "pq-p2p-key.hex")); err != nil {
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
	return c.startAllWaves()
}

func (c *cluster) startAllLocal() error {
	if c.remoteMode {
		return nil
	}
	return c.startAllWaves()
}

func (c *cluster) startAllWaves() error {
	// Start bootnode val-00 first, wait briefly for port bind, then start val-01..23.
	if err := c.startValidator(c.validators[0]); err != nil {
		return err
	}
	if err := c.waitForGRPCPort(c.validators[0], 30*time.Second); err != nil {
		return err
	}
	for i := 1; i <= 2; i++ {
		if err := c.startValidator(c.validators[i]); err != nil {
			return err
		}
	}
	for i := 1; i <= 2; i++ {
		if err := c.waitForGRPCPort(c.validators[i], 30*time.Second); err != nil {
			return err
		}
	}
	for waveStart := 3; waveStart < numValidators; waveStart += 3 {
		waveEnd := waveStart + 3
		if waveEnd > numValidators {
			waveEnd = numValidators
		}
		for i := waveStart; i < waveEnd; i++ {
			if err := c.startValidator(c.validators[i]); err != nil {
				return err
			}
			time.Sleep(1000 * time.Millisecond)
		}
		var wg sync.WaitGroup
		errs := make(chan error, waveEnd-waveStart)
		for i := waveStart; i < waveEnd; i++ {
			wg.Add(1)
			go func(val *validatorAccount) {
				defer wg.Done()
				if err := c.waitForGRPCPort(val, 45*time.Second); err != nil {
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
		time.Sleep(2500 * time.Millisecond)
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

func (c *cluster) waitForGRPCPort(v *validatorAccount, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		cli, err := c.grpcClient(v)
		if err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, err = cli.GetChainMeta(ctx, &iotexapi.GetChainMetaRequest{})
			cancel()
			if err == nil {
				return nil
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	return fmt.Errorf("timeout waiting for val-%02d gRPC (%s)", v.Index, v.remoteEndpoint())
}

func (c *cluster) getHeight(v *validatorAccount) (uint64, error) {
	cli, err := c.grpcClient(v)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	resp, err := cli.GetChainMeta(ctx, &iotexapi.GetChainMetaRequest{})
	if err != nil {
		return 0, err
	}
	return resp.GetChainMeta().GetHeight(), nil
}

func (c *cluster) waitForAllHeight(target uint64, timeout time.Duration, skip map[int]bool) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		minH := ^uint64(0)
		allReady := true
		for _, v := range c.validators {
			if skip[v.Index] {
				continue
			}
			h, err := c.getHeight(v)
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
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("timeout waiting for cluster to reach height %d", target)
}

func (c *cluster) waitForAnyHeight(target uint64, timeout time.Duration, skip map[int]bool) (uint64, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var maxH uint64
		for _, v := range c.validators {
			if skip[v.Index] {
				continue
			}
			h, err := c.getHeight(v)
			if err == nil && h > maxH {
				maxH = h
			}
		}
		if maxH >= target {
			return maxH, nil
		}
		time.Sleep(400 * time.Millisecond)
	}
	return 0, fmt.Errorf("timeout waiting for any validator to reach height %d", target)
}

func (c *cluster) accountNonce(v *validatorAccount, addr string) (uint64, error) {
	cli, err := c.grpcClient(v)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	resp, err := cli.GetAccount(ctx, &iotexapi.GetAccountRequest{Address: addr})
	if err != nil {
		return 0, err
	}
	return resp.GetAccountMeta().GetPendingNonce(), nil
}

func (c *cluster) sendEnvelope(v *validatorAccount, elp action.Envelope, sk crypto.PrivateKey) (string, error) {
	selp, err := action.Sign(elp, sk)
	if err != nil {
		return "", err
	}
	cli, err := c.grpcClient(v)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := cli.SendAction(ctx, &iotexapi.SendActionRequest{Action: selp.Proto()})
	if err != nil {
		return "", err
	}
	return resp.GetActionHash(), nil
}

func (c *cluster) waitReceiptSuccess(v *validatorAccount, actionHash string, timeout time.Duration) (*iotextypes.Receipt, error) {
	cli, err := c.grpcClient(v)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		resp, err := cli.GetReceiptByAction(ctx, &iotexapi.GetReceiptByActionRequest{ActionHash: actionHash})
		cancel()
		if err == nil && resp.GetReceiptInfo() != nil && resp.GetReceiptInfo().GetReceipt() != nil {
			r := resp.GetReceiptInfo().GetReceipt()
			if r.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
				return r, fmt.Errorf("action %s failed receipt status=%d revert=%s", actionHash, r.GetStatus(), r.GetExecutionRevertMsg())
			}
			return r, nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return nil, fmt.Errorf("timeout waiting for receipt %s", actionHash)
}

func (c *cluster) blockHashAt(v *validatorAccount, height uint64) ([32]byte, error) {
	cli, err := c.grpcClient(v)
	if err != nil {
		return [32]byte{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	resp, err := cli.GetBlockMetas(ctx, &iotexapi.GetBlockMetasRequest{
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

func (c *cluster) getRawBlocks(v *validatorAccount, start, count uint64) ([]*iotextypes.Block, error) {
	cli, err := c.grpcClient(v)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := cli.GetRawBlocks(ctx, &iotexapi.GetRawBlocksRequest{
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

func (c *cluster) runIoctlJSON(args ...string) ([]byte, error) {
	cmd := exec.Command(c.ioctlBin, args...)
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

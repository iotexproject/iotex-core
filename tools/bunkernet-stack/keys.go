// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

// PersistedKeys stores deterministic actor private keys and PQ seeds in
// <data-dir>/keys.json (mode 0600, never committed to git) so restarts
// preserve genesis balances, contract ownership, sidecar committee keys,
// and faucet/relayer identities.
type PersistedKeys struct {
	DeployerHex        string `json:"deployerHex"`
	FaucetHex          string `json:"faucetHex"`
	RelayerHex         string `json:"relayerHex"`
	AliceHex           string `json:"aliceHex"`
	BobHex             string `json:"bobHex"`
	CarolHex           string `json:"carolHex"`
	AliceWOTSSecretHex string `json:"aliceWotsSecretHex"`
	HubAnchorPKHex     string `json:"hubAnchorPkHex"`
	HubAnchorSKHex     string `json:"hubAnchorSkHex"`
	CompactMQSeedHex   string `json:"compactMqSeedHex"`
	AliceSubnetSeedHex string `json:"aliceSubnetSeedHex"`
	BobSubnetSeedHex   string `json:"bobSubnetSeedHex"`
	CanarySeedHex      string `json:"canarySeedHex"`
	ArsenalSeedHex     string `json:"arsenalSeedHex"`
}

// RuntimeKeys holds parsed keys ready for signing.
type RuntimeKeys struct {
	Deployer        *ecdsa.PrivateKey
	DeployerAddr    common.Address
	Faucet          *ecdsa.PrivateKey
	FaucetAddr      common.Address
	Relayer         *ecdsa.PrivateKey
	RelayerAddr     common.Address
	Alice           *ecdsa.PrivateKey
	AliceAddr       common.Address
	Bob             *ecdsa.PrivateKey
	BobAddr         common.Address
	Carol           *ecdsa.PrivateKey
	CarolAddr       common.Address
	AliceWOTSSecret []byte
	HubAnchorPK     []byte
	HubAnchorSK     []byte
	CompactMQSeed   []byte
	AliceSubnetSeed []byte
	BobSubnetSeed   []byte
	CanarySeed      []byte
	ArsenalSeed     []byte
}

func randomBytes(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return b, nil
}

func genECDSAHex() (string, error) {
	k, err := crypto.GenerateKey()
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(crypto.FromECDSA(k)), nil
}

func parseECDSAHex(s string) (*ecdsa.PrivateKey, common.Address, error) {
	raw, err := hex.DecodeString(s)
	if err != nil {
		return nil, common.Address{}, err
	}
	k, err := crypto.ToECDSA(raw)
	if err != nil {
		return nil, common.Address{}, err
	}
	return k, crypto.PubkeyToAddress(k.PublicKey), nil
}

func loadOrCreateKeys(dataDir string) (*RuntimeKeys, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	keysPath := filepath.Join(dataDir, "keys.json")
	var pk PersistedKeys

	if raw, err := os.ReadFile(keysPath); err == nil {
		if err := json.Unmarshal(raw, &pk); err != nil {
			return nil, fmt.Errorf("parse %s: %w", keysPath, err)
		}
	} else if os.IsNotExist(err) {
		var err error
		if pk.DeployerHex, err = genECDSAHex(); err != nil {
			return nil, err
		}
		if pk.FaucetHex, err = genECDSAHex(); err != nil {
			return nil, err
		}
		if pk.RelayerHex, err = genECDSAHex(); err != nil {
			return nil, err
		}
		if pk.AliceHex, err = genECDSAHex(); err != nil {
			return nil, err
		}
		if pk.BobHex, err = genECDSAHex(); err != nil {
			return nil, err
		}
		if pk.CarolHex, err = genECDSAHex(); err != nil {
			return nil, err
		}
		for _, dst := range []*string{
			&pk.AliceWOTSSecretHex,
			&pk.CompactMQSeedHex,
			&pk.AliceSubnetSeedHex,
			&pk.BobSubnetSeedHex,
			&pk.CanarySeedHex,
			&pk.ArsenalSeedHex,
		} {
			b, err := randomBytes(32)
			if err != nil {
				return nil, err
			}
			*dst = hex.EncodeToString(b)
		}
		anchorPK, anchorSK, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, nil)
		if err != nil {
			return nil, fmt.Errorf("generate Hub SLH-DSA-192s anchor key: %w", err)
		}
		pk.HubAnchorPKHex = hex.EncodeToString(anchorPK)
		pk.HubAnchorSKHex = hex.EncodeToString(anchorSK)

		enc, err := json.MarshalIndent(pk, "", "  ")
		if err != nil {
			return nil, err
		}
		tmpPath := keysPath + ".tmp"
		if err := os.WriteFile(tmpPath, enc, 0o600); err != nil {
			return nil, fmt.Errorf("write %s: %w", tmpPath, err)
		}
		if err := os.Rename(tmpPath, keysPath); err != nil {
			return nil, fmt.Errorf("rename %s: %w", keysPath, err)
		}
	} else {
		return nil, fmt.Errorf("read %s: %w", keysPath, err)
	}

	rk := &RuntimeKeys{}
	var err error
	if rk.Deployer, rk.DeployerAddr, err = parseECDSAHex(pk.DeployerHex); err != nil {
		return nil, fmt.Errorf("deployer key: %w", err)
	}
	if rk.Faucet, rk.FaucetAddr, err = parseECDSAHex(pk.FaucetHex); err != nil {
		return nil, fmt.Errorf("faucet key: %w", err)
	}
	if rk.Relayer, rk.RelayerAddr, err = parseECDSAHex(pk.RelayerHex); err != nil {
		return nil, fmt.Errorf("relayer key: %w", err)
	}
	if rk.Alice, rk.AliceAddr, err = parseECDSAHex(pk.AliceHex); err != nil {
		return nil, fmt.Errorf("alice key: %w", err)
	}
	if rk.Bob, rk.BobAddr, err = parseECDSAHex(pk.BobHex); err != nil {
		return nil, fmt.Errorf("bob key: %w", err)
	}
	if rk.Carol, rk.CarolAddr, err = parseECDSAHex(pk.CarolHex); err != nil {
		return nil, fmt.Errorf("carol key: %w", err)
	}
	decode := func(h string) ([]byte, error) { return hex.DecodeString(h) }
	if rk.AliceWOTSSecret, err = decode(pk.AliceWOTSSecretHex); err != nil {
		return nil, err
	}
	if rk.HubAnchorPK, err = decode(pk.HubAnchorPKHex); err != nil {
		return nil, err
	}
	if rk.HubAnchorSK, err = decode(pk.HubAnchorSKHex); err != nil {
		return nil, err
	}
	if rk.CompactMQSeed, err = decode(pk.CompactMQSeedHex); err != nil {
		return nil, err
	}
	if rk.AliceSubnetSeed, err = decode(pk.AliceSubnetSeedHex); err != nil {
		return nil, err
	}
	if rk.BobSubnetSeed, err = decode(pk.BobSubnetSeedHex); err != nil {
		return nil, err
	}
	if rk.CanarySeed, err = decode(pk.CanarySeedHex); err != nil {
		return nil, err
	}
	if rk.ArsenalSeed, err = decode(pk.ArsenalSeedHex); err != nil {
		return nil, err
	}
	return rk, nil
}

// DeployedContracts records all Hub and Subnet contract addresses persisted in state.json.
type DeployedContracts struct {
	EIP8141FrameOps       string `json:"eip8141FrameOps"`
	ProofVerifierAdapter  string `json:"proofVerifierAdapter"`
	PQAccountImpl         string `json:"pqAccountImpl"`
	LightClientRegistry   string `json:"lightClientRegistry"`
	SubnetEscrowRouter    string `json:"subnetEscrowRouter"`
	CipherAccountFactory  string `json:"cipherAccountFactory"`
	Subnet9001InboxOutbox string `json:"subnet9001InboxOutbox"`
	Subnet9002InboxOutbox string `json:"subnet9002InboxOutbox"`
	Subnet9003InboxOutbox string `json:"subnet9003InboxOutbox,omitempty"`
	ZcashBountyRegistry   string `json:"zcashBountyRegistry,omitempty"`
}

// IIP64Contracts records canonical IIP-64 §10.1 CREATE2 addresses on BunkerNet Hub (identical to Mainnet 4689).
type IIP64Contracts struct {
	Create2Deployer        string `json:"create2Deployer"`
	PQVerifier             string `json:"pqVerifier"`
	DisabledAlgOracle      string `json:"disabledAlgOracle"`
	PQProofVerifierAdapter string `json:"pqProofVerifierAdapter"`
	EIP8141FrameOps        string `json:"eip8141FrameOps"`
	IoTeXPQAccountImpl     string `json:"iotexPqAccountImpl"`
	IoTeXPQAccountFactory  string `json:"iotexPqAccountFactory"`
	FrameTxExpiryVerifier  string `json:"frameTxExpiryVerifier"`
}

// PublicActors records public addresses (no secrets) for observability.
type PublicActors struct {
	Deployer string `json:"deployer"`
	Faucet   string `json:"faucet"`
	Relayer  string `json:"relayer"`
	Alice    string `json:"alice"`
	Bob      string `json:"bob"`
	Carol    string `json:"carol"`
}

// SchemeMeta records metadata for registered ciphers on Hub 0x670001 + 0x670002.
type SchemeMeta struct {
	SchemeID       uint16 `json:"schemeId"`
	ID             string `json:"id"`
	Name           string `json:"name"`
	Family         string `json:"family"`
	Kind           uint8  `json:"kind"`
	MaxVerifyGas   uint64 `json:"maxVerifyGas"`
	PubKeyMinBytes uint32 `json:"pubKeyMinBytes"`
	PubKeyMaxBytes uint32 `json:"pubKeyMaxBytes"`
	SigMaxBytes    uint32 `json:"sigMaxBytes"`
	CodeHash       string `json:"codeHash"`
	MetadataURI    string `json:"metadataURI"`
	VaultID        uint64 `json:"vaultId,omitempty"`
	RegisterTxHash string `json:"registerTxHash,omitempty"`
	VaultTxHash    string `json:"vaultTxHash,omitempty"`
}

// SubnetMeta records persistent metadata + latest checkpoint tx hash per subnet.
type SubnetMeta struct {
	SubnetID               uint32 `json:"subnetId"`
	ID                     string `json:"id"`
	Name                   string `json:"name"`
	AlgFamily              string `json:"algFamily"`
	Track                  string `json:"track"`
	Description            string `json:"description"`
	Quorum                 string `json:"quorum"`
	VerifyQCBinBytes       int    `json:"verifyQCBinBytes"`
	CommitteeRoot          string `json:"committeeRoot"`
	RegisterTxHash         string `json:"registerTxHash"`
	LatestCheckpointTxHash string `json:"latestCheckpointTxHash"`
	VerifiedBlockHeight    uint64 `json:"verifiedBlockHeight,omitempty"`
}

// ActivityItem represents a real on-chain transaction recorded in the live ring buffer.
type ActivityItem struct {
	Timestamp   int64  `json:"timestamp"`
	Chain       string `json:"chain"`
	Kind        string `json:"kind"`
	Summary     string `json:"summary"`
	TxHash      string `json:"txHash"`
	BlockNumber uint64 `json:"blockNumber"`
	GasUsed     uint64 `json:"gasUsed,omitempty"`
	SubnetID    string `json:"subnetId,omitempty"`
	SchemeID    string `json:"schemeId,omitempty"`
}

// StackState is persisted atomically to <data-dir>/state.json.
type StackState struct {
	Bootstrapped      bool                   `json:"bootstrapped"`
	Contracts         DeployedContracts      `json:"contracts"`
	IIP64Contracts    IIP64Contracts         `json:"iip64Contracts"`
	ActiveCanaryID    string                 `json:"activeCanaryId,omitempty"`
	CanaryEpochsSlain int                    `json:"canaryEpochsSlain"`
	Actors            PublicActors           `json:"actors"`
	Schemes           []SchemeMeta           `json:"schemes"`
	Subnets           map[uint32]*SubnetMeta `json:"subnets"`
	BootstrapTxs      map[string]string      `json:"bootstrapTxs"`
	RecentActivity    []ActivityItem         `json:"recentActivity"`
}

const maxRecentActivity = 100

// StateStore manages thread-safe access and atomic persistence of StackState.
type StateStore struct {
	mu   sync.RWMutex
	path string
	data StackState
}

func loadStateStore(dataDir string) (*StateStore, error) {
	p := filepath.Join(dataDir, "state.json")
	st := &StateStore{
		path: p,
		data: StackState{
			Subnets:      make(map[uint32]*SubnetMeta),
			BootstrapTxs: make(map[string]string),
		},
	}
	if raw, err := os.ReadFile(p); err == nil {
		if err := json.Unmarshal(raw, &st.data); err != nil {
			return nil, fmt.Errorf("parse %s: %w", p, err)
		}
		if st.data.Subnets == nil {
			st.data.Subnets = make(map[uint32]*SubnetMeta)
		}
		if st.data.BootstrapTxs == nil {
			st.data.BootstrapTxs = make(map[string]string)
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("read %s: %w", p, err)
	}
	return st, nil
}

func (s *StateStore) Snapshot() StackState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := s.data
	cp.Schemes = append([]SchemeMeta(nil), s.data.Schemes...)
	cp.RecentActivity = append([]ActivityItem(nil), s.data.RecentActivity...)
	cp.Subnets = make(map[uint32]*SubnetMeta, len(s.data.Subnets))
	for k, v := range s.data.Subnets {
		vc := *v
		cp.Subnets[k] = &vc
	}
	cp.BootstrapTxs = make(map[string]string, len(s.data.BootstrapTxs))
	for k, v := range s.data.BootstrapTxs {
		cp.BootstrapTxs[k] = v
	}
	return cp
}

func (s *StateStore) Update(fn func(*StackState)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.data)
	return s.persistLocked()
}

func (s *StateStore) AddActivity(item ActivityItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.RecentActivity = append([]ActivityItem{item}, s.data.RecentActivity...)
	if len(s.data.RecentActivity) > maxRecentActivity {
		s.data.RecentActivity = s.data.RecentActivity[:maxRecentActivity]
	}
	_ = s.persistLocked()
}

func (s *StateStore) SetSubnetCheckpoint(subnetID uint32, txHash string, verifiedBlockHeight uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sm, ok := s.data.Subnets[subnetID]; ok {
		sm.LatestCheckpointTxHash = txHash
		if verifiedBlockHeight > sm.VerifiedBlockHeight {
			sm.VerifiedBlockHeight = verifiedBlockHeight
		}
	}
	_ = s.persistLocked()
}

func (s *StateStore) SetSubnetCheckpointTx(subnetID uint32, txHash string) {
	s.SetSubnetCheckpoint(subnetID, txHash, 0)
}

func (s *StateStore) UpsertSubnetMeta(sm *SubnetMeta) {
	if sm == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data.Subnets == nil {
		s.data.Subnets = make(map[uint32]*SubnetMeta)
	}
	cp := *sm
	s.data.Subnets[sm.SubnetID] = &cp
	_ = s.persistLocked()
}

func (s *StateStore) SetActiveCanary(subnetID uint32, slainCount int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if subnetID > 0 {
		s.data.ActiveCanaryID = fmt.Sprintf("0x%04x", subnetID)
	}
	s.data.CanaryEpochsSlain = slainCount
	_ = s.persistLocked()
}

func (s *StateStore) persistLocked() error {
	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

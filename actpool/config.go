package actpool

import (
	"math/big"
	"time"

	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/log"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
)

const (
	// FrameTxAdmissionModeAll accepts any FrameTx satisfying standard
	// admission rules (default).
	FrameTxAdmissionModeAll = string(evm.FrameTxAdmissionModeAll)
	// FrameTxAdmissionModeOfficial accepts only self-paid FrameTxs whose
	// executed VERIFY code matches the canonical IoTeXPQAccount runtime code.
	FrameTxAdmissionModeOfficial = string(evm.FrameTxAdmissionModeOfficial)
	// FrameTxAdmissionModeOff refuses all FrameTxs in actpool, gossip, and
	// local block production without affecting consensus block validation.
	FrameTxAdmissionModeOff = string(evm.FrameTxAdmissionModeOff)
)

var (
	// DefaultConfig is the default config for actpool
	DefaultConfig = Config{
		MaxNumActsPerPool:    32000,
		MaxGasLimitPerPool:   320000000,
		MaxNumActsPerAcct:    2000,
		WorkerBufferSize:     2000,
		ActionExpiry:         10 * time.Minute,
		MinGasPriceStr:       big.NewInt(unit.Qev).String(),
		MaxNumBlobsPerAcct:   16,
		MaxNumBlobsPerPool:   256,
		RejectBlobTx:         false,
		FrameTxAdmissionMode: FrameTxAdmissionModeAll,
		EnableBundlePool:     true,
		// By default the pool refuses the senders that MainNet refuses as
		// EIP-7702 authorities.
		BlackList:             genesis.MainnetSetCodeAuthorityBlackList(),
		BlackListActiveHeight: genesis.MainnetSetCodeAuthorityBlackListActiveHeight,
		BlackListRemoval:      genesis.MainnetSetCodeAuthorityBlackListRemoval(),
		Store: &StoreConfig{
			Datadir: "/var/data/actpool.cache",
		},
	}
)

// Config is the actpool config
type Config struct {
	// MaxNumActsPerPool indicates maximum number of actions the whole actpool can hold
	MaxNumActsPerPool uint64 `yaml:"maxNumActsPerPool"`
	// MaxGasLimitPerPool indicates maximum gas limit the whole actpool can hold
	MaxGasLimitPerPool uint64 `yaml:"maxGasLimitPerPool"`
	// MaxNumActsPerAcct indicates maximum number of actions an account queue can hold
	MaxNumActsPerAcct uint64 `yaml:"maxNumActsPerAcct"`
	// WorkerBufferSize indicates the buffer size for each worker's job queue
	WorkerBufferSize uint64 `yaml:"bufferPerAcct"`
	// ActionExpiry defines how long an action will be kept in action pool.
	ActionExpiry time.Duration `yaml:"actionExpiry"`
	// MinGasPriceStr defines the minimal gas price the delegate will accept for an action
	MinGasPriceStr string `yaml:"minGasPrice"`
	// BlackList lists the account address that are banned from initiating actions.
	// It is admission policy only: the EIP-7702 authority check in block
	// execution reads genesis.SetCodeAuthorityBlackListParams instead.
	BlackList []string `yaml:"blackList"`
	// BlackListActiveHeight is the height from which the blacklist is enforced (0 means always enforced)
	BlackListActiveHeight uint64 `yaml:"blackListActiveHeight"`
	// BlackListRemoval lists the account addresses that stop being treated as
	// blacklisted once the Zanzibar fork activates
	BlackListRemoval []string `yaml:"blackListRemoval"`
	// Store defines the config for persistent cache
	Store *StoreConfig `yaml:"store"`
	// MaxNumBlobsPerAcct defines the maximum number of blob txs an account can have
	MaxNumBlobsPerAcct uint64 `yaml:"maxNumBlobsPerAcct"`
	// MaxNumBlobsPerPool limits the total number of blobs across all accounts. Zero uses the default.
	MaxNumBlobsPerPool uint64 `yaml:"maxNumBlobsPerPool"`
	// RejectBlobTx refuses EIP-4844 blob transactions at actpool admission.
	// It is local admission policy only and does not affect block validation.
	RejectBlobTx bool `yaml:"rejectBlobTx"`
	// FrameTxAdmissionMode configures node-local admission, relay, and
	// block-building policy for EIP-8141 Type 0x06 FrameTxs ("all", "official",
	// or "off"). Empty defaults to "all". Quote "off" in YAML to avoid YAML 1.1
	// boolean parsing. It never affects consensus block validation.
	FrameTxAdmissionMode string `yaml:"frameTxAdmissionMode"`
	// EnableBundlePool indicates whether to enable bundle pool
	EnableBundlePool bool `yaml:"enableBundlePool"`
}

// ParseFrameTxAdmissionMode validates and returns the normalized node-local
// FrameTx admission mode.
func (ap Config) ParseFrameTxAdmissionMode() (evm.FrameTxAdmissionMode, error) {
	return evm.ParseFrameTxAdmissionMode(ap.FrameTxAdmissionMode)
}

// MinGasPrice returns the minimal gas price threshold
func (ap Config) MinGasPrice() *big.Int {
	mgp, ok := new(big.Int).SetString(ap.MinGasPriceStr, 10)
	if !ok {
		log.S().Panicf("Error when parsing minimal gas price string: %s", ap.MinGasPriceStr)
	}
	return mgp
}

// IsBlackListedFunc returns a function that checks if an address is blacklisted
// at a given height. removalHeight is the Zanzibar fork height from genesis:
// from it onwards the BlackListRemoval entries stop counting as blacklisted.
func (ap Config) IsBlackListedFunc(removalHeight uint64) func(addr string, height uint64) bool {
	return IsBlackListedFunc(ap.BlackList, ap.BlackListActiveHeight, ap.BlackListRemoval, removalHeight)
}

// StoreConfig is the configuration for the blob store
type StoreConfig struct {
	Datadir string `yaml:"datadir"` // Data directory containing the currently executable blobs
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"bytes"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	bncli "github.com/iotexproject/iotex-core/v2/ioctl/bunkernet"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	bn "github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
)

type cmdEVMClient struct {
	db      *state.StateDB
	evm     *vm.EVM
	caller  common.Address
	chainID uint64
	height  uint64
	nonce   uint64
}

func newCmdEVMClient(t *testing.T, caller common.Address) *cmdEVMClient {
	t.Helper()
	sdb, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	require.NoError(t, err)
	sdb.AddBalance(caller, uint256.MustFromBig(new(big.Int).Mul(big.NewInt(1_000_000), big.NewInt(1e18))), tracing.BalanceChangeUnspecified)

	cfg := *params.AllDevChainProtocolChanges
	cfg.ChainID = big.NewInt(int64(bn.BunkerNetEVMChainID))

	evm := vm.NewEVM(vm.BlockContext{
		BlockNumber: big.NewInt(100),
		Time:        1700000000,
		Random:      &common.Hash{},
		CanTransfer: func(db vm.StateDB, addr common.Address, amount *uint256.Int) bool {
			return db.GetBalance(addr).Cmp(amount) >= 0
		},
		Transfer: func(db vm.StateDB, sender, recipient common.Address, amount *uint256.Int) {
			db.SubBalance(sender, amount, tracing.BalanceChangeTransfer)
			db.AddBalance(recipient, amount, tracing.BalanceChangeTransfer)
		},
	}, sdb, &cfg, vm.Config{})

	c := &cmdEVMClient{
		db:      sdb,
		evm:     evm,
		caller:  caller,
		chainID: bn.BunkerNetEVMChainID,
		height:  100,
	}
	sb := cmdStateAdapter{c}
	evm.SetPrecompiles(vm.PrecompiledContracts{
		common.BytesToAddress([]byte{2}): vm.PrecompiledContractsCancun[common.BytesToAddress([]byte{2})],
		bn.AddrCipherRegistry: &bn.CipherRegistry{
			Backend:     sb,
			Context:     bn.CallContext{Caller: caller, To: bn.AddrCipherRegistry},
			IsBunkerNet: true,
		},
		bn.AddrPQVerifier: &bn.PQVerifier{
			Backend:     sb,
			IsBunkerNet: true,
		},
	})
	return c
}

type cmdStateAdapter struct {
	*cmdEVMClient
}

func (a cmdStateAdapter) BlockHash(uint64) common.Hash { return common.Hash{} }

func (c *cmdEVMClient) GetState(a common.Address, k common.Hash) common.Hash {
	return c.db.GetState(a, k)
}
func (c *cmdEVMClient) SetState(a common.Address, k, v common.Hash) {
	c.db.SetState(a, k, v)
}
func (c *cmdEVMClient) GetBalance(a common.Address) *big.Int {
	return c.db.GetBalance(a).ToBig()
}
func (c *cmdEVMClient) Transfer(from, to common.Address, amount *big.Int) error {
	u, overflow := uint256.FromBig(amount)
	if overflow {
		return bn.ErrOverflow
	}
	if c.db.GetBalance(from).Cmp(u) < 0 {
		return bn.ErrInvalidInput
	}
	c.db.SubBalance(from, u, tracing.BalanceChangeUnspecified)
	c.db.AddBalance(to, u, tracing.BalanceChangeUnspecified)
	return nil
}
func (c *cmdEVMClient) AddLog(addr common.Address, topics []common.Hash, data []byte) {
	c.db.AddLog(&types.Log{Address: addr, Topics: topics, Data: data, BlockNumber: c.height})
}
func (c *cmdEVMClient) BlockNumber() uint64     { return c.height }
func (c *cmdEVMClient) ChainID() uint64         { return c.chainID }
func (c *cmdEVMClient) FinalizedHeight() uint64 { return c.height }
func (c *cmdEVMClient) ActiveDelegateSnapshot() (uint64, [32]byte, [24]bn.DelegateKeyInfo, bool) {
	return 0, [32]byte{}, [24]bn.DelegateKeyInfo{}, false
}
func (c *cmdEVMClient) ReadContract(to common.Address, calldata []byte) ([]byte, error) {
	out, _, err := c.evm.StaticCall(c.caller, to, calldata, 10_000_000)
	return out, err
}
func (c *cmdEVMClient) SendExecution(to common.Address, amountRau *big.Int, calldata []byte) (*bncli.TxResult, error) {
	if amountRau == nil {
		amountRau = big.NewInt(0)
	}
	val, overflow := uint256.FromBig(amountRau)
	if overflow {
		return nil, bn.ErrOverflow
	}
	startLogs := len(c.db.Logs())
	var (
		ret      []byte
		deployed common.Address
		err      error
	)
	if to == (common.Address{}) {
		ret, deployed, _, err = c.evm.Create(c.caller, calldata, 20_000_000, val)
	} else {
		ret, _, err = c.evm.Call(c.caller, to, calldata, 20_000_000, val)
	}
	if err != nil {
		return nil, err
	}
	c.nonce++
	txHash := crypto.Keccak256Hash(c.caller[:], to[:], calldata, []byte{byte(c.nonce)})
	res := &bncli.TxResult{
		TxHash:      txHash.Hex(),
		ReturnData:  ret,
		BlockHeight: c.height,
	}
	if deployed != (common.Address{}) {
		res.ContractAddress = deployed.Hex()
	}
	for _, lg := range c.db.Logs()[startLogs:] {
		res.Logs = append(res.Logs, bncli.EventLog{
			Address: lg.Address,
			Topics:  lg.Topics,
			Data:    lg.Data,
		})
	}
	return res, nil
}
func (c *cmdEVMClient) ChainInfo() (bncli.ChainInfo, error) {
	return bncli.ChainInfo{
		NativeChainID:   bn.BunkerNetNativeChainID,
		EVMChainID:      c.chainID,
		BlockHeight:     c.height,
		FinalizedHeight: c.height,
	}, nil
}
func (c *cmdEVMClient) BlockHash(uint64) ([32]byte, error)     { return [32]byte{}, nil }
func (c *cmdEVMClient) CallerAddress() (common.Address, error) { return c.caller, nil }

func TestBunkerNetAccountCLI(t *testing.T) {
	r := require.New(t)
	origFactory := clientFactory
	origFmt := output.Format
	defer func() {
		clientFactory = origFactory
		output.Format = origFmt
	}()

	caller := common.HexToAddress("0x1111111111111111111111111111111111111111")
	recipient := common.HexToAddress("0x3333333333333333333333333333333333333333")
	client := newCmdEVMClient(t, caller)
	clientFactory = func(bool) (bncli.Client, error) {
		return client, nil
	}

	abcPath := filepath.Clean("../../../pkg/bunkernet/account/testdata/abc.bin")
	_, err := os.Stat(abcPath)
	r.NoError(err)

	output.Format = "json"
	// 1. publish-cipher ABC
	out, err := runBunkerNetCLI(t,
		"publish-cipher",
		"--elf", abcPath,
		"--pubkey-size", "32",
		"--sig-size", "64",
		"--witness-mode", "forgery",
		"--corpus-uri", "sha256:0000000000000000000000000000000000000000000000000000000000000001",
	)
	r.NoError(err)
	var pubEnv struct {
		Message bncli.PublishCipherResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &pubEnv))
	r.Equal(uint16(0x8000), pubEnv.Message.SchemeID)

	// 2. account deploy-factory
	out, err = runBunkerNetCLI(t, "account", "deploy-factory")
	r.NoError(err)
	var depEnv struct {
		Message bncli.DeployFactoryResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &depEnv))
	r.NotEmpty(depEnv.Message.FactoryEVM)

	// 3. account address & account create with ABC + SLH-DSA recovery
	slhSeed := bytes.Repeat([]byte{0x33}, signer.SeedSize(pqcrypto.AlgSLHDSA192s))
	slhKey, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, slhSeed)
	r.NoError(err)
	slhPKHex := bncli.EncodeHex(slhKey.PublicKey().Bytes())

	out, err = runBunkerNetCLI(t,
		"account", "address",
		"--factory", depEnv.Message.FactoryEVM,
		"--scheme-id", "32768",
		"--abc-secret", "demo-abc-secret",
		"--recovery-scheme-id", "0x0012",
		"--recovery-pubkey", slhPKHex,
		"--rpc",
	)
	r.NoError(err)
	var addrEnv struct {
		Message bncli.ComputeAccountAddressResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &addrEnv))

	out, err = runBunkerNetCLI(t,
		"account", "create",
		"--factory", depEnv.Message.FactoryEVM,
		"--scheme-id", "32768",
		"--abc-secret", "demo-abc-secret",
		"--recovery-scheme-id", "0x0012",
		"--recovery-pubkey", slhPKHex,
		"--amount", "15",
	)
	r.NoError(err)
	var createEnv struct {
		Message bncli.CreateAccountResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &createEnv))
	r.Equal(addrEnv.Message.AccountEVM, createEnv.Message.AccountEVM)

	// 4. account digest & account exec
	out, err = runBunkerNetCLI(t,
		"account", "digest",
		"--account", createEnv.Message.AccountEVM,
		"--to", recipient.Hex(),
		"--amount", "4",
	)
	r.NoError(err)
	var digEnv struct {
		Message bncli.AccountDigestResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &digEnv))

	out, err = runBunkerNetCLI(t,
		"account", "exec",
		"--account", createEnv.Message.AccountEVM,
		"--to", recipient.Hex(),
		"--amount", "4",
		"--abc-secret", "demo-abc-secret",
	)
	r.NoError(err)
	var execEnv struct {
		Message bncli.ExecAccountResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &execEnv))
	r.Equal(digEnv.Message.Digest, execEnv.Message.Digest)
	r.NotEmpty(execEnv.Message.TxHash)
	r.Equal(uint256.MustFromBig(new(big.Int).Mul(big.NewInt(4), big.NewInt(1e18))), client.db.GetBalance(recipient))

	// 5. account rotate
	out, err = runBunkerNetCLI(t,
		"account", "rotate",
		"--account", createEnv.Message.AccountEVM,
		"--new-scheme-id", "0x0012",
		"--new-pubkey", slhPKHex,
		"--recovery-slh-seed", bncli.EncodeHex(slhSeed),
	)
	r.NoError(err)
	var rotEnv struct {
		Message bncli.RotateAccountResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &rotEnv))
	r.Equal(uint64(1), rotEnv.Message.Nonce)
	r.NotEmpty(rotEnv.Message.TxHash)

	// 6. Offline text output
	output.Format = ""
	out, err = runBunkerNetCLI(t, "account", "deploy-factory", "--offline")
	r.NoError(err)
	r.Contains(out, "BunkerNet CipherAccountFactory Deploy")
}

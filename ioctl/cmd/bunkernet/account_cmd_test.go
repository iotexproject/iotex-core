// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/account"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/arsenal"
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
	closed  bool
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
func (c *cmdEVMClient) ContractCode(addr common.Address) ([]byte, error) {
	return bytes.Clone(c.db.GetCode(addr)), nil
}
func (c *cmdEVMClient) ReadContract(to common.Address, calldata []byte) ([]byte, error) {
	out, _, err := c.evm.StaticCall(c.caller, to, calldata, 15_000_000)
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
func (c *cmdEVMClient) Close() error {
	c.closed = true
	return nil
}

func writeTempSecretFile(t *testing.T, dir, name string, data []byte, perm os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(p, data, perm))
	require.NoError(t, os.Chmod(p, perm))
	return p
}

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

	tmpDir := t.TempDir()
	abcPath := filepath.Clean("../../../pkg/bunkernet/account/testdata/abc.bin")
	_, err := os.Stat(abcPath)
	r.NoError(err)

	output.Format = "json"
	// 1. publish-cipher ABC (WOTS-w16) + ML-DSA-44 + Lamport-HORS
	out, err := runBunkerNetCLI(t,
		"publish-cipher",
		"--elf", abcPath,
		"--pubkey-size", strconv.Itoa(account.ABCPubKeySize),
		"--sig-size", strconv.Itoa(account.ABCSigSize),
		"--witness-mode", "forgery",
		"--corpus-uri", "sha256:0000000000000000000000000000000000000000000000000000000000000001",
	)
	r.NoError(err)
	var pubEnv struct {
		Message bncli.PublishCipherResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &pubEnv))
	r.Equal(uint16(0x8000), pubEnv.Message.SchemeID)
	r.True(client.closed)

	mlDesc, err := arsenal.GetCipher(arsenal.CipherMLDSA44)
	r.NoError(err)
	mlBin := filepath.Join(tmpDir, "ml_dsa_44.bin")
	r.NoError(os.WriteFile(mlBin, mlDesc.Code, 0o600))
	out, err = runBunkerNetCLI(t,
		"publish-cipher",
		"--elf", mlBin,
		"--pubkey-size", strconv.FormatUint(uint64(mlDesc.PubKeySize), 10),
		"--sig-size", strconv.FormatUint(uint64(mlDesc.SigSize), 10),
		"--max-gas", strconv.FormatUint(mlDesc.MaxVerifyGas, 10),
		"--witness-mode", "forgery",
		"--corpus-uri", mlDesc.CorpusURI,
	)
	r.NoError(err)
	r.NoError(json.Unmarshal([]byte(out), &pubEnv))
	mlSchemeID := pubEnv.Message.SchemeID
	r.Equal(uint16(0x8001), mlSchemeID)

	lamDesc, err := arsenal.GetCipher(arsenal.CipherLamportOTS256)
	r.NoError(err)
	lamBin := filepath.Join(tmpDir, "lamport.bin")
	r.NoError(os.WriteFile(lamBin, lamDesc.Code, 0o600))
	out, err = runBunkerNetCLI(t,
		"publish-cipher",
		"--elf", lamBin,
		"--pubkey-size", strconv.FormatUint(uint64(lamDesc.PubKeySize), 10),
		"--sig-size", strconv.FormatUint(uint64(lamDesc.SigSize), 10),
		"--max-gas", strconv.FormatUint(lamDesc.MaxVerifyGas, 10),
		"--witness-mode", "forgery",
		"--corpus-uri", lamDesc.CorpusURI,
	)
	r.NoError(err)
	r.NoError(json.Unmarshal([]byte(out), &pubEnv))
	lamSchemeID := pubEnv.Message.SchemeID
	r.Equal(uint16(0x8002), lamSchemeID)

	// 2. account deploy-factory
	out, err = runBunkerNetCLI(t, "account", "deploy-factory")
	r.NoError(err)
	var depEnv struct {
		Message bncli.DeployFactoryResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &depEnv))
	r.NotEmpty(depEnv.Message.FactoryEVM)
	r.NotEmpty(depEnv.Message.AccountImplEVM)

	// 3. Prepare 0600 seed files & verify legacy secret argv flags, 0644 seed files, and raw binary whitespace preservation!
	abcSeedFile := writeTempSecretFile(t, tmpDir, "abc.seed", []byte("demo-abc-wots-seed"), 0o600)
	mlSeedFile := writeTempSecretFile(t, tmpDir, "mldsa.seed", []byte("demo-mldsa44-wallet-seed"), 0o600)
	lamSeedFile := writeTempSecretFile(t, tmpDir, "lamport.seed", []byte("demo-lamport-seed"), 0o600)
	insecureFile := writeTempSecretFile(t, tmpDir, "bad.seed", []byte("exposed-secret"), 0o644)
	// Raw binary 72-byte SLH-DSA seed with leading ' ' (0x20) and trailing '\n' (0x0a) MUST NOT be trimmed!
	rawWSSeed := bytes.Repeat([]byte{0x55}, signer.SeedSize(pqcrypto.AlgSLHDSA192s))
	rawWSSeed[0] = ' '
	rawWSSeed[len(rawWSSeed)-1] = '\n'
	rawWSSeedFile := writeTempSecretFile(t, tmpDir, "slh_ws.bin", rawWSSeed, 0o600)
	rawWSPK, err := bncli.CipherPublicKey(bncli.CipherSLHDSA192s, rawWSSeed)
	r.NoError(err)
	// Also test stateless XMSS auto-sign rejection & raw binary whitespace preservation in CLI readSecretFile.
	out, err = runBunkerNetCLI(t,
		"account", "address",
		"--factory", depEnv.Message.FactoryEVM,
		"--scheme-id", "0x0012",
		"--cipher", "slh_dsa_192s",
		"--seed-file", rawWSSeedFile,
	)
	r.NoError(err)
	var wsAddrEnv struct {
		Message bncli.ComputeAccountAddressResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &wsAddrEnv))
	expectedWSAddr, err := account.ComputeCreate2Address(common.HexToAddress(depEnv.Message.FactoryEVM), bn.SchemeSLHDSA192s, rawWSPK, 0, [32]byte{}, [32]byte{})
	r.NoError(err)
	r.Equal(expectedWSAddr.Hex(), wsAddrEnv.Message.AccountEVM)

	slhSeed := bytes.Repeat([]byte{0x33}, signer.SeedSize(pqcrypto.AlgSLHDSA192s))
	slhKey, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, slhSeed)
	r.NoError(err)
	slhPKHex := bncli.EncodeHex(slhKey.PublicKey().Bytes())
	slhSeedFile := writeTempSecretFile(t, tmpDir, "slh.seed", []byte(bncli.EncodeHex(slhSeed)), 0o600)

	// Legacy secret-bearing flags must not exist.
	output.Format = ""
	_, err = runBunkerNetCLI(t, "account", "exec", "--account", caller.Hex(), "--to", recipient.Hex(), "--abc-secret", "leak")
	r.Error(err)
	_, err = runBunkerNetCLI(t, "account", "rotate", "--account", caller.Hex(), "--new-scheme-id", "0x0012", "--new-pubkey", slhPKHex, "--recovery-slh-seed", "0x11")
	r.Error(err)

	// World/group-readable 0644 seed file must be rejected.
	_, err = runBunkerNetCLI(t,
		"account", "address",
		"--factory", depEnv.Message.FactoryEVM,
		"--scheme-id", "32768",
		"--seed-file", insecureFile,
	)
	r.Error(err)
	r.Contains(err.Error(), "insecure permissions")

	// Non-contract factory address must fail online account address verification.
	_, err = runBunkerNetCLI(t,
		"account", "address",
		"--factory", recipient.Hex(),
		"--scheme-id", "32768",
		"--seed-file", abcSeedFile,
	)
	r.Error(err)
	r.Contains(err.Error(), "no deployed contract bytecode")
	output.Format = "json"

	// 4. Online default `account address` (verifies factory bytecode + computeAddress on-chain)
	out, err = runBunkerNetCLI(t,
		"account", "address",
		"--factory", depEnv.Message.FactoryEVM,
		"--scheme-id", "32768",
		"--seed-file", abcSeedFile,
		"--recovery-scheme-id", "0x0012",
		"--recovery-pubkey", slhPKHex,
	)
	r.NoError(err)
	var addrEnv struct {
		Message bncli.ComputeAccountAddressResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &addrEnv))
	r.True(addrEnv.Message.VerifiedOnChain)
	r.False(addrEnv.Message.Offline)

	// Explicit --offline `account address`
	out, err = runBunkerNetCLI(t,
		"account", "address",
		"--factory", depEnv.Message.FactoryEVM,
		"--scheme-id", "32768",
		"--cipher", "abc",
		"--seed-file", abcSeedFile,
		"--recovery-scheme-id", "0x0012",
		"--recovery-pubkey", slhPKHex,
		"--offline",
	)
	r.NoError(err)
	var offAddrEnv struct {
		Message bncli.ComputeAccountAddressResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &offAddrEnv))
	r.True(offAddrEnv.Message.Offline)
	r.False(offAddrEnv.Message.VerifiedOnChain)
	r.Equal(addrEnv.Message.AccountEVM, offAddrEnv.Message.AccountEVM)

	// 5. `account create` funded with 25 IOTX
	out, err = runBunkerNetCLI(t,
		"account", "create",
		"--factory", depEnv.Message.FactoryEVM,
		"--scheme-id", "32768",
		"--seed-file", abcSeedFile,
		"--recovery-scheme-id", "0x0012",
		"--recovery-pubkey", slhPKHex,
		"--amount", "25",
	)
	r.NoError(err)
	var createEnv struct {
		Message bncli.CreateAccountResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &createEnv))
	r.Equal(addrEnv.Message.AccountEVM, createEnv.Message.AccountEVM)

	// 6. `account digest` & `account exec` auto-detecting WOTS-w16 ABC via --seed-file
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
		"--seed-file", abcSeedFile,
	)
	r.NoError(err)
	var execEnv struct {
		Message bncli.ExecAccountResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &execEnv))
	r.Equal(digEnv.Message.Digest, execEnv.Message.Digest)
	r.Equal(bncli.CipherABC, execEnv.Message.Cipher)
	r.NotEmpty(execEnv.Message.TxHash)
	r.Equal(uint256.MustFromBig(new(big.Int).Mul(big.NewInt(4), big.NewInt(1e18))), client.db.GetBalance(recipient))

	// 7. `account rotate` to ML-DSA-44 using --recovery-seed-file, then `account batch` + `account deploy` using auto-detected ml_dsa_44!
	out, err = runBunkerNetCLI(t,
		"account", "rotate",
		"--account", createEnv.Message.AccountEVM,
		"--new-scheme-id", strconv.Itoa(int(mlSchemeID)),
		"--new-cipher", "ml_dsa_44",
		"--new-seed-file", mlSeedFile,
		"--recovery-seed-file", slhSeedFile,
	)
	r.NoError(err)
	var rotEnv struct {
		Message bncli.RotateAccountResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &rotEnv))
	r.Equal(uint64(1), rotEnv.Message.Nonce)
	r.NotEmpty(rotEnv.Message.TxHash)

	callsJSON := fmt.Sprintf(`[{"to":%q,"value":"1000000000000000000","data":"0x"},{"to":%q,"value":"2000000000000000000","data":"0x"}]`, recipient.Hex(), recipient.Hex())
	out, err = runBunkerNetCLI(t,
		"account", "batch",
		"--account", createEnv.Message.AccountEVM,
		"--calls-json", callsJSON,
		"--seed-file", mlSeedFile,
	)
	r.NoError(err)
	var batchEnv struct {
		Message bncli.ExecBatchAccountResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &batchEnv))
	r.Equal(bncli.CipherMLDSA44, batchEnv.Message.Cipher)
	r.Equal(2, batchEnv.Message.CallCount)
	r.Equal(uint256.MustFromBig(new(big.Int).Mul(big.NewInt(7), big.NewInt(1e18))), client.db.GetBalance(recipient))

	// `account deploy` using textual 0x-prefixed hex + trailing newline via stdin '-'!
	cmd := NewBunkerNetCmd()
	cmd.SetIn(strings.NewReader(bncli.EncodeHex([]byte("demo-mldsa44-wallet-seed")) + "\n"))
	var outBuf bytes.Buffer
	cmd.SetOut(&outBuf)
	cmd.SetErr(&outBuf)
	cmd.SetArgs([]string{
		"account", "deploy",
		"--account", createEnv.Message.AccountEVM,
		"--bytecode", "0x600a600c600039600a6000f3602a60005260206000f3",
		"--seed-file", "-",
	})
	r.NoError(cmd.Execute())
	var depContractEnv struct {
		Message bncli.DeployContractAccountResult `json:"message"`
	}
	r.NoError(json.Unmarshal(outBuf.Bytes(), &depContractEnv))
	r.NotEmpty(depContractEnv.Message.DeployedEVM)
	r.NotEmpty(client.db.GetCode(common.HexToAddress(depContractEnv.Message.DeployedEVM)))

	// 8. `account rotate` to Lamport-HORS and sign an exec auto-detecting lamport_ots_256!
	out, err = runBunkerNetCLI(t,
		"account", "rotate",
		"--account", createEnv.Message.AccountEVM,
		"--new-scheme-id", strconv.Itoa(int(lamSchemeID)),
		"--new-cipher", "lamport_ots_256",
		"--new-seed-file", lamSeedFile,
		"--recovery-seed-file", slhSeedFile,
	)
	r.NoError(err)
	out, err = runBunkerNetCLI(t,
		"account", "exec",
		"--account", createEnv.Message.AccountEVM,
		"--to", recipient.Hex(),
		"--amount", "1",
		"--seed-file", lamSeedFile,
	)
	r.NoError(err)
	r.NoError(json.Unmarshal([]byte(out), &execEnv))
	r.Equal(bncli.CipherLamportOTS256, execEnv.Message.Cipher)

	// 9. `account rotate-recovery` using --seed-file
	mlPK, err := bncli.CipherPublicKey(bncli.CipherMLDSA44, []byte("demo-mldsa44-wallet-seed"))
	r.NoError(err)
	out, err = runBunkerNetCLI(t,
		"account", "rotate-recovery",
		"--account", createEnv.Message.AccountEVM,
		"--new-recovery-scheme-id", strconv.Itoa(int(mlSchemeID)),
		"--new-recovery-pubkey", bncli.EncodeHex(mlPK),
		"--cipher", "slh_dsa_192s",
		"--seed-file", slhSeedFile,
	)
	r.NoError(err)
	var rotRecEnv struct {
		Message bncli.RotateRecoveryResult `json:"message"`
	}
	r.NoError(json.Unmarshal([]byte(out), &rotRecEnv))
	r.Equal("rotateRecovery", rotRecEnv.Message.Method)

	// XMSS stateless auto-signing via --seed-file must be rejected cleanly.
	output.Format = ""
	_, err = runBunkerNetCLI(t,
		"account", "exec",
		"--account", createEnv.Message.AccountEVM,
		"--to", recipient.Hex(),
		"--amount", "1",
		"--cipher", "xmss_10_192",
		"--seed-file", mlSeedFile,
	)
	r.ErrorContains(err, "stateful")

	// 10. Offline text output
	output.Format = ""
	out, err = runBunkerNetCLI(t, "account", "deploy-factory", "--offline")
	r.NoError(err)
	r.Contains(out, "BunkerNet CipherAccountFactory Deploy")
}

func TestRPCClientCloseAndTimeout(t *testing.T) {
	r := require.New(t)
	rc := &rpcClient{}
	r.NoError(rc.Close())
	ctx, cancel := rc.rpcContext(0)
	defer cancel()
	_, ok := ctx.Deadline()
	r.True(ok, "rpcContext must enforce a non-zero deadline")
}

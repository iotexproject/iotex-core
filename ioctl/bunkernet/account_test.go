// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"bytes"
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

	bn "github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/account"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/arsenal"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

type evmAccountBackend struct {
	db      *state.StateDB
	evm     *vm.EVM
	caller  common.Address
	chainID uint64
	height  uint64
	nonce   uint64
}

func newEVMAccountBackend(t *testing.T, caller common.Address) *evmAccountBackend {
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

	b := &evmAccountBackend{
		db:      sdb,
		evm:     evm,
		caller:  caller,
		chainID: bn.BunkerNetEVMChainID,
		height:  100,
	}
	sb := evmStateAdapter{b}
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
	return b
}

type evmStateAdapter struct {
	*evmAccountBackend
}

func (a evmStateAdapter) BlockHash(uint64) common.Hash { return common.Hash{} }

func (b *evmAccountBackend) GetState(a common.Address, k common.Hash) common.Hash {
	return b.db.GetState(a, k)
}
func (b *evmAccountBackend) SetState(a common.Address, k, v common.Hash) {
	b.db.SetState(a, k, v)
}
func (b *evmAccountBackend) GetBalance(a common.Address) *big.Int {
	return b.db.GetBalance(a).ToBig()
}
func (b *evmAccountBackend) Transfer(from, to common.Address, amount *big.Int) error {
	u, overflow := uint256.FromBig(amount)
	if overflow {
		return bn.ErrOverflow
	}
	if b.db.GetBalance(from).Cmp(u) < 0 {
		return bn.ErrInvalidInput
	}
	b.db.SubBalance(from, u, tracing.BalanceChangeUnspecified)
	b.db.AddBalance(to, u, tracing.BalanceChangeUnspecified)
	return nil
}
func (b *evmAccountBackend) AddLog(addr common.Address, topics []common.Hash, data []byte) {
	b.db.AddLog(&types.Log{Address: addr, Topics: topics, Data: data, BlockNumber: b.height})
}
func (b *evmAccountBackend) BlockNumber() uint64     { return b.height }
func (b *evmAccountBackend) ChainID() uint64         { return b.chainID }
func (b *evmAccountBackend) FinalizedHeight() uint64 { return b.height }
func (b *evmAccountBackend) ActiveDelegateSnapshot() (uint64, [32]byte, [24]bn.DelegateKeyInfo, bool) {
	return 0, [32]byte{}, [24]bn.DelegateKeyInfo{}, false
}

func (b *evmAccountBackend) ContractCode(addr common.Address) ([]byte, error) {
	return bytes.Clone(b.db.GetCode(addr)), nil
}

func (b *evmAccountBackend) ReadContract(to common.Address, calldata []byte) ([]byte, error) {
	out, _, err := b.evm.StaticCall(b.caller, to, calldata, 15_000_000)
	return out, err
}

func (b *evmAccountBackend) SendExecution(to common.Address, amountRau *big.Int, calldata []byte) (*TxResult, error) {
	if amountRau == nil {
		amountRau = big.NewInt(0)
	}
	val, overflow := uint256.FromBig(amountRau)
	if overflow {
		return nil, bn.ErrOverflow
	}
	startLogs := len(b.db.Logs())
	var (
		ret      []byte
		deployed common.Address
		err      error
	)
	if to == (common.Address{}) {
		ret, deployed, _, err = b.evm.Create(b.caller, calldata, 20_000_000, val)
	} else {
		ret, _, err = b.evm.Call(b.caller, to, calldata, 20_000_000, val)
	}
	if err != nil {
		return nil, err
	}
	b.nonce++
	txHash := crypto.Keccak256Hash(b.caller[:], to[:], calldata, []byte{byte(b.nonce)})
	res := &TxResult{
		TxHash:      txHash.Hex(),
		ReturnData:  ret,
		BlockHeight: b.height,
	}
	if deployed != (common.Address{}) {
		res.ContractAddress = deployed.Hex()
	}
	for _, lg := range b.db.Logs()[startLogs:] {
		res.Logs = append(res.Logs, EventLog{
			Address: lg.Address,
			Topics:  lg.Topics,
			Data:    lg.Data,
		})
	}
	return res, nil
}

func (b *evmAccountBackend) ChainInfo() (ChainInfo, error) {
	return ChainInfo{
		NativeChainID:   bn.BunkerNetNativeChainID,
		EVMChainID:      b.chainID,
		BlockHeight:     b.height,
		FinalizedHeight: b.height,
	}, nil
}

func (b *evmAccountBackend) BlockHash(height uint64) ([32]byte, error) {
	return [32]byte{}, nil
}

func (b *evmAccountBackend) CallerAddress() (common.Address, error) {
	return b.caller, nil
}

func TestAccountLifecycleClientHelpers(t *testing.T) {
	r := require.New(t)
	abcCode, err := os.ReadFile(filepath.Join("..", "..", "pkg", "bunkernet", "account", "testdata", "abc.bin"))
	r.NoError(err)

	caller := common.HexToAddress("0x1111111111111111111111111111111111111111")
	recipient := common.HexToAddress("0x2222222222222222222222222222222222222222")
	client := newEVMAccountBackend(t, caller)

	// 1. Register ABC (WOTS-w16) + ML-DSA-44 + Lamport-HORS on 0x670001.
	pubABC, err := PublishCipher(PublishCipherParams{
		Code:           abcCode,
		WitnessMode:    "forgery",
		PubKeyMinBytes: account.ABCPubKeySize,
		PubKeyMaxBytes: account.ABCPubKeySize,
		SigMaxBytes:    account.ABCSigSize,
		MaxVerifyGas:   rv64im.MaxVerifyGasMainnet,
		CorpusURI:      "sha256:1111111111111111111111111111111111111111111111111111111111111111",
	}, client)
	r.NoError(err)
	r.Equal(uint16(0x8000), pubABC.SchemeID)

	mlDesc, err := arsenal.GetCipher(arsenal.CipherMLDSA44)
	r.NoError(err)
	pubML, err := PublishCipher(PublishCipherParams{
		Code:           mlDesc.Code,
		WitnessMode:    "forgery",
		PubKeyMinBytes: mlDesc.PubKeySize,
		PubKeyMaxBytes: mlDesc.PubKeySize,
		SigMaxBytes:    mlDesc.SigSize,
		MaxVerifyGas:   mlDesc.MaxVerifyGas,
		CorpusURI:      mlDesc.CorpusURI,
	}, client)
	r.NoError(err)
	r.Equal(uint16(0x8001), pubML.SchemeID)

	// 2. Deploy CipherAccountFactory.
	depRes, err := DeployAccountFactory(false, client)
	r.NoError(err)
	r.NotEmpty(depRes.FactoryEVM)
	r.NotEmpty(depRes.AccountImplEVM)
	r.NotEmpty(depRes.ImplementationEVM)
	factoryAddr := common.HexToAddress(depRes.FactoryEVM)

	// 3. Compute counterfactual address (online verified by default, rejects empty-code address).
	abcSeed := []byte("cli-abc-wots-secret-01")
	abcPK := ABCPublicKey(abcSeed)
	slhSeed := bytes.Repeat([]byte{0x55}, signer.SeedSize(pqcrypto.AlgSLHDSA192s))
	slhKey, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, slhSeed)
	r.NoError(err)
	slhPKHash := crypto.Keccak256Hash(slhKey.PublicKey().Bytes())
	salt := crypto.Keccak256Hash([]byte("cli-salt"))

	_, err = ComputeAccountAddress(ComputeAccountAddressParams{
		Factory:  recipient, // no contract code at recipient
		SchemeID: pubABC.SchemeID,
		PubKey:   abcPK,
		Salt:     salt,
	}, client)
	r.Error(err)

	addrRes, err := ComputeAccountAddress(ComputeAccountAddressParams{
		Factory:            factoryAddr,
		SchemeID:           pubABC.SchemeID,
		PubKey:             abcPK,
		RecoverySchemeID:   bn.SchemeSLHDSA192s,
		RecoveryPubKeyHash: slhPKHash,
		Salt:               salt,
	}, client)
	r.NoError(err)
	r.True(addrRes.VerifiedOnChain)
	r.False(addrRes.Offline)
	acctAddr := common.HexToAddress(addrRes.AccountEVM)

	// 4. Create account with 20 IOTX initial funding.
	twentyIOTX, err := ParseIOTXToRau("20")
	r.NoError(err)
	createRes, err := CreateAccount(CreateAccountParams{
		Factory:            factoryAddr,
		SchemeID:           pubABC.SchemeID,
		PubKey:             abcPK,
		RecoverySchemeID:   bn.SchemeSLHDSA192s,
		RecoveryPubKeyHash: slhPKHash,
		Salt:               salt,
		AmountRau:          twentyIOTX,
	}, client)
	r.NoError(err)
	r.Equal(acctAddr.Hex(), createRes.AccountEVM)

	// 5. Execute 5 IOTX transfer auto-detecting WOTS-w16 ABC from 0x670001 CodeHash!
	fiveIOTX, err := ParseIOTXToRau("5")
	r.NoError(err)
	digRes, err := ComputeAccountDigest(AccountDigestParams{
		Mode:     "intent",
		Account:  acctAddr,
		To:       recipient,
		ValueRau: fiveIOTX,
	}, client)
	r.NoError(err)
	r.Equal(uint64(0), digRes.Nonce)

	execRes, err := ExecAccount(ExecAccountParams{
		Account:  acctAddr,
		To:       recipient,
		ValueRau: fiveIOTX,
		Seed:     abcSeed,
	}, client)
	r.NoError(err)
	r.Equal(CipherABC, execRes.Cipher)
	r.Equal(digRes.Digest, execRes.Digest)
	r.Equal(uint256.MustFromBig(fiveIOTX), client.db.GetBalance(recipient))

	// 6. Rotate account to ML-DSA-44 using SLH-DSA recovery seed, then run batch + deploy using auto-detected ML-DSA-44!
	mlSeed := []byte("user-ml-dsa-44-wallet-seed-01")
	mlPK, err := CipherPublicKey(CipherMLDSA44, mlSeed)
	r.NoError(err)

	rotRes, err := RotateAccount(RotateAccountParams{
		Account:      acctAddr,
		NewSchemeID:  pubML.SchemeID,
		NewPubKey:    mlPK,
		RecoverySeed: slhSeed,
	}, client)
	r.NoError(err)
	r.Equal(uint64(1), rotRes.Nonce)
	r.NotEmpty(rotRes.TxHash)

	viewCall, err := account.PackAccountView("activeSchemeId")
	r.NoError(err)
	raw, err := client.ReadContract(acctAddr, viewCall)
	r.NoError(err)
	activeSID, err := account.UnpackUint16Output("activeSchemeId", raw)
	r.NoError(err)
	r.Equal(pubML.SchemeID, activeSID)

	// 6b. Batch transfer via auto-detected ML-DSA-44.
	oneIOTX, err := ParseIOTXToRau("1")
	r.NoError(err)
	batchRes, err := ExecBatchAccount(ExecBatchAccountParams{
		Account: acctAddr,
		Calls: []account.Call{
			{To: recipient, Value: oneIOTX},
			{To: recipient, Value: oneIOTX},
		},
		Seed: mlSeed,
	}, client)
	r.NoError(err)
	r.Equal(CipherMLDSA44, batchRes.Cipher)
	r.Equal(uint64(2), batchRes.Nonce)
	r.Equal(uint256.MustFromBig(new(big.Int).Mul(big.NewInt(7), big.NewInt(1e18))), client.db.GetBalance(recipient))

	// 6c. Direct CREATE2 contract deployment from the smart account via auto-detected ML-DSA-44.
	// Minimal initcode returning runtime 0x602a60005260206000f3 (returns 42).
	minimalInitCode := common.FromHex("600a600c600039600a6000f3602a60005260206000f3")
	deployRes, err := DeployContractAccount(DeployContractAccountParams{
		Account:    acctAddr,
		InitCode:   minimalInitCode,
		Salt:       salt,
		UseCreate2: true,
		Seed:       mlSeed,
	}, client)
	r.NoError(err)
	r.NotEmpty(deployRes.DeployedEVM)
	r.NotEmpty(client.db.GetCode(common.HexToAddress(deployRes.DeployedEVM)))

	// 6c-2. Plain CREATE deploy with logs-only RPC response (no ReturnData, matching rpcClient receipt polling).
	logsOnlyClient := &logsOnlyTxClient{Client: client}
	createDeployRes, err := DeployContractAccount(DeployContractAccountParams{
		Account:    acctAddr,
		ValueRau:   big.NewInt(0),
		InitCode:   minimalInitCode,
		UseCreate2: false,
		Seed:       mlSeed,
	}, logsOnlyClient)
	r.NoError(err)
	r.NotEmpty(createDeployRes.DeployedEVM)
	r.NotEmpty(client.db.GetCode(common.HexToAddress(createDeployRes.DeployedEVM)))

	// 6d. Rotate recovery key using SLH-DSA-192s to ML-DSA-44 recovery.
	rec2Hash := crypto.Keccak256Hash(mlPK)
	rotRecRes, err := RotateRecoveryAccount(RotateRecoveryParams{
		Account:               acctAddr,
		NewRecoverySchemeID:   pubML.SchemeID,
		NewRecoveryPubKeyHash: rec2Hash,
		Seed:                  slhSeed,
	}, client)
	r.NoError(err)
	r.Equal("rotateRecovery", rotRecRes.Method)

	// 7. Offline mode checks.
	offDeploy, err := DeployAccountFactory(true, nil)
	r.NoError(err)
	r.True(offDeploy.Action.Offline)
	r.Contains(offDeploy.String(), "Bytecode")

	offAddr, err := ComputeAccountAddress(ComputeAccountAddressParams{
		Factory:  factoryAddr,
		SchemeID: pubML.SchemeID,
		PubKey:   mlPK,
		Salt:     salt,
		Offline:  true,
	}, nil)
	r.NoError(err)
	r.True(offAddr.Offline)
	r.False(offAddr.VerifiedOnChain)

	offExec, err := ExecAccount(ExecAccountParams{
		Account:  acctAddr,
		To:       recipient,
		ValueRau: fiveIOTX,
		Nonce:    5,
		HasNonce: true,
		Cipher:   CipherMLDSA44,
		Seed:     mlSeed,
		Offline:  true,
	}, nil)
	r.NoError(err)
	r.True(offExec.Action.Offline)
	r.Equal(bn.BunkerNetEVMChainID, offExec.ChainID)

	// 8. Stateful XMSS (xmss_10_192) allows read-only pubkey derivation, but MUST reject stateless auto-signing.
	xmssSeed := []byte("xmss-stateful-seed-01")
	xmssPK, err := CipherPublicKey(CipherXMSS10192, xmssSeed)
	r.NoError(err)
	r.NotEmpty(xmssPK)
	_, _, err = CipherSign(CipherXMSS10192, xmssSeed, [32]byte{1})
	r.ErrorContains(err, "stateful")
}

type logsOnlyTxClient struct {
	Client
}

func (c *logsOnlyTxClient) SendExecution(to common.Address, amountRau *big.Int, calldata []byte) (*TxResult, error) {
	res, err := c.Client.SendExecution(to, amountRau, calldata)
	if res != nil {
		res.ReturnData = nil
	}
	return res, err
}

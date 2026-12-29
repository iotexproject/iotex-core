// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqaccount_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-address/address"
	"github.com/mohae/deepcopy"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/api"
	apitypes "github.com/iotexproject/iotex-core/v2/api/types"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/chainservice"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/p2p"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// testIIP64SystemHook deploys the EIP-2470 Deterministic Deployment Proxy at
// AtlanticBlockHeight and optionally installs the IIP-64 §5.3 disabled-algorithm
// governance oracle at 0x000000000000000000000000000000000064000c when triggered.
type testIIP64SystemHook struct {
	disabledAlg atomic.Uint32
}

func (p *testIIP64SystemHook) Name() string { return "test_iip64_sys_hook" }

func (p *testIIP64SystemHook) Register(r *protocol.Registry) error {
	return r.Register(p.Name(), p)
}

func (p *testIIP64SystemHook) ForceRegister(r *protocol.Registry) error {
	return r.ForceRegister(p.Name(), p)
}

func (p *testIIP64SystemHook) Handle(context.Context, action.Envelope, protocol.StateManager) (*action.Receipt, error) {
	return nil, nil
}

func (p *testIIP64SystemHook) Validate(context.Context, action.Envelope, protocol.StateReader) error {
	return nil
}

func (p *testIIP64SystemHook) ReadState(context.Context, protocol.StateReader, []byte, ...[]byte) ([]byte, uint64, error) {
	return nil, 0, protocol.ErrUnimplemented
}

func (p *testIIP64SystemHook) CreatePreStates(ctx context.Context, sm protocol.StateManager) error {
	g := genesis.MustExtractGenesisContext(ctx)
	blkCtx := protocol.MustGetBlockCtx(ctx)
	bcCtx := protocol.MustGetBlockchainCtx(ctx)

	var addrs []address.Address
	var codes [][]byte

	if blkCtx.BlockHeight == g.AtlanticBlockHeight {
		eip2470Eth := common.HexToAddress(pq.CanonicalCreate2Deployer)
		eip2470Io, err := address.FromBytes(eip2470Eth.Bytes())
		if err != nil {
			return err
		}
		eip2470Runtime := pq.MustDecodeHex(
			"7fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffe03601600081602082378035828234f58015156039578182fd5b8082525050506014600cf3",
		)
		addrs = append(addrs, eip2470Io)
		codes = append(codes, eip2470Runtime)
	}

	if alg := p.disabledAlg.Swap(0); alg != 0 {
		oracleIo, err := address.FromBytes(pqaccountTestOracleAddr().Bytes())
		if err != nil {
			return err
		}
		// Bytecode returning uint256(1) iff uint16(calldataload(4)) == alg.
		oracleCode := []byte{
			byte(vm.PUSH1), 4, byte(vm.CALLDATALOAD),
			byte(vm.PUSH2), byte(alg >> 8), byte(alg), byte(vm.EQ),
			byte(vm.PUSH0), byte(vm.MSTORE),
			byte(vm.PUSH1), 32, byte(vm.PUSH0), byte(vm.RETURN),
		}
		addrs = append(addrs, oracleIo)
		codes = append(codes, oracleCode)
	}

	if len(addrs) == 0 {
		return nil
	}

	sysIo, err := address.FromBytes(common.HexToAddress("0xfffffffffffffffffffffffffffffffffffffffe").Bytes())
	if err != nil {
		return err
	}
	acc, err := accountutil.LoadOrCreateAccount(sm, sysIo)
	if err != nil {
		return err
	}
	sctx := protocol.WithActionCtx(ctx, protocol.ActionCtx{
		Caller:   sysIo,
		Nonce:    acc.PendingNonceConsideringFreshAccount(),
		GasPrice: big.NewInt(0),
	})
	blkCtx.BaseFee = nil
	blkCtx.GasLimit = math.MaxUint64
	sctx = protocol.WithBlockCtx(sctx, blkCtx)
	sctx = evm.WithHelperCtx(sctx, evm.HelperContext{
		DepositGasFunc: func(context.Context, protocol.StateManager, *big.Int, ...protocol.DepositOption) ([]*action.TransactionLog, error) {
			return nil, nil
		},
		GetBlockHash: bcCtx.GetBlockHash,
		GetBlockTime: bcCtx.GetBlockTime,
	})
	return evm.DeploySystemContracts(sctx, sm, addrs, codes)
}

func pqaccountTestOracleAddr() common.Address {
	return common.HexToAddress("0x000000000000000000000000000000000064000c")
}

type atlanticE2EHarness struct {
	t             *testing.T
	cs            *chainservice.ChainService
	sysHook       *testIIP64SystemHook
	rpcURL        string
	funderECDSA   *ecdsa.PrivateKey
	funderEth     common.Address
	funderKeyPath string

	mu       sync.Mutex
	nextTime time.Time
}

func startAtlanticE2EHarness(t *testing.T) *atlanticE2EHarness {
	t.Helper()
	r := require.New(t)
	dir := t.TempDir()

	funderPrivKey := identityset.PrivateKey(28)
	funderIo := identityset.Address(28)
	funderECDSA, err := crypto.HexToECDSA(funderPrivKey.HexString())
	r.NoError(err)
	funderEth := crypto.PubkeyToAddress(funderECDSA.PublicKey)
	funderKeyPath := filepath.Join(dir, "funder.hex")
	r.NoError(os.WriteFile(funderKeyPath, []byte("0x"+funderPrivKey.HexString()+"\n"), 0o600))

	cfg := deepcopy.Copy(config.Default).(config.Config)
	cfg.Consensus.Scheme = config.NOOPScheme
	cfg.Chain.ID = 1
	cfg.Chain.EVMNetworkID = 4689
	cfg.Chain.ProducerPrivKey = identityset.PrivateKey(0).HexString()
	cfg.Chain.ChainDBPath = filepath.Join(dir, "chain.db")
	cfg.Chain.TrieDBPath = filepath.Join(dir, "trie.db")
	cfg.Chain.TrieDBPatchFile = ""
	cfg.Chain.IndexDBPath = filepath.Join(dir, "index.db")
	cfg.Chain.BloomfilterIndexDBPath = filepath.Join(dir, "bloom.db")
	cfg.Chain.CandidateIndexDBPath = filepath.Join(dir, "cand.db")
	cfg.Chain.StakingIndexDBPath = filepath.Join(dir, "staking.db")
	cfg.Chain.ContractStakingIndexDBPath = filepath.Join(dir, "cstaking.db")
	cfg.Chain.SGDIndexDBPath = filepath.Join(dir, "sgd.db")
	cfg.Chain.BlobStoreDBPath = filepath.Join(dir, "blob.db")
	cfg.ActPool.MinGasPriceStr = "0"
	cfg.ActPool.Store = nil
	cfg.Chain.EnableAsyncIndexWrite = false
	cfg.Plugins[config.GatewayPlugin] = true
	// Set non-zero HTTPPort so cs.NewAPIServer builds CoreService (we serve HTTP via httptest.NewServer).
	cfg.API.GRPCPort = 0
	cfg.API.WebSocketPort = 0
	cfg.API.HTTPPort = 1

	g := genesis.TestDefault()
	g.PacificBlockHeight = 0
	g.AleutianBlockHeight = 0
	g.BeringBlockHeight = 0
	g.CookBlockHeight = 0
	g.DardanellesBlockHeight = 0
	g.DaytonaBlockHeight = 0
	g.EasterBlockHeight = 0
	g.FairbankBlockHeight = 0
	g.FbkMigrationBlockHeight = 0
	g.GreenlandBlockHeight = 0
	g.HawaiiBlockHeight = 0
	g.IcelandBlockHeight = 0
	g.JutlandBlockHeight = 0
	g.KamchatkaBlockHeight = 0
	g.LordHoweBlockHeight = 0
	g.MidwayBlockHeight = 0
	g.NewfoundlandBlockHeight = 0
	g.OkhotskBlockHeight = 0
	g.PalauBlockHeight = 0
	g.QuebecBlockHeight = 0
	g.RedseaBlockHeight = 0
	g.SumatraBlockHeight = 0
	g.TsunamiBlockHeight = 0
	g.UpernavikBlockHeight = 0
	g.VanuatuBlockHeight = 1
	g.WakeBlockHeight = 1
	g.XinguBlockHeight = 1
	g.XinguBetaBlockHeight = 1
	g.YapBlockHeight = 1
	g.YapBetaBlockHeight = 1
	g.ZanzibarBlockHeight = math.MaxUint64
	g.ZanzibarBetaBlockHeight = math.MaxUint64
	g.ZanzibarGammaBlockHeight = math.MaxUint64
	g.AtlanticBlockHeight = 2
	// Fund sponsor account with 1,000,000 IOTX.
	g.InitBalanceMap[funderIo.String()] = "1000000000000000000000000"
	cfg.Genesis = g

	builder := chainservice.NewBuilder(cfg)
	builder.SetP2PAgent(p2p.NewDummyAgent())
	cs, err := builder.Build()
	r.NoError(err)

	sysHook := &testIIP64SystemHook{}
	r.NoError(sysHook.Register(cs.Registry()))

	apiSvr, err := cs.NewAPIServer(cfg.API, false)
	r.NoError(err)
	r.NotNil(apiSvr)
	r.NoError(cs.Blockchain().AddSubscriber(apiSvr))

	ctx := context.Background()
	r.NoError(cs.Start(ctx))
	r.NoError(apiSvr.CoreService().Start(ctx))
	t.Cleanup(func() {
		_ = apiSvr.CoreService().Stop(ctx)
		_ = cs.Stop(ctx)
	})

	h := &atlanticE2EHarness{
		t:             t,
		cs:            cs,
		sysHook:       sysHook,
		funderECDSA:   funderECDSA,
		funderEth:     funderEth,
		funderKeyPath: funderKeyPath,
		nextTime:      time.Unix(cs.Blockchain().Genesis().Timestamp, 0).Add(10 * time.Second),
	}

	// Mint Block 1 (Yap/Vanuatu) and Block 2 (Atlantic activation + EIP-2470 deployer).
	h.mintBlock()
	h.mintBlock()
	r.Equal(uint64(2), cs.Blockchain().TipHeight())

	web3Handler := api.NewWeb3Handler(apiSvr.CoreService(), "", 100)
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, readErr := io.ReadAll(req.Body)
		require.NoError(t, readErr)

		var respBuf bytes.Buffer
		err := web3Handler.HandlePOSTReq(
			req.Context(),
			bytes.NewReader(body),
			apitypes.NewResponseWriter(func(in any) (int, error) {
				raw, mErr := json.Marshal(in)
				if mErr != nil {
					return 0, mErr
				}
				return respBuf.Write(raw)
			}),
		)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		// Auto-mint a block synchronously whenever eth_sendRawTransaction succeeds!
		if bytes.Contains(body, []byte(`"eth_sendRawTransaction"`)) {
			var rpcResp struct {
				Result string          `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			if json.Unmarshal(respBuf.Bytes(), &rpcResp) == nil && len(rpcResp.Error) == 0 && strings.HasPrefix(rpcResp.Result, "0x") {
				h.mintBlock()
			}
		}

		w.Header().Set("Content-Type", "application/json; charset=UTF-8")
		_, _ = w.Write(respBuf.Bytes())
	}))
	t.Cleanup(httpSrv.Close)
	h.rpcURL = httpSrv.URL

	// Deploy all 4 canonical IIP-64 §10.1 contracts via EIP-2470 proxy using real EIP-1559 transactions!
	h.deployCanonicalIIP64Contracts()
	return h
}

func (h *atlanticE2EHarness) mintBlock() {
	h.mu.Lock()
	defer h.mu.Unlock()
	ts := h.nextTime
	h.nextTime = h.nextTime.Add(5 * time.Second)
	blk, err := h.cs.Blockchain().MintNewBlock(ts)
	require.NoError(h.t, err)
	require.NoError(h.t, h.cs.Blockchain().CommitBlock(blk))
	h.cs.ActionPool().Reset()
}

func (h *atlanticE2EHarness) sendSponsorTx(to *common.Address, value *big.Int, data []byte, gasLimit uint64) common.Hash {
	h.t.Helper()
	r := require.New(h.t)
	ctx := context.Background()

	funderIo, err := address.FromBytes(h.funderEth.Bytes())
	r.NoError(err)
	acc, err := accountutil.AccountState(ctx, h.cs.StateFactory(), funderIo)
	r.NoError(err)
	nonce := acc.PendingNonceConsideringFreshAccount()

	cid := big.NewInt(4689)
	inner := &types.DynamicFeeTx{
		ChainID:   cid,
		Nonce:     nonce,
		GasTipCap: big.NewInt(1_000_000_000),
		GasFeeCap: big.NewInt(2_000_000_000_000),
		Gas:       gasLimit,
		To:        to,
		Value:     value,
		Data:      data,
	}
	signedTx, err := types.SignNewTx(h.funderECDSA, types.NewLondonSigner(cid), inner)
	r.NoError(err)
	raw, err := signedTx.MarshalBinary()
	r.NoError(err)

	reqBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "eth_sendRawTransaction",
		"params":  []any{"0x" + hex.EncodeToString(raw)},
	})
	resp, err := http.Post(h.rpcURL, "application/json", bytes.NewReader(reqBody))
	r.NoError(err)
	defer func() { _ = resp.Body.Close() }()
	var rpcResp struct {
		Result string          `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	r.NoError(json.NewDecoder(resp.Body).Decode(&rpcResp))
	r.Empty(rpcResp.Error, "eth_sendRawTransaction error: %s", string(rpcResp.Error))

	// Verify receipt status == 0x1.
	rcptReq, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "eth_getTransactionReceipt",
		"params":  []any{rpcResp.Result},
	})
	rcptResp, err := http.Post(h.rpcURL, "application/json", bytes.NewReader(rcptReq))
	r.NoError(err)
	defer func() { _ = rcptResp.Body.Close() }()
	var rcptOut struct {
		Result struct {
			Status          string `json:"status"`
			ContractAddress string `json:"contractAddress"`
		} `json:"result"`
	}
	r.NoError(json.NewDecoder(rcptResp.Body).Decode(&rcptOut))
	r.Equal("0x1", rcptOut.Result.Status, "sponsor tx %s reverted", rpcResp.Result)
	return common.HexToHash(rpcResp.Result)
}

func (h *atlanticE2EHarness) deployCanonicalIIP64Contracts() {
	r := require.New(h.t)
	eip2470 := common.HexToAddress(pq.CanonicalCreate2Deployer)
	zeroSalt := common.HexToHash(pq.CanonicalCreate2Salt)

	deployVia2470 := func(initCode []byte) {
		payload := append(append([]byte(nil), zeroSalt.Bytes()...), initCode...)
		floorGas, err := action.FloorDataGas(payload)
		r.NoError(err)
		gasLim := floorGas + 3_500_000
		if gasLim < 6_000_000 {
			gasLim = 6_000_000
		}
		h.sendSponsorTx(&eip2470, big.NewInt(0), payload, gasLim)
	}

	// 1. PQProofVerifierAdapter
	deployVia2470(pq.MustDecodeHex(pq.PQProofVerifierAdapterBin))
	// 2. EIP8141FrameOps
	deployVia2470(pq.MustDecodeHex(pq.EIP8141FrameOpsBin))

	// 3. IoTeXPQAccount canonical singleton
	type keySpec struct {
		AlgID  uint16 `abi:"algID"`
		PubKey []byte `abi:"pubKey"`
	}
	acctABI := pq.IoTeXPQAccountABI()
	acctArgs, err := acctABI.Pack(
		"",
		common.HexToAddress(pq.PQProofVerifierAdapterAddr),
		common.HexToAddress(pq.EIP8141FrameOpsAddr),
		keySpec{}, keySpec{}, false, uint64(0), []byte{}, []byte{},
	)
	r.NoError(err)
	singletonInit := append(pq.MustDecodeHex(pq.IoTeXPQAccountBin), acctArgs...)
	deployVia2470(singletonInit)

	// 4. IoTeXPQAccountFactory
	factoryABI := pq.IoTeXPQAccountFactoryABI()
	factoryArgs, err := factoryABI.Pack(
		"",
		common.HexToAddress(pq.PQProofVerifierAdapterAddr),
		common.HexToAddress(pq.EIP8141FrameOpsAddr),
	)
	r.NoError(err)
	factoryInit := append(pq.MustDecodeHex(pq.IoTeXPQAccountFactoryBin), factoryArgs...)
	deployVia2470(factoryInit)
}

func (h *atlanticE2EHarness) deploySimpleStorageTarget() common.Address {
	r := require.New(h.t)
	// Minimal storage/getter contract:
	// - If calldatasize == 0: PUSH0 SLOAD, PUSH0 MSTORE, PUSH1 32, PUSH0 RETURN
	// - Else: PUSH0 CALLDATALOAD, PUSH0 SSTORE, STOP
	runtime := []byte{
		byte(vm.CALLDATASIZE),
		byte(vm.PUSH1), 0x0c,
		byte(vm.JUMPI),
		byte(vm.PUSH0), byte(vm.SLOAD),
		byte(vm.PUSH0), byte(vm.MSTORE),
		byte(vm.PUSH1), 0x20, byte(vm.PUSH0), byte(vm.RETURN),
		byte(vm.JUMPDEST),
		byte(vm.PUSH0), byte(vm.CALLDATALOAD),
		byte(vm.PUSH0), byte(vm.SSTORE),
		byte(vm.STOP),
	}
	initCode := []byte{
		0x60, byte(len(runtime)),
		0x60, 0x0a,
		0x5f,
		0x39,
		0x60, byte(len(runtime)),
		0x5f,
		0xf3,
	}
	initCode = append(initCode, runtime...)

	txHash := h.sendSponsorTx(nil, big.NewInt(0), initCode, 500_000)
	rcptReq, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "eth_getTransactionReceipt",
		"params":  []any{txHash.Hex()},
	})
	resp, err := http.Post(h.rpcURL, "application/json", bytes.NewReader(rcptReq))
	r.NoError(err)
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		Result struct {
			ContractAddress string `json:"contractAddress"`
		} `json:"result"`
	}
	r.NoError(json.NewDecoder(resp.Body).Decode(&out))
	r.True(common.IsHexAddress(out.Result.ContractAddress))
	return common.HexToAddress(out.Result.ContractAddress)
}

func (h *atlanticE2EHarness) ethCall(to common.Address, dataHex string) []byte {
	r := require.New(h.t)
	reqBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "eth_call",
		"params":  []any{map[string]string{"to": to.Hex(), "data": dataHex}, "latest"},
	})
	resp, err := http.Post(h.rpcURL, "application/json", bytes.NewReader(reqBody))
	r.NoError(err)
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		Result string `json:"result"`
	}
	r.NoError(json.NewDecoder(resp.Body).Decode(&out))
	raw, err := hex.DecodeString(strings.TrimPrefix(out.Result, "0x"))
	r.NoError(err)
	return raw
}

// TestPQAccountCLIEndToEndAtlantic spins up a real in-process Atlantic node +
// Web3 JSON-RPC server with all 4 canonical IIP-64 contracts deployed at their
// exact Mainnet CREATE2 addresses and exercises the full CLI lifecycle:
//   - Flow A: predict -> create --wait -> info (NATIVE_PQ_CONTRACT) -> send --wait
//     (native IOTX + --ttl expiry, arbitrary --data contract call, external
//     ECDSA-sponsored FrameTx) -> rotate --wait (single->single, single->hybrid,
//     hybrid->single) -> send --wait
//   - Flow B: info (LEGACY_EOA) -> upgrade --wait (self-funded EOA + PQ-sponsored
//     zero-balance EOA) -> info (PQ_LOCKED_EOA, 0xef0101) -> send --wait ->
//     bump-nonce --wait -> info (keyNonce == 2)
//   - Flow C: activate 0x64000c oracle disabling ML-DSA-65 -> recover-anchor --wait ->
//     info -> send --wait
func TestPQAccountCLIEndToEndAtlantic(t *testing.T) {
	r := require.New(t)
	h := startAtlanticE2EHarness(t)
	dir := t.TempDir()
	pwFile := writePasswordFile(t, dir, "pw.txt", "atlantic-e2e-pw")

	ml65Key1, _, _ := writeTestPQKeyFile(t, dir, "ml65_1.json", "ML-DSA-65", "atlantic-e2e-pw")
	ml44Key1, _, _ := writeTestPQKeyFile(t, dir, "ml44_1.json", "ML-DSA-44", "atlantic-e2e-pw")
	ml87Key1, _, _ := writeTestPQKeyFile(t, dir, "ml87_1.json", "ML-DSA-87", "atlantic-e2e-pw")
	slh192Key1, _, _ := writeTestPQKeyFile(t, dir, "slh192_1.json", "SLH-DSA-SHA2-192s", "atlantic-e2e-pw")
	slh192Key2, _, _ := writeTestPQKeyFile(t, dir, "slh192_2.json", "SLH-DSA-SHA2-192s", "atlantic-e2e-pw")

	runJSON := func(args ...string) map[string]any {
		t.Helper()
		fullArgs := append([]string{"--endpoint", h.rpcURL}, args...)
		stdout, stderr, err := execPQAccountCLI(t, "json", fullArgs...)
		r.NoError(err, "CLI failed for %v\nstdout=%s\nstderr=%s", args, stdout, stderr)
		r.Empty(stderr)
		env := mustDecodeJSONEnvelope(t, stdout)
		r.Equal("result", env.MessageType, "envelope: %+v", env)
		return env.Message
	}

	// =========================================================================
	// FLOW A: predict -> create -> info -> send -> rotate -> send
	// =========================================================================
	predRes := runJSON("predict", "--keyfile", ml65Key1, "--salt", "0x42")
	predictedAddrHex := predRes["predicted_address"].(string)
	predictedAddr := common.HexToAddress(predictedAddrHex)

	// Before deployment, predicted address is LEGACY_EOA with 0 balance.
	preCreateInfo := runJSON("info", predictedAddrHex)
	r.Equal("LEGACY_EOA", preCreateInfo["account_state"])

	// Deploy native PQ smart account via IoTeXPQAccountFactory (`create --wait`).
	createRes := runJSON(
		"create",
		"--keyfile", ml65Key1,
		"--password-file", pwFile,
		"--salt", "0x42",
		"--sponsor-ecdsa-key", h.funderKeyPath,
		"--wait",
	)
	r.Equal(predictedAddrHex, createRes["account"])
	createRcpt := createRes["receipt"].(map[string]any)
	r.Equal(float64(1), createRcpt["status"])

	// `info` now classifies it as NATIVE_PQ_CONTRACT with ML-DSA-65 and keyNonce == 1!
	nativeInfo := runJSON("info", predictedAddrHex)
	r.Equal("NATIVE_PQ_CONTRACT", nativeInfo["account_state"])
	r.Equal(true, nativeInfo["initialized"])
	r.Equal(false, nativeInfo["is_hybrid"])
	r.Equal("ML-DSA-65", nativeInfo["primary_scheme"])
	r.Equal(float64(1), nativeInfo["key_nonce"])

	// Fund the native PQ smart account with 1,000 IOTX.
	fiftyIOTX, _ := new(big.Int).SetString("1000000000000000000000", 10)
	h.sendSponsorTx(&predictedAddr, fiftyIOTX, nil, 100_000)

	// 1. `send --wait` native IOTX value transfer (2.5 IOTX) + `--ttl 10m` (live FrameTxExpiryVerifier!).
	bobAddr := common.HexToAddress("0x000000000000000000000000000000000000b0b9")
	sendValRes := runJSON(
		"send",
		"--from", predictedAddrHex,
		"--keyfile", ml65Key1,
		"--password-file", pwFile,
		"--to", bobAddr.Hex(),
		"--value", "2.5",
		"--ttl", "10m",
		"--wait",
	)
	sendValRcpt := sendValRes["receipt"].(map[string]any)
	r.Equal(float64(1), sendValRcpt["status"])
	r.Equal(strings.ToLower(predictedAddrHex), strings.ToLower(sendValRcpt["payer"].(string)))
	// Frames: 0=PQ PROOF, 1=validateFrame VERIFY, 2=ExpiryVerifier VERIFY, 3=SENDER transfer -> 4 frameReceipts!
	r.Len(sendValRcpt["frame_receipts"].([]any), 4)

	bobInfo := runJSON("info", bobAddr.Hex())
	r.Equal("2500000000000000000", bobInfo["balance_wei"])

	// 2. `send --wait` arbitrary `--data` contract call!
	storageTarget := h.deploySimpleStorageTarget()
	const storedWordHex = "0x00000000000000000000000000000000000000000000000000000000cafebabe"
	runJSON(
		"send",
		"--from", predictedAddrHex,
		"--keyfile", ml65Key1,
		"--password-file", pwFile,
		"--to", storageTarget.Hex(),
		"--data", storedWordHex,
		"--wait",
	)
	gotWord := h.ethCall(storageTarget, "0x")
	r.Equal(common.HexToHash(storedWordHex), common.BytesToHash(gotWord))

	// 3. `send --wait` with external ECDSA fee payer (`--payer-ecdsa-key`): PQ account balance only loses transfer value, 0 gas!
	beforeSponsoredBal := runJSON("info", predictedAddrHex)["balance_wei"].(string)
	sponsoredSend := runJSON(
		"send",
		"--from", predictedAddrHex,
		"--keyfile", ml65Key1,
		"--password-file", pwFile,
		"--payer-ecdsa-key", h.funderKeyPath,
		"--to", bobAddr.Hex(),
		"--value-wei", "1000",
		"--wait",
	)
	spRcpt := sponsoredSend["receipt"].(map[string]any)
	r.Equal(strings.ToLower(h.funderEth.Hex()), strings.ToLower(spRcpt["payer"].(string)))
	afterSponsoredBal := runJSON("info", predictedAddrHex)["balance_wei"].(string)
	beforeBig, _ := new(big.Int).SetString(beforeSponsoredBal, 10)
	afterBig, _ := new(big.Int).SetString(afterSponsoredBal, 10)
	r.Equal(big.NewInt(1000), new(big.Int).Sub(beforeBig, afterBig), "external payer must pay 100% of gas fee")

	// 4. `rotate --wait` (Single ML-DSA-65 -> Single ML-DSA-44, keyNonce 1 -> 2), then `send --wait` with ML-DSA-44!
	runJSON(
		"rotate",
		"--account", predictedAddrHex,
		"--current-keyfile", ml65Key1,
		"--new-keyfile", ml44Key1,
		"--password-file", pwFile,
		"--wait",
	)
	infoAfterRot1 := runJSON("info", predictedAddrHex)
	r.Equal("ML-DSA-44", infoAfterRot1["primary_scheme"])
	r.Equal(float64(2), infoAfterRot1["key_nonce"])

	// 5. `rotate --wait` (Single ML-DSA-44 -> Unlocked 2-of-2 Hybrid ML-DSA-65 + SLH-DSA-SHA2-192s, keyNonce 2 -> 3), then 2-of-2 `send --wait`!
	runJSON(
		"rotate",
		"--account", predictedAddrHex,
		"--current-keyfile", ml44Key1,
		"--new-primary-keyfile", ml65Key1,
		"--new-secondary-keyfile", slh192Key1,
		"--password-file", pwFile,
		"--wait",
	)
	infoAfterRot2 := runJSON("info", predictedAddrHex)
	r.Equal(true, infoAfterRot2["is_hybrid"])
	r.Equal(false, infoAfterRot2["is_hybrid_required"])
	r.Equal("ML-DSA-65", infoAfterRot2["primary_scheme"])
	r.Equal("SLH-DSA-SHA2-192s", infoAfterRot2["secondary_scheme"])
	r.Equal(float64(3), infoAfterRot2["key_nonce"])

	runJSON(
		"send",
		"--from", predictedAddrHex,
		"--primary-keyfile", ml65Key1,
		"--secondary-keyfile", slh192Key1,
		"--password-file", pwFile,
		"--to", bobAddr.Hex(),
		"--value-wei", "500",
		"--wait",
	)

	// 6. `rotate --wait` (`downgradeToSingleKey`: Unlocked Hybrid -> Single ML-DSA-87, keyNonce 3 -> 4), then `send --wait` with ML-DSA-87!
	runJSON(
		"rotate",
		"--account", predictedAddrHex,
		"--current-primary-keyfile", ml65Key1,
		"--current-secondary-keyfile", slh192Key1,
		"--new-keyfile", ml87Key1,
		"--password-file", pwFile,
		"--wait",
	)
	infoAfterRot3 := runJSON("info", predictedAddrHex)
	r.Equal(false, infoAfterRot3["is_hybrid"])
	r.Equal("ML-DSA-87", infoAfterRot3["primary_scheme"])
	r.Equal(float64(4), infoAfterRot3["key_nonce"])

	runJSON(
		"send",
		"--from", predictedAddrHex,
		"--keyfile", ml87Key1,
		"--password-file", pwFile,
		"--to", bobAddr.Hex(),
		"--value-wei", "500",
		"--wait",
	)

	// =========================================================================
	// FLOW B: info (LEGACY_EOA) -> upgrade --wait -> info (PQ_LOCKED_EOA) -> send -> bump-nonce -> info
	// =========================================================================
	eoa1KeyPath, _, eoa1Addr := writeECDSAKeyHexFile(t, dir, "eoa1.hex")
	twentyIOTX, _ := new(big.Int).SetString("500000000000000000000", 10)
	h.sendSponsorTx(&eoa1Addr, twentyIOTX, nil, 100_000)

	r.Equal("LEGACY_EOA", runJSON("info", eoa1Addr.Hex())["account_state"])

	upg1Res := runJSON(
		"upgrade",
		"--ecdsa-key", eoa1KeyPath,
		"--keyfile", ml65Key1,
		"--password-file", pwFile,
		"--wait",
	)
	upg1Rcpt := upg1Res["receipt"].(map[string]any)
	r.Equal(float64(1), upg1Rcpt["status"])
	r.Equal(strings.ToLower(eoa1Addr.Hex()), strings.ToLower(upg1Rcpt["payer"].(string)))
	r.Len(upg1Rcpt["frame_receipts"].([]any), 4)

	eoa1Info := runJSON("info", eoa1Addr.Hex())
	r.Equal("PQ_LOCKED_EOA", eoa1Info["account_state"])
	r.Equal("0xef0101", eoa1Info["delegation_prefix"])
	r.Equal(pq.IoTeXPQAccountSingletonAddr, eoa1Info["delegation_target"])
	r.Equal(true, eoa1Info["canonical_singleton"])
	r.Equal("ML-DSA-65", eoa1Info["primary_scheme"])
	r.Equal(float64(1), eoa1Info["key_nonce"])

	// Re-attempting `upgrade` on an already 0xef0101-locked EOA fails cleanly at preflight!
	_, _, dupErr := execPQAccountCLI(t, "json",
		"--endpoint", h.rpcURL,
		"upgrade", "--ecdsa-key", eoa1KeyPath, "--keyfile", ml65Key1, "--password-file", pwFile,
	)
	r.Error(dupErr)

	// `send --wait` from the upgraded same-0x PQ_LOCKED_EOA!
	runJSON(
		"send",
		"--from", eoa1Addr.Hex(),
		"--keyfile", ml65Key1,
		"--password-file", pwFile,
		"--to", bobAddr.Hex(),
		"--value", "1",
		"--wait",
	)

	// `bump-nonce --wait` increments keyNonce from 1 to 2!
	runJSON(
		"bump-nonce",
		"--account", eoa1Addr.Hex(),
		"--keyfile", ml65Key1,
		"--password-file", pwFile,
		"--wait",
	)
	r.Equal(float64(2), runJSON("info", eoa1Addr.Hex())["key_nonce"])

	// Also upgrade a ZERO-BALANCE EOA into a locked 2-of-2 hybrid account sponsored by the native PQ account (`--payer-pq-account`)!
	eoa2KeyPath, _, eoa2Addr := writeECDSAKeyHexFile(t, dir, "eoa2_zero_bal.hex")
	upg2Res := runJSON(
		"upgrade",
		"--ecdsa-key", eoa2KeyPath,
		"--primary-keyfile", ml65Key1,
		"--secondary-keyfile", slh192Key1,
		"--lock-hybrid",
		"--password-file", pwFile,
		"--payer-pq-account", predictedAddrHex,
		"--payer-pq-keyfile", ml87Key1,
		"--payer-pq-password-file", pwFile,
		"--wait",
	)
	upg2Rcpt := upg2Res["receipt"].(map[string]any)
	r.Equal(strings.ToLower(predictedAddrHex), strings.ToLower(upg2Rcpt["payer"].(string)))

	eoa2Info := runJSON("info", eoa2Addr.Hex())
	r.Equal("PQ_LOCKED_EOA", eoa2Info["account_state"])
	r.Equal(true, eoa2Info["is_hybrid"])
	r.Equal(true, eoa2Info["is_hybrid_required"])
	r.Equal("ML-DSA-65", eoa2Info["primary_scheme"])
	r.Equal("SLH-DSA-SHA2-192s", eoa2Info["secondary_scheme"])

	// =========================================================================
	// FLOW C: Governance disables ML-DSA-65 (0x0002) in 0x64000c -> recover-anchor --wait -> send --wait!
	// =========================================================================
	h.sysHook.disabledAlg.Store(uint32(0x0002))
	h.mintBlock()

	// Recover `eoa2Addr` using ONLY its surviving Core Hash Anchor (`slh192Key1`) — zero access to `ml65Key1`! —
	// into healthy `ML-DSA-87 + SLH-DSA-SHA2-192s`, sponsored by the native PQ account (`--sponsor-pq-account`)!
	recRes := runJSON(
		"recover-anchor",
		"--account", eoa2Addr.Hex(),
		"--anchor-keyfile", slh192Key1,
		"--new-primary-keyfile", ml87Key1,
		"--new-secondary-keyfile", slh192Key2,
		"--password-file", pwFile,
		"--sponsor-pq-account", predictedAddrHex,
		"--sponsor-pq-keyfile", ml87Key1,
		"--sponsor-pq-password-file", pwFile,
		"--wait",
	)
	r.Equal(float64(1), recRes["receipt"].(map[string]any)["status"])

	eoa2AfterRec := runJSON("info", eoa2Addr.Hex())
	r.Equal("ML-DSA-87", eoa2AfterRec["primary_scheme"])
	r.Equal("SLH-DSA-SHA2-192s", eoa2AfterRec["secondary_scheme"])
	r.Equal(true, eoa2AfterRec["is_hybrid_required"])
	r.Equal(float64(2), eoa2AfterRec["key_nonce"])

	// Fund `eoa2Addr` and send a 2-of-2 hybrid FrameTx with its recovered `ML-DSA-87 + SLH-DSA-SHA2-192s` bundle!
	h.sendSponsorTx(&eoa2Addr, twentyIOTX, nil, 100_000)
	runJSON(
		"send",
		"--from", eoa2Addr.Hex(),
		"--primary-keyfile", ml87Key1,
		"--secondary-keyfile", slh192Key2,
		"--password-file", pwFile,
		"--to", bobAddr.Hex(),
		"--value", "1",
		"--wait",
	)
}

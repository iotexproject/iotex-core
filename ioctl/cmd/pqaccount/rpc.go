// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqaccount

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
)

const (
	defaultMainnetWeb3Endpoint = "https://babel-api.mainnet.iotex.io"
	defaultTestnetWeb3Endpoint = "https://babel-api.testnet.iotex.io"
	defaultHTTPTimeout         = 30 * time.Second
	schemeHTTPS                = "https"
)

// resolveRPCURL resolves the JSON-RPC endpoint from an explicit CLI flag,
// environment override, or ioctl's configured endpoint, defaulting schemeless
// hosts to HTTPS.
func resolveRPCURL(flagEndpoint string) (string, error) {
	ep := strings.TrimSpace(flagEndpoint)
	if ep == "" {
		ep = strings.TrimSpace(os.Getenv("IOCTL_WEB3_ENDPOINT"))
	}
	if ep == "" {
		switch cfgEp := strings.TrimSpace(config.ReadConfig.Endpoint); cfgEp {
		case "", "api.iotex.one:443":
			ep = defaultMainnetWeb3Endpoint
		case "api.testnet.iotex.one:443":
			ep = defaultTestnetWeb3Endpoint
		default:
			ep = cfgEp
		}
	}
	if ep == "" {
		return "", output.NewError(output.ConfigError, "no JSON-RPC endpoint configured; pass --endpoint <https://host:port>", nil)
	}
	if strings.Contains(ep, "://") {
		u, err := url.Parse(ep)
		plainScheme := strings.TrimSuffix(schemeHTTPS, "s")
		if err != nil || u.Host == "" || (!strings.EqualFold(u.Scheme, schemeHTTPS) && !strings.EqualFold(u.Scheme, plainScheme)) {
			return "", output.NewError(output.ConfigError, fmt.Sprintf("invalid JSON-RPC endpoint URL %q", ep), err)
		}
		return u.String(), nil
	}
	u := &url.URL{
		Scheme: schemeHTTPS,
		Host:   ep,
	}
	return u.String(), nil
}

// rpcClient is a minimal Ethereum Web3 JSON-RPC 2.0 client supporting Type 0x06 FrameTx receipts.
type rpcClient struct {
	endpoint   string
	httpClient *http.Client
	nextID     atomic.Uint64
}

func newRPCClient(endpoint string, customHTTP *http.Client) (*rpcClient, error) {
	resolvedURL, err := resolveRPCURL(endpoint)
	if err != nil {
		return nil, err
	}
	hc := customHTTP
	if hc == nil {
		hc = &http.Client{Timeout: defaultHTTPTimeout}
	}
	return &rpcClient{
		endpoint:   resolvedURL,
		httpClient: hc,
	}, nil
}

type jsonRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      uint64 `json:"id"`
	Method  string `json:"method"`
	Params  []any  `json:"params"`
}

type jsonRPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *jsonRPCError) Error() string {
	if len(e.Data) > 0 {
		var dataStr string
		if json.Unmarshal(e.Data, &dataStr) == nil && strings.HasPrefix(dataStr, "0x") {
			if decoded := decodePQCustomError(dataStr); decoded != "" {
				return fmt.Sprintf("JSON-RPC error %d: %s (%s)", e.Code, e.Message, decoded)
			}
			return fmt.Sprintf("JSON-RPC error %d: %s (data=%s)", e.Code, e.Message, dataStr)
		}
	}
	return fmt.Sprintf("JSON-RPC error %d: %s", e.Code, e.Message)
}

func decodePQCustomError(hexData string) string {
	raw, err := decodeHexBytes(hexData)
	if err != nil || len(raw) < 4 {
		return ""
	}
	var sel [4]byte
	copy(sel[:], raw[:4])
	for _, contractABI := range []abi.ABI{pq.IoTeXPQAccountABI(), pq.IoTeXPQAccountFactoryABI()} {
		cABI := contractABI
		if abiErr, findErr := cABI.ErrorByID(sel); findErr == nil && abiErr != nil {
			return abiErr.Sig
		}
	}
	return ""
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      uint64          `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

func (c *rpcClient) callRaw(ctx context.Context, method string, params ...any) (json.RawMessage, error) {
	if params == nil {
		params = []any{}
	}
	reqBody, err := json.Marshal(jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      c.nextID.Add(1),
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("%s failed against %s: %w", method, c.endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("failed to read %s response: %w", method, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s returned HTTP %d: %s", method, resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	var rpcResp jsonRPCResponse
	if err := json.Unmarshal(respBytes, &rpcResp); err != nil {
		return nil, fmt.Errorf("invalid JSON-RPC response for %s: %w", method, err)
	}
	if rpcResp.Error != nil {
		return nil, rpcResp.Error
	}
	return rpcResp.Result, nil
}

func (c *rpcClient) callHexString(ctx context.Context, method string, params ...any) (string, error) {
	raw, err := c.callRaw(ctx, method, params...)
	if err != nil {
		return "", err
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("unexpected %s result %s: %w", method, string(raw), err)
	}
	return s, nil
}

func parseHexUint64(s string) (uint64, error) {
	trimmed := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s), "0x"), "0X")
	if trimmed == "" {
		return 0, nil
	}
	return strconv.ParseUint(trimmed, 16, 64)
}

func parseHexBigInt(s string) (*big.Int, error) {
	trimmed := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s), "0x"), "0X")
	if trimmed == "" {
		return big.NewInt(0), nil
	}
	n, ok := new(big.Int).SetString(trimmed, 16)
	if !ok {
		return nil, fmt.Errorf("invalid hex quantity %q", s)
	}
	return n, nil
}

func (c *rpcClient) ChainID(ctx context.Context) (uint64, error) {
	s, err := c.callHexString(ctx, "eth_chainId")
	if err != nil {
		return 0, err
	}
	return parseHexUint64(s)
}

func (c *rpcClient) BlockNumber(ctx context.Context) (uint64, error) {
	s, err := c.callHexString(ctx, "eth_blockNumber")
	if err != nil {
		return 0, err
	}
	return parseHexUint64(s)
}

func (c *rpcClient) LatestBlockTimestamp(ctx context.Context) (uint64, error) {
	raw, err := c.callRaw(ctx, "eth_getBlockByNumber", "latest", false)
	if err != nil {
		return 0, err
	}
	var blk struct {
		Timestamp string `json:"timestamp"`
	}
	if err := json.Unmarshal(raw, &blk); err != nil || blk.Timestamp == "" {
		return uint64(time.Now().Unix()), nil
	}
	return parseHexUint64(blk.Timestamp)
}

func (c *rpcClient) GetBalance(ctx context.Context, addr common.Address) (*big.Int, error) {
	s, err := c.callHexString(ctx, "eth_getBalance", addr.Hex(), "latest")
	if err != nil {
		return nil, err
	}
	return parseHexBigInt(s)
}

func (c *rpcClient) GetTransactionCount(ctx context.Context, addr common.Address, tag string) (uint64, error) {
	if tag == "" {
		tag = "latest"
	}
	s, err := c.callHexString(ctx, "eth_getTransactionCount", addr.Hex(), tag)
	if err != nil {
		return 0, err
	}
	return parseHexUint64(s)
}

func (c *rpcClient) GetCode(ctx context.Context, addr common.Address) ([]byte, error) {
	s, err := c.callHexString(ctx, "eth_getCode", addr.Hex(), "latest")
	if err != nil {
		return nil, err
	}
	return decodeHexBytes(s)
}

func (c *rpcClient) EthCall(ctx context.Context, to common.Address, data []byte) ([]byte, error) {
	callObj := map[string]string{
		"to":   to.Hex(),
		"data": "0x" + hex.EncodeToString(data),
	}
	s, err := c.callHexString(ctx, "eth_call", callObj, "latest")
	if err != nil {
		return nil, err
	}
	return decodeHexBytes(s)
}

func (c *rpcClient) GasPrice(ctx context.Context) (*big.Int, error) {
	s, err := c.callHexString(ctx, "eth_gasPrice")
	if err != nil {
		return nil, err
	}
	return parseHexBigInt(s)
}

func (c *rpcClient) MaxPriorityFeePerGas(ctx context.Context) (*big.Int, error) {
	s, err := c.callHexString(ctx, "eth_maxPriorityFeePerGas")
	if err != nil {
		return big.NewInt(1_000_000_000), nil
	}
	return parseHexBigInt(s)
}

func (c *rpcClient) SendRawTransaction(ctx context.Context, rawTx []byte) (common.Hash, error) {
	s, err := c.callHexString(ctx, "eth_sendRawTransaction", "0x"+hex.EncodeToString(rawTx))
	if err != nil {
		return common.Hash{}, err
	}
	return common.HexToHash(s), nil
}

// FrameReceiptItem represents one per-frame execution receipt entry in a Type 0x06 FrameTx receipt.
type FrameReceiptItem struct {
	Index      int    `json:"index"`
	Status     uint64 `json:"status"`
	StatusText string `json:"status_text"`
	GasUsed    uint64 `json:"gas_used"`
}

// RPCReceipt represents a parsed eth_getTransactionReceipt result (including IIP-64 FrameTx fields).
type RPCReceipt struct {
	TransactionHash   string             `json:"transaction_hash"`
	Type              string             `json:"type"`
	Status            uint64             `json:"status"`
	BlockNumber       uint64             `json:"block_number"`
	BlockHash         string             `json:"block_hash"`
	From              string             `json:"from"`
	To                string             `json:"to,omitempty"`
	ContractAddress   string             `json:"contract_address,omitempty"`
	Payer             string             `json:"payer,omitempty"`
	GasUsed           uint64             `json:"gas_used"`
	EffectiveGasPrice string             `json:"effective_gas_price,omitempty"`
	FrameReceipts     []FrameReceiptItem `json:"frame_receipts,omitempty"`
}

func frameStatusText(status uint64) string {
	switch status {
	case 0:
		return "FAILED"
	case 1:
		return "SUCCEEDED"
	case 2:
		return "SKIPPED"
	default:
		return fmt.Sprintf("UNKNOWN(%d)", status)
	}
}

func (c *rpcClient) GetTransactionReceipt(ctx context.Context, txHash common.Hash) (*RPCReceipt, error) {
	raw, err := c.callRaw(ctx, "eth_getTransactionReceipt", txHash.Hex())
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var wire struct {
		TransactionHash   string  `json:"transactionHash"`
		Type              string  `json:"type"`
		Status            string  `json:"status"`
		BlockNumber       string  `json:"blockNumber"`
		BlockHash         string  `json:"blockHash"`
		From              string  `json:"from"`
		To                *string `json:"to"`
		ContractAddress   *string `json:"contractAddress"`
		Payer             string  `json:"payer"`
		GasUsed           string  `json:"gasUsed"`
		EffectiveGasPrice string  `json:"effectiveGasPrice"`
		FrameReceipts     []struct {
			Status  string `json:"status"`
			GasUsed string `json:"gasUsed"`
		} `json:"frameReceipts"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("failed to decode transaction receipt: %w", err)
	}
	status, _ := parseHexUint64(wire.Status)
	blkNum, _ := parseHexUint64(wire.BlockNumber)
	gasUsed, _ := parseHexUint64(wire.GasUsed)

	out := &RPCReceipt{
		TransactionHash:   wire.TransactionHash,
		Type:              wire.Type,
		Status:            status,
		BlockNumber:       blkNum,
		BlockHash:         wire.BlockHash,
		From:              wire.From,
		Payer:             wire.Payer,
		GasUsed:           gasUsed,
		EffectiveGasPrice: wire.EffectiveGasPrice,
	}
	if wire.To != nil {
		out.To = *wire.To
	}
	if wire.ContractAddress != nil {
		out.ContractAddress = *wire.ContractAddress
	}
	if len(wire.FrameReceipts) > 0 {
		out.FrameReceipts = make([]FrameReceiptItem, len(wire.FrameReceipts))
		for i, fr := range wire.FrameReceipts {
			st, _ := parseHexUint64(fr.Status)
			gu, _ := parseHexUint64(fr.GasUsed)
			out.FrameReceipts[i] = FrameReceiptItem{
				Index:      i,
				Status:     st,
				StatusText: frameStatusText(st),
				GasUsed:    gu,
			}
		}
	}
	return out, nil
}

func (c *rpcClient) WaitForReceipt(ctx context.Context, txHash common.Hash, pollInterval time.Duration) (*RPCReceipt, error) {
	if pollInterval <= 0 {
		pollInterval = 250 * time.Millisecond
	}
	for {
		rcpt, err := c.GetTransactionReceipt(ctx, txHash)
		if err != nil {
			return nil, err
		}
		if rcpt != nil {
			return rcpt, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("timed out waiting for transaction %s receipt: %w", txHash.Hex(), ctx.Err())
		case <-time.After(pollInterval):
		}
	}
}

// OnChainPQConfig holds the decoded return tuple of IoTeXPQAccount.getAccountConfig()
// plus currentBundleHash(), proofVerifier(), and frameOps().
type OnChainPQConfig struct {
	Initialized         bool        `json:"initialized"`
	IsHybrid            bool        `json:"is_hybrid"`
	IsHybridRequired    bool        `json:"is_hybrid_required"`
	KeyNonce            uint64      `json:"key_nonce"`
	PrimaryAlgID        uint16      `json:"primary_alg_id"`
	PrimaryScheme       string      `json:"primary_scheme"`
	PrimaryPubKeyHash   common.Hash `json:"primary_pubkey_hash"`
	PrimaryKeyHash      common.Hash `json:"primary_key_hash"`
	SecondaryAlgID      uint16      `json:"secondary_alg_id"`
	SecondaryScheme     string      `json:"secondary_scheme"`
	SecondaryPubKeyHash common.Hash `json:"secondary_pubkey_hash"`
	SecondaryKeyHash    common.Hash `json:"secondary_key_hash"`
	BundleHash          common.Hash `json:"bundle_hash"`
	ProofVerifier       string      `json:"proof_verifier,omitempty"`
	FrameOps            string      `json:"frame_ops,omitempty"`
}

func (c *rpcClient) callOptionalAddressView(ctx context.Context, addr common.Address, method string) string {
	acctABI := pq.IoTeXPQAccountABI()
	cd, err := acctABI.Pack(method)
	if err != nil {
		return ""
	}
	ret, err := c.EthCall(ctx, addr, cd)
	if err != nil || len(ret) != common.HashLength {
		return ""
	}
	vals, err := acctABI.Unpack(method, ret)
	if err != nil || len(vals) != 1 {
		return ""
	}
	return vals[0].(common.Address).Hex()
}

func (c *rpcClient) resolveOnChainBundleHash(ctx context.Context, addr common.Address, cfg *OnChainPQConfig) common.Hash {
	if cfg.PrimaryAlgID == 0 {
		return common.Hash{}
	}
	fallback := BundleHash(cfg.PrimaryAlgID, cfg.PrimaryPubKeyHash, cfg.SecondaryAlgID, cfg.SecondaryPubKeyHash)
	cd, err := pq.IoTeXPQAccountABI().Pack("currentBundleHash")
	if err != nil {
		return fallback
	}
	ret, err := c.EthCall(ctx, addr, cd)
	if err != nil || len(ret) != common.HashLength {
		return fallback
	}
	return common.BytesToHash(ret)
}

// queryPQAccountConfig queries IoTeXPQAccount.getAccountConfig() (and optional
// currentBundleHash/proofVerifier/frameOps) via eth_call. Returns (nil, false, nil)
// if the target contract does not implement IoTeXPQAccount's getAccountConfig() interface.
func (c *rpcClient) queryPQAccountConfig(ctx context.Context, addr common.Address) (*OnChainPQConfig, bool, error) {
	acctABI := pq.IoTeXPQAccountABI()
	cd, err := acctABI.Pack("getAccountConfig")
	if err != nil {
		return nil, false, err
	}
	ret, err := c.EthCall(ctx, addr, cd)
	if err != nil {
		var rpcErr *jsonRPCError
		if errors.As(err, &rpcErr) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if len(ret) != 8*common.HashLength {
		return nil, false, nil
	}
	vals, err := acctABI.Unpack("getAccountConfig", ret)
	if err != nil || len(vals) != 8 {
		return nil, false, nil
	}

	cfg := &OnChainPQConfig{
		PrimaryAlgID:        vals[0].(uint16),
		SecondaryAlgID:      vals[1].(uint16),
		IsHybridRequired:    vals[2].(bool),
		KeyNonce:            vals[3].(uint64),
		PrimaryPubKeyHash:   common.Hash(vals[4].([32]byte)),
		SecondaryPubKeyHash: common.Hash(vals[5].([32]byte)),
		PrimaryKeyHash:      common.Hash(vals[6].([32]byte)),
		SecondaryKeyHash:    common.Hash(vals[7].([32]byte)),
		ProofVerifier:       c.callOptionalAddressView(ctx, addr, "proofVerifier"),
		FrameOps:            c.callOptionalAddressView(ctx, addr, "frameOps"),
	}
	if cfg.PrimaryAlgID == 0 && cfg.ProofVerifier == "" {
		return nil, false, nil
	}
	cfg.Initialized = cfg.PrimaryAlgID != 0
	cfg.IsHybrid = cfg.SecondaryAlgID != 0
	cfg.PrimaryScheme = FormatAlgName(cfg.PrimaryAlgID)
	cfg.SecondaryScheme = FormatAlgName(cfg.SecondaryAlgID)
	cfg.BundleHash = c.resolveOnChainBundleHash(ctx, addr, cfg)
	return cfg, true, nil
}

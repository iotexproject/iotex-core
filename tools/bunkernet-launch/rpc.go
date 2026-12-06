// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/pkg/errors"
)

// RPCClient talks to a BunkerNet Web3 JSON-RPC endpoint.
type RPCClient struct {
	Endpoint string
	ChainIDN uint64
	http     *http.Client
	reqID    atomic.Uint64

	nonceMu sync.Mutex
	nonces  map[common.Address]uint64
}

// TxLog represents an EVM log entry in a transaction receipt.
type TxLog struct {
	Address string   `json:"address"`
	Topics  []string `json:"topics"`
	Data    string   `json:"data"`
}

// TxReceipt represents a subset of eth_getTransactionReceipt fields.
type TxReceipt struct {
	TransactionHash string  `json:"transactionHash"`
	ContractAddress string  `json:"contractAddress"`
	BlockNumber     string  `json:"blockNumber"`
	BlockHash       string  `json:"blockHash"`
	GasUsed         string  `json:"gasUsed"`
	Status          string  `json:"status"`
	Logs            []TxLog `json:"logs"`
}

// BlockNumberUint64 parses the hex BlockNumber of the receipt.
func (r *TxReceipt) BlockNumberUint64() (uint64, error) {
	return parseHexUint64(r.BlockNumber)
}

// NewRPCClient constructs a Web3 JSON-RPC client targeting endpoint.
func NewRPCClient(endpoint string, chainID uint64) *RPCClient {
	return &RPCClient{
		Endpoint: endpoint,
		ChainIDN: chainID,
		http:     &http.Client{Timeout: 95 * time.Second},
		nonces:   make(map[common.Address]uint64),
	}
}

type jsonRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      uint64 `json:"id"`
	Method  string `json:"method"`
	Params  []any  `json:"params"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      uint64          `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    any    `json:"data,omitempty"`
	} `json:"error,omitempty"`
}

func (c *RPCClient) rawCall(ctx context.Context, method string, params ...any) (json.RawMessage, error) {
	const maxAttempts = 4
	for attempt := 0; attempt < maxAttempts; attempt++ {
		res, err := c.rawCallOnce(ctx, method, params...)
		if err == nil {
			return res, nil
		}
		// IoTeX non-archive "latest" state queries can briefly straddle a simultaneous
		// block commit and report "historical state at height N is not available ...".
		msg := err.Error()
		if attempt < maxAttempts-1 &&
			(strings.Contains(msg, "historical state at height") || strings.Contains(msg, "not available on a non-archive node")) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(50 * time.Millisecond):
				continue
			}
		}
		return nil, err
	}
	return nil, errors.New("unreachable")
}

func (c *RPCClient) rawCallOnce(ctx context.Context, method string, params ...any) (json.RawMessage, error) {
	if params == nil {
		params = []any{}
	}
	payload, err := json.Marshal(jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      c.reqID.Add(1),
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, errors.Errorf("rpc %s status %d: %s", method, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var rpcResp jsonRPCResponse
	if err := json.Unmarshal(body, &rpcResp); err != nil {
		return nil, errors.Wrapf(err, "decode rpc %s response: %s", method, string(body))
	}
	if rpcResp.Error != nil {
		return nil, errors.Errorf("rpc %s error (%d): %s", method, rpcResp.Error.Code, rpcResp.Error.Message)
	}
	return rpcResp.Result, nil
}

// ChainIDHex returns the raw hex string from eth_chainId.
func (c *RPCClient) ChainIDHex(ctx context.Context) (string, error) {
	raw, err := c.rawCall(ctx, "eth_chainId")
	if err != nil {
		return "", err
	}
	var out string
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	return out, nil
}

// BlockNumber returns the current eth_blockNumber.
func (c *RPCClient) BlockNumber(ctx context.Context) (uint64, error) {
	raw, err := c.rawCall(ctx, "eth_blockNumber")
	if err != nil {
		return 0, err
	}
	var hexStr string
	if err := json.Unmarshal(raw, &hexStr); err != nil {
		return 0, err
	}
	return parseHexUint64(hexStr)
}

// BlockHash returns the block hash at height via eth_getBlockByNumber.
func (c *RPCClient) BlockHash(ctx context.Context, height uint64) (common.Hash, error) {
	raw, err := c.rawCall(ctx, "eth_getBlockByNumber", fmt.Sprintf("0x%x", height), false)
	if err != nil {
		return common.Hash{}, err
	}
	var blk struct {
		Hash string `json:"hash"`
	}
	if err := json.Unmarshal(raw, &blk); err != nil {
		return common.Hash{}, err
	}
	if blk.Hash == "" {
		return common.Hash{}, errors.Errorf("block %d not found", height)
	}
	return common.HexToHash(blk.Hash), nil
}

// Balance returns the Rau balance of addr via eth_getBalance.
func (c *RPCClient) Balance(ctx context.Context, addr common.Address) (*big.Int, error) {
	raw, err := c.rawCall(ctx, "eth_getBalance", addr.Hex(), "latest")
	if err != nil {
		return nil, err
	}
	var hexStr string
	if err := json.Unmarshal(raw, &hexStr); err != nil {
		return nil, err
	}
	return parseHexBigInt(hexStr)
}

// PendingNonce returns the pending nonce for addr via eth_getTransactionCount.
func (c *RPCClient) PendingNonce(ctx context.Context, addr common.Address) (uint64, error) {
	raw, err := c.rawCall(ctx, "eth_getTransactionCount", addr.Hex(), "pending")
	if err != nil {
		return 0, err
	}
	var hexStr string
	if err := json.Unmarshal(raw, &hexStr); err != nil {
		return 0, err
	}
	return parseHexUint64(hexStr)
}

// GasPrice returns the current gas price (floored at 1 Qev).
func (c *RPCClient) GasPrice(ctx context.Context) (*big.Int, error) {
	raw, err := c.rawCall(ctx, "eth_gasPrice")
	if err != nil {
		return nil, err
	}
	var hexStr string
	if err := json.Unmarshal(raw, &hexStr); err != nil {
		return nil, err
	}
	gp, err := parseHexBigInt(hexStr)
	if err != nil {
		return nil, err
	}
	floor := big.NewInt(unit.Qev)
	if gp.Cmp(floor) < 0 {
		gp = floor
	}
	return gp, nil
}

// CodeAt returns the contract bytecode at addr via eth_getCode.
func (c *RPCClient) CodeAt(ctx context.Context, addr common.Address) ([]byte, error) {
	raw, err := c.rawCall(ctx, "eth_getCode", addr.Hex(), "latest")
	if err != nil {
		return nil, err
	}
	var outHex string
	if err := json.Unmarshal(raw, &outHex); err != nil {
		return nil, err
	}
	return hex.DecodeString(strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(outHex), "0x"), "0X"))
}

// EstimateGas calls eth_estimateGas for the given call/deploy parameters.
func (c *RPCClient) EstimateGas(ctx context.Context, from common.Address, to *common.Address, value *big.Int, data []byte) (uint64, error) {
	callObj := map[string]any{
		"data": "0x" + hex.EncodeToString(data),
	}
	if from != (common.Address{}) {
		callObj["from"] = from.Hex()
	}
	if to != nil {
		callObj["to"] = to.Hex()
	}
	if value != nil && value.Sign() > 0 {
		callObj["value"] = fmt.Sprintf("0x%x", value)
	}
	raw, err := c.rawCall(ctx, "eth_estimateGas", callObj, "latest")
	if err != nil {
		return 0, err
	}
	var hexStr string
	if err := json.Unmarshal(raw, &hexStr); err != nil {
		return 0, err
	}
	return parseHexUint64(hexStr)
}

// Call executes an eth_call against to with calldata data and returns the raw output bytes.
func (c *RPCClient) Call(ctx context.Context, from, to common.Address, data []byte, gas uint64) ([]byte, error) {
	callObj := map[string]any{
		"to":   to.Hex(),
		"data": "0x" + hex.EncodeToString(data),
	}
	if from != (common.Address{}) {
		callObj["from"] = from.Hex()
	}
	if gas > 0 {
		callObj["gas"] = fmt.Sprintf("0x%x", gas)
	}
	raw, err := c.rawCall(ctx, "eth_call", callObj, "latest")
	if err != nil {
		return nil, err
	}
	var outHex string
	if err := json.Unmarshal(raw, &outHex); err != nil {
		return nil, err
	}
	return hex.DecodeString(strings.TrimPrefix(outHex, "0x"))
}

// SendTx signs an EIP-155 transaction for ChainIDN and submits it via eth_sendRawTransaction.
func (c *RPCClient) SendTx(ctx context.Context, keyHex string, to common.Address, value *big.Int, data []byte, gasLimit uint64) (common.Hash, error) {
	return c.SendTxToPtr(ctx, keyHex, &to, value, data, gasLimit)
}

// SendTxToPtr signs an EIP-155 transaction (contract creation when to is nil) and submits it via eth_sendRawTransaction.
func (c *RPCClient) SendTxToPtr(ctx context.Context, keyHex string, to *common.Address, value *big.Int, data []byte, gasLimit uint64) (common.Hash, error) {
	priv, err := crypto.HexToECDSA(strings.TrimPrefix(strings.TrimSpace(keyHex), "0x"))
	if err != nil {
		return common.Hash{}, errors.Wrap(err, "parse ecdsa key")
	}
	return c.sendTxECDSAPtr(ctx, priv, to, value, data, gasLimit)
}

// SendTxECDSA signs and submits a transaction using an ECDSA private key.
func (c *RPCClient) SendTxECDSA(ctx context.Context, priv *ecdsa.PrivateKey, to common.Address, value *big.Int, data []byte, gasLimit uint64) (common.Hash, error) {
	return c.sendTxECDSAPtr(ctx, priv, &to, value, data, gasLimit)
}

func (c *RPCClient) sendTxECDSAPtr(ctx context.Context, priv *ecdsa.PrivateKey, to *common.Address, value *big.Int, data []byte, gasLimit uint64) (common.Hash, error) {
	from := crypto.PubkeyToAddress(priv.PublicKey)
	if value == nil {
		value = big.NewInt(0)
	}
	if gasLimit == 0 {
		gasLimit = 5_000_000
	}
	gp, err := c.GasPrice(ctx)
	if err != nil {
		gp = big.NewInt(unit.Qev)
	}

	c.nonceMu.Lock()
	nonce, err := c.PendingNonce(ctx, from)
	if err != nil {
		c.nonceMu.Unlock()
		return common.Hash{}, err
	}
	if localNext, ok := c.nonces[from]; ok && localNext > nonce {
		nonce = localNext
	}
	c.nonces[from] = nonce + 1
	c.nonceMu.Unlock()

	tx := types.NewTx(&types.LegacyTx{
		Nonce:    nonce,
		GasPrice: gp,
		Gas:      gasLimit,
		To:       to,
		Value:    value,
		Data:     data,
	})
	signed, err := types.SignTx(tx, types.NewEIP155Signer(new(big.Int).SetUint64(c.ChainIDN)), priv)
	if err != nil {
		return common.Hash{}, err
	}
	rawTx, err := signed.MarshalBinary()
	if err != nil {
		return common.Hash{}, err
	}
	raw, err := c.rawCall(ctx, "eth_sendRawTransaction", "0x"+hex.EncodeToString(rawTx))
	if err != nil {
		c.nonceMu.Lock()
		delete(c.nonces, from)
		c.nonceMu.Unlock()
		return common.Hash{}, err
	}
	var txHashHex string
	if err := json.Unmarshal(raw, &txHashHex); err != nil {
		return common.Hash{}, err
	}
	return common.HexToHash(txHashHex), nil
}

// SendSignedTxRaw submits a pre-signed Ethereum transaction verbatim via
// eth_sendRawTransaction without advancing the client's local nonce cache.
func (c *RPCClient) SendSignedTxRaw(ctx context.Context, signed *types.Transaction) (common.Hash, error) {
	if signed == nil {
		return common.Hash{}, errors.New("nil transaction")
	}
	rawTx, err := signed.MarshalBinary()
	if err != nil {
		return common.Hash{}, err
	}
	raw, err := c.rawCallOnce(ctx, "eth_sendRawTransaction", "0x"+hex.EncodeToString(rawTx))
	if err != nil {
		return common.Hash{}, err
	}
	var txHashHex string
	if err := json.Unmarshal(raw, &txHashHex); err != nil {
		return common.Hash{}, err
	}
	return common.HexToHash(txHashHex), nil
}

// DeployContract deploys initCode via a contract-creation transaction and returns the deployed address and receipt.
func (c *RPCClient) DeployContract(ctx context.Context, keyHex string, value *big.Int, initCode []byte, gasLimit uint64, timeout time.Duration) (common.Address, *TxReceipt, error) {
	txHash, err := c.SendTxToPtr(ctx, keyHex, nil, value, initCode, gasLimit)
	if err != nil {
		return common.Address{}, nil, err
	}
	rcpt, err := c.WaitReceipt(ctx, txHash, timeout)
	if err != nil {
		return common.Address{}, rcpt, err
	}
	if !common.IsHexAddress(rcpt.ContractAddress) {
		return common.Address{}, rcpt, errors.Errorf("missing contractAddress in deploy receipt %s", txHash.Hex())
	}
	addr := common.HexToAddress(rcpt.ContractAddress)
	if addr == (common.Address{}) {
		return common.Address{}, rcpt, errors.Errorf("zero contractAddress in deploy receipt %s", txHash.Hex())
	}
	return addr, rcpt, nil
}

// SendAndWait submits a transaction and waits for a successful receipt.
func (c *RPCClient) SendAndWait(ctx context.Context, keyHex string, to common.Address, value *big.Int, data []byte, gasLimit uint64, timeout time.Duration) (*TxReceipt, error) {
	txHash, err := c.SendTx(ctx, keyHex, to, value, data, gasLimit)
	if err != nil {
		return nil, err
	}
	return c.WaitReceipt(ctx, txHash, timeout)
}

// WaitReceipt polls eth_getTransactionReceipt until confirmed or timeout.
func (c *RPCClient) WaitReceipt(ctx context.Context, txHash common.Hash, timeout time.Duration) (*TxReceipt, error) {
	deadline := time.Now().Add(timeout)
	for {
		raw, err := c.rawCall(ctx, "eth_getTransactionReceipt", txHash.Hex())
		if err == nil && len(raw) > 0 && string(raw) != "null" {
			var rcpt TxReceipt
			if uerr := json.Unmarshal(raw, &rcpt); uerr == nil && rcpt.BlockNumber != "" {
				if rcpt.Status != "0x1" {
					return &rcpt, errors.Errorf("tx %s reverted (status=%s block=%s)", txHash.Hex(), rcpt.Status, rcpt.BlockNumber)
				}
				return &rcpt, nil
			}
		}
		if time.Now().After(deadline) {
			return nil, errors.Errorf("timeout waiting for receipt %s", txHash.Hex())
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

// WaitForBlock waits until eth_blockNumber >= targetHeight.
func (c *RPCClient) WaitForBlock(ctx context.Context, targetHeight uint64, timeout time.Duration) (uint64, error) {
	deadline := time.Now().Add(timeout)
	for {
		h, err := c.BlockNumber(ctx)
		if err == nil && h >= targetHeight {
			return h, nil
		}
		if time.Now().After(deadline) {
			return 0, errors.Errorf("timeout waiting for block %d", targetHeight)
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// WaitForHealthy waits until eth_chainId responds and block number reaches minBlock.
func (c *RPCClient) WaitForHealthy(ctx context.Context, minBlock uint64, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		idHex, err := c.ChainIDHex(ctx)
		if err == nil && strings.EqualFold(idHex, fmt.Sprintf("0x%x", c.ChainIDN)) {
			h, berr := c.BlockNumber(ctx)
			if berr == nil && h >= minBlock {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return errors.Errorf("timeout waiting for healthy RPC at %s (expected chainId 0x%x, minBlock %d)", c.Endpoint, c.ChainIDN, minBlock)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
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
	v, ok := new(big.Int).SetString(trimmed, 16)
	if !ok {
		return nil, errors.Errorf("invalid hex big int %q", s)
	}
	return v, nil
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/grpc-ecosystem/go-grpc-middleware/util/metautils"
	iotexcrypto "github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	coreaction "github.com/iotexproject/iotex-core/v2/action"
	bncli "github.com/iotexproject/iotex-core/v2/ioctl/bunkernet"
	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/account"
	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/action"
	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
	bn "github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
)

const (
	defaultRPCTimeout     = 15 * time.Second
	defaultReceiptTimeout = 60 * time.Second
	defaultExecGasLimit   = uint64(20000000)
)

var evmChainIDFallback = map[uint32]uint64{
	1: bn.MainnetEVMChainID,
	2: 4690,
	3: bn.BunkerNetEVMChainID,
}

type rpcClient struct {
	wait         bool
	assumeYes    bool
	hasGasLimit  bool
	gasLimit     uint64
	hasGasPrice  bool
	gasPrice     string
	nonce        uint64
	signerFlag   string
	password     string
	rpcTimeout   time.Duration
	cachedSigner *common.Address

	signerResolver func() (string, error)
	keyLoader      func(signer, password string) (iotexcrypto.PrivateKey, error)
	confirmFn      func(prompt string) (bool, error)

	mu   sync.Mutex
	conn *grpc.ClientConn
	api  iotexapi.APIServiceClient
}

func (c *rpcClient) applyWriteFlags(cmd *cobra.Command) {
	if cmd == nil {
		return
	}
	flags := cmd.Flags()
	if v, err := flags.GetUint64("gas-limit"); err == nil {
		c.gasLimit = v
		c.hasGasLimit = true
	}
	if v, err := flags.GetString("gas-price"); err == nil {
		c.gasPrice = v
		c.hasGasPrice = true
	}
	if v, err := flags.GetUint64("nonce"); err == nil {
		c.nonce = v
	}
	if v, err := flags.GetString("signer"); err == nil && v != "" {
		c.signerFlag = v
	}
	if v, err := flags.GetBool("assume-yes"); err == nil {
		c.assumeYes = v
	}
	if v, err := flags.GetBool("wait"); err == nil {
		c.wait = v
	}
	if v, err := flags.GetString("password"); err == nil && v != "" {
		c.password = v
	}
}

func (c *rpcClient) effectiveTimeout() time.Duration {
	if c.rpcTimeout > 0 {
		return c.rpcTimeout
	}
	return defaultRPCTimeout
}

// Close closes the underlying pooled gRPC connection if opened.
func (c *rpcClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return nil
	}
	err := c.conn.Close()
	c.conn = nil
	c.api = nil
	return err
}

func (c *rpcClient) apiClient() (iotexapi.APIServiceClient, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.api != nil {
		return c.api, nil
	}
	conn, err := util.ConnectToEndpoint(config.ReadConfig.SecureConnect && !config.Insecure)
	if err != nil {
		return nil, output.NewError(output.NetworkError, "failed to connect to endpoint", err)
	}
	c.conn = conn
	c.api = iotexapi.NewAPIServiceClient(conn)
	return c.api, nil
}

func (c *rpcClient) rpcContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		timeout = c.effectiveTimeout()
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	if jwtMD, err := util.JwtAuth(); err == nil {
		ctx = metautils.NiceMD(jwtMD).ToOutgoing(ctx)
	}
	return ctx, cancel
}

func wrapRPCError(err error, fallbackMsg string) error {
	if sta, ok := status.FromError(err); ok {
		return output.NewError(output.APIError, sta.Message(), nil)
	}
	return output.NewError(output.NetworkError, fallbackMsg, err)
}

func (c *rpcClient) getCachedSigner() *common.Address {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cachedSigner == nil {
		return nil
	}
	cp := *c.cachedSigner
	return &cp
}

func (c *rpcClient) setCachedSigner(addr common.Address) {
	c.mu.Lock()
	cp := addr
	c.cachedSigner = &cp
	c.mu.Unlock()
}

func (c *rpcClient) resolveRawSigner() (string, error) {
	if c.signerFlag != "" {
		if util.AliasIsHdwalletKey(c.signerFlag) {
			return c.signerFlag, nil
		}
		if addr, err := util.GetAddress(c.signerFlag); err == nil {
			return addr, nil
		}
		return c.signerFlag, nil
	}
	if c.signerResolver != nil {
		return c.signerResolver()
	}
	return action.Signer()
}

func (c *rpcClient) passwordValue() string {
	if c.password != "" {
		return c.password
	}
	return account.PasswordByFlag()
}

func (c *rpcClient) loadPrivateKey(signer, password string) (iotexcrypto.PrivateKey, error) {
	if c.keyLoader != nil {
		return c.keyLoader(signer, password)
	}
	return account.PrivateKeyFromSigner(signer, password)
}

func (c *rpcClient) ReadContract(to common.Address, calldata []byte) ([]byte, error) {
	ioAddr, err := address.FromBytes(to.Bytes())
	if err != nil {
		return nil, output.NewError(output.AddressError, "invalid contract address", err)
	}
	api, err := c.apiClient()
	if err != nil {
		return nil, err
	}

	callerAddr := address.ZeroAddress
	if cached := c.getCachedSigner(); cached != nil {
		if a, err := address.FromBytes(cached.Bytes()); err == nil {
			callerAddr = a.String()
		}
	} else if s, err := c.resolveRawSigner(); err == nil && s != "" && !util.AliasIsHdwalletKey(s) {
		callerAddr = s
	}

	ctx, cancel := c.rpcContext(c.effectiveTimeout())
	defer cancel()
	res, err := api.ReadContract(
		ctx,
		&iotexapi.ReadContractRequest{
			Execution: &iotextypes.Execution{
				Amount:   "0",
				Contract: ioAddr.String(),
				Data:     calldata,
			},
			CallerAddress: callerAddr,
			GasLimit:      0,
		},
	)
	if err != nil {
		return nil, wrapRPCError(err, "failed to invoke ReadContract api")
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(res.Data), "0x"))
	if err != nil {
		return nil, output.NewError(output.ConvertError, "failed to decode ReadContract hex output", err)
	}
	return raw, nil
}

func (c *rpcClient) ContractCode(addr common.Address) ([]byte, error) {
	ioAddr, err := address.FromBytes(addr.Bytes())
	if err != nil {
		return nil, output.NewError(output.AddressError, "invalid contract address", err)
	}
	api, err := c.apiClient()
	if err != nil {
		return nil, err
	}
	ctx, cancel := c.rpcContext(c.effectiveTimeout())
	defer cancel()
	resp, err := api.GetAccount(ctx, &iotexapi.GetAccountRequest{Address: ioAddr.String()})
	if err != nil {
		return nil, wrapRPCError(err, "failed to invoke GetAccount api")
	}
	meta := resp.GetAccountMeta()
	if meta == nil {
		return nil, nil
	}
	if len(meta.GetContractByteCode()) > 0 {
		return bytes.Clone(meta.GetContractByteCode()), nil
	}
	if meta.GetIsContract() {
		return []byte{0xfe}, nil
	}
	return nil, nil
}

func (c *rpcClient) SendExecutionAndWait(to common.Address, amountRau *big.Int, calldata []byte) (*bncli.TxResult, error) {
	return c.sendExecution(to, amountRau, calldata, true)
}

func (c *rpcClient) SendExecution(to common.Address, amountRau *big.Int, calldata []byte) (*bncli.TxResult, error) {
	return c.sendExecution(to, amountRau, calldata, c.wait)
}

func (c *rpcClient) resolveGasPriceRau(api iotexapi.APIServiceClient) (*big.Int, error) {
	if account.CryptoSm2 {
		return big.NewInt(0), nil
	}
	gasPrice := "1"
	if c.hasGasPrice {
		gasPrice = c.gasPrice
	}
	if len(gasPrice) != 0 {
		return util.StringToRau(gasPrice, util.GasPriceDecimalNum)
	}
	ctx, cancel := c.rpcContext(c.effectiveTimeout())
	defer cancel()
	resp, err := api.SuggestGasPrice(ctx, &iotexapi.SuggestGasPriceRequest{})
	if err != nil {
		return nil, wrapRPCError(err, "failed to invoke SuggestGasPrice api")
	}
	return new(big.Int).SetUint64(resp.GasPrice), nil
}

func (c *rpcClient) getAccountMeta(api iotexapi.APIServiceClient, ioAddr string) (*iotextypes.AccountMeta, error) {
	ctx, cancel := c.rpcContext(c.effectiveTimeout())
	defer cancel()
	resp, err := api.GetAccount(ctx, &iotexapi.GetAccountRequest{Address: ioAddr})
	if err != nil {
		return nil, wrapRPCError(err, "failed to invoke GetAccount api")
	}
	meta := resp.GetAccountMeta()
	if meta == nil {
		return nil, output.NewError(output.APIError, fmt.Sprintf("empty AccountMeta response for %s", ioAddr), nil)
	}
	return meta, nil
}

func (c *rpcClient) estimateExecutionGas(api iotexapi.APIServiceClient, callerIoAddr string, tx *coreaction.Execution) (uint64, error) {
	ctx, cancel := c.rpcContext(c.effectiveTimeout())
	defer cancel()
	res, err := api.EstimateActionGasConsumption(ctx, &iotexapi.EstimateActionGasConsumptionRequest{
		Action: &iotexapi.EstimateActionGasConsumptionRequest_Execution{
			Execution: tx.Proto(),
		},
		CallerAddress: callerIoAddr,
	})
	if err != nil {
		return 0, wrapRPCError(err, "failed to invoke EstimateActionGasConsumption api")
	}
	return res.GetGas(), nil
}

func (c *rpcClient) resolveExecutionCaller(rawSigner, pw string) (callerIoAddr string, prvKey iotexcrypto.PrivateKey, err error) {
	if util.AliasIsHdwalletKey(rawSigner) {
		prvKey, err = c.loadPrivateKey(rawSigner, pw)
		if err != nil {
			return "", nil, err
		}
		ioAddr := prvKey.PublicKey().Address()
		if ioAddr == nil {
			prvKey.Zero()
			return "", nil, output.NewError(output.AddressError, "HD-wallet key has nil address", nil)
		}
		c.setCachedSigner(common.BytesToAddress(ioAddr.Bytes()))
		return ioAddr.String(), prvKey, nil
	}
	ethAddr, err := bncli.ParseCommonAddress(rawSigner)
	if err != nil {
		return "", nil, output.NewError(output.AddressError, "invalid signer address", err)
	}
	ioAddr, err := address.FromBytes(ethAddr.Bytes())
	if err != nil {
		return "", nil, output.NewError(output.AddressError, "invalid signer address", err)
	}
	c.setCachedSigner(ethAddr)
	return ioAddr.String(), nil, nil
}

func (c *rpcClient) sendExecution(to common.Address, amountRau *big.Int, calldata []byte, wait bool) (*bncli.TxResult, error) {
	contractStr := ""
	if to != (common.Address{}) {
		ioAddr, err := address.FromBytes(to.Bytes())
		if err != nil {
			return nil, output.NewError(output.AddressError, "invalid contract address", err)
		}
		contractStr = ioAddr.String()
	}
	if len(contractStr) == 0 && len(calldata) == 0 {
		return nil, output.NewError(output.InputError, "failed to deploy contract with empty bytecode", nil)
	}
	if amountRau == nil {
		amountRau = big.NewInt(0)
	}

	api, err := c.apiClient()
	if err != nil {
		return nil, err
	}

	rawSigner, err := c.resolveRawSigner()
	if err != nil {
		return nil, output.NewError(output.AddressError, "failed to get signer address", err)
	}
	pw := c.passwordValue()
	callerIoAddr, prvKey, err := c.resolveExecutionCaller(rawSigner, pw)
	if err != nil {
		return nil, err
	}
	defer func() {
		if prvKey != nil {
			prvKey.Zero()
		}
	}()

	gasPriceRau, err := c.resolveGasPriceRau(api)
	if err != nil {
		return nil, output.NewError(0, "failed to get gas price", err)
	}
	info, err := c.ChainInfo()
	if err != nil {
		return nil, output.NewError(0, "failed to get chain meta", err)
	}
	acctMeta, err := c.getAccountMeta(api, callerIoAddr)
	if err != nil {
		return nil, output.NewError(0, "failed to get account meta", err)
	}

	txNonce := c.nonce
	if txNonce == 0 {
		txNonce = acctMeta.GetPendingNonce()
	}

	tx := coreaction.NewExecution(contractStr, amountRau, calldata)
	gasLimit := defaultExecGasLimit
	if c.hasGasLimit {
		gasLimit = c.gasLimit
	}
	if gasLimit == 0 {
		gasLimit, err = c.estimateExecutionGas(api, callerIoAddr, tx)
		if err != nil {
			return nil, output.NewError(0, "failed to fix Execution gaslimit", err)
		}
	}

	elp := (&coreaction.EnvelopeBuilder{}).
		SetChainID(info.NativeChainID).
		SetNonce(txNonce).
		SetGasPrice(gasPriceRau).
		SetGasLimit(gasLimit).
		SetAction(tx).
		Build()

	if prvKey == nil {
		signTarget := callerIoAddr
		if util.AliasIsHdwalletKey(rawSigner) {
			signTarget = rawSigner
		}
		prvKey, err = c.loadPrivateKey(signTarget, pw)
		if err != nil {
			return nil, err
		}
	}
	sealed, err := coreaction.Sign(elp, prvKey)
	prvKey.Zero()
	prvKey = nil
	if err != nil {
		return nil, output.NewError(output.CryptoError, "failed to sign action", err)
	}

	bal, ok := new(big.Int).SetString(acctMeta.GetBalance(), 10)
	if !ok {
		return nil, output.NewError(output.ConvertError, "failed to convert balance into big int", nil)
	}
	cost, err := sealed.Cost()
	if err != nil {
		return nil, output.NewError(output.RuntimeError, "failed to check cost of an action", nil)
	}
	if bal.Cmp(cost) < 0 {
		return nil, output.NewError(output.ValidationError, "balance is not enough", nil)
	}

	if !c.assumeYes {
		prompt := fmt.Sprintf(
			"chainID: %d\nnonce: %d\ngasLimit: %d\ngasPrice: %s\ncontract: %s\namount: %s\ncalldataBytes: %d\nsigner: %s\n\nPlease confirm your action.\n",
			info.NativeChainID, txNonce, gasLimit, gasPriceRau.String(), contractStr, amountRau.String(), len(calldata), callerIoAddr,
		)
		var confirmed bool
		if c.confirmFn != nil {
			confirmed, err = c.confirmFn(prompt)
		} else {
			confirmed, err = output.Confirm(prompt)
		}
		if err != nil {
			return nil, output.NewError(output.InputError, "use -y flag to skip confirmation", err)
		}
		if !confirmed {
			return nil, nil
		}
	}

	sendCtx, sendCancel := c.rpcContext(c.effectiveTimeout())
	defer sendCancel()
	resp, err := api.SendAction(sendCtx, &iotexapi.SendActionRequest{Action: sealed.Proto()})
	if err != nil {
		return nil, wrapRPCError(err, "failed to invoke SendAction api")
	}
	if resp == nil {
		return nil, nil
	}

	res := &bncli.TxResult{TxHash: resp.ActionHash}
	if wait && resp.ActionHash != "" {
		receipt, err := c.pollReceipt(resp.ActionHash)
		if err != nil {
			return res, err
		}
		res.GasUsed = receipt.GetGasConsumed()
		res.BlockHeight = receipt.GetBlkHeight()
		if receipt.GetContractAddress() != "" {
			if addr, err := bncli.ParseCommonAddress(receipt.GetContractAddress()); err == nil {
				res.ContractAddress = addr.Hex()
			} else {
				res.ContractAddress = receipt.GetContractAddress()
			}
		}
		if receipt.GetStatus() == uint64(iotextypes.ReceiptStatus_ErrExecutionReverted) {
			return res, output.NewError(output.APIError, fmt.Sprintf("execution reverted: %s", receipt.GetExecutionRevertMsg()), nil)
		}
		if receipt.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
			return res, output.NewError(output.APIError, fmt.Sprintf("action failed with receipt status %d", receipt.GetStatus()), nil)
		}
		for _, lg := range receipt.GetLogs() {
			lgAddr, err := bncli.ParseCommonAddress(lg.GetContractAddress())
			if err != nil {
				continue
			}
			topics := make([]common.Hash, 0, len(lg.GetTopics()))
			for _, t := range lg.GetTopics() {
				topics = append(topics, common.BytesToHash(t))
			}
			res.Logs = append(res.Logs, bncli.EventLog{
				Address: lgAddr,
				Topics:  topics,
				Data:    lg.GetData(),
			})
		}
	}
	return res, nil
}

func (c *rpcClient) ChainInfo() (bncli.ChainInfo, error) {
	api, err := c.apiClient()
	if err != nil {
		return bncli.ChainInfo{}, err
	}
	ctx, cancel := c.rpcContext(c.effectiveTimeout())
	defer cancel()
	resp, err := api.GetChainMeta(ctx, &iotexapi.GetChainMetaRequest{})
	if err != nil {
		return bncli.ChainInfo{}, wrapRPCError(err, "failed to invoke GetChainMeta api")
	}
	meta := resp.GetChainMeta()
	if meta == nil {
		return bncli.ChainInfo{}, output.NewError(output.APIError, "empty ChainMeta response", nil)
	}
	nativeID := meta.GetChainID()
	evmID, ok := evmChainIDFallback[nativeID]
	if !ok {
		evmID = uint64(nativeID)
	}
	return bncli.ChainInfo{
		NativeChainID:   nativeID,
		EVMChainID:      evmID,
		BlockHeight:     meta.GetHeight(),
		FinalizedHeight: meta.GetHeight(),
	}, nil
}

func (c *rpcClient) BlockHash(height uint64) ([32]byte, error) {
	var out [32]byte
	api, err := c.apiClient()
	if err != nil {
		return out, err
	}
	ctx, cancel := c.rpcContext(c.effectiveTimeout())
	defer cancel()
	resp, err := api.GetBlockMetas(ctx, &iotexapi.GetBlockMetasRequest{
		Lookup: &iotexapi.GetBlockMetasRequest_ByIndex{
			ByIndex: &iotexapi.GetBlockMetasByIndexRequest{
				Start: height,
				Count: 1,
			},
		},
	})
	if err != nil {
		return out, wrapRPCError(err, "failed to invoke GetBlockMetas api")
	}
	metas := resp.GetBlkMetas()
	if len(metas) == 0 || metas[0] == nil {
		return out, output.NewError(output.APIError, fmt.Sprintf("block meta not found for height %d", height), nil)
	}
	if metas[0].GetHeight() != height {
		return out, output.NewError(output.APIError, fmt.Sprintf("asked for block %d, got block %d", height, metas[0].GetHeight()), nil)
	}
	b, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(metas[0].GetHash()), "0x"))
	if err != nil || len(b) != len(out) {
		return out, output.NewError(output.ConvertError, fmt.Sprintf("invalid hash %q of block %d", metas[0].GetHash(), height), err)
	}
	copy(out[:], b)
	return out, nil
}

func (c *rpcClient) CallerAddress() (common.Address, error) {
	if cached := c.getCachedSigner(); cached != nil {
		return *cached, nil
	}
	signer, err := c.resolveRawSigner()
	if err != nil {
		return common.Address{}, output.NewError(output.AddressError, "failed to get signer address", err)
	}
	addr, err := c.resolveSignerString(signer)
	if err != nil {
		return common.Address{}, err
	}
	c.setCachedSigner(addr)
	return addr, nil
}

func resolveSignerString(signer string) (common.Address, error) {
	return (&rpcClient{}).resolveSignerString(signer)
}

func (c *rpcClient) resolveSignerString(signer string) (common.Address, error) {
	if util.AliasIsHdwalletKey(signer) {
		prvKey, err := c.loadPrivateKey(signer, c.passwordValue())
		if err != nil {
			return common.Address{}, err
		}
		ioAddr := prvKey.PublicKey().Address()
		prvKey.Zero()
		if ioAddr == nil {
			return common.Address{}, output.NewError(output.AddressError, "HD-wallet key has nil address", nil)
		}
		return common.BytesToAddress(ioAddr.Bytes()), nil
	}
	addr, err := bncli.ParseCommonAddress(signer)
	if err != nil {
		return common.Address{}, output.NewError(output.AddressError, "invalid signer address", err)
	}
	return addr, nil
}

func (c *rpcClient) pollReceipt(txHash string) (*iotextypes.Receipt, error) {
	api, err := c.apiClient()
	if err != nil {
		return nil, err
	}
	perCall := c.effectiveTimeout()
	outerCtx, outerCancel := c.rpcContext(defaultReceiptTimeout)
	defer outerCancel()

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-outerCtx.Done():
			return nil, fmt.Errorf("timeout waiting for receipt of %s", txHash)
		case <-ticker.C:
			rpcCtx, rpcCancel := context.WithTimeout(outerCtx, perCall)
			resp, err := api.GetReceiptByAction(rpcCtx, &iotexapi.GetReceiptByActionRequest{ActionHash: txHash})
			rpcCancel()
			if err != nil {
				if sta, ok := status.FromError(err); ok && (sta.Code() == codes.NotFound || sta.Code() == codes.DeadlineExceeded) {
					continue
				}
				return nil, err
			}
			if resp.GetReceiptInfo() != nil && resp.GetReceiptInfo().GetReceipt() != nil {
				return resp.GetReceiptInfo().GetReceipt(), nil
			}
		}
	}
}

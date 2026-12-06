// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"context"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/grpc-ecosystem/go-grpc-middleware/util/metautils"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	bncli "github.com/iotexproject/iotex-core/v2/ioctl/bunkernet"
	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/account"
	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/action"
	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/bc"
	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
	bn "github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
)

var evmChainIDFallback = map[uint32]uint64{
	1: bn.MainnetEVMChainID,
	2: 4690,
	3: bn.BunkerNetEVMChainID,
}

type rpcClient struct {
	wait         bool
	cachedSigner *common.Address
}

func (c *rpcClient) ReadContract(to common.Address, calldata []byte) ([]byte, error) {
	ioAddr, err := address.FromBytes(to.Bytes())
	if err != nil {
		return nil, output.NewError(output.AddressError, "invalid contract address", err)
	}
	conn, err := util.ConnectToEndpoint(config.ReadConfig.SecureConnect && !config.Insecure)
	if err != nil {
		return nil, output.NewError(output.NetworkError, "failed to connect to endpoint", err)
	}
	defer conn.Close()

	ctx := context.Background()
	if jwtMD, err := util.JwtAuth(); err == nil {
		ctx = metautils.NiceMD(jwtMD).ToOutgoing(ctx)
	}

	callerAddr := address.ZeroAddress
	if c.cachedSigner != nil {
		if a, err := address.FromBytes(c.cachedSigner.Bytes()); err == nil {
			callerAddr = a.String()
		}
	} else if s, err := action.Signer(); err == nil && s != "" && !util.AliasIsHdwalletKey(s) {
		callerAddr = s
	}

	res, err := iotexapi.NewAPIServiceClient(conn).ReadContract(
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
		if sta, ok := status.FromError(err); ok {
			return nil, output.NewError(output.APIError, sta.Message(), nil)
		}
		return nil, output.NewError(output.NetworkError, "failed to invoke ReadContract api", err)
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(res.Data), "0x"))
	if err != nil {
		return nil, output.NewError(output.ConvertError, "failed to decode ReadContract hex output", err)
	}
	return raw, nil
}

func (c *rpcClient) SendExecutionAndWait(to common.Address, amountRau *big.Int, calldata []byte) (*bncli.TxResult, error) {
	return c.sendExecution(to, amountRau, calldata, true)
}

func (c *rpcClient) SendExecution(to common.Address, amountRau *big.Int, calldata []byte) (*bncli.TxResult, error) {
	return c.sendExecution(to, amountRau, calldata, c.wait)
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
	if amountRau == nil {
		amountRau = big.NewInt(0)
	}
	resp, err := action.ExecuteAndResponse(contractStr, amountRau, calldata)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, nil
	}
	res := &bncli.TxResult{TxHash: resp.ActionHash}
	if wait && resp.ActionHash != "" {
		receipt, err := pollReceipt(resp.ActionHash)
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
	meta, err := bc.GetChainMeta()
	if err != nil {
		return bncli.ChainInfo{}, err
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
	return bc.GetBlockHash(height)
}

func (c *rpcClient) CallerAddress() (common.Address, error) {
	if c.cachedSigner != nil {
		return *c.cachedSigner, nil
	}
	signer, err := action.Signer()
	if err != nil {
		return common.Address{}, output.NewError(output.AddressError, "failed to get signer address", err)
	}
	addr, err := resolveSignerString(signer)
	if err != nil {
		return common.Address{}, err
	}
	c.cachedSigner = &addr
	return addr, nil
}

func resolveSignerString(signer string) (common.Address, error) {
	if util.AliasIsHdwalletKey(signer) {
		prvKey, err := account.PrivateKeyFromSigner(signer, account.PasswordByFlag())
		if err != nil {
			return common.Address{}, output.NewError(output.CryptoError, "failed to derive HD-wallet signer address", err)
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

func pollReceipt(txHash string) (*iotextypes.Receipt, error) {
	conn, err := util.ConnectToEndpoint(config.ReadConfig.SecureConnect && !config.Insecure)
	if err != nil {
		return nil, output.NewError(output.NetworkError, "failed to connect to endpoint", err)
	}
	defer conn.Close()
	cli := iotexapi.NewAPIServiceClient(conn)

	baseCtx := context.Background()
	if jwtMD, err := util.JwtAuth(); err == nil {
		baseCtx = metautils.NiceMD(jwtMD).ToOutgoing(baseCtx)
	}
	outerCtx, cancel := context.WithTimeout(baseCtx, 60*time.Second)
	defer cancel()

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-outerCtx.Done():
			return nil, fmt.Errorf("timeout waiting for receipt of %s", txHash)
		case <-ticker.C:
			rpcCtx, rpcCancel := context.WithTimeout(outerCtx, 10*time.Second)
			resp, err := cli.GetReceiptByAction(rpcCtx, &iotexapi.GetReceiptByActionRequest{ActionHash: txHash})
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

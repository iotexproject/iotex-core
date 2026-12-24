// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package subnet

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	bnc "github.com/iotexproject/iotex-core/v2/systemcontracts/bunkernet"
)

// RPCClient wraps ethclient + raw rpc.Client for both standard EVM transactions
// and Hegota Type 0x06 FrameTx against live IoTeX Hub / Subnet nodes.
type RPCClient struct {
	Eth     *ethclient.Client
	Raw     *rpc.Client
	ChainID *big.Int
}

func DialRPC(ctx context.Context, rawURL string) (*RPCClient, error) {
	raw, err := rpc.DialContext(ctx, rawURL)
	if err != nil {
		return nil, fmt.Errorf("dial rpc %s: %w", rawURL, err)
	}
	eth := ethclient.NewClient(raw)
	cid, err := eth.ChainID(ctx)
	if err != nil {
		raw.Close()
		return nil, fmt.Errorf("eth_chainId %s: %w", rawURL, err)
	}
	return &RPCClient{Eth: eth, Raw: raw, ChainID: cid}, nil
}

func (c *RPCClient) Close() {
	if c.Raw != nil {
		c.Raw.Close()
	}
}

// WaitReceipt polls eth_getTransactionReceipt until mined or ctx expires.
func (c *RPCClient) WaitReceipt(ctx context.Context, txHash common.Hash) (*types.Receipt, error) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		rcpt, err := c.Eth.TransactionReceipt(ctx, txHash)
		if err == nil && rcpt != nil {
			return rcpt, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("timeout waiting for receipt %s: %w", txHash.Hex(), ctx.Err())
		case <-ticker.C:
		}
	}
}

// SendTx signs and broadcasts a standard EVM transaction (call or deploy) and waits for receipt.
func (c *RPCClient) SendTx(
	ctx context.Context,
	privKey *ecdsa.PrivateKey,
	to *common.Address,
	value *big.Int,
	gasLimit uint64,
	data []byte,
) (*types.Receipt, error) {
	from := crypto.PubkeyToAddress(privKey.PublicKey)
	nonce, err := c.Eth.PendingNonceAt(ctx, from)
	if err != nil {
		return nil, fmt.Errorf("pending nonce: %w", err)
	}
	gasPrice, err := c.Eth.SuggestGasPrice(ctx)
	if err != nil || gasPrice.Sign() == 0 {
		gasPrice = big.NewInt(1_000_000_000_000) // 1 Qev fallback
	}
	if value == nil {
		value = big.NewInt(0)
	}
	var tx *types.Transaction
	if to == nil {
		tx = types.NewContractCreation(nonce, value, gasLimit, gasPrice, data)
	} else {
		tx = types.NewTransaction(nonce, *to, value, gasLimit, gasPrice, data)
	}
	signed, err := types.SignTx(tx, types.NewEIP155Signer(c.ChainID), privKey)
	if err != nil {
		return nil, fmt.Errorf("sign tx: %w", err)
	}
	if err := c.Eth.SendTransaction(ctx, signed); err != nil {
		return nil, fmt.Errorf("send tx: %w", err)
	}
	return c.WaitReceipt(ctx, signed.Hash())
}

// SendFrameTx broadcasts a Hegota EIP-8141 Type 0x06 FrameTx via eth_sendRawTransaction.
func (c *RPCClient) SendFrameTx(ctx context.Context, ftx *types.FrameTx) (*types.Receipt, error) {
	ethTx := types.NewTx(ftx)
	raw, err := ethTx.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("marshal frame tx: %w", err)
	}
	var txHash common.Hash
	if err := c.Raw.CallContext(ctx, &txHash, "eth_sendRawTransaction", hexutil.Encode(raw)); err != nil {
		return nil, fmt.Errorf("eth_sendRawTransaction (FrameTx): %w", err)
	}
	return c.WaitReceipt(ctx, txHash)
}

// DeployContract deploys initCode and returns the deployed contract address.
func (c *RPCClient) DeployContract(
	ctx context.Context,
	privKey *ecdsa.PrivateKey,
	initCode []byte,
	value *big.Int,
	gasLimit uint64,
) (common.Address, *types.Receipt, error) {
	rcpt, err := c.SendTx(ctx, privKey, nil, value, gasLimit, initCode)
	if err != nil {
		return common.Address{}, nil, err
	}
	if rcpt.Status != types.ReceiptStatusSuccessful {
		return common.Address{}, rcpt, fmt.Errorf("contract deploy reverted: tx %s", rcpt.TxHash.Hex())
	}
	return rcpt.ContractAddress, rcpt, nil
}

// CallContract performs a read-only eth_call at latest block.
func (c *RPCClient) CallContract(ctx context.Context, to common.Address, data []byte) ([]byte, error) {
	return c.CallContractAt(ctx, to, data, nil)
}

// CallContractAt performs a read-only eth_call pinned to blockNumber (or latest if nil).
func (c *RPCClient) CallContractAt(ctx context.Context, to common.Address, data []byte, blockNumber *big.Int) ([]byte, error) {
	return c.Eth.CallContract(ctx, ethereum.CallMsg{To: &to, Data: data}, blockNumber)
}

// ScorecardEntry is a live on-chain telemetry row read from LightClientRegistry.
type ScorecardEntry struct {
	SubnetID           uint32
	Status             string
	Registrar          common.Address
	Name               string
	AlgFamily          string
	VerifierCodeHash   common.Hash
	CommitteeRoot      common.Hash
	ThresholdNum       uint16
	ThresholdDen       uint16
	TargetBlockMs      uint32
	FinalizedHeight    uint64
	BountyBalance      *big.Int
	TotalCheckpoints   uint64
	AvgQCBytes         uint64
	MinQCBytes         uint32
	MaxQCBytes         uint32
	LastQCBytes        uint32
	LastVerifyGas      uint64
	LastCheckpointTime uint64
	QuarantinedHeight  uint64
	FraudProver        common.Address
}

// RegisterSubnet registers a subnet's RV64IM VerifyQC binary on Hub's LightClientRegistry.
func RegisterSubnet(
	ctx context.Context,
	hub *RPCClient,
	privKey *ecdsa.PrivateKey,
	registryAddr common.Address,
	info PluginInfo,
	committeeRoot common.Hash,
	bountyWei *big.Int,
) (uint32, *types.Receipt, error) {
	regABI := bnc.LightClientRegistryABI()
	data, err := regABI.Pack(
		"registerSubnet",
		info.Name,
		info.AlgFamily,
		info.VerifyQCBin,
		committeeRoot,
		info.ThresholdNum,
		info.ThresholdDen,
		info.TargetBlockMs,
		info.MaxVerifyGas,
	)
	if err != nil {
		return 0, nil, err
	}
	rcpt, err := hub.SendTx(ctx, privKey, &registryAddr, bountyWei, 45_000_000, data)
	if err != nil {
		return 0, nil, err
	}
	if rcpt.Status != types.ReceiptStatusSuccessful {
		return 0, rcpt, fmt.Errorf("registerSubnet reverted: tx %s", rcpt.TxHash.Hex())
	}
	evID := regABI.Events["SubnetRegistered"].ID
	for _, lg := range rcpt.Logs {
		if lg.Address == registryAddr && len(lg.Topics) >= 2 && lg.Topics[0] == evID {
			subnetID := uint32(new(big.Int).SetBytes(lg.Topics[1].Bytes()).Uint64())
			return subnetID, rcpt, nil
		}
	}
	return 0, rcpt, errors.New("SubnetRegistered event not found in receipt")
}

// SubmitCheckpoint submits a signed PQ QC to Hub's LightClientRegistry.
func SubmitCheckpoint(
	ctx context.Context,
	hub *RPCClient,
	privKey *ecdsa.PrivateKey,
	registryAddr common.Address,
	hdr CheckpointHeader,
	qcBytes []byte,
) (uint64, *types.Receipt, error) {
	regABI := bnc.LightClientRegistryABI()
	data, err := regABI.Pack(
		"submitCheckpoint",
		hdr.SubnetID,
		hdr.Height,
		hdr.Round,
		hdr.BlockHash,
		hdr.OutboxRoot,
		hdr.Bitmap,
		qcBytes,
	)
	if err != nil {
		return 0, nil, err
	}
	rcpt, err := hub.SendTx(ctx, privKey, &registryAddr, nil, 32_000_000, data)
	if err != nil {
		return 0, nil, err
	}
	if rcpt.Status != types.ReceiptStatusSuccessful {
		return 0, rcpt, fmt.Errorf("submitCheckpoint reverted: tx %s", rcpt.TxHash.Hex())
	}
	ev := regABI.Events["CheckpointVerified"]
	for _, lg := range rcpt.Logs {
		if lg.Address == registryAddr && len(lg.Topics) > 0 && lg.Topics[0] == ev.ID {
			vals, err := ev.Inputs.NonIndexed().Unpack(lg.Data)
			if err == nil && len(vals) >= 5 {
				if gasUsed, ok := vals[4].(uint64); ok {
					return gasUsed, rcpt, nil
				}
			}
		}
	}
	return 0, rcpt, nil
}

// SubmitFraudProof submits two conflicting valid QCs at the same (subnetId, height)
// for 1-tx emergency quarantine (burns bounty to prevent MEV front-running).
// Red-teamers claiming the bounty should use CommitFraudProof + RevealFraudProof.
func SubmitFraudProof(
	ctx context.Context,
	hub *RPCClient,
	privKey *ecdsa.PrivateKey,
	registryAddr common.Address,
	hdrA CheckpointHeader,
	qcA []byte,
	hdrB CheckpointHeader,
	qcB []byte,
) (*types.Receipt, error) {
	regABI := bnc.LightClientRegistryABI()
	data, err := regABI.Pack(
		"submitFraudProof",
		hdrA.SubnetID,
		hdrA.Height,
		hdrA.Round,
		hdrA.BlockHash,
		hdrA.OutboxRoot,
		hdrA.Bitmap,
		qcA,
		hdrB.Round,
		hdrB.BlockHash,
		hdrB.OutboxRoot,
		hdrB.Bitmap,
		qcB,
	)
	if err != nil {
		return nil, err
	}
	rcpt, err := hub.SendTx(ctx, privKey, &registryAddr, nil, 60_000_000, data)
	if err != nil {
		return nil, err
	}
	if rcpt.Status != types.ReceiptStatusSuccessful {
		return rcpt, fmt.Errorf("submitFraudProof reverted: tx %s", rcpt.TxHash.Hex())
	}
	return rcpt, nil
}

// ComputeFraudProofCommitHash calls LightClientRegistry.fraudProofCommitHash
// to derive the exact front-run-proof commitment hash bound to prover + salt.
func ComputeFraudProofCommitHash(
	ctx context.Context,
	hub *RPCClient,
	registryAddr common.Address,
	prover common.Address,
	hdrA CheckpointHeader,
	qcA []byte,
	hdrB CheckpointHeader,
	qcB []byte,
	salt [32]byte,
) (common.Hash, error) {
	regABI := bnc.LightClientRegistryABI()
	callData, err := regABI.Pack(
		"fraudProofCommitHash",
		hdrA.SubnetID,
		prover,
		hdrA.Height,
		hdrA.Round,
		hdrA.BlockHash,
		hdrA.OutboxRoot,
		hdrA.Bitmap,
		crypto.Keccak256Hash(qcA),
		hdrB.Round,
		hdrB.BlockHash,
		hdrB.OutboxRoot,
		hdrB.Bitmap,
		crypto.Keccak256Hash(qcB),
		salt,
	)
	if err != nil {
		return common.Hash{}, err
	}
	out, err := hub.CallContract(ctx, registryAddr, callData)
	if err != nil {
		return common.Hash{}, err
	}
	vals, err := regABI.Unpack("fraudProofCommitHash", out)
	if err != nil {
		return common.Hash{}, err
	}
	return common.Hash(vals[0].([32]byte)), nil
}

// CommitFraudProof submits Phase 1 of a front-run-proof fraud proof bounty claim.
func CommitFraudProof(
	ctx context.Context,
	hub *RPCClient,
	privKey *ecdsa.PrivateKey,
	registryAddr common.Address,
	subnetID uint32,
	commitHash common.Hash,
) (*types.Receipt, error) {
	regABI := bnc.LightClientRegistryABI()
	data, err := regABI.Pack("commitFraudProof", subnetID, commitHash)
	if err != nil {
		return nil, err
	}
	rcpt, err := hub.SendTx(ctx, privKey, &registryAddr, nil, 5_000_000, data)
	if err != nil {
		return nil, err
	}
	if rcpt.Status != types.ReceiptStatusSuccessful {
		return rcpt, fmt.Errorf("commitFraudProof reverted: tx %s", rcpt.TxHash.Hex())
	}
	return rcpt, nil
}

// RevealFraudProof submits Phase 2 of a front-run-proof fraud proof bounty claim,
// quarantining the broken subnet and transferring its full bountyBalance to prover.
func RevealFraudProof(
	ctx context.Context,
	hub *RPCClient,
	privKey *ecdsa.PrivateKey,
	registryAddr common.Address,
	hdrA CheckpointHeader,
	qcA []byte,
	hdrB CheckpointHeader,
	qcB []byte,
	salt [32]byte,
) (*types.Receipt, error) {
	regABI := bnc.LightClientRegistryABI()
	data, err := regABI.Pack(
		"revealFraudProof",
		hdrA.SubnetID,
		hdrA.Height,
		hdrA.Round,
		hdrA.BlockHash,
		hdrA.OutboxRoot,
		hdrA.Bitmap,
		qcA,
		hdrB.Round,
		hdrB.BlockHash,
		hdrB.OutboxRoot,
		hdrB.Bitmap,
		qcB,
		salt,
	)
	if err != nil {
		return nil, err
	}
	rcpt, err := hub.SendTx(ctx, privKey, &registryAddr, nil, 60_000_000, data)
	if err != nil {
		return nil, err
	}
	if rcpt.Status != types.ReceiptStatusSuccessful {
		return rcpt, fmt.Errorf("revealFraudProof reverted: tx %s", rcpt.TxHash.Hex())
	}
	return rcpt, nil
}

// FetchScorecard queries all registered subnets and their live on-chain telemetry
// directly from BunkerNet Hub's LightClientRegistry.
func FetchScorecard(ctx context.Context, hub *RPCClient, registryAddr common.Address) ([]ScorecardEntry, error) {
	regABI := bnc.LightClientRegistryABI()
	cntCall, err := regABI.Pack("subnetCount")
	if err != nil {
		return nil, err
	}
	cntRaw, err := hub.CallContract(ctx, registryAddr, cntCall)
	if err != nil {
		return nil, fmt.Errorf("subnetCount: %w", err)
	}
	cntVals, err := regABI.Unpack("subnetCount", cntRaw)
	if err != nil {
		return nil, err
	}
	n := int(cntVals[0].(*big.Int).Uint64())
	entries := make([]ScorecardEntry, 0, n)

	statusNames := map[uint8]string{0: "NONE", 1: "ACTIVE", 2: "QUARANTINED"}
	for i := 0; i < n; i++ {
		idCall, _ := regABI.Pack("subnetIds", big.NewInt(int64(i)))
		idRaw, err := hub.CallContract(ctx, registryAddr, idCall)
		if err != nil {
			return nil, err
		}
		idVals, err := regABI.Unpack("subnetIds", idRaw)
		if err != nil {
			return nil, err
		}
		sid := idVals[0].(uint32)

		infoCall, _ := regABI.Pack("subnets", sid)
		infoRaw, err := hub.CallContract(ctx, registryAddr, infoCall)
		if err != nil {
			return nil, err
		}
		vals, err := regABI.Unpack("subnets", infoRaw)
		if err != nil {
			return nil, err
		}
		statusCode := vals[1].(uint8)
		totalCP := vals[14].(uint64)
		totalBytes := vals[15].(uint64)
		var avgBytes uint64
		if totalCP > 0 {
			avgBytes = totalBytes / totalCP
		}
		entries = append(entries, ScorecardEntry{
			SubnetID:           vals[0].(uint32),
			Status:             statusNames[statusCode],
			Registrar:          vals[2].(common.Address),
			Name:               vals[3].(string),
			AlgFamily:          vals[4].(string),
			VerifierCodeHash:   vals[5].([32]byte),
			CommitteeRoot:      vals[6].([32]byte),
			ThresholdNum:       vals[7].(uint16),
			ThresholdDen:       vals[8].(uint16),
			TargetBlockMs:      vals[9].(uint32),
			FinalizedHeight:    vals[12].(uint64),
			BountyBalance:      vals[13].(*big.Int),
			TotalCheckpoints:   totalCP,
			AvgQCBytes:         avgBytes,
			MinQCBytes:         vals[16].(uint32),
			MaxQCBytes:         vals[17].(uint32),
			LastQCBytes:        vals[18].(uint32),
			LastVerifyGas:      vals[19].(uint64),
			LastCheckpointTime: vals[20].(uint64),
			QuarantinedHeight:  vals[21].(uint64),
			FraudProver:        vals[22].(common.Address),
		})
	}
	return entries, nil
}

// SignHubCheckpointAnchor signs a Hub packet-root checkpoint using BunkerNet Hub's
// SLH-DSA-SHA2-192s (0x0012) hash-anchor secret key.
func SignHubCheckpointAnchor(hubAnchorSK []byte, hubHeight uint64, hubHeaderHash, hubPacketRoot common.Hash) ([]byte, error) {
	digest := bnc.HubCheckpointDigest(hubHeight, hubHeaderHash, hubPacketRoot)
	return pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, hubAnchorSK, digest[:], nil)
}

// FetchOutboxLeaves reads a consistent snapshot of all committed outbound leaves
// and currentOutboxRoot from a SubnetInboxOutbox contract pinned to a single
// block number, verifying that the reconstructed Merkle root matches on-chain state.
func FetchOutboxLeaves(ctx context.Context, subnetRPC *RPCClient, inboxOutboxAddr common.Address) ([]common.Hash, common.Hash, error) {
	blkNum, err := subnetRPC.Eth.BlockNumber(ctx)
	if err != nil {
		return nil, common.Hash{}, fmt.Errorf("resolve outbox snapshot block: %w", err)
	}
	pin := new(big.Int).SetUint64(blkNum)
	abiObj := bnc.SubnetInboxOutboxABI()
	cntCall, _ := abiObj.Pack("outboxCount")
	cntRaw, err := subnetRPC.CallContractAt(ctx, inboxOutboxAddr, cntCall, pin)
	if err != nil {
		return nil, common.Hash{}, err
	}
	cntVals, err := abiObj.Unpack("outboxCount", cntRaw)
	if err != nil {
		return nil, common.Hash{}, err
	}
	n := int(cntVals[0].(*big.Int).Uint64())
	leaves := make([]common.Hash, n)
	for i := 0; i < n; i++ {
		lc, _ := abiObj.Pack("outboxLeaves", big.NewInt(int64(i)))
		lr, err := subnetRPC.CallContractAt(ctx, inboxOutboxAddr, lc, pin)
		if err != nil {
			return nil, common.Hash{}, err
		}
		lv, err := abiObj.Unpack("outboxLeaves", lr)
		if err != nil {
			return nil, common.Hash{}, err
		}
		leaves[i] = lv[0].([32]byte)
	}
	rc, _ := abiObj.Pack("currentOutboxRoot")
	rr, err := subnetRPC.CallContractAt(ctx, inboxOutboxAddr, rc, pin)
	if err != nil {
		return nil, common.Hash{}, err
	}
	rv, err := abiObj.Unpack("currentOutboxRoot", rr)
	if err != nil {
		return nil, common.Hash{}, err
	}
	root := common.Hash(rv[0].([32]byte))
	if got := bnc.ComputeSortedMerkleRoot(leaves); got != root {
		return nil, common.Hash{}, fmt.Errorf("inconsistent outbox snapshot at block %d: computed root %s != on-chain %s", blkNum, got.Hex(), root.Hex())
	}
	return leaves, root, nil
}

// FetchHubPacketLeaves reads a consistent snapshot of all routed packet leaves
// and currentHubPacketRoot from Hub's SubnetEscrowRouter pinned to a single
// block number, verifying root consistency before returning.
func FetchHubPacketLeaves(ctx context.Context, hub *RPCClient, routerAddr common.Address) ([]common.Hash, common.Hash, error) {
	blkNum, err := hub.Eth.BlockNumber(ctx)
	if err != nil {
		return nil, common.Hash{}, fmt.Errorf("resolve hub packet snapshot block: %w", err)
	}
	pin := new(big.Int).SetUint64(blkNum)
	abiObj := bnc.SubnetEscrowRouterABI()
	cntCall, _ := abiObj.Pack("hubPacketCount")
	cntRaw, err := hub.CallContractAt(ctx, routerAddr, cntCall, pin)
	if err != nil {
		return nil, common.Hash{}, err
	}
	cntVals, err := abiObj.Unpack("hubPacketCount", cntRaw)
	if err != nil {
		return nil, common.Hash{}, err
	}
	n := int(cntVals[0].(*big.Int).Uint64())
	leaves := make([]common.Hash, n)
	for i := 0; i < n; i++ {
		lc, _ := abiObj.Pack("hubPacketLeaves", big.NewInt(int64(i)))
		lr, err := hub.CallContractAt(ctx, routerAddr, lc, pin)
		if err != nil {
			return nil, common.Hash{}, err
		}
		lv, err := abiObj.Unpack("hubPacketLeaves", lr)
		if err != nil {
			return nil, common.Hash{}, err
		}
		leaves[i] = lv[0].([32]byte)
	}
	rc, _ := abiObj.Pack("currentHubPacketRoot")
	rr, err := hub.CallContractAt(ctx, routerAddr, rc, pin)
	if err != nil {
		return nil, common.Hash{}, err
	}
	rv, err := abiObj.Unpack("currentHubPacketRoot", rr)
	if err != nil {
		return nil, common.Hash{}, err
	}
	root := common.Hash(rv[0].([32]byte))
	if got := bnc.ComputeSortedMerkleRoot(leaves); got != root {
		return nil, common.Hash{}, fmt.Errorf("inconsistent hub packet snapshot at block %d: computed root %s != on-chain %s", blkNum, got.Hex(), root.Hex())
	}
	return leaves, root, nil
}

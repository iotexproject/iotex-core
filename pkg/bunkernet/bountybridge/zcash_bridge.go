// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bountybridge

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/mlkem"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/subnet"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	bnc "github.com/iotexproject/iotex-core/v2/systemcontracts/bunkernet"
)

// ZcashDepositRecord mirrors ZcashBountyRegistry.ZcashDeposit on BunkerNet Hub.
type ZcashDepositRecord struct {
	DepositID              *big.Int       `json:"depositId"`
	Submitter              common.Address `json:"submitter"`
	ZcashBlockHash         common.Hash    `json:"zcashBlockHash"`
	ZcashTxid              common.Hash    `json:"zcashTxid"`
	DepositVoutIdx         uint32         `json:"depositVoutIdx"`
	Zatoshis               uint64         `json:"zatoshis"`
	TargetKind             uint8          `json:"targetKind"`
	TargetID               uint32         `json:"targetId"`
	PinnedVerifierCodeHash common.Hash    `json:"pinnedVerifierCodeHash"`
	HubBlockNumber         uint64         `json:"hubBlockNumber"`
	VerifyGas              uint64         `json:"verifyGas"`
}

// ZcashClaimRecord mirrors ZcashBountyRegistry.ShieldedClaim on BunkerNet Hub.
type ZcashClaimRecord struct {
	ClaimID                   *big.Int       `json:"claimId"`
	TargetKind                uint8          `json:"targetKind"`
	TargetID                  uint32         `json:"targetId"`
	PinnedVerifierCodeHash    common.Hash    `json:"pinnedVerifierCodeHash"`
	Winner                    common.Address `json:"winner"`
	BrokenHubBlock            uint64         `json:"brokenHubBlock"`
	Zatoshis                  uint64         `json:"zatoshis"`
	Mlkem768CiphertextAndAead []byte         `json:"mlkem768CiphertextAndAead"`
	Settled                   bool           `json:"settled"`
	ZcashShieldedTxOrOpID     common.Hash    `json:"zcashShieldedTxOrOpId"`
	FrostSignature            []byte         `json:"frostSignature"`
}

type abiZcashDepositTuple struct {
	DepositId              *big.Int
	Submitter              common.Address
	ZcashBlockHash         [32]byte
	ZcashTxid              [32]byte
	DepositVoutIdx         uint32
	Zatoshis               uint64
	TargetKind             uint8
	TargetId               uint32
	PinnedVerifierCodeHash [32]byte
	HubBlockNumber         uint64
	VerifyGas              uint64
}

type abiZcashClaimTuple struct {
	ClaimId                   *big.Int
	TargetKind                uint8
	TargetId                  uint32
	PinnedVerifierCodeHash    [32]byte
	Winner                    common.Address
	BrokenHubBlock            uint64
	Zatoshis                  uint64
	Mlkem768CiphertextAndAead []byte
	Settled                   bool
	ZcashShieldedTxOrOpId     [32]byte
	FrostSignature            []byte
}

// DeployZcashBountyRegistry deploys ZcashBountyRegistry.sol on BunkerNet Hub with
// the embedded RV64IM verify_zcash_spv.bin light client binary.
func DeployZcashBountyRegistry(
	ctx context.Context,
	hubRPC *subnet.RPCClient,
	deployerKey *ecdsa.PrivateKey,
	lightClientRegistryAddr common.Address,
	equihashN, equihashK, minDifficultyBits uint32,
	vaultP2SHHash [20]byte,
	frostGroupPubKey33 []byte,
	frostMlkem768EncapKey []byte,
) (common.Address, *types.Receipt, error) {
	regABI := bnc.ZcashBountyRegistryABI()
	ctorArgs, err := regABI.Pack(
		"",
		lightClientRegistryAddr,
		VerifyZcashSPVBin,
		equihashN,
		equihashK,
		minDifficultyBits,
		vaultP2SHHash,
		frostGroupPubKey33,
		frostMlkem768EncapKey,
	)
	if err != nil {
		return common.Address{}, nil, fmt.Errorf("pack ZcashBountyRegistry ctor: %w", err)
	}
	initCode := append(bnc.MustDecodeHex(bnc.ZcashBountyRegistryBin), ctorArgs...)
	return hubRPC.DeployContract(ctx, deployerKey, initCode, nil, 45_000_000)
}

// RegisterZcashBountyDeposit submits a Zcash block header + SPV Merkle proof to
// ZcashBountyRegistry.sol on BunkerNet Hub (executed inside 0x67000C RV64IM Sandbox).
func RegisterZcashBountyDeposit(
	ctx context.Context,
	hubRPC *subnet.RPCClient,
	relayerKey *ecdsa.PrivateKey,
	zcashRegistryAddr common.Address,
	zcashTxid [32]byte,
	depositVoutIdx uint32,
	zatoshis uint64,
	targetKind uint8,
	targetID uint32,
	pinnedCodeHash common.Hash,
	spvProof []byte,
) (*big.Int, uint64, common.Hash, *types.Receipt, error) {
	regABI := bnc.ZcashBountyRegistryABI()
	data, err := regABI.Pack(
		"registerZcashBountyDeposit",
		zcashTxid,
		depositVoutIdx,
		zatoshis,
		targetKind,
		targetID,
		pinnedCodeHash,
		spvProof,
	)
	if err != nil {
		return nil, 0, common.Hash{}, nil, err
	}
	rcpt, err := hubRPC.SendTx(ctx, relayerKey, &zcashRegistryAddr, nil, 28_000_000, data)
	if err != nil {
		return nil, 0, common.Hash{}, nil, err
	}
	if rcpt.Status != types.ReceiptStatusSuccessful {
		return nil, 0, common.Hash{}, rcpt, fmt.Errorf("registerZcashBountyDeposit reverted: tx %s", rcpt.TxHash.Hex())
	}
	ev := regABI.Events["ZcashBountyDepositRegistered"]
	for _, lg := range rcpt.Logs {
		if lg.Address == zcashRegistryAddr && len(lg.Topics) >= 4 && lg.Topics[0] == ev.ID {
			depID := new(big.Int).SetBytes(lg.Topics[1].Bytes())
			vals, uErr := ev.Inputs.NonIndexed().Unpack(lg.Data)
			if uErr == nil && len(vals) >= 6 {
				blkHash := common.Hash(vals[4].([32]byte))
				vGas := vals[5].(uint64)
				return depID, vGas, blkHash, rcpt, nil
			}
			return depID, 0, common.Hash{}, rcpt, nil
		}
	}
	return nil, 0, common.Hash{}, rcpt, errors.New("ZcashBountyDepositRegistered event not found")
}

// SubmitShieldedPayoutClaim submits an ML-KEM-768 encrypted ZIP-316 Orchard Unified
// Address claim from the verified on-chain break winner to ZcashBountyRegistry.sol.
func SubmitShieldedPayoutClaim(
	ctx context.Context,
	hubRPC *subnet.RPCClient,
	winnerKey *ecdsa.PrivateKey,
	zcashRegistryAddr common.Address,
	targetKind uint8,
	targetID uint32,
	mlkemCiphertextAndAead []byte,
) (*big.Int, *types.Receipt, error) {
	regABI := bnc.ZcashBountyRegistryABI()
	data, err := regABI.Pack("submitShieldedPayoutClaim", targetKind, targetID, mlkemCiphertextAndAead)
	if err != nil {
		return nil, nil, err
	}
	rcpt, err := hubRPC.SendTx(ctx, winnerKey, &zcashRegistryAddr, nil, 5_000_000, data)
	if err != nil {
		return nil, nil, err
	}
	if rcpt.Status != types.ReceiptStatusSuccessful {
		return nil, rcpt, fmt.Errorf("submitShieldedPayoutClaim reverted: tx %s", rcpt.TxHash.Hex())
	}
	evID := regABI.Events["ShieldedPayoutRequested"].ID
	for _, lg := range rcpt.Logs {
		if lg.Address == zcashRegistryAddr && len(lg.Topics) >= 2 && lg.Topics[0] == evID {
			return new(big.Int).SetBytes(lg.Topics[1].Bytes()), rcpt, nil
		}
	}
	return nil, rcpt, errors.New("ShieldedPayoutRequested event not found")
}

// GetZcashDeposit reads a deposit record from ZcashBountyRegistry.sol.
func GetZcashDeposit(
	ctx context.Context,
	hubRPC *subnet.RPCClient,
	zcashRegistryAddr common.Address,
	depositID *big.Int,
) (*ZcashDepositRecord, error) {
	regABI := bnc.ZcashBountyRegistryABI()
	callData, err := regABI.Pack("getDeposit", depositID)
	if err != nil {
		return nil, err
	}
	raw, err := hubRPC.CallContract(ctx, zcashRegistryAddr, callData)
	if err != nil {
		return nil, err
	}
	var out struct {
		Rec abiZcashDepositTuple
	}
	if err := regABI.UnpackIntoInterface(&out, "getDeposit", raw); err != nil {
		return nil, err
	}
	t := out.Rec
	return &ZcashDepositRecord{
		DepositID:              t.DepositId,
		Submitter:              t.Submitter,
		ZcashBlockHash:         common.Hash(t.ZcashBlockHash),
		ZcashTxid:              common.Hash(t.ZcashTxid),
		DepositVoutIdx:         t.DepositVoutIdx,
		Zatoshis:               t.Zatoshis,
		TargetKind:             t.TargetKind,
		TargetID:               t.TargetId,
		PinnedVerifierCodeHash: common.Hash(t.PinnedVerifierCodeHash),
		HubBlockNumber:         t.HubBlockNumber,
		VerifyGas:              t.VerifyGas,
	}, nil
}

// FetchAllZcashDeposits queries depositCount() and reads all verified Zcash deposits.
func FetchAllZcashDeposits(
	ctx context.Context,
	hubRPC *subnet.RPCClient,
	zcashRegistryAddr common.Address,
) ([]ZcashDepositRecord, error) {
	regABI := bnc.ZcashBountyRegistryABI()
	cntData, err := regABI.Pack("depositCount")
	if err != nil {
		return nil, err
	}
	raw, err := hubRPC.CallContract(ctx, zcashRegistryAddr, cntData)
	if err != nil {
		return nil, err
	}
	vals, err := regABI.Unpack("depositCount", raw)
	if err != nil {
		return nil, err
	}
	n := int(vals[0].(*big.Int).Uint64())
	res := make([]ZcashDepositRecord, 0, n)
	for i := 1; i <= n; i++ {
		rec, err := GetZcashDeposit(ctx, hubRPC, zcashRegistryAddr, big.NewInt(int64(i)))
		if err != nil {
			return nil, err
		}
		res = append(res, *rec)
	}
	return res, nil
}

// GetZcashClaim reads a shielded claim record from ZcashBountyRegistry.sol.
func GetZcashClaim(
	ctx context.Context,
	hubRPC *subnet.RPCClient,
	zcashRegistryAddr common.Address,
	claimID *big.Int,
) (*ZcashClaimRecord, error) {
	regABI := bnc.ZcashBountyRegistryABI()
	callData, err := regABI.Pack("getClaim", claimID)
	if err != nil {
		return nil, err
	}
	raw, err := hubRPC.CallContract(ctx, zcashRegistryAddr, callData)
	if err != nil {
		return nil, err
	}
	var out struct {
		Rec abiZcashClaimTuple
	}
	if err := regABI.UnpackIntoInterface(&out, "getClaim", raw); err != nil {
		return nil, err
	}
	t := out.Rec
	return &ZcashClaimRecord{
		ClaimID:                   t.ClaimId,
		TargetKind:                t.TargetKind,
		TargetID:                  t.TargetId,
		PinnedVerifierCodeHash:    common.Hash(t.PinnedVerifierCodeHash),
		Winner:                    t.Winner,
		BrokenHubBlock:            t.BrokenHubBlock,
		Zatoshis:                  t.Zatoshis,
		Mlkem768CiphertextAndAead: t.Mlkem768CiphertextAndAead,
		Settled:                   t.Settled,
		ZcashShieldedTxOrOpID:     common.Hash(t.ZcashShieldedTxOrOpId),
		FrostSignature:            t.FrostSignature,
	}, nil
}

// FetchAllZcashClaims queries claimCount() and reads all shielded payout claims.
func FetchAllZcashClaims(
	ctx context.Context,
	hubRPC *subnet.RPCClient,
	zcashRegistryAddr common.Address,
) ([]ZcashClaimRecord, error) {
	regABI := bnc.ZcashBountyRegistryABI()
	cntData, err := regABI.Pack("claimCount")
	if err != nil {
		return nil, err
	}
	raw, err := hubRPC.CallContract(ctx, zcashRegistryAddr, cntData)
	if err != nil {
		return nil, err
	}
	vals, err := regABI.Unpack("claimCount", raw)
	if err != nil {
		return nil, err
	}
	n := int(vals[0].(*big.Int).Uint64())
	res := make([]ZcashClaimRecord, 0, n)
	for i := 1; i <= n; i++ {
		rec, err := GetZcashClaim(ctx, hubRPC, zcashRegistryAddr, big.NewInt(int64(i)))
		if err != nil {
			return nil, err
		}
		res = append(res, *rec)
	}
	return res, nil
}

// FROSTShieldedPayoutDigest computes the canonical 32-byte authorization digest signed
// by the 2-of-3 FROST committee before releasing vault funds into an Orchard shielded note.
func FROSTShieldedPayoutDigest(
	bunkerChainID uint64,
	zcashRegistryAddr common.Address,
	claimID *big.Int,
	targetKind uint8,
	targetID uint32,
	pinnedCodeHash common.Hash,
	winner common.Address,
	zatoshis uint64,
	orchardReceiver [43]byte,
	hubKillsMerkleRoot common.Hash,
) [32]byte {
	var cid, zat [8]byte
	var tid [4]byte
	var clm [32]byte
	binary.BigEndian.PutUint64(cid[:], bunkerChainID)
	binary.BigEndian.PutUint64(zat[:], zatoshis)
	binary.BigEndian.PutUint32(tid[:], targetID)
	if claimID != nil {
		claimID.FillBytes(clm[:])
	}
	h := sha256.New()
	h.Write([]byte("IoTeX-BunkerNet-Zcash-FROST-Orchard-Payout-v1"))
	h.Write(cid[:])
	h.Write(zcashRegistryAddr.Bytes())
	h.Write(clm[:])
	h.Write([]byte{targetKind})
	h.Write(tid[:])
	h.Write(pinnedCodeHash.Bytes())
	h.Write(winner.Bytes())
	h.Write(zat[:])
	h.Write(orchardReceiver[:])
	h.Write(hubKillsMerkleRoot.Bytes())
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// ShieldedPayoutDispatch contains the FROST-authorized Orchard payout request.
type ShieldedPayoutDispatch struct {
	VaultAddress       string
	RecipientUnifiedUA string
	OrchardReceiver43  [43]byte
	ShieldedMemo       string
	Zatoshis           uint64
	DepositUTXOs       []ZcashDepositRecord
	PayoutDigest       [32]byte
	FROSTSignature     *FROSTSignature
}

// ShieldedPayoutReceipt records a settled Orchard shielded payout on Zcash.
type ShieldedPayoutReceipt struct {
	ZcashTxID           [32]byte
	OperationOrTxDigest common.Hash
	OrchardNoteCmx      [32]byte
	PaidZatoshis        uint64
	MinedBlockHash      [32]byte
}

// ZcashShieldedExecutor abstracts shielded Orchard transaction broadcast so the
// FROST coordinator drives both production zcashd/zingo JSON-RPC nodes and
// deterministic in-process SimulatedZcashTestnet runs with identical logic.
type ZcashShieldedExecutor interface {
	DispatchShieldedOrchardPayout(ctx context.Context, req ShieldedPayoutDispatch) (*ShieldedPayoutReceipt, error)
}

// ZcashJSONRPCExecutor dispatches shielded Orchard payouts via zcashd / zingo JSON-RPC
// (`z_sendmany` + `z_getoperationstatus`).
type ZcashJSONRPCExecutor struct {
	RPCURL     string
	RPCUser    string
	RPCPass    string
	HTTPClient *http.Client
	PollPeriod time.Duration
}

func (e *ZcashJSONRPCExecutor) callRPC(ctx context.Context, method string, params any, result any) error {
	cli := e.HTTPClient
	if cli == nil {
		cli = &http.Client{Timeout: 30 * time.Second}
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "1.0",
		"id":      "bunkernet-frost",
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.RPCURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if e.RPCUser != "" || e.RPCPass != "" {
		req.SetBasicAuth(e.RPCUser, e.RPCPass)
	}
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	var rpcResp struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rpcResp); err != nil {
		return err
	}
	if rpcResp.Error != nil {
		return fmt.Errorf("zcash rpc %s error %d: %s", method, rpcResp.Error.Code, rpcResp.Error.Message)
	}
	if result != nil {
		return json.Unmarshal(rpcResp.Result, result)
	}
	return nil
}

// DispatchShieldedOrchardPayout executes z_sendmany from the CLTV vault address to the
// winner's ZIP-316 Orchard Unified Address and polls z_getoperationstatus until mined.
func (e *ZcashJSONRPCExecutor) DispatchShieldedOrchardPayout(
	ctx context.Context,
	req ShieldedPayoutDispatch,
) (*ShieldedPayoutReceipt, error) {
	if req.FROSTSignature == nil {
		return nil, errors.New("zcash rpc: missing FROST threshold authorization")
	}
	zecFloat := float64(req.Zatoshis) / 1e8
	dest := map[string]any{
		"address": req.RecipientUnifiedUA,
		"amount":  zecFloat,
	}
	if req.ShieldedMemo != "" {
		dest["memo"] = hex.EncodeToString([]byte(req.ShieldedMemo))
	}
	var opID string
	if err := e.callRPC(ctx, "z_sendmany", []any{req.VaultAddress, []any{dest}, 1, 0.0001, "AllowRevealedSenders"}, &opID); err != nil {
		return nil, err
	}

	poll := e.PollPeriod
	if poll <= 0 {
		poll = 2 * time.Second
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		var statuses []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Result *struct {
				TxID string `json:"txid"`
			} `json:"result"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := e.callRPC(ctx, "z_getoperationstatus", []any{[]string{opID}}, &statuses); err != nil {
			return nil, err
		}
		if len(statuses) > 0 {
			st := statuses[0]
			switch st.Status {
			case "success":
				var txidLE [32]byte
				if st.Result != nil && st.Result.TxID != "" {
					txidLE, _ = DecodeDisplayHashHex(st.Result.TxID)
				}
				opDigest := sha256.Sum256([]byte(opID))
				if txidLE != ([32]byte{}) {
					opDigest = txidLE
				}
				return &ShieldedPayoutReceipt{
					ZcashTxID:           txidLE,
					OperationOrTxDigest: common.Hash(opDigest),
					PaidZatoshis:        req.Zatoshis,
				}, nil
			case "failed", "cancelled":
				msg := st.Status
				if st.Error != nil {
					msg = st.Error.Message
				}
				return nil, fmt.Errorf("zcash z_sendmany %s failed: %s", opID, msg)
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// SimulatedOrchardNote represents a shielded Orchard note settled in SimulatedZcashTestnet.
type SimulatedOrchardNote struct {
	UnifiedAddress    string
	OrchardReceiver43 [43]byte
	Zatoshis          uint64
	Memo              string
	CommitmentCmx     [32]byte
	TxID              [32]byte
	BlockHeight       uint32
}

type simVaultUTXO struct {
	TxID     [32]byte
	Vout     uint32
	Zatoshis uint64
	Spent    bool
}

// SimulatedZcashTestnet runs a deterministic in-process Equihash (48, 5) Zcash chain
// with CLTV P2SH vault UTXO enforcement and an Orchard shielded note commitment tree
// for zero-mock end-to-end multi-chain testing.
type SimulatedZcashTestnet struct {
	mu           sync.Mutex
	Network      ZcashNetwork
	EquihashN    uint32
	EquihashK    uint32
	NBits        uint32
	Vault        *ZcashCLTVVault
	Height       uint32
	TipHash      [32]byte
	Blocks       []*MinedZcashBlock
	vaultUTXOs   map[[36]byte]*simVaultUTXO
	orchardNotes []SimulatedOrchardNote
}

// NewSimulatedZcashTestnet initializes an in-process Equihash (48, 5) Zcash chain bound to vault.
func NewSimulatedZcashTestnet(vault *ZcashCLTVVault) *SimulatedZcashTestnet {
	return &SimulatedZcashTestnet{
		Network:    vault.Network,
		EquihashN:  48,
		EquihashK:  5,
		NBits:      ZcashRegtestNBits,
		Vault:      vault,
		Height:     100,
		vaultUTXOs: make(map[[36]byte]*simVaultUTXO),
	}
}

func utxoMapKey(txid [32]byte, vout uint32) [36]byte {
	var k [36]byte
	copy(k[0:32], txid[:])
	binary.BigEndian.PutUint32(k[32:36], vout)
	return k
}

// MineBountyDepositTx creates a Zcash v4 deposit transaction funding the CLTV P2SH
// vault + 53-byte BNKZEC01 OP_RETURN tag (alongside a block coinbase tx so Merkle
// depth >= 1), mines a real Equihash block, and returns the block + SPV proof bytes.
func (z *SimulatedZcashTestnet) MineBountyDepositTx(
	zatoshis uint64,
	bunkerChainID uint64,
	targetKind uint8,
	targetID uint32,
	pinnedCodeHash common.Hash,
) (block *MinedZcashBlock, depositTx []byte, depositTxid [32]byte, depositVoutIdx uint32, spvProof []byte, err error) {
	z.mu.Lock()
	defer z.mu.Unlock()

	if z.Vault == nil {
		return nil, nil, [32]byte{}, 0, nil, errors.New("simzcash: nil CLTV vault")
	}

	// Transaction 0: block coinbase transaction so the block has >= 2 txs (non-trivial Merkle branch!).
	var cbPrev [32]byte
	var cbScript [12]byte
	copy(cbScript[0:8], "BNKZCB01")
	binary.LittleEndian.PutUint32(cbScript[8:12], z.Height+1)
	cbTx, cbTxid := BuildZcashV4DepositTx(
		cbPrev,
		0xffffffff,
		cbScript[:],
		[]ZcashTxOut{{Zatoshis: 312_500_000, ScriptPubKey: []byte{0x51}}},
		0,
		0,
	)

	// Transaction 1: sponsor deposit into CLTV P2SH vault (vout 0) + BNKZEC01 OP_RETURN tag (vout 1).
	var sponsorPrev [32]byte
	binary.BigEndian.PutUint32(sponsorPrev[0:4], z.Height+1)
	copy(sponsorPrev[4:16], "SPONSOR_UTXO")
	memoScript := BuildBountyTagOpReturnScript(bunkerChainID, targetKind, targetID, pinnedCodeHash)
	depositVoutIdx = 0
	const memoVoutIdx = uint32(1)
	depositTx, depositTxid = BuildZcashV4DepositTx(
		sponsorPrev,
		0,
		[]byte{0x51},
		[]ZcashTxOut{
			{Zatoshis: zatoshis, ScriptPubKey: z.Vault.ScriptPubKey},
			{Zatoshis: 0, ScriptPubKey: memoScript},
		},
		0,
		0,
	)

	txs := [][]byte{cbTx, depositTx}
	txids := [][32]byte{cbTxid, depositTxid}
	nTime := uint32(1_735_000_000 + uint64(z.Height)*75)
	mined, err := MineZcashEquihashBlock(z.EquihashN, z.EquihashK, z.NBits, z.TipHash, nTime, txs, txids)
	if err != nil {
		return nil, nil, [32]byte{}, 0, nil, err
	}
	_, branch, err := ComputeZcashMerkleRootAndBranch(txids, 1)
	if err != nil {
		return nil, nil, [32]byte{}, 0, nil, err
	}

	z.Height++
	z.TipHash = mined.BlockHash
	z.Blocks = append(z.Blocks, mined)
	z.vaultUTXOs[utxoMapKey(depositTxid, depositVoutIdx)] = &simVaultUTXO{
		TxID:     depositTxid,
		Vout:     depositVoutIdx,
		Zatoshis: zatoshis,
		Spent:    false,
	}

	spvProof = EncodeZcashV4SPVProof(mined.RawHeader, depositTx, memoVoutIdx, 1, branch)
	return mined, depositTx, depositTxid, depositVoutIdx, spvProof, nil
}

// DispatchShieldedOrchardPayout verifies the 2-of-3 FROST signature against the CLTV
// vault's 33-byte FROST group public key, spends the vault UTXOs, mines a Zcash block,
// and appends the Orchard shielded note for the winner's Unified Address.
func (z *SimulatedZcashTestnet) DispatchShieldedOrchardPayout(
	_ context.Context,
	req ShieldedPayoutDispatch,
) (*ShieldedPayoutReceipt, error) {
	z.mu.Lock()
	defer z.mu.Unlock()

	if z.Vault == nil {
		return nil, errors.New("simzcash: nil vault")
	}
	if req.VaultAddress != z.Vault.P2SHAddress {
		return nil, fmt.Errorf("simzcash: vault address mismatch (%s != %s)", req.VaultAddress, z.Vault.P2SHAddress)
	}
	if !VerifyFROSTSignature(z.Vault.FROSTGroupPubKey, req.PayoutDigest[:], req.FROSTSignature) {
		return nil, errors.New("simzcash: FROST threshold signature invalid under CLTV vault group pubkey")
	}
	parsedUA, err := DecodeShieldedUnifiedAddress(req.RecipientUnifiedUA, z.Network)
	if err != nil {
		return nil, err
	}
	orchard43, ok := parsedUA.OrchardReceiver()
	if !ok || orchard43 != req.OrchardReceiver43 {
		return nil, errors.New("simzcash: Orchard receiver mismatch")
	}
	if len(req.DepositUTXOs) == 0 {
		return nil, errors.New("simzcash: no deposit UTXOs supplied")
	}

	var totalAvailable uint64
	var toSpend []*simVaultUTXO
	for _, d := range req.DepositUTXOs {
		var txid [32]byte
		copy(txid[:], d.ZcashTxid[:])
		u, exists := z.vaultUTXOs[utxoMapKey(txid, d.DepositVoutIdx)]
		if !exists || u.Spent {
			return nil, fmt.Errorf("simzcash: vault UTXO %x:%d missing or already spent", txid, d.DepositVoutIdx)
		}
		totalAvailable += u.Zatoshis
		toSpend = append(toSpend, u)
	}
	if totalAvailable < req.Zatoshis {
		return nil, fmt.Errorf("simzcash: insufficient vault balance (%d < %d)", totalAvailable, req.Zatoshis)
	}
	for _, u := range toSpend {
		u.Spent = true
	}

	var zat8 [8]byte
	binary.LittleEndian.PutUint64(zat8[:], req.Zatoshis)
	cmx := Blake2b256Personalized(
		[]byte("BNK-OrchardNoteC"),
		orchard43[:],
		zat8[:],
		req.PayoutDigest[:],
		req.FROSTSignature.MarshalBinary(),
	)

	// Build a shielding ZIP-244 v5 transaction commitment spending the vault input into the Orchard pool.
	firstUTXO := toSpend[0]
	var hdr20 [20]byte
	binary.LittleEndian.PutUint32(hdr20[0:4], 0x80000005)
	binary.LittleEndian.PutUint32(hdr20[4:8], ZcashNU5VersionGroupID)
	binary.LittleEndian.PutUint32(hdr20[8:12], ZcashNU5ConsensusBranchID)
	var outpoint [36]byte
	copy(outpoint[0:32], firstUTXO.TxID[:])
	binary.LittleEndian.PutUint32(outpoint[32:36], firstUTXO.Vout)
	prevDigest := Blake2b256Personalized([]byte("ZTxIdPrevoutHash"), outpoint[:])
	seqDigest := Blake2b256Personalized([]byte("ZTxIdSequencHash"), []byte{0xff, 0xff, 0xff, 0xff})
	outDigest := Blake2b256Personalized([]byte("ZTxIdOutputsHash"))
	trDigest := Blake2b256Personalized([]byte("ZTxIdTranspaHash"), prevDigest[:], seqDigest[:], outDigest[:])
	sapDigest := Blake2b256Personalized([]byte("ZTxIdSaplingHash"))
	orcDigest := Blake2b256Personalized([]byte("ZTxIdOrchardHash"), cmx[:])
	hdrDigest := Blake2b256Personalized([]byte("ZTxIdHeadersHash"), hdr20[:])
	var txPers [16]byte
	copy(txPers[0:12], "ZcashTxHash_")
	copy(txPers[12:16], hdr20[8:12])
	shieldedTxID := Blake2b256Personalized(txPers[:], hdrDigest[:], trDigest[:], sapDigest[:], orcDigest[:])

	nTime := uint32(1_735_000_000 + uint64(z.Height+1)*75)
	mined, err := MineZcashEquihashBlock(z.EquihashN, z.EquihashK, z.NBits, z.TipHash, nTime, nil, [][32]byte{shieldedTxID})
	if err != nil {
		return nil, err
	}
	z.Height++
	z.TipHash = mined.BlockHash
	z.Blocks = append(z.Blocks, mined)

	z.orchardNotes = append(z.orchardNotes, SimulatedOrchardNote{
		UnifiedAddress:    req.RecipientUnifiedUA,
		OrchardReceiver43: orchard43,
		Zatoshis:          req.Zatoshis,
		Memo:              req.ShieldedMemo,
		CommitmentCmx:     cmx,
		TxID:              shieldedTxID,
		BlockHeight:       z.Height,
	})

	return &ShieldedPayoutReceipt{
		ZcashTxID:           shieldedTxID,
		OperationOrTxDigest: common.Hash(shieldedTxID),
		OrchardNoteCmx:      cmx,
		PaidZatoshis:        req.Zatoshis,
		MinedBlockHash:      mined.BlockHash,
	}, nil
}

// ShieldedOrchardBalance returns total shielded zatoshis received by unifiedAddr (or its 43-byte Orchard receiver).
func (z *SimulatedZcashTestnet) ShieldedOrchardBalance(unifiedAddr string) (uint64, []SimulatedOrchardNote, error) {
	parsed, err := DecodeShieldedUnifiedAddress(unifiedAddr, z.Network)
	if err != nil {
		return 0, nil, err
	}
	orc, ok := parsed.OrchardReceiver()
	if !ok {
		return 0, nil, errors.New("simzcash: missing Orchard receiver")
	}
	z.mu.Lock()
	defer z.mu.Unlock()
	var total uint64
	var notes []SimulatedOrchardNote
	for _, n := range z.orchardNotes {
		if n.OrchardReceiver43 == orc {
			total += n.Zatoshis
			notes = append(notes, n)
		}
	}
	return total, notes, nil
}

// ZcashFROSTCoordinator coordinates the 2-of-3 FROST committee to verify BunkerNet Hub's
// SLH-DSA-SHA2-192s kill proof, decrypt ML-KEM-768 shielded payout claims, co-sign via
// FROST(secp256k1), and dispatch shielded Orchard payouts.
type ZcashFROSTCoordinator struct {
	Network                 ZcashNetwork
	HubRPC                  *subnet.RPCClient
	RegistrarKey            *ecdsa.PrivateKey
	LightClientRegistryAddr common.Address
	ZcashRegistryAddr       common.Address
	HubAnchorPK             []byte
	HubAnchorSK             []byte // optional: used when coordinator co-located with Hub attestor
	Vault                   *ZcashCLTVVault
	MLKEMDecapKey           *mlkem.DecapsulationKey768
	FROSTKeys               *FROSTKeySet
	ActiveSignerIndices     []int // e.g. []int{0, 2} for any 2-of-3 quorum
	Executor                ZcashShieldedExecutor
}

// SettledZcashClaimSummary summarizes a completed Zcash FROST shielded payout.
type SettledZcashClaimSummary struct {
	ClaimID             *big.Int
	WinnerOnBunker      common.Address
	RecipientUnifiedUA  string
	OrchardReceiver43   [43]byte
	Zatoshis            uint64
	HubKillRoot         common.Hash
	HubSLHDSASig        []byte
	FROSTSignature      *FROSTSignature
	ZcashPayoutReceipt  *ShieldedPayoutReceipt
	HubSettlementTxHash common.Hash
}

// SettleClaim verifies all cryptographic invariants for claimID on ZcashBountyRegistry,
// executes the 2-of-3 FROST signing round, dispatches the shielded Orchard payout, and
// records the settlement receipt on BunkerNet Hub.
func (c *ZcashFROSTCoordinator) SettleClaim(
	ctx context.Context,
	claimID *big.Int,
	hubKillSnap *HubKillSnapshot,
	hubKillSLHDSASig []byte,
) (*SettledZcashClaimSummary, error) {
	if c.HubRPC == nil || c.Vault == nil || c.MLKEMDecapKey == nil || c.FROSTKeys == nil || c.Executor == nil {
		return nil, errors.New("zcash coordinator: incomplete configuration")
	}

	// 1. Fetch on-Hub claim and verified RV64IM Zcash deposits.
	claim, err := GetZcashClaim(ctx, c.HubRPC, c.ZcashRegistryAddr, claimID)
	if err != nil {
		return nil, fmt.Errorf("fetch claim %s: %w", claimID, err)
	}
	if claim.Settled {
		return nil, fmt.Errorf("claim %s already settled", claimID)
	}

	allDeposits, err := FetchAllZcashDeposits(ctx, c.HubRPC, c.ZcashRegistryAddr)
	if err != nil {
		return nil, fmt.Errorf("fetch deposits: %w", err)
	}
	var matchingDeposits []ZcashDepositRecord
	var verifiedDepositSum uint64
	for _, d := range allDeposits {
		if d.TargetKind == claim.TargetKind &&
			d.TargetID == claim.TargetID &&
			d.PinnedVerifierCodeHash == claim.PinnedVerifierCodeHash {
			matchingDeposits = append(matchingDeposits, d)
			verifiedDepositSum += d.Zatoshis
		}
	}
	if len(matchingDeposits) == 0 || verifiedDepositSum < claim.Zatoshis {
		return nil, fmt.Errorf("verified deposit sum %d < claim zatoshis %d", verifiedDepositSum, claim.Zatoshis)
	}

	// 2. Build (if needed) and verify BunkerNet Hub's SLH-DSA-SHA2-192s (0x0012) kill attestation!
	bunkerChainID := c.HubRPC.ChainID.Uint64()
	if hubKillSnap == nil {
		hubKillSnap, err = FetchHubKillSnapshot(ctx, c.HubRPC, c.LightClientRegistryAddr)
		if err != nil {
			return nil, fmt.Errorf("fetch hub kill snapshot: %w", err)
		}
	}
	if len(hubKillSLHDSASig) == 0 {
		if len(c.HubAnchorSK) == 0 {
			return nil, errors.New("missing SLH-DSA-SHA2-192s kill root signature")
		}
		hubKillSLHDSASig, _, err = SignHubKillRoot(c.HubAnchorSK, c.HubAnchorPK, bunkerChainID, c.ZcashRegistryAddr, hubKillSnap)
		if err != nil {
			return nil, err
		}
	}
	rootDigest := bnc.BountyRootDigest(
		bunkerChainID,
		c.ZcashRegistryAddr,
		hubKillSnap.BunkerChainID,
		hubKillSnap.HubBlockNumber,
		hubKillSnap.HubBlockHash,
		hubKillSnap.KillsMerkleRoot,
	)
	if err := pqcrypto.Verify(pqcrypto.AlgSLHDSASHA2192s, c.HubAnchorPK, rootDigest[:], nil, hubKillSLHDSASig); err != nil {
		return nil, fmt.Errorf("verify Hub SLH-DSA-SHA2-192s kill attestation: %w", err)
	}
	expectedKillLeaf := bnc.KillLeafHash(
		claim.TargetKind,
		claim.TargetID,
		claim.PinnedVerifierCodeHash,
		claim.Winner,
		claim.BrokenHubBlock,
	)
	merkleProof, ok := bnc.ComputeSortedPairMerkleProof(hubKillSnap.Leaves, expectedKillLeaf)
	if !ok || !bnc.VerifySortedPairMerkleProof(expectedKillLeaf, merkleProof, hubKillSnap.KillsMerkleRoot) {
		return nil, errors.New("claim winner/target not present in verified Hub SLH-DSA kill Merkle tree")
	}

	// 3. Decrypt ML-KEM-768 + ChaCha20-Poly1305 encrypted claim & validate ZIP-316 Orchard UA!
	decrypted, err := DecryptShieldedPayoutClaim(
		c.MLKEMDecapKey,
		claim.Mlkem768CiphertextAndAead,
		c.Network,
		bunkerChainID,
		claim.TargetKind,
		claim.TargetID,
		claim.PinnedVerifierCodeHash,
		claim.Winner,
	)
	if err != nil {
		return nil, fmt.Errorf("ML-KEM-768 claim decryption failed: %w", err)
	}
	orchard43, ok := decrypted.ParsedUA.OrchardReceiver()
	if !ok {
		return nil, errors.New("decrypted Unified Address has no Orchard receiver")
	}

	// 4. Run 2-of-3 FROST(secp256k1) two-round threshold signing ceremony!
	signerIndices := c.ActiveSignerIndices
	if len(signerIndices) == 0 {
		signerIndices = make([]int, c.FROSTKeys.Threshold)
		for i := 0; i < c.FROSTKeys.Threshold; i++ {
			signerIndices[i] = i
		}
	}
	if len(signerIndices) < c.FROSTKeys.Threshold {
		return nil, errors.New("insufficient active FROST signers")
	}

	payoutDigest := FROSTShieldedPayoutDigest(
		bunkerChainID,
		c.ZcashRegistryAddr,
		claim.ClaimID,
		claim.TargetKind,
		claim.TargetID,
		claim.PinnedVerifierCodeHash,
		claim.Winner,
		claim.Zatoshis,
		orchard43,
		hubKillSnap.KillsMerkleRoot,
	)

	commits := make([]FROSTCommitment, len(signerIndices))
	nonces := make([]*FROSTNonceState, len(signerIndices))
	pubShares := make(map[uint16][33]byte, len(c.FROSTKeys.Shares))
	for _, sh := range c.FROSTKeys.Shares {
		pubShares[sh.ID] = sh.PublicShare33
	}
	for i, idx := range signerIndices {
		comm, nonce, cErr := c.FROSTKeys.Shares[idx].Round1Commit(nil)
		if cErr != nil {
			return nil, cErr
		}
		commits[i] = comm
		nonces[i] = nonce
	}
	shares := make([]FROSTSignatureShare, len(signerIndices))
	for i, idx := range signerIndices {
		sh, sErr := c.FROSTKeys.Shares[idx].Round2Sign(nonces[i], payoutDigest[:], commits)
		if sErr != nil {
			return nil, sErr
		}
		shares[i] = sh
	}
	frostSig, err := AggregateFROSTSignature(
		c.FROSTKeys.GroupPubKey33,
		pubShares,
		payoutDigest[:],
		commits,
		shares,
		c.FROSTKeys.Threshold,
	)
	if err != nil {
		return nil, fmt.Errorf("FROST threshold aggregation failed: %w", err)
	}

	// 5. Dispatch shielded Orchard payout (t-addr CLTV vault -> utest1.../u1... Orchard note)!
	zcashRcpt, err := c.Executor.DispatchShieldedOrchardPayout(ctx, ShieldedPayoutDispatch{
		VaultAddress:       c.Vault.P2SHAddress,
		RecipientUnifiedUA: decrypted.UnifiedAddress,
		OrchardReceiver43:  orchard43,
		ShieldedMemo:       decrypted.ShieldedMemo,
		Zatoshis:           claim.Zatoshis,
		DepositUTXOs:       matchingDeposits,
		PayoutDigest:       payoutDigest,
		FROSTSignature:     frostSig,
	})
	if err != nil {
		return nil, fmt.Errorf("dispatch shielded Orchard payout: %w", err)
	}

	// 6. Record settlement receipt on ZcashBountyRegistry if RegistrarKey is configured.
	var hubSettleTx common.Hash
	if c.RegistrarKey != nil {
		regABI := bnc.ZcashBountyRegistryABI()
		settleData, err := regABI.Pack(
			"recordShieldedPayoutSettled",
			claim.ClaimID,
			zcashRcpt.OperationOrTxDigest,
			frostSig.MarshalBinary(),
		)
		if err != nil {
			return nil, err
		}
		rcpt, err := c.HubRPC.SendTx(ctx, c.RegistrarKey, &c.ZcashRegistryAddr, nil, 2_000_000, settleData)
		if err != nil {
			return nil, err
		}
		if rcpt.Status != types.ReceiptStatusSuccessful {
			return nil, fmt.Errorf("recordShieldedPayoutSettled reverted: tx %s", rcpt.TxHash.Hex())
		}
		hubSettleTx = rcpt.TxHash
	}

	return &SettledZcashClaimSummary{
		ClaimID:             claim.ClaimID,
		WinnerOnBunker:      claim.Winner,
		RecipientUnifiedUA:  decrypted.UnifiedAddress,
		OrchardReceiver43:   orchard43,
		Zatoshis:            claim.Zatoshis,
		HubKillRoot:         hubKillSnap.KillsMerkleRoot,
		HubSLHDSASig:        hubKillSLHDSASig,
		FROSTSignature:      frostSig,
		ZcashPayoutReceipt:  zcashRcpt,
		HubSettlementTxHash: hubSettleTx,
	}, nil
}

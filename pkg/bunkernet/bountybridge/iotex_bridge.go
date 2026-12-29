// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bountybridge

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"
	"sort"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/subnet"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	bnc "github.com/iotexproject/iotex-core/v2/systemcontracts/bunkernet"
)

const (
	// TargetKindCipherVault identifies a BunkerNet Hub 0x670002 BountyVault / 0x670001 cipher target.
	TargetKindCipherVault uint8 = 1
	// TargetKindConsensusSubnet identifies a BunkerNet Hub LightClientRegistry consensus subnet target.
	TargetKindConsensusSubnet uint8 = 2
)

// KillRecord represents one verified on-chain break event on BunkerNet Hub.
type KillRecord struct {
	TargetKind             uint8          `json:"targetKind"`
	TargetID               uint32         `json:"targetId"`
	PinnedVerifierCodeHash common.Hash    `json:"pinnedVerifierCodeHash"`
	WinnerOnBunker         common.Address `json:"winnerOnBunker"`
	BrokenHubBlock         uint64         `json:"brokenHubBlock"`
	LeafHash               common.Hash    `json:"leafHash"`
}

// HubKillSnapshot captures a deterministic, block-pinned Merkle tree of all
// finalized cipher & subnet breaks on BunkerNet Hub.
type HubKillSnapshot struct {
	BunkerChainID   uint64        `json:"bunkerChainId"`
	HubBlockNumber  uint64        `json:"hubBlockNumber"`
	HubBlockHash    common.Hash   `json:"hubBlockHash"`
	Kills           []KillRecord  `json:"kills"`
	Leaves          []common.Hash `json:"leaves"`
	KillsMerkleRoot common.Hash   `json:"killsMerkleRoot"`
}

// OriginEscrowRecord mirrors BunkerBountyEscrow.Escrow on Origin IoTeX.
type OriginEscrowRecord struct {
	EscrowID               *big.Int       `json:"escrowId"`
	Sponsor                common.Address `json:"sponsor"`
	Token                  common.Address `json:"token"`
	Amount                 *big.Int       `json:"amount"`
	TargetKind             uint8          `json:"targetKind"`
	TargetID               uint32         `json:"targetId"`
	PinnedVerifierCodeHash common.Hash    `json:"pinnedVerifierCodeHash"`
	CreatedAt              uint64         `json:"createdAt"`
	ExpiryTimestamp        uint64         `json:"expiryTimestamp"`
	Claimed                bool           `json:"claimed"`
	Refunded               bool           `json:"refunded"`
	WinnerOnBunker         common.Address `json:"winnerOnBunker"`
	PayoutRecipient        common.Address `json:"payoutRecipient"`
	BrokenHubBlock         uint64         `json:"brokenHubBlock"`
}

// KillClaimPayload matches BunkerBountyEscrow.KillClaim ABI tuple.
type KillClaimPayload struct {
	WinnerOnBunker      common.Address
	PayoutRecipient     common.Address
	BrokenHubBlock      uint64
	HubBlockNumber      uint64
	HubBlockHash        [32]byte
	KillsMerkleRoot     [32]byte
	MerkleProof         [][32]byte
	HubSlhDsaSig        []byte
	WinnerPayoutAuthSig []byte
}

type brokenVaultRow struct {
	VaultID        uint64
	SchemeID       uint16
	Status         uint8
	PinnedCodeHash common.Hash
	BrokenBlock    uint64
	Winner         common.Address
}

type abiVaultTuple struct {
	VaultId                 uint64
	SchemeId                uint16
	Mode                    uint8
	Status                  uint8
	Creator                 common.Address
	BountyBalance           *big.Int
	CreatedBlock            uint64
	LockUntilBlock          uint64
	PinnedCodeHash          [32]byte
	BrokenBlock             uint64
	Winner                  common.Address
	WinnerEscrow            *big.Int
	QualificationCommitment [32]byte
	ActiveUnrevealedCommits uint32
	ChallengePubKey         []byte
	OracleCorpusRoot        [32]byte
	TargetHash              [32]byte
	SeedInputHash           [32]byte
	CorpusURI               string
}

type abiEscrowTuple struct {
	EscrowId               *big.Int
	Sponsor                common.Address
	Token                  common.Address
	Amount                 *big.Int
	TargetKind             uint8
	TargetId               uint32
	PinnedVerifierCodeHash [32]byte
	CreatedAt              uint64
	ExpiryTimestamp        uint64
	Claimed                bool
	Refunded               bool
	WinnerOnBunker         common.Address
	PayoutRecipient        common.Address
	BrokenHubBlock         uint64
}

// DeployBunkerBountyEscrow deploys BunkerBountyEscrow.sol onto the Origin IoTeX Chain.
func DeployBunkerBountyEscrow(
	ctx context.Context,
	originRPC *subnet.RPCClient,
	deployerKey *ecdsa.PrivateKey,
	bunkerChainID uint64,
	hubAnchorAlgID uint16,
	hubAnchorPubKey []byte,
) (common.Address, *types.Receipt, error) {
	escrowABI := bnc.BunkerBountyEscrowABI()
	ctorArgs, err := escrowABI.Pack("", bunkerChainID, hubAnchorAlgID, hubAnchorPubKey)
	if err != nil {
		return common.Address{}, nil, fmt.Errorf("pack BunkerBountyEscrow ctor: %w", err)
	}
	initCode := append(bnc.MustDecodeHex(bnc.BunkerBountyEscrowBin), ctorArgs...)
	return originRPC.DeployContract(ctx, deployerKey, initCode, nil, 4_800_000)
}

// CreateNativeBounty locks native IOTX on Origin IoTeX BunkerBountyEscrow.
func CreateNativeBounty(
	ctx context.Context,
	originRPC *subnet.RPCClient,
	sponsorKey *ecdsa.PrivateKey,
	escrowAddr common.Address,
	amountWei *big.Int,
	targetKind uint8,
	targetID uint32,
	pinnedCodeHash common.Hash,
	expiryTimestamp uint64,
) (*big.Int, *types.Receipt, error) {
	escrowABI := bnc.BunkerBountyEscrowABI()
	data, err := escrowABI.Pack("createNativeBounty", targetKind, targetID, pinnedCodeHash, expiryTimestamp)
	if err != nil {
		return nil, nil, err
	}
	rcpt, err := originRPC.SendTx(ctx, sponsorKey, &escrowAddr, amountWei, 3_000_000, data)
	if err != nil {
		return nil, nil, err
	}
	if rcpt.Status != types.ReceiptStatusSuccessful {
		return nil, rcpt, fmt.Errorf("createNativeBounty reverted: tx %s", rcpt.TxHash.Hex())
	}
	evID := escrowABI.Events["BountyCreated"].ID
	for _, lg := range rcpt.Logs {
		if lg.Address == escrowAddr && len(lg.Topics) >= 2 && lg.Topics[0] == evID {
			return new(big.Int).SetBytes(lg.Topics[1].Bytes()), rcpt, nil
		}
	}
	return nil, rcpt, errors.New("BountyCreated event not found in receipt")
}

// TopUpNativeBounty adds more native IOTX to an active origin bounty escrow.
func TopUpNativeBounty(
	ctx context.Context,
	originRPC *subnet.RPCClient,
	contributorKey *ecdsa.PrivateKey,
	escrowAddr common.Address,
	escrowID *big.Int,
	addedWei *big.Int,
) (*types.Receipt, error) {
	escrowABI := bnc.BunkerBountyEscrowABI()
	data, err := escrowABI.Pack("topUpNativeBounty", escrowID)
	if err != nil {
		return nil, err
	}
	rcpt, err := originRPC.SendTx(ctx, contributorKey, &escrowAddr, addedWei, 2_000_000, data)
	if err != nil {
		return nil, err
	}
	if rcpt.Status != types.ReceiptStatusSuccessful {
		return rcpt, fmt.Errorf("topUpNativeBounty reverted: tx %s", rcpt.TxHash.Hex())
	}
	return rcpt, nil
}

// CreateERC20Bounty locks ERC-20 tokens (e.g. USDC) on Origin IoTeX BunkerBountyEscrow.
// Caller must have approved escrowAddr for at least amount beforehand.
func CreateERC20Bounty(
	ctx context.Context,
	originRPC *subnet.RPCClient,
	sponsorKey *ecdsa.PrivateKey,
	escrowAddr common.Address,
	tokenAddr common.Address,
	amount *big.Int,
	targetKind uint8,
	targetID uint32,
	pinnedCodeHash common.Hash,
	expiryTimestamp uint64,
) (*big.Int, *types.Receipt, error) {
	escrowABI := bnc.BunkerBountyEscrowABI()
	data, err := escrowABI.Pack("createERC20Bounty", tokenAddr, amount, targetKind, targetID, pinnedCodeHash, expiryTimestamp)
	if err != nil {
		return nil, nil, err
	}
	rcpt, err := originRPC.SendTx(ctx, sponsorKey, &escrowAddr, nil, 3_500_000, data)
	if err != nil {
		return nil, nil, err
	}
	if rcpt.Status != types.ReceiptStatusSuccessful {
		return nil, rcpt, fmt.Errorf("createERC20Bounty reverted: tx %s", rcpt.TxHash.Hex())
	}
	evID := escrowABI.Events["BountyCreated"].ID
	for _, lg := range rcpt.Logs {
		if lg.Address == escrowAddr && len(lg.Topics) >= 2 && lg.Topics[0] == evID {
			return new(big.Int).SetBytes(lg.Topics[1].Bytes()), rcpt, nil
		}
	}
	return nil, rcpt, errors.New("BountyCreated event not found in receipt")
}

// RefundExpiredBounty refunds principal back to sponsor once block.timestamp > expiryTimestamp.
func RefundExpiredBounty(
	ctx context.Context,
	originRPC *subnet.RPCClient,
	callerKey *ecdsa.PrivateKey,
	escrowAddr common.Address,
	escrowID *big.Int,
) (*types.Receipt, error) {
	escrowABI := bnc.BunkerBountyEscrowABI()
	data, err := escrowABI.Pack("refundExpiredBounty", escrowID)
	if err != nil {
		return nil, err
	}
	rcpt, err := originRPC.SendTx(ctx, callerKey, &escrowAddr, nil, 3_000_000, data)
	if err != nil {
		return nil, err
	}
	if rcpt.Status != types.ReceiptStatusSuccessful {
		return rcpt, fmt.Errorf("refundExpiredBounty reverted: tx %s", rcpt.TxHash.Hex())
	}
	return rcpt, nil
}

// GetOriginEscrow reads a single escrow record from Origin IoTeX BunkerBountyEscrow.
func GetOriginEscrow(
	ctx context.Context,
	originRPC *subnet.RPCClient,
	escrowAddr common.Address,
	escrowID *big.Int,
) (*OriginEscrowRecord, error) {
	escrowABI := bnc.BunkerBountyEscrowABI()
	callData, err := escrowABI.Pack("getEscrow", escrowID)
	if err != nil {
		return nil, err
	}
	raw, err := originRPC.CallContract(ctx, escrowAddr, callData)
	if err != nil {
		return nil, err
	}
	var out struct {
		Rec abiEscrowTuple
	}
	if err := escrowABI.UnpackIntoInterface(&out, "getEscrow", raw); err != nil {
		return nil, fmt.Errorf("unpack getEscrow: %w", err)
	}
	t := out.Rec
	return &OriginEscrowRecord{
		EscrowID:               t.EscrowId,
		Sponsor:                t.Sponsor,
		Token:                  t.Token,
		Amount:                 t.Amount,
		TargetKind:             t.TargetKind,
		TargetID:               t.TargetId,
		PinnedVerifierCodeHash: common.Hash(t.PinnedVerifierCodeHash),
		CreatedAt:              t.CreatedAt,
		ExpiryTimestamp:        t.ExpiryTimestamp,
		Claimed:                t.Claimed,
		Refunded:               t.Refunded,
		WinnerOnBunker:         t.WinnerOnBunker,
		PayoutRecipient:        t.PayoutRecipient,
		BrokenHubBlock:         t.BrokenHubBlock,
	}, nil
}

// FetchAllOriginEscrows queries escrowCount() and reads all escrows from BunkerBountyEscrow.
func FetchAllOriginEscrows(
	ctx context.Context,
	originRPC *subnet.RPCClient,
	escrowAddr common.Address,
) ([]OriginEscrowRecord, error) {
	escrowABI := bnc.BunkerBountyEscrowABI()
	cntData, err := escrowABI.Pack("escrowCount")
	if err != nil {
		return nil, err
	}
	cntRaw, err := originRPC.CallContract(ctx, escrowAddr, cntData)
	if err != nil {
		return nil, err
	}
	vals, err := escrowABI.Unpack("escrowCount", cntRaw)
	if err != nil {
		return nil, err
	}
	n := int(vals[0].(*big.Int).Uint64())
	res := make([]OriginEscrowRecord, 0, n)
	for i := 1; i <= n; i++ {
		rec, err := GetOriginEscrow(ctx, originRPC, escrowAddr, big.NewInt(int64(i)))
		if err != nil {
			return nil, err
		}
		res = append(res, *rec)
	}
	return res, nil
}

// WatchBountyCreatedEvents scans BountyCreated event logs from BunkerBountyEscrow
// starting at fromBlock up to the latest Origin block.
func WatchBountyCreatedEvents(
	ctx context.Context,
	originRPC *subnet.RPCClient,
	escrowAddr common.Address,
	fromBlock uint64,
) ([]OriginEscrowRecord, error) {
	escrowABI := bnc.BunkerBountyEscrowABI()
	evID := escrowABI.Events["BountyCreated"].ID
	logs, err := originRPC.Eth.FilterLogs(ctx, ethereum.FilterQuery{
		FromBlock: new(big.Int).SetUint64(fromBlock),
		Addresses: []common.Address{escrowAddr},
		Topics:    [][]common.Hash{{evID}},
	})
	if err != nil {
		return nil, err
	}
	out := make([]OriginEscrowRecord, 0, len(logs))
	for _, lg := range logs {
		if len(lg.Topics) < 4 {
			continue
		}
		escrowID := new(big.Int).SetBytes(lg.Topics[1].Bytes())
		rec, err := GetOriginEscrow(ctx, originRPC, escrowAddr, escrowID)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	return out, nil
}

// FetchHubKillSnapshot reads all broken vaults from BunkerNet Hub 0x670002 (BountyVault)
// and all quarantined connected chains from LightClientRegistry at the latest Hub block,
// constructing the canonical sorted-pair kill Merkle tree.
func FetchHubKillSnapshot(
	ctx context.Context,
	hubRPC *subnet.RPCClient,
	lightClientRegistryAddr common.Address,
) (*HubKillSnapshot, error) {
	blkNum, err := hubRPC.Eth.BlockNumber(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetch hub block number: %w", err)
	}
	return FetchHubKillSnapshotAtBlock(ctx, hubRPC, lightClientRegistryAddr, blkNum)
}

// FetchIoTeXBlockHash queries eth_getBlockByNumber via raw JSON-RPC so the native
// IoTeX block hash is returned directly (rather than go-ethereum's local RLP header hash).
func FetchIoTeXBlockHash(ctx context.Context, client *subnet.RPCClient, height uint64) (common.Hash, error) {
	var blk struct {
		Hash common.Hash `json:"hash"`
	}
	if err := client.Raw.CallContext(ctx, &blk, "eth_getBlockByNumber", fmt.Sprintf("0x%x", height), false); err != nil {
		return common.Hash{}, err
	}
	if blk.Hash == (common.Hash{}) {
		return common.Hash{}, fmt.Errorf("empty block hash for height %d", height)
	}
	return blk.Hash, nil
}

// FetchHubKillSnapshotAtBlock reads a block-pinned snapshot of all finalized kills
// on BunkerNet Hub at hubBlockNumber.
func FetchHubKillSnapshotAtBlock(
	ctx context.Context,
	hubRPC *subnet.RPCClient,
	lightClientRegistryAddr common.Address,
	hubBlockNumber uint64,
) (*HubKillSnapshot, error) {
	pin := new(big.Int).SetUint64(hubBlockNumber)
	blkHash, err := FetchIoTeXBlockHash(ctx, hubRPC, hubBlockNumber)
	if err != nil {
		return nil, fmt.Errorf("fetch hub block hash %d: %w", hubBlockNumber, err)
	}

	var kills []KillRecord

	// 1. Scan BunkerNet Hub 0x670002 (BountyVault) for all Broken (status == 2) vaults.
	var brokenVaults []brokenVaultRow
	for vid := uint64(1); vid <= 1024; vid++ {
		callData, err := bunkernet.PackVaultCall("getVault", vid)
		if err != nil {
			return nil, err
		}
		raw, err := hubRPC.CallContractAt(ctx, bunkernet.AddrBountyVault, callData, pin)
		if err != nil || len(raw) == 0 {
			break
		}
		var out struct {
			Record abiVaultTuple
		}
		if err := bunkernet.VaultABI.UnpackIntoInterface(&out, "getVault", raw); err != nil {
			break
		}
		rec := out.Record
		if rec.VaultId == 0 {
			break
		}
		if rec.Status == uint8(bunkernet.Broken) && rec.Winner != (common.Address{}) {
			brokenVaults = append(brokenVaults, brokenVaultRow{
				VaultID:        rec.VaultId,
				SchemeID:       rec.SchemeId,
				Status:         rec.Status,
				PinnedCodeHash: common.Hash(rec.PinnedCodeHash),
				BrokenBlock:    rec.BrokenBlock,
				Winner:         rec.Winner,
			})
		}
	}

	type schemeCodeKey struct {
		SchemeID uint16
		CodeHash common.Hash
	}
	earliestByScheme := make(map[schemeCodeKey]brokenVaultRow)
	for _, bv := range brokenVaults {
		// Emit vault-specific kill record (TargetID = VaultID).
		if bv.VaultID <= uint64(^uint32(0)) {
			vid32 := uint32(bv.VaultID)
			leaf := bnc.KillLeafHash(TargetKindCipherVault, vid32, bv.PinnedCodeHash, bv.Winner, bv.BrokenBlock)
			kills = append(kills, KillRecord{
				TargetKind:             TargetKindCipherVault,
				TargetID:               vid32,
				PinnedVerifierCodeHash: bv.PinnedCodeHash,
				WinnerOnBunker:         bv.Winner,
				BrokenHubBlock:         bv.BrokenBlock,
				LeafHash:               leaf,
			})
		}
		// Track canonical first-break winner per (SchemeID, PinnedCodeHash) so bounties
		// targeting Arena schemeId (e.g. 0x8004) resolve deterministically to the first breaker.
		sk := schemeCodeKey{SchemeID: bv.SchemeID, CodeHash: bv.PinnedCodeHash}
		prev, exists := earliestByScheme[sk]
		if !exists || bv.BrokenBlock < prev.BrokenBlock || (bv.BrokenBlock == prev.BrokenBlock && bv.VaultID < prev.VaultID) {
			earliestByScheme[sk] = bv
		}
	}
	for sk, bv := range earliestByScheme {
		sid32 := uint32(sk.SchemeID)
		if uint64(sid32) == bv.VaultID {
			continue
		}
		leaf := bnc.KillLeafHash(TargetKindCipherVault, sid32, bv.PinnedCodeHash, bv.Winner, bv.BrokenBlock)
		kills = append(kills, KillRecord{
			TargetKind:             TargetKindCipherVault,
			TargetID:               sid32,
			PinnedVerifierCodeHash: bv.PinnedCodeHash,
			WinnerOnBunker:         bv.Winner,
			BrokenHubBlock:         bv.BrokenBlock,
			LeafHash:               leaf,
		})
	}

	// 2. Scan LightClientRegistry for all QUARANTINED subnets with fraudProver != 0x0.
	if lightClientRegistryAddr != (common.Address{}) {
		regABI := bnc.LightClientRegistryABI()
		cntCall, _ := regABI.Pack("subnetCount")
		cntRaw, err := hubRPC.CallContractAt(ctx, lightClientRegistryAddr, cntCall, pin)
		if err == nil && len(cntRaw) >= 32 {
			cntVals, err := regABI.Unpack("subnetCount", cntRaw)
			if err == nil {
				n := int(cntVals[0].(*big.Int).Uint64())
				for i := 0; i < n; i++ {
					idCall, _ := regABI.Pack("subnetIds", big.NewInt(int64(i)))
					idRaw, err := hubRPC.CallContractAt(ctx, lightClientRegistryAddr, idCall, pin)
					if err != nil {
						return nil, err
					}
					idVals, err := regABI.Unpack("subnetIds", idRaw)
					if err != nil {
						return nil, err
					}
					sid := idVals[0].(uint32)

					infoCall, _ := regABI.Pack("subnets", sid)
					infoRaw, err := hubRPC.CallContractAt(ctx, lightClientRegistryAddr, infoCall, pin)
					if err != nil {
						return nil, err
					}
					vals, err := regABI.Unpack("subnets", infoRaw)
					if err != nil {
						return nil, err
					}
					statusCode := vals[1].(uint8)
					codeHash := common.Hash(vals[5].([32]byte))
					quarantinedHeight := vals[21].(uint64)
					fraudProver := vals[22].(common.Address)
					if statusCode == 2 && fraudProver != (common.Address{}) && codeHash != (common.Hash{}) {
						leaf := bnc.KillLeafHash(TargetKindConsensusSubnet, sid, codeHash, fraudProver, quarantinedHeight)
						kills = append(kills, KillRecord{
							TargetKind:             TargetKindConsensusSubnet,
							TargetID:               sid,
							PinnedVerifierCodeHash: codeHash,
							WinnerOnBunker:         fraudProver,
							BrokenHubBlock:         quarantinedHeight,
							LeafHash:               leaf,
						})
					}
				}
			}
		}
	}

	// Sort kills deterministically by LeafHash ascending.
	sort.Slice(kills, func(i, j int) bool {
		return bytes.Compare(kills[i].LeafHash[:], kills[j].LeafHash[:]) < 0
	})
	leaves := make([]common.Hash, 0, len(kills))
	for _, k := range kills {
		if len(leaves) == 0 || leaves[len(leaves)-1] != k.LeafHash {
			leaves = append(leaves, k.LeafHash)
		}
	}
	root := bnc.ComputeSortedPairMerkleRoot(leaves)

	return &HubKillSnapshot{
		BunkerChainID:   hubRPC.ChainID.Uint64(),
		HubBlockNumber:  hubBlockNumber,
		HubBlockHash:    blkHash,
		Kills:           kills,
		Leaves:          leaves,
		KillsMerkleRoot: root,
	}, nil
}

// SignHubKillRoot signs the domain-separated Origin IoTeX kill-root attestation digest
// using BunkerNet Hub's SLH-DSA-SHA2-192s (0x0012) secret key (with verify-before-release).
func SignHubKillRoot(
	hubAnchorSK []byte,
	hubAnchorPK []byte,
	originChainID uint64,
	escrowContract common.Address,
	snap *HubKillSnapshot,
) ([]byte, [32]byte, error) {
	if snap == nil || len(snap.Leaves) == 0 || snap.KillsMerkleRoot == (common.Hash{}) {
		return nil, [32]byte{}, errors.New("bountybridge: empty hub kill snapshot")
	}
	rootDigest := bnc.BountyRootDigest(
		originChainID,
		escrowContract,
		snap.BunkerChainID,
		snap.HubBlockNumber,
		snap.HubBlockHash,
		snap.KillsMerkleRoot,
	)
	sig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, hubAnchorSK, rootDigest[:], nil)
	if err != nil {
		return nil, [32]byte{}, fmt.Errorf("sign SLH-DSA-SHA2-192s kill root: %w", err)
	}
	if len(hubAnchorPK) > 0 {
		if err := pqcrypto.Verify(pqcrypto.AlgSLHDSASHA2192s, hubAnchorPK, rootDigest[:], nil, sig); err != nil {
			return nil, [32]byte{}, fmt.Errorf("SLH-DSA-SHA2-192s verify-before-release failed: %w", err)
		}
	}
	return sig, rootDigest, nil
}

// SignWinnerPayoutRedirect produces the 65-byte EIP-191 ECDSA personal_sign signature
// authorizing BunkerBountyEscrow to route an escrow payout to a fresh recipient address.
func SignWinnerPayoutRedirect(
	winnerKey *ecdsa.PrivateKey,
	originChainID uint64,
	escrowContract common.Address,
	escrowID *big.Int,
	payoutRecipient common.Address,
) ([]byte, error) {
	winnerAddr := crypto.PubkeyToAddress(winnerKey.PublicKey)
	redirectDigest := bnc.PayoutRedirectDigest(originChainID, escrowContract, escrowID, winnerAddr, payoutRecipient)
	ethHash := bnc.PayoutRedirectPersonalSignHash(redirectDigest)
	sig, err := crypto.Sign(ethHash.Bytes(), winnerKey)
	if err != nil {
		return nil, err
	}
	sig[64] += 27
	return sig, nil
}

// BuildKillClaim constructs a complete SLH-DSA-SHA2-192s signed KillClaimPayload for
// an Origin IoTeX escrowID against live BunkerNet Hub state.
func BuildKillClaim(
	ctx context.Context,
	hubRPC *subnet.RPCClient,
	lightClientRegistryAddr common.Address,
	hubAnchorSK []byte,
	hubAnchorPK []byte,
	originRPC *subnet.RPCClient,
	escrowContract common.Address,
	escrowID *big.Int,
	payoutRecipient common.Address,
	winnerRedirectKey *ecdsa.PrivateKey,
) (*KillClaimPayload, *HubKillSnapshot, error) {
	escrow, err := GetOriginEscrow(ctx, originRPC, escrowContract, escrowID)
	if err != nil {
		return nil, nil, fmt.Errorf("read origin escrow %s: %w", escrowID, err)
	}
	if escrow.Claimed || escrow.Refunded {
		return nil, nil, fmt.Errorf("origin escrow %s is no longer active", escrowID)
	}

	snap, err := FetchHubKillSnapshot(ctx, hubRPC, lightClientRegistryAddr)
	if err != nil {
		return nil, nil, err
	}
	var matched *KillRecord
	for i := range snap.Kills {
		k := &snap.Kills[i]
		if k.TargetKind == escrow.TargetKind &&
			k.TargetID == escrow.TargetID &&
			k.PinnedVerifierCodeHash == escrow.PinnedVerifierCodeHash {
			matched = k
			break
		}
	}
	if matched == nil {
		return nil, snap, fmt.Errorf("target (kind=%d, id=0x%x, codeHash=%s) not broken on Hub",
			escrow.TargetKind, escrow.TargetID, escrow.PinnedVerifierCodeHash.Hex())
	}

	proofHashes, ok := bnc.ComputeSortedPairMerkleProof(snap.Leaves, matched.LeafHash)
	if !ok {
		return nil, snap, errors.New("failed to compute sorted-pair kill Merkle proof")
	}

	originChainID := originRPC.ChainID.Uint64()
	slhSig, _, err := SignHubKillRoot(hubAnchorSK, hubAnchorPK, originChainID, escrowContract, snap)
	if err != nil {
		return nil, snap, err
	}

	if payoutRecipient == (common.Address{}) {
		payoutRecipient = matched.WinnerOnBunker
	}
	var redirectSig []byte
	if payoutRecipient != matched.WinnerOnBunker {
		if winnerRedirectKey == nil {
			return nil, snap, errors.New("winnerRedirectKey required when payoutRecipient != winnerOnBunker")
		}
		redirectSig, err = SignWinnerPayoutRedirect(winnerRedirectKey, originChainID, escrowContract, escrowID, payoutRecipient)
		if err != nil {
			return nil, snap, err
		}
	}

	proof32 := make([][32]byte, len(proofHashes))
	for i, h := range proofHashes {
		proof32[i] = h
	}

	return &KillClaimPayload{
		WinnerOnBunker:      matched.WinnerOnBunker,
		PayoutRecipient:     payoutRecipient,
		BrokenHubBlock:      matched.BrokenHubBlock,
		HubBlockNumber:      snap.HubBlockNumber,
		HubBlockHash:        snap.HubBlockHash,
		KillsMerkleRoot:     snap.KillsMerkleRoot,
		MerkleProof:         proof32,
		HubSlhDsaSig:        slhSig,
		WinnerPayoutAuthSig: redirectSig,
	}, snap, nil
}

// SubmitKillClaim broadcasts claimWithKillProof to Origin IoTeX BunkerBountyEscrow.
func SubmitKillClaim(
	ctx context.Context,
	originRPC *subnet.RPCClient,
	submitterKey *ecdsa.PrivateKey,
	escrowContract common.Address,
	escrowID *big.Int,
	claim *KillClaimPayload,
) (*types.Receipt, error) {
	if claim == nil {
		return nil, errors.New("nil kill claim")
	}
	escrowABI := bnc.BunkerBountyEscrowABI()
	data, err := escrowABI.Pack("claimWithKillProof", escrowID, *claim)
	if err != nil {
		return nil, fmt.Errorf("pack claimWithKillProof: %w", err)
	}
	rcpt, err := originRPC.SendTx(ctx, submitterKey, &escrowContract, nil, 4_900_000, data)
	if err != nil {
		return nil, err
	}
	if rcpt.Status != types.ReceiptStatusSuccessful {
		return rcpt, fmt.Errorf("claimWithKillProof reverted: tx %s", rcpt.TxHash.Hex())
	}
	return rcpt, nil
}

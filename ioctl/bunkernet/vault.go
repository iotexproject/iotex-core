// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"

	bn "github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
)

// CreateVaultParams configures reserveChallenge or createSignatureVault/createHashVault on 0x670002.
type CreateVaultParams struct {
	Phase            string // "auto", "reserve", or "create"
	SchemeID         uint16
	WitnessMode      string
	Creator          common.Address
	BountyRau        *big.Int
	DurationBlocks   uint64
	LockUntilBlock   uint64
	CurrentBlock     uint64
	AnchorBlock      uint64
	PubKey           []byte
	SigA             []byte
	SigB             []byte
	Seed             []byte
	OracleCorpusRoot [32]byte
	CorpusURI        string
	Offline          bool
}

// DefaultReserveDurationBlocks adds the 24-block anchor delay plus a 256-block creation window on top of MinLockBlocks.
const DefaultReserveDurationBlocks = bn.MinLockBlocks + bn.AnchorDelayBlocks + 256

// CreateVaultResult captures the output of reserveChallenge or createVault.
type CreateVaultResult struct {
	Phase           string        `json:"phase"`
	SchemeID        uint16        `json:"schemeId"`
	Mode            string        `json:"mode"`
	VaultID         uint64        `json:"vaultId,omitempty"`
	AnchorBlock     uint64        `json:"anchorBlock,omitempty"`
	EstimatedAnchor uint64        `json:"estimatedAnchor,omitempty"`
	LockUntilBlock  uint64        `json:"lockUntilBlock"`
	ConfigHash      string        `json:"configHash"`
	BountyIOTX      string        `json:"bountyIotx,omitempty"`
	CorpusURI       string        `json:"corpusUri,omitempty"`
	TxHash          string        `json:"txHash,omitempty"`
	Action          ActionPayload `json:"action"`
}

// CreateVault executes or prepares either reserveChallenge or createSignatureVault/createHashVault on 0x670002.
func CreateVault(p CreateVaultParams, client Client) (*CreateVaultResult, error) {
	if p.SchemeID == 0 {
		return nil, fmt.Errorf("--scheme-id is required")
	}
	kind, mode, err := ParseWitnessMode(p.WitnessMode)
	if err != nil {
		return nil, err
	}
	phase := strings.ToLower(strings.TrimSpace(p.Phase))
	if phase == "" || phase == "auto" {
		if p.AnchorBlock > 0 {
			phase = "create"
		} else {
			phase = "reserve"
		}
	}
	if phase != "reserve" && phase != "create" {
		return nil, fmt.Errorf("invalid --phase %q (expected auto, reserve, or create)", p.Phase)
	}

	curBlock := p.CurrentBlock
	if !p.Offline && curBlock == 0 {
		if client == nil {
			return nil, fmt.Errorf("RPC client is required unless --offline is set")
		}
		info, err := client.ChainInfo()
		if err != nil {
			return nil, fmt.Errorf("query chain info: %w", err)
		}
		curBlock = info.BlockHeight
	}

	lockUntil := p.LockUntilBlock
	if phase == "create" {
		if lockUntil == 0 {
			return nil, fmt.Errorf("--lock-until is required for --phase create (pass the exact lockUntilBlock output from --phase reserve)")
		}
		if lockUntil < curBlock+bn.MinLockBlocks {
			return nil, fmt.Errorf("lockUntilBlock %d must be at least currentBlock (%d) + MinLockBlocks (%d)",
				lockUntil, curBlock, bn.MinLockBlocks)
		}
	} else {
		if lockUntil == 0 {
			dur := p.DurationBlocks
			if dur == 0 {
				dur = DefaultReserveDurationBlocks
			}
			lockUntil = curBlock + dur
		}
		minReserveLock := curBlock + bn.MinLockBlocks + bn.AnchorDelayBlocks
		if lockUntil < minReserveLock {
			return nil, fmt.Errorf("reserve lockUntilBlock %d must be at least currentBlock (%d) + MinLockBlocks (%d) + AnchorDelayBlocks (%d) so create phase can still meet MinLockBlocks after anchor matures",
				lockUntil, curBlock, bn.MinLockBlocks, bn.AnchorDelayBlocks)
		}
	}
	if p.Creator == (common.Address{}) {
		return nil, fmt.Errorf("creator address is required (set -s/--signer or --creator)")
	}
	if kind == bn.Signature && len(p.PubKey) == 0 {
		return nil, fmt.Errorf("--pubkey is required for signature vaults")
	}
	if kind == bn.Hash && len(p.PubKey) != 0 {
		return nil, fmt.Errorf("--pubkey must be empty for hash vaults")
	}

	conf := bn.ChallengeConfigHash(p.SchemeID, p.Creator, lockUntil, mode, p.PubKey, p.Seed)
	res := &CreateVaultResult{
		Phase:          phase,
		SchemeID:       p.SchemeID,
		Mode:           ChallengeModeName(mode),
		LockUntilBlock: lockUntil,
		ConfigHash:     EncodeHex(conf[:]),
		CorpusURI:      p.CorpusURI,
	}

	if phase == "reserve" {
		calldata, err := bn.PackVaultCall("reserveChallenge", conf)
		if err != nil {
			return nil, fmt.Errorf("encode reserveChallenge: %w", err)
		}
		res.Action = buildActionPayload(bn.AddrBountyVault, "reserveChallenge", big.NewInt(0), calldata, p.Offline)
		if p.Offline {
			res.EstimatedAnchor = curBlock + bn.AnchorDelayBlocks
			return res, nil
		}
		txRes, err := client.SendExecution(bn.AddrBountyVault, big.NewInt(0), calldata)
		if err != nil {
			return nil, err
		}
		if txRes != nil {
			res.TxHash = txRes.TxHash
			if anchor, ok := unpackUint64TopicOrOutput(txRes, "reserveChallenge", bn.AddrBountyVault, "", 0); ok {
				res.AnchorBlock = anchor
			} else if txRes.BlockHeight > 0 {
				res.AnchorBlock = txRes.BlockHeight + bn.AnchorDelayBlocks
			} else {
				res.EstimatedAnchor = curBlock + bn.AnchorDelayBlocks
			}
		}
		return res, nil
	}

	// Phase "create"
	if p.AnchorBlock == 0 {
		return nil, fmt.Errorf("--anchor is required for --phase create (run --phase reserve first and wait %d blocks)", bn.AnchorDelayBlocks)
	}
	res.AnchorBlock = p.AnchorBlock
	if p.BountyRau == nil || p.BountyRau.Cmp(bn.MinBountyStake) < 0 {
		return nil, fmt.Errorf("bounty must be at least %s IOTX", FormatRauToIOTX(bn.MinBountyStake))
	}
	res.BountyIOTX = FormatRauToIOTX(p.BountyRau)

	var (
		method   string
		calldata []byte
	)
	if mode == bn.SigEUFCMA {
		if len(p.SigA) == 0 || len(p.SigB) == 0 {
			return nil, fmt.Errorf("--sig-a and --sig-b are required for createSignatureVault")
		}
		method = "createSignatureVault"
		calldata, err = bn.PackVaultCall(method, p.SchemeID, lockUntil, p.PubKey, p.OracleCorpusRoot, p.CorpusURI, p.AnchorBlock, p.SigA, p.SigB)
	} else {
		method = "createHashVault"
		calldata, err = bn.PackVaultCall(method, p.SchemeID, uint8(mode), lockUntil, p.AnchorBlock, p.Seed, p.CorpusURI)
	}
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", method, err)
	}
	res.Action = buildActionPayload(bn.AddrBountyVault, method, p.BountyRau, calldata, p.Offline)
	if p.Offline {
		return res, nil
	}
	txRes, err := client.SendExecution(bn.AddrBountyVault, p.BountyRau, calldata)
	if err != nil {
		return nil, err
	}
	if txRes != nil {
		res.TxHash = txRes.TxHash
		if vid, ok := unpackUint64TopicOrOutput(txRes, method, bn.AddrBountyVault, "VaultCreated(uint64,uint16,uint8,address,uint256,uint64)", 1); ok {
			res.VaultID = vid
		}
	}
	return res, nil
}

// PoolActionResult summarizes a backShield or backSword invocation.
type PoolActionResult struct {
	VaultID    uint64        `json:"vaultId"`
	Side       string        `json:"side"`
	AmountIOTX string        `json:"amountIotx"`
	TxHash     string        `json:"txHash,omitempty"`
	Action     ActionPayload `json:"action"`
}

// BackPool stakes IOTX into either the "shield" or "sword" pool of vaultID on 0x670002.
func BackPool(vaultID uint64, side string, amountRau *big.Int, offline bool, client Client) (*PoolActionResult, error) {
	if vaultID == 0 {
		return nil, fmt.Errorf("--vault-id must be > 0")
	}
	if amountRau == nil || amountRau.Sign() <= 0 {
		return nil, fmt.Errorf("--amount must be > 0 IOTX")
	}
	var method string
	switch strings.ToLower(strings.TrimSpace(side)) {
	case "shield":
		method = "backShield"
	case "sword":
		method = "backSword"
	default:
		return nil, fmt.Errorf("invalid pool side %q (expected shield or sword)", side)
	}
	calldata, err := bn.PackVaultCall(method, vaultID)
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", method, err)
	}
	res := &PoolActionResult{
		VaultID:    vaultID,
		Side:       strings.ToLower(side),
		AmountIOTX: FormatRauToIOTX(amountRau),
		Action:     buildActionPayload(bn.AddrBountyVault, method, amountRau, calldata, offline),
	}
	if offline {
		return res, nil
	}
	if client == nil {
		return nil, fmt.Errorf("RPC client is required unless --offline is set")
	}
	txRes, err := client.SendExecution(bn.AddrBountyVault, amountRau, calldata)
	if err != nil {
		return nil, err
	}
	if txRes != nil {
		res.TxHash = txRes.TxHash
	}
	return res, nil
}

// CommitBreakParams configures an anti-frontrunning commitBreak call on 0x670002.
type CommitBreakParams struct {
	VaultID       uint64
	Caller        common.Address
	Proof         []byte
	Salt          [32]byte
	HasSalt       bool
	BondRau       *big.Int
	SkipPrune     bool
	ExplicitNonce bool
	ChainID       uint64
	SchemeID      uint16
	Mode          bn.ChallengeMode
	ActiveCommits uint32
	Offline       bool
}

// CommitBreakResult captures commitHash, salt, required quadratic bond, and commitId.
type CommitBreakResult struct {
	VaultID          uint64        `json:"vaultId"`
	SchemeID         uint16        `json:"schemeId"`
	Mode             string        `json:"mode"`
	CommitID         uint64        `json:"commitId,omitempty"`
	CommitHash       string        `json:"commitHash"`
	Salt             string        `json:"salt"`
	BondIOTX         string        `json:"bondIotx"`
	BondRau          string        `json:"bondRau"`
	TargetDigest     string        `json:"targetDigest,omitempty"`
	RevealAfterBlock uint64        `json:"revealAfterBlock,omitempty"`
	RevealByBlock    uint64        `json:"revealByBlock,omitempty"`
	TxHash           string        `json:"txHash,omitempty"`
	Action           ActionPayload `json:"action"`
}

// NewRandomSalt generates a cryptographically random 32-byte commitment salt.
func NewRandomSalt() ([32]byte, error) {
	var salt [32]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return salt, fmt.Errorf("generate random salt: %w", err)
	}
	return salt, nil
}

// CommitBreak computes the anti-frontrunning CommitHash and quadratic bond, then sends or encodes commitBreak.
func CommitBreak(p CommitBreakParams, client Client) (*CommitBreakResult, error) {
	if p.VaultID == 0 {
		return nil, fmt.Errorf("--vault-id must be > 0")
	}
	if p.Caller == (common.Address{}) {
		return nil, fmt.Errorf("challenger address is required (set -s/--signer or --challenger)")
	}
	if len(p.Proof) == 0 {
		return nil, fmt.Errorf("proof is required")
	}

	salt := p.Salt
	if !p.HasSalt {
		if _, err := rand.Read(salt[:]); err != nil {
			return nil, fmt.Errorf("generate random salt: %w", err)
		}
	}

	var (
		vaultRec bn.Vault
		chainID  = p.ChainID
		blockNow uint64
	)
	if !p.Offline {
		if client == nil {
			return nil, fmt.Errorf("RPC client is required unless --offline is set")
		}
		info, err := client.ChainInfo()
		if err != nil {
			return nil, fmt.Errorf("query chain info: %w", err)
		}
		if chainID == 0 {
			chainID = info.EVMChainID
		}
		blockNow = info.BlockHeight
		v, err := QueryVault(client, p.VaultID)
		if err != nil {
			return nil, fmt.Errorf("query vault %d: %w", p.VaultID, err)
		}
		if v.ActiveUnrevealedCommits > 0 && p.BondRau == nil && !p.SkipPrune {
			if p.ExplicitNonce {
				return nil, fmt.Errorf("vault %d has %d active commitment(s); cannot auto-prune when --nonce is explicitly set (pass --bond or --skip-prune)", p.VaultID, v.ActiveUnrevealedCommits)
			}
			pruneData, err := bn.PackVaultCall("pruneExpiredCommits", p.VaultID)
			if err != nil {
				return nil, fmt.Errorf("encode pruneExpiredCommits: %w", err)
			}
			sendPrune := client.SendExecution
			if wc, ok := client.(interface {
				SendExecutionAndWait(common.Address, *big.Int, []byte) (*TxResult, error)
			}); ok {
				sendPrune = wc.SendExecutionAndWait
			}
			if _, err := sendPrune(bn.AddrBountyVault, big.NewInt(0), pruneData); err != nil {
				return nil, fmt.Errorf("prune expired commits on vault %d: %w", p.VaultID, err)
			}
			v, err = QueryVault(client, p.VaultID)
			if err != nil {
				return nil, fmt.Errorf("re-query vault %d after prune: %w", p.VaultID, err)
			}
		}
		vaultRec = v
	} else {
		if chainID == 0 {
			chainID = bn.BunkerNetEVMChainID
		}
		if p.SchemeID == 0 || p.Mode == bn.ModeNone {
			return nil, fmt.Errorf("--scheme-id and --witness-mode are required in --offline mode for CommitHash")
		}
		vaultRec = bn.Vault{
			VaultId:                 p.VaultID,
			SchemeId:                p.SchemeID,
			Mode:                    p.Mode,
			ActiveUnrevealedCommits: p.ActiveCommits,
		}
	}

	k := uint64(vaultRec.ActiveUnrevealedCommits)
	requiredBond := new(big.Int).Mul(bn.ClaimBond, new(big.Int).SetUint64((k+1)*(k+1)))
	bond := requiredBond
	if p.BondRau != nil && p.BondRau.Sign() > 0 {
		bond = p.BondRau
	}

	commitHash := bn.CommitHash(chainID, vaultRec, p.Caller, salt, p.Proof)
	calldata, err := bn.PackVaultCall("commitBreak", p.VaultID, commitHash)
	if err != nil {
		return nil, fmt.Errorf("encode commitBreak: %w", err)
	}

	res := &CommitBreakResult{
		VaultID:    p.VaultID,
		SchemeID:   vaultRec.SchemeId,
		Mode:       ChallengeModeName(vaultRec.Mode),
		CommitHash: EncodeHex(commitHash[:]),
		Salt:       EncodeHex(salt[:]),
		BondIOTX:   FormatRauToIOTX(bond),
		BondRau:    bond.String(),
		Action:     buildActionPayload(bn.AddrBountyVault, "commitBreak", bond, calldata, p.Offline),
	}
	if vaultRec.Mode == bn.SigEUFCMA {
		td := bn.TargetDigest(chainID, vaultRec, p.Caller)
		res.TargetDigest = EncodeHex(td[:])
	}
	if blockNow > 0 {
		res.RevealAfterBlock = blockNow + bn.MinRevealBlocks
		res.RevealByBlock = blockNow + bn.MaxRevealBlocks
	}
	if p.Offline {
		return res, nil
	}

	txRes, err := client.SendExecution(bn.AddrBountyVault, bond, calldata)
	if txRes != nil {
		res.TxHash = txRes.TxHash
	}
	if err != nil {
		if res.TxHash != "" {
			return res, fmt.Errorf("commitBreak post-broadcast failure (KEEP salt=%s commitHash=%s txHash=%s): %w", res.Salt, res.CommitHash, res.TxHash, err)
		}
		return nil, err
	}
	if txRes != nil {
		if cid, ok := unpackUint64TopicOrOutput(txRes, "commitBreak", bn.AddrBountyVault, "BreakCommitted(uint64,uint64,address,bytes32)", 2); ok {
			res.CommitID = cid
		}
		if txRes.BlockHeight > 0 {
			res.RevealAfterBlock = txRes.BlockHeight + bn.MinRevealBlocks
			res.RevealByBlock = txRes.BlockHeight + bn.MaxRevealBlocks
		}
	}
	return res, nil
}

// RevealBreakResult captures the outcome of revealBreak on 0x670002.
type RevealBreakResult struct {
	VaultID  uint64        `json:"vaultId"`
	CommitID uint64        `json:"commitId"`
	TxHash   string        `json:"txHash,omitempty"`
	Action   ActionPayload `json:"action"`
}

// RevealBreak submits revealBreak(vaultID, commitID, salt, proof) to claim the jackpot and quarantine broken ciphers.
func RevealBreak(vaultID, commitID uint64, salt [32]byte, proof []byte, offline bool, client Client) (*RevealBreakResult, error) {
	if vaultID == 0 || commitID == 0 {
		return nil, fmt.Errorf("--vault-id and --commit-id must be > 0")
	}
	if len(proof) == 0 {
		return nil, fmt.Errorf("proof is required")
	}
	calldata, err := bn.PackVaultCall("revealBreak", vaultID, commitID, salt, proof)
	if err != nil {
		return nil, fmt.Errorf("encode revealBreak: %w", err)
	}
	res := &RevealBreakResult{
		VaultID:  vaultID,
		CommitID: commitID,
		Action:   buildActionPayload(bn.AddrBountyVault, "revealBreak", big.NewInt(0), calldata, offline),
	}
	if offline {
		return res, nil
	}
	if client == nil {
		return nil, fmt.Errorf("RPC client is required unless --offline is set")
	}
	txRes, err := client.SendExecution(bn.AddrBountyVault, big.NewInt(0), calldata)
	if err != nil {
		return nil, err
	}
	if txRes != nil {
		res.TxHash = txRes.TxHash
	}
	return res, nil
}

// SubmitBreakResult captures submitAttackTicket execution and the 40/40/20 fee split.
type SubmitBreakResult struct {
	VaultID         uint64        `json:"vaultId"`
	FeeIOTX         string        `json:"feeIotx"`
	JackpotShare    string        `json:"jackpotShareIotx"`
	ShieldYield     string        `json:"shieldYieldIotx"`
	BurnedToDead    string        `json:"burnedToDeadIotx"`
	BurnSink        string        `json:"burnSink"`
	BreakSucceeded  bool          `json:"breakSucceeded,omitempty"`
	HasReturnResult bool          `json:"hasReturnResult,omitempty"`
	TxHash          string        `json:"txHash,omitempty"`
	Action          ActionPayload `json:"action"`
}

// SubmitBreak invokes submitAttackTicket(vaultID, proof) with the 40% jackpot / 40% shield yield / 20% 0x...dEaD burn fee.
func SubmitBreak(vaultID uint64, feeRau *big.Int, proof []byte, offline bool, client Client) (*SubmitBreakResult, error) {
	if vaultID == 0 {
		return nil, fmt.Errorf("--vault-id must be > 0")
	}
	if len(proof) == 0 {
		return nil, fmt.Errorf("proof is required")
	}
	if feeRau == nil {
		feeRau = new(big.Int).Set(bn.MinAttackTicketFee)
	}
	if feeRau.Cmp(bn.MinAttackTicketFee) < 0 {
		return nil, fmt.Errorf("attack ticket fee must be at least %s IOTX", FormatRauToIOTX(bn.MinAttackTicketFee))
	}
	calldata, err := bn.PackVaultCall("submitAttackTicket", vaultID, proof)
	if err != nil {
		return nil, fmt.Errorf("encode submitAttackTicket: %w", err)
	}

	jackpot := new(big.Int).Div(new(big.Int).Mul(feeRau, big.NewInt(4)), big.NewInt(10))
	burn := new(big.Int).Sub(feeRau, new(big.Int).Mul(jackpot, big.NewInt(2)))

	res := &SubmitBreakResult{
		VaultID:      vaultID,
		FeeIOTX:      FormatRauToIOTX(feeRau),
		JackpotShare: FormatRauToIOTX(jackpot),
		ShieldYield:  FormatRauToIOTX(jackpot),
		BurnedToDead: FormatRauToIOTX(burn),
		BurnSink:     bn.AddrBurnSink.Hex(),
		Action:       buildActionPayload(bn.AddrBountyVault, "submitAttackTicket", feeRau, calldata, offline),
	}
	if offline {
		return res, nil
	}
	if client == nil {
		return nil, fmt.Errorf("RPC client is required unless --offline is set")
	}
	txRes, err := client.SendExecution(bn.AddrBountyVault, feeRau, calldata)
	if err != nil {
		return nil, err
	}
	if txRes != nil {
		res.TxHash = txRes.TxHash
		if len(txRes.ReturnData) > 0 {
			if vals, err := bn.VaultABI.Methods["submitAttackTicket"].Outputs.Unpack(txRes.ReturnData); err == nil && len(vals) == 1 {
				if ok, castOK := vals[0].(bool); castOK {
					res.BreakSucceeded = ok
					res.HasReturnResult = true
				}
			}
		}
	}
	return res, nil
}

// VaultPayoutResult summarizes releaseAward or claimCredit calls on 0x670002.
type VaultPayoutResult struct {
	VaultID uint64        `json:"vaultId,omitempty"`
	Method  string        `json:"method"`
	TxHash  string        `json:"txHash,omitempty"`
	Action  ActionPayload `json:"action"`
}

// ReleaseAward executes releaseAward(vaultID) after LockUntilBlock to move WinnerEscrow to claimable credits.
func ReleaseAward(vaultID uint64, offline bool, client Client) (*VaultPayoutResult, error) {
	if vaultID == 0 {
		return nil, fmt.Errorf("--vault-id must be > 0")
	}
	calldata, err := bn.PackVaultCall("releaseAward", vaultID)
	if err != nil {
		return nil, fmt.Errorf("encode releaseAward: %w", err)
	}
	return runZeroValueVaultCall("releaseAward", vaultID, calldata, offline, client)
}

// ClaimCredit executes claimCredit() on 0x670002 to withdraw unlocked pull credits.
func ClaimCredit(offline bool, client Client) (*VaultPayoutResult, error) {
	calldata, err := bn.PackVaultCall("claimCredit")
	if err != nil {
		return nil, fmt.Errorf("encode claimCredit: %w", err)
	}
	return runZeroValueVaultCall("claimCredit", 0, calldata, offline, client)
}

func runZeroValueVaultCall(method string, vaultID uint64, calldata []byte, offline bool, client Client) (*VaultPayoutResult, error) {
	res := &VaultPayoutResult{
		VaultID: vaultID,
		Method:  method,
		Action:  buildActionPayload(bn.AddrBountyVault, method, big.NewInt(0), calldata, offline),
	}
	if offline {
		return res, nil
	}
	if client == nil {
		return nil, fmt.Errorf("RPC client is required unless --offline is set")
	}
	txRes, err := client.SendExecution(bn.AddrBountyVault, big.NewInt(0), calldata)
	if err != nil {
		return nil, err
	}
	if txRes != nil {
		res.TxHash = txRes.TxHash
	}
	return res, nil
}

// String renders CreateVaultResult.
func (r *CreateVaultResult) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "BunkerNet Create Vault (phase=%s, schemeId=%d, mode=%s)\n", r.Phase, r.SchemeID, r.Mode)
	fmt.Fprintf(&sb, "  Contract      : %s (%s)\n", r.Action.ContractEVM, r.Action.ContractIoTeX)
	fmt.Fprintf(&sb, "  Method        : %s\n", r.Action.Method)
	fmt.Fprintf(&sb, "  ConfigHash    : %s\n", r.ConfigHash)
	fmt.Fprintf(&sb, "  LockUntilBlock: %d\n", r.LockUntilBlock)
	if r.AnchorBlock != 0 {
		fmt.Fprintf(&sb, "  AnchorBlock   : %d\n", r.AnchorBlock)
	} else if r.EstimatedAnchor != 0 {
		fmt.Fprintf(&sb, "  EstAnchorBlock: %d (pending inclusion; actual anchor = receipt.blkHeight + %d)\n", r.EstimatedAnchor, bn.AnchorDelayBlocks)
	}
	if r.BountyIOTX != "" {
		fmt.Fprintf(&sb, "  BountyStake   : %s IOTX\n", r.BountyIOTX)
	}
	if r.VaultID != 0 {
		fmt.Fprintf(&sb, "  VaultID       : %d\n", r.VaultID)
	}
	if r.TxHash != "" {
		fmt.Fprintf(&sb, "  TxHash        : %s\n", r.TxHash)
	}
	if r.Action.Offline {
		fmt.Fprintf(&sb, "  Calldata      : %s", r.Action.CalldataHex)
	}
	return strings.TrimRight(sb.String(), "\n")
}

// String renders PoolActionResult.
func (r *PoolActionResult) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "BunkerNet Pool Stake (%s)\n", r.Side)
	fmt.Fprintf(&sb, "  VaultID : %d\n", r.VaultID)
	fmt.Fprintf(&sb, "  Amount  : %s IOTX\n", r.AmountIOTX)
	fmt.Fprintf(&sb, "  Contract: %s (%s)\n", r.Action.ContractEVM, r.Action.ContractIoTeX)
	if r.TxHash != "" {
		fmt.Fprintf(&sb, "  TxHash  : %s\n", r.TxHash)
	}
	if r.Action.Offline {
		fmt.Fprintf(&sb, "  Calldata: %s", r.Action.CalldataHex)
	}
	return strings.TrimRight(sb.String(), "\n")
}

// String renders CommitBreakResult.
func (r *CommitBreakResult) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "BunkerNet Commit Break (vaultId=%d, schemeId=%d, mode=%s)\n", r.VaultID, r.SchemeID, r.Mode)
	fmt.Fprintf(&sb, "  CommitHash : %s\n", r.CommitHash)
	fmt.Fprintf(&sb, "  Salt       : %s  (KEEP THIS FOR reveal-break!)\n", r.Salt)
	fmt.Fprintf(&sb, "  Bond       : %s IOTX\n", r.BondIOTX)
	if r.TargetDigest != "" {
		fmt.Fprintf(&sb, "  TargetDig  : %s\n", r.TargetDigest)
	}
	if r.CommitID != 0 {
		fmt.Fprintf(&sb, "  CommitID   : %d\n", r.CommitID)
	}
	if r.RevealAfterBlock != 0 {
		fmt.Fprintf(&sb, "  RevealWin  : blocks %d .. %d\n", r.RevealAfterBlock, r.RevealByBlock)
	}
	if r.TxHash != "" {
		fmt.Fprintf(&sb, "  TxHash     : %s\n", r.TxHash)
	}
	if r.Action.Offline {
		fmt.Fprintf(&sb, "  Calldata   : %s", r.Action.CalldataHex)
	}
	return strings.TrimRight(sb.String(), "\n")
}

// String renders RevealBreakResult.
func (r *RevealBreakResult) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "BunkerNet Reveal Break (vaultId=%d, commitId=%d)\n", r.VaultID, r.CommitID)
	fmt.Fprintf(&sb, "  Contract: %s (%s)\n", r.Action.ContractEVM, r.Action.ContractIoTeX)
	if r.TxHash != "" {
		fmt.Fprintf(&sb, "  TxHash  : %s\n", r.TxHash)
	}
	if r.Action.Offline {
		fmt.Fprintf(&sb, "  Calldata: %s", r.Action.CalldataHex)
	}
	return strings.TrimRight(sb.String(), "\n")
}

// String renders SubmitBreakResult.
func (r *SubmitBreakResult) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "BunkerNet Submit Attack Ticket (vaultId=%d)\n", r.VaultID)
	fmt.Fprintf(&sb, "  TicketFee     : %s IOTX\n", r.FeeIOTX)
	fmt.Fprintf(&sb, "  Split (40/40/20): jackpot=+%s IOTX | shieldYield=+%s IOTX | burned(%s)=%s IOTX\n",
		r.JackpotShare, r.ShieldYield, r.BurnSink, r.BurnedToDead)
	if r.HasReturnResult {
		fmt.Fprintf(&sb, "  BreakValid    : %v\n", r.BreakSucceeded)
	}
	if r.TxHash != "" {
		fmt.Fprintf(&sb, "  TxHash        : %s\n", r.TxHash)
	}
	if r.Action.Offline {
		fmt.Fprintf(&sb, "  Calldata      : %s", r.Action.CalldataHex)
	}
	return strings.TrimRight(sb.String(), "\n")
}

// String renders VaultPayoutResult.
func (r *VaultPayoutResult) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "BunkerNet %s\n", r.Method)
	if r.VaultID != 0 {
		fmt.Fprintf(&sb, "  VaultID : %d\n", r.VaultID)
	}
	fmt.Fprintf(&sb, "  Contract: %s (%s)\n", r.Action.ContractEVM, r.Action.ContractIoTeX)
	if r.TxHash != "" {
		fmt.Fprintf(&sb, "  TxHash  : %s\n", r.TxHash)
	}
	if r.Action.Offline {
		fmt.Fprintf(&sb, "  Calldata: %s", r.Action.CalldataHex)
	}
	return strings.TrimRight(sb.String(), "\n")
}

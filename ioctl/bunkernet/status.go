// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"

	bn "github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
)

// SchemeStatusView represents decoded CipherRegistry (0x670001) metadata for a cipher scheme.
type SchemeStatusView struct {
	SchemeID             uint16 `json:"schemeId"`
	Kind                 string `json:"kind"`
	Tier                 string `json:"tier"`
	Quarantined          bool   `json:"quarantined"`
	CodeHash             string `json:"codeHash"`
	PubKeyMinBytes       uint32 `json:"pubKeyMinBytes"`
	PubKeyMaxBytes       uint32 `json:"pubKeyMaxBytes"`
	SigMaxBytes          uint32 `json:"sigMaxBytes"`
	MaxVerifyGas         uint64 `json:"maxVerifyGas"`
	Registrant           string `json:"registrant"`
	RegisteredBlock      uint64 `json:"registeredBlock"`
	TierUpdatedBlock     uint64 `json:"tierUpdatedBlock"`
	SurvivedBountyBlocks uint64 `json:"survivedBountyBlocks"`
	MetadataURI          string `json:"metadataUri"`
}

// VaultStatusView represents decoded BountyVaultRegistry (0x670002) state for a vault.
type VaultStatusView struct {
	VaultID                 uint64 `json:"vaultId"`
	SchemeID                uint16 `json:"schemeId"`
	Mode                    string `json:"mode"`
	Status                  string `json:"status"`
	Creator                 string `json:"creator"`
	RollingJackpotIOTX      string `json:"rollingJackpotIotx"`
	RollingJackpotRau       string `json:"rollingJackpotRau"`
	Winner                  string `json:"winner"`
	WinnerEscrowIOTX        string `json:"winnerEscrowIotx"`
	CreatedBlock            uint64 `json:"createdBlock"`
	LockUntilBlock          uint64 `json:"lockUntilBlock"`
	BrokenBlock             uint64 `json:"brokenBlock"`
	SurvivedBountyBlocks    uint64 `json:"survivedBountyBlocks"`
	PinnedCodeHash          string `json:"pinnedCodeHash"`
	ActiveUnrevealedCommits uint32 `json:"activeUnrevealedCommits"`
	CorpusURI               string `json:"corpusUri"`
}

// AccountingView represents cumulative protocol accounting from 0x670002 accountingTotals().
type AccountingView struct {
	TotalDepositsIOTX             string `json:"totalDepositsIotx"`
	ActiveBountyBalancesIOTX      string `json:"activeBountyBalancesIotx"`
	WinnerEscrowsIOTX             string `json:"winnerEscrowsIotx"`
	UnrevealedCommitBondsIOTX     string `json:"unrevealedCommitBondsIotx"`
	PromotionBondsIOTX            string `json:"promotionBondsIotx"`
	ClaimableCreditsIOTX          string `json:"claimableCreditsIotx"`
	CumulativePayoutsAndBurnsIOTX string `json:"cumulativePayoutsAndBurnsIotx"`
	ShieldPoolIOTX                string `json:"shieldPoolIotx"`
	SwordPoolIOTX                 string `json:"swordPoolIotx"`
	DefenderYieldIOTX             string `json:"defenderYieldIotx"`
}

// StatusReport aggregates scheme, vault, accounting, and optional account pending credit state.
type StatusReport struct {
	BlockHeight       uint64            `json:"blockHeight,omitempty"`
	EVMChainID        uint64            `json:"evmChainId,omitempty"`
	BurnSink          string            `json:"burnSink"`
	Scheme            *SchemeStatusView `json:"scheme,omitempty"`
	Vault             *VaultStatusView  `json:"vault,omitempty"`
	Accounting        *AccountingView   `json:"accounting,omitempty"`
	Account           string            `json:"account,omitempty"`
	PendingCreditIOTX string            `json:"pendingCreditIotx,omitempty"`
}

type abiSchemeRecord struct {
	SchemeId         uint16
	Kind             uint8
	Tier             uint8
	CodeHash         [32]byte
	PubKeyMinBytes   uint32
	PubKeyMaxBytes   uint32
	SigMaxBytes      uint32
	MaxVerifyGas     uint64
	Registrant       common.Address
	RegisteredBlock  uint64
	TierUpdatedBlock uint64
	MetadataURI      string
}

type abiVaultRecord struct {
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

// QueryScheme calls CipherRegistry.getScheme(schemeID) via ReadContract.
func QueryScheme(client Client, schemeID uint16) (bn.SchemeRecord, error) {
	calldata, err := bn.PackRegistryCall("getScheme", schemeID)
	if err != nil {
		return bn.SchemeRecord{}, err
	}
	raw, err := client.ReadContract(bn.AddrCipherRegistry, calldata)
	if err != nil {
		return bn.SchemeRecord{}, err
	}
	var out struct {
		Record abiSchemeRecord
	}
	if err := bn.RegistryABI.UnpackIntoInterface(&out, "getScheme", raw); err != nil {
		return bn.SchemeRecord{}, fmt.Errorf("decode getScheme: %w", err)
	}
	r := out.Record
	return bn.SchemeRecord{
		SchemeId:         r.SchemeId,
		Kind:             bn.SchemeKind(r.Kind),
		Tier:             bn.SchemeTier(r.Tier),
		CodeHash:         r.CodeHash,
		PubKeyMinBytes:   r.PubKeyMinBytes,
		PubKeyMaxBytes:   r.PubKeyMaxBytes,
		SigMaxBytes:      r.SigMaxBytes,
		MaxVerifyGas:     r.MaxVerifyGas,
		Registrant:       r.Registrant,
		RegisteredBlock:  r.RegisteredBlock,
		TierUpdatedBlock: r.TierUpdatedBlock,
		MetadataURI:      r.MetadataURI,
	}, nil
}

// QueryVault calls BountyVaultRegistry.getVault(vaultID) via ReadContract.
func QueryVault(client Client, vaultID uint64) (bn.Vault, error) {
	calldata, err := bn.PackVaultCall("getVault", vaultID)
	if err != nil {
		return bn.Vault{}, err
	}
	raw, err := client.ReadContract(bn.AddrBountyVault, calldata)
	if err != nil {
		return bn.Vault{}, err
	}
	var out struct {
		Record abiVaultRecord
	}
	if err := bn.VaultABI.UnpackIntoInterface(&out, "getVault", raw); err != nil {
		return bn.Vault{}, fmt.Errorf("decode getVault: %w", err)
	}
	v := out.Record
	return bn.Vault{
		VaultId:                 v.VaultId,
		SchemeId:                v.SchemeId,
		Mode:                    bn.ChallengeMode(v.Mode),
		Status:                  bn.VaultStatus(v.Status),
		Creator:                 v.Creator,
		BountyBalance:           v.BountyBalance,
		CreatedBlock:            v.CreatedBlock,
		LockUntilBlock:          v.LockUntilBlock,
		PinnedCodeHash:          v.PinnedCodeHash,
		BrokenBlock:             v.BrokenBlock,
		Winner:                  v.Winner,
		WinnerEscrow:            v.WinnerEscrow,
		QualificationCommitment: v.QualificationCommitment,
		ActiveUnrevealedCommits: v.ActiveUnrevealedCommits,
		ChallengePubKey:         v.ChallengePubKey,
		OracleCorpusRoot:        v.OracleCorpusRoot,
		TargetHash:              v.TargetHash,
		SeedInputHash:           v.SeedInputHash,
		CorpusURI:               v.CorpusURI,
	}, nil
}

// QueryAccountingTotals calls BountyVaultRegistry.accountingTotals() via ReadContract.
func QueryAccountingTotals(client Client) (AccountingView, error) {
	calldata, err := bn.PackVaultCall("accountingTotals")
	if err != nil {
		return AccountingView{}, err
	}
	raw, err := client.ReadContract(bn.AddrBountyVault, calldata)
	if err != nil {
		return AccountingView{}, err
	}
	vals, err := bn.VaultABI.Methods["accountingTotals"].Outputs.Unpack(raw)
	if err != nil || len(vals) != 10 {
		return AccountingView{}, fmt.Errorf("decode accountingTotals: %w", err)
	}
	asIOTX := func(i int) string {
		n, _ := vals[i].(*big.Int)
		return FormatRauToIOTX(n)
	}
	return AccountingView{
		TotalDepositsIOTX:             asIOTX(0),
		ActiveBountyBalancesIOTX:      asIOTX(1),
		WinnerEscrowsIOTX:             asIOTX(2),
		UnrevealedCommitBondsIOTX:     asIOTX(3),
		PromotionBondsIOTX:            asIOTX(4),
		ClaimableCreditsIOTX:          asIOTX(5),
		CumulativePayoutsAndBurnsIOTX: asIOTX(6),
		ShieldPoolIOTX:                asIOTX(7),
		SwordPoolIOTX:                 asIOTX(8),
		DefenderYieldIOTX:             asIOTX(9),
	}, nil
}

func queryUint64VaultView(client Client, method string, arg any) (uint64, error) {
	calldata, err := bn.PackVaultCall(method, arg)
	if err != nil {
		return 0, err
	}
	raw, err := client.ReadContract(bn.AddrBountyVault, calldata)
	if err != nil {
		return 0, err
	}
	vals, err := bn.VaultABI.Methods[method].Outputs.Unpack(raw)
	if err != nil || len(vals) != 1 {
		return 0, fmt.Errorf("decode %s: %w", method, err)
	}
	v, ok := vals[0].(uint64)
	if !ok {
		return 0, fmt.Errorf("unexpected %s return type %T", method, vals[0])
	}
	return v, nil
}

// QueryStatus reads cipher, vault, and protocol accounting state from 0x670001 and 0x670002.
func QueryStatus(client Client, schemeID *uint16, vaultID *uint64, account *common.Address) (*StatusReport, error) {
	if client == nil {
		return nil, fmt.Errorf("RPC client is required")
	}
	report := &StatusReport{
		BurnSink: bn.AddrBurnSink.Hex(),
	}
	if info, err := client.ChainInfo(); err == nil {
		report.BlockHeight = info.BlockHeight
		report.EVMChainID = info.EVMChainID
	}

	resolvedSchemeID := schemeID
	if vaultID != nil && *vaultID > 0 {
		v, err := QueryVault(client, *vaultID)
		if err != nil {
			return nil, err
		}
		survived, _ := queryUint64VaultView(client, "survivedBountyBlocks", *vaultID)
		report.Vault = &VaultStatusView{
			VaultID:                 v.VaultId,
			SchemeID:                v.SchemeId,
			Mode:                    ChallengeModeName(v.Mode),
			Status:                  VaultStatusName(v.Status),
			Creator:                 v.Creator.Hex(),
			RollingJackpotIOTX:      FormatRauToIOTX(v.BountyBalance),
			RollingJackpotRau:       v.BountyBalance.String(),
			Winner:                  v.Winner.Hex(),
			WinnerEscrowIOTX:        FormatRauToIOTX(v.WinnerEscrow),
			CreatedBlock:            v.CreatedBlock,
			LockUntilBlock:          v.LockUntilBlock,
			BrokenBlock:             v.BrokenBlock,
			SurvivedBountyBlocks:    survived,
			PinnedCodeHash:          EncodeHex(v.PinnedCodeHash[:]),
			ActiveUnrevealedCommits: v.ActiveUnrevealedCommits,
			CorpusURI:               v.CorpusURI,
		}
		if resolvedSchemeID == nil {
			id := v.SchemeId
			resolvedSchemeID = &id
		}
	}

	if resolvedSchemeID != nil && *resolvedSchemeID > 0 {
		rec, err := QueryScheme(client, *resolvedSchemeID)
		if err != nil {
			return nil, err
		}
		survived, _ := queryUint64VaultView(client, "schemeSurvivedBountyBlocks", *resolvedSchemeID)
		report.Scheme = &SchemeStatusView{
			SchemeID:             rec.SchemeId,
			Kind:                 SchemeKindName(rec.Kind),
			Tier:                 SchemeTierName(rec.Tier),
			Quarantined:          rec.Tier == bn.Tier3Quarantined,
			CodeHash:             EncodeHex(rec.CodeHash[:]),
			PubKeyMinBytes:       rec.PubKeyMinBytes,
			PubKeyMaxBytes:       rec.PubKeyMaxBytes,
			SigMaxBytes:          rec.SigMaxBytes,
			MaxVerifyGas:         rec.MaxVerifyGas,
			Registrant:           rec.Registrant.Hex(),
			RegisteredBlock:      rec.RegisteredBlock,
			TierUpdatedBlock:     rec.TierUpdatedBlock,
			SurvivedBountyBlocks: survived,
			MetadataURI:          rec.MetadataURI,
		}
	}

	acct, err := QueryAccountingTotals(client)
	if err != nil {
		return nil, err
	}
	report.Accounting = &acct

	if account != nil && *account != (common.Address{}) {
		calldata, err := bn.PackVaultCall("pendingCredit", *account)
		if err != nil {
			return nil, err
		}
		raw, err := client.ReadContract(bn.AddrBountyVault, calldata)
		if err != nil {
			return nil, err
		}
		vals, err := bn.VaultABI.Methods["pendingCredit"].Outputs.Unpack(raw)
		if err != nil || len(vals) != 1 {
			return nil, fmt.Errorf("decode pendingCredit: %w", err)
		}
		credit, _ := vals[0].(*big.Int)
		report.Account = account.Hex()
		report.PendingCreditIOTX = FormatRauToIOTX(credit)
	}

	return report, nil
}

// String renders StatusReport as a structured summary for terminal display.
func (r *StatusReport) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "BunkerNet Status (chainId=%d block=%d)\n", r.EVMChainID, r.BlockHeight)
	if r.Scheme != nil {
		s := r.Scheme
		fmt.Fprintf(&sb, "  [Cipher Scheme #%d]\n", s.SchemeID)
		fmt.Fprintf(&sb, "    Kind / Tier        : %s / %s (quarantined=%v)\n", s.Kind, s.Tier, s.Quarantined)
		fmt.Fprintf(&sb, "    CodeHash           : %s\n", s.CodeHash)
		fmt.Fprintf(&sb, "    Key / Sig Bounds   : pk=[%d..%d] sig<=%d maxGas=%d\n", s.PubKeyMinBytes, s.PubKeyMaxBytes, s.SigMaxBytes, s.MaxVerifyGas)
		fmt.Fprintf(&sb, "    Registrant         : %s (regBlock=%d tierBlock=%d)\n", s.Registrant, s.RegisteredBlock, s.TierUpdatedBlock)
		fmt.Fprintf(&sb, "    SurvivedBlocks     : %d\n", s.SurvivedBountyBlocks)
		if s.MetadataURI != "" {
			fmt.Fprintf(&sb, "    MetadataURI        : %s\n", s.MetadataURI)
		}
	}
	if r.Vault != nil {
		v := r.Vault
		fmt.Fprintf(&sb, "  [Bounty Vault #%d]\n", v.VaultID)
		fmt.Fprintf(&sb, "    Scheme / Mode      : #%d / %s\n", v.SchemeID, v.Mode)
		fmt.Fprintf(&sb, "    Status             : %s (created=%d lockUntil=%d broken=%d)\n", v.Status, v.CreatedBlock, v.LockUntilBlock, v.BrokenBlock)
		fmt.Fprintf(&sb, "    Rolling Jackpot    : %s IOTX\n", v.RollingJackpotIOTX)
		fmt.Fprintf(&sb, "    Winner / Escrow    : %s / %s IOTX\n", v.Winner, v.WinnerEscrowIOTX)
		fmt.Fprintf(&sb, "    PinnedCodeHash     : %s\n", v.PinnedCodeHash)
		fmt.Fprintf(&sb, "    ActiveCommits      : %d | SurvivedBlocks=%d\n", v.ActiveUnrevealedCommits, v.SurvivedBountyBlocks)
		if v.CorpusURI != "" {
			fmt.Fprintf(&sb, "    CorpusURI          : %s\n", v.CorpusURI)
		}
	}
	if r.Accounting != nil {
		a := r.Accounting
		fmt.Fprintf(&sb, "  [Protocol Accounting (0x670002)]\n")
		fmt.Fprintf(&sb, "    TotalDeposits (D)  : %s IOTX\n", a.TotalDepositsIOTX)
		fmt.Fprintf(&sb, "    ActiveJackpots (B) : %s IOTX\n", a.ActiveBountyBalancesIOTX)
		fmt.Fprintf(&sb, "    ShieldPool / Sword : %s IOTX / %s IOTX\n", a.ShieldPoolIOTX, a.SwordPoolIOTX)
		fmt.Fprintf(&sb, "    DefenderYield      : %s IOTX\n", a.DefenderYieldIOTX)
		fmt.Fprintf(&sb, "    WinnerEscrows (E)  : %s IOTX | CommitBonds (U): %s IOTX\n", a.WinnerEscrowsIOTX, a.UnrevealedCommitBondsIOTX)
		fmt.Fprintf(&sb, "    Claimable (C)      : %s IOTX | Payouts+Burns (P->%s): %s IOTX\n", a.ClaimableCreditsIOTX, r.BurnSink, a.CumulativePayoutsAndBurnsIOTX)
	}
	if r.Account != "" {
		fmt.Fprintf(&sb, "  [Account Credit: %s]\n", r.Account)
		fmt.Fprintf(&sb, "    PendingCredit      : %s IOTX\n", r.PendingCreditIOTX)
	}
	return strings.TrimRight(sb.String(), "\n")
}

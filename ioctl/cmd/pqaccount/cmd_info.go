// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqaccount

import (
	"context"
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-address/address"
	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
)

// Account state classifications reported by `ioctl pqaccount info`.
const (
	AccountStateLegacyEOA        = "LEGACY_EOA"
	AccountStateEIP7702EOA       = "EIP7702_EOA"
	AccountStatePQLockedEOA      = "PQ_LOCKED_EOA"
	AccountStateNativePQContract = "NATIVE_PQ_CONTRACT"
	AccountStateOtherContract    = "OTHER_CONTRACT"
)

type infoResult struct {
	Endpoint            string `json:"endpoint"`
	ChainID             uint64 `json:"chain_id"`
	BlockNumber         uint64 `json:"block_number"`
	Address             string `json:"address"`
	IoAddress           string `json:"io_address"`
	AccountState        string `json:"account_state"`
	BalanceWei          string `json:"balance_wei"`
	BalanceIOTX         string `json:"balance_iotx"`
	Nonce               uint64 `json:"nonce"`
	CodeSize            int    `json:"code_size"`
	CodeHash            string `json:"code_hash"`
	DelegationPrefix    string `json:"delegation_prefix,omitempty"`
	DelegationTarget    string `json:"delegation_target,omitempty"`
	DelegationTargetIo  string `json:"delegation_target_io,omitempty"`
	CanonicalSingleton  *bool  `json:"canonical_singleton,omitempty"`
	Initialized         *bool  `json:"initialized,omitempty"`
	IsHybrid            *bool  `json:"is_hybrid,omitempty"`
	IsHybridRequired    *bool  `json:"is_hybrid_required,omitempty"`
	KeyNonce            uint64 `json:"key_nonce,omitempty"`
	PrimaryAlgID        string `json:"primary_alg_id,omitempty"`
	PrimaryScheme       string `json:"primary_scheme,omitempty"`
	PrimaryPubKeyHash   string `json:"primary_pubkey_hash,omitempty"`
	PrimaryKeyHash      string `json:"primary_key_hash,omitempty"`
	SecondaryAlgID      string `json:"secondary_alg_id,omitempty"`
	SecondaryScheme     string `json:"secondary_scheme,omitempty"`
	SecondaryPubKeyHash string `json:"secondary_pubkey_hash,omitempty"`
	SecondaryKeyHash    string `json:"secondary_key_hash,omitempty"`
	BundleHash          string `json:"bundle_hash,omitempty"`
	ProofVerifier       string `json:"proof_verifier,omitempty"`
	FrameOps            string `json:"frame_ops,omitempty"`
}

func (m *infoResult) formatPQSection() []string {
	if m.Initialized == nil {
		return nil
	}
	lines := []string{fmt.Sprintf("  PQ Initialized:       %t", *m.Initialized)}
	if *m.Initialized {
		hyb := m.IsHybrid != nil && *m.IsHybrid
		hybReq := m.IsHybridRequired != nil && *m.IsHybridRequired
		lines = append(lines,
			fmt.Sprintf("  Key Nonce:            %d", m.KeyNonce),
			fmt.Sprintf("  Hybrid Mode:          isHybrid=%t, isHybridRequired=%t", hyb, hybReq),
			fmt.Sprintf("  Primary Key:          %s (%s)", m.PrimaryScheme, m.PrimaryAlgID),
			fmt.Sprintf("  Primary PubKeyHash:   %s", m.PrimaryPubKeyHash),
			fmt.Sprintf("  Primary KeyHash:      %s", m.PrimaryKeyHash),
		)
		if hyb {
			lines = append(lines,
				fmt.Sprintf("  Secondary Key:        %s (%s)", m.SecondaryScheme, m.SecondaryAlgID),
				fmt.Sprintf("  Secondary PubKeyHash: %s", m.SecondaryPubKeyHash),
				fmt.Sprintf("  Secondary KeyHash:    %s", m.SecondaryKeyHash),
			)
		}
		lines = append(lines, fmt.Sprintf("  Bundle Hash:          %s", m.BundleHash))
	}
	if m.ProofVerifier != "" {
		lines = append(lines, fmt.Sprintf("  Proof Verifier:       %s", m.ProofVerifier))
	}
	if m.FrameOps != "" {
		lines = append(lines, fmt.Sprintf("  FrameOps Helper:      %s", m.FrameOps))
	}
	return lines
}

func (m *infoResult) String() string {
	if output.Format != "" {
		return output.FormatString(output.Result, m)
	}
	lines := []string{
		"PQ Account Info",
		fmt.Sprintf("  Address:              %s (%s)", m.Address, m.IoAddress),
		fmt.Sprintf("  Endpoint:             %s (ChainID=%d, Block=%d)", m.Endpoint, m.ChainID, m.BlockNumber),
		fmt.Sprintf("  Account State:        %s", m.AccountState),
		fmt.Sprintf("  Balance:              %s IOTX (%s wei)", m.BalanceIOTX, m.BalanceWei),
		fmt.Sprintf("  Tx Nonce:             %d", m.Nonce),
		fmt.Sprintf("  Code Size / Hash:     %d B / %s", m.CodeSize, m.CodeHash),
	}
	if m.DelegationTarget != "" {
		canon := m.CanonicalSingleton != nil && *m.CanonicalSingleton
		lines = append(lines, fmt.Sprintf(
			"  Delegation Indicator: %s -> %s (%s, canonicalSingleton=%t)",
			m.DelegationPrefix, m.DelegationTarget, m.DelegationTargetIo, canon,
		))
	}
	lines = append(lines, m.formatPQSection()...)
	return strings.Join(lines, "\n")
}

func newInfoCmd(opts cmdOptions, getEndpoint func() string) *cobra.Command {
	return &cobra.Command{
		Use:   "info <0x-or-io-address>",
		Short: config.TranslateInLang(_infoCmdShorts, config.UILanguage),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			if len(args) != 1 {
				return handleCmdError(cmd, output.NewError(output.FlagError, fmt.Sprintf("info requires exactly 1 <0x-or-io-address> argument, got %d", len(args)), nil))
			}
			return handleCmdError(cmd, runInfo(cmd, opts, getEndpoint(), args[0]))
		},
	}
}

func (m *infoResult) applyOnChainPQConfig(cfg *OnChainPQConfig) {
	initVal := cfg.Initialized
	hybVal := cfg.IsHybrid
	hybReqVal := cfg.IsHybridRequired
	m.Initialized = &initVal
	m.IsHybrid = &hybVal
	m.IsHybridRequired = &hybReqVal
	m.ProofVerifier = cfg.ProofVerifier
	m.FrameOps = cfg.FrameOps
	if !cfg.Initialized {
		return
	}
	m.KeyNonce = cfg.KeyNonce
	m.PrimaryAlgID = fmt.Sprintf("0x%04x", cfg.PrimaryAlgID)
	m.PrimaryScheme = cfg.PrimaryScheme
	m.PrimaryPubKeyHash = cfg.PrimaryPubKeyHash.Hex()
	m.PrimaryKeyHash = cfg.PrimaryKeyHash.Hex()
	m.BundleHash = cfg.BundleHash.Hex()
	if cfg.IsHybrid {
		m.SecondaryAlgID = fmt.Sprintf("0x%04x", cfg.SecondaryAlgID)
		m.SecondaryScheme = cfg.SecondaryScheme
		m.SecondaryPubKeyHash = cfg.SecondaryPubKeyHash.Hex()
		m.SecondaryKeyHash = cfg.SecondaryKeyHash.Hex()
	}
}

func (m *infoResult) inspectDelegatedEOA(ctx context.Context, client *rpcClient, ethAddr common.Address, code []byte, stateName, prefix string) error {
	m.AccountState = stateName
	target := common.BytesToAddress(code[3:23])
	targetIo, _ := address.FromBytes(target.Bytes())
	isCanon := target == CanonicalSingletonAddr
	m.DelegationPrefix = prefix
	m.DelegationTarget = target.Hex()
	if targetIo != nil {
		m.DelegationTargetIo = targetIo.String()
	}
	m.CanonicalSingleton = &isCanon

	pqCfg, ok, err := client.queryPQAccountConfig(ctx, ethAddr)
	if err != nil {
		return output.NewError(output.NetworkError, errQueryOnChainPQConfig, err)
	}
	if ok {
		m.applyOnChainPQConfig(pqCfg)
	}
	return nil
}

func runInfo(cmd *cobra.Command, opts cmdOptions, endpointFlag, rawAddr string) error {
	ethAddr, ioAddr, err := resolveIoOrEthAddress(rawAddr)
	if err != nil {
		return err
	}
	client, err := newRPCClient(endpointFlag, opts.httpClient)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	chainID, err := client.ChainID(ctx)
	if err != nil {
		return output.NewError(output.NetworkError, "failed to query eth_chainId", err)
	}
	blockNum, err := client.BlockNumber(ctx)
	if err != nil {
		return output.NewError(output.NetworkError, "failed to query eth_blockNumber", err)
	}
	balance, err := client.GetBalance(ctx, ethAddr)
	if err != nil {
		return output.NewError(output.NetworkError, "failed to query eth_getBalance", err)
	}
	nonce, err := client.GetTransactionCount(ctx, ethAddr, "latest")
	if err != nil {
		return output.NewError(output.NetworkError, "failed to query eth_getTransactionCount", err)
	}
	code, err := client.GetCode(ctx, ethAddr)
	if err != nil {
		return output.NewError(output.NetworkError, "failed to query eth_getCode", err)
	}

	res := &infoResult{
		Endpoint:    client.endpoint,
		ChainID:     chainID,
		BlockNumber: blockNum,
		Address:     ethAddr.Hex(),
		IoAddress:   ioAddr.String(),
		BalanceWei:  balance.String(),
		BalanceIOTX: util.RauToString(balance, util.IotxDecimalNum),
		Nonce:       nonce,
		CodeSize:    len(code),
		CodeHash:    crypto.Keccak256Hash(code).Hex(),
	}

	switch {
	case len(code) == 0:
		res.AccountState = AccountStateLegacyEOA
	case types.IsEIP7702Delegation(code):
		if err := res.inspectDelegatedEOA(ctx, client, ethAddr, code, AccountStateEIP7702EOA, "0xef0100"); err != nil {
			return err
		}
	case types.IsEIP7851Delegation(code):
		if err := res.inspectDelegatedEOA(ctx, client, ethAddr, code, AccountStatePQLockedEOA, "0xef0101"); err != nil {
			return err
		}
	default:
		pqCfg, ok, qErr := client.queryPQAccountConfig(ctx, ethAddr)
		if qErr != nil {
			return output.NewError(output.NetworkError, "failed to inspect contract PQ interface", qErr)
		}
		if ok {
			res.AccountState = AccountStateNativePQContract
			res.applyOnChainPQConfig(pqCfg)
		} else {
			res.AccountState = AccountStateOtherContract
		}
	}
	return writeFormattedOutput(cmd.OutOrStdout(), res)
}

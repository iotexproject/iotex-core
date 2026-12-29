// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqaccount

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/pqkey"
	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
)

var (
	_pqaccountCmdShorts = map[config.Language]string{
		config.English: "Manage IIP-64 post-quantum accounts (predict, info, create, upgrade, send, rotate, bump-nonce, recover-anchor)",
		config.Chinese: "管理 IIP-64 后量子账户（地址预测、查询、创建、原地升级、发送交易、密钥轮换、递增密钥随机数、锚点恢复）",
	}
	_predictCmdShorts = map[config.Language]string{
		config.English: "Predict deterministic CREATE2 address for an IoTeXPQAccountFactory deployment",
		config.Chinese: "预测 IoTeXPQAccountFactory 的确定性 CREATE2 部署地址",
	}
	_infoCmdShorts = map[config.Language]string{
		config.English: "Inspect on-chain post-quantum account state, delegation target, and key configuration",
		config.Chinese: "查询链上后量子账户状态、委托目标与密钥配置",
	}
	_createCmdShorts = map[config.Language]string{
		config.English: "Deploy a native post-quantum smart account via IoTeXPQAccountFactory",
		config.Chinese: "通过 IoTeXPQAccountFactory 部署原生后量子智能账户",
	}
	_upgradeCmdShorts = map[config.Language]string{
		config.English: "Atomically upgrade and permanently lock an EOA to 0xef0101 || IoTeXPQAccount via Type 0x06 FrameTx",
		config.Chinese: "通过 Type 0x06 FrameTx 原子升级并永久锁定 EOA 至 0xef0101 || IoTeXPQAccount",
	}
	_sendCmdShorts = map[config.Language]string{
		config.English: "Build, sign, and broadcast an EIP-8141 Type 0x06 FrameTx from a post-quantum account",
		config.Chinese: "从后量子账户构建、签名并广播 EIP-8141 Type 0x06 FrameTx 交易",
	}
	_rotateCmdShorts = map[config.Language]string{
		config.English: "Rotate keys or switch between single-key and 2-of-2 hybrid bundles on an IoTeXPQAccount",
		config.Chinese: "在 IoTeXPQAccount 上轮换密钥或切换单密钥与 2-of-2 混合密钥束",
	}
	_bumpNonceCmdShorts = map[config.Language]string{
		config.English: "Increment keyNonce on an IoTeXPQAccount to revoke pending signed rotation/recovery payloads",
		config.Chinese: "递增 IoTeXPQAccount 的 keyNonce 以撤销未提交的轮换或恢复签名",
	}
	_recoverAnchorCmdShorts = map[config.Language]string{
		config.English: "Recover a 2-of-2 hybrid IoTeXPQAccount via its Core Hash Anchor when its lattice scheme is disabled",
		config.Chinese: "当格密码算法被治理禁用时通过核心哈希锚点恢复 2-of-2 混合后量子账户",
	}
)

const (
	defaultDeadlineBlocks = uint64(1000)
	defaultWaitTimeout    = 30 * time.Second
)

// PQAccountCmd represents the top-level `ioctl pqaccount` command.
var PQAccountCmd = NewPQAccountCmd()

type cmdOptions struct {
	scrypt       pqkey.ScryptConfig
	promptFn     func() (string, error)
	signFn       pqSignFunc
	httpClient   *http.Client
	pollInterval time.Duration
}

// NewPQAccountCmd constructs a fresh `pqaccount` command tree with isolated flag state.
func NewPQAccountCmd() *cobra.Command {
	return newPQAccountCmdWithOptions(cmdOptions{
		scrypt:       pqkey.DefaultScryptConfig(),
		pollInterval: 250 * time.Millisecond,
	})
}

func newPQAccountCmdWithOptions(opts cmdOptions) *cobra.Command {
	var endpoint string
	root := &cobra.Command{
		Use:   "pqaccount",
		Short: config.TranslateInLang(_pqaccountCmdShorts, config.UILanguage),
	}
	root.PersistentFlags().StringVar(&endpoint, "endpoint", "",
		"Ethereum/IoTeX Web3 JSON-RPC HTTP(S) endpoint (defaults to ioctl config or Mainnet Babel RPC)")

	getEndpoint := func() string { return endpoint }

	root.AddCommand(
		newPredictCmd(opts),
		newInfoCmd(opts, getEndpoint),
		newCreateCmd(opts, getEndpoint),
		newUpgradeCmd(opts, getEndpoint),
		newSendCmd(opts, getEndpoint),
		newRotateCmd(opts, getEndpoint),
		newBumpNonceCmd(opts, getEndpoint),
		newRecoverAnchorCmd(opts, getEndpoint),
	)
	return root
}

func handleCmdError(cmd *cobra.Command, err error) error {
	if err == nil {
		return nil
	}
	if output.Format != "" {
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
		if root := cmd.Root(); root != nil {
			root.SilenceErrors = true
			root.SilenceUsage = true
		}
		msg := output.NewError(0, "", err).(output.ErrorMessage)
		if _, writeErr := fmt.Fprintln(cmd.OutOrStdout(), msg.String()); writeErr != nil {
			return fmt.Errorf("%w (failed to write formatted error: %w)", err, writeErr)
		}
		return err
	}
	return err
}

func writeFormattedOutput(w io.Writer, msg output.Message) error {
	if _, err := fmt.Fprintln(w, msg.String()); err != nil {
		return output.NewError(output.WriteFileError, "failed to write output", err)
	}
	return nil
}

// txSubmissionResult is the unified human + JSON output structure for all
// transaction-producing subcommands (create, upgrade, send, rotate, bump-nonce, recover-anchor).
type txSubmissionResult struct {
	Mode          string      `json:"mode"`
	Operation     string      `json:"operation"`
	ChainID       uint64      `json:"chain_id"`
	Account       string      `json:"account"`
	IoAddress     string      `json:"io_address"`
	TxType        string      `json:"tx_type"`
	TxHash        string      `json:"tx_hash,omitempty"`
	SigHash       string      `json:"sig_hash,omitempty"`
	Sender        string      `json:"sender,omitempty"`
	Payer         string      `json:"payer,omitempty"`
	Nonce         *uint64     `json:"nonce,omitempty"`
	KeyNonce      *uint64     `json:"key_nonce,omitempty"`
	DeadlineBlock *uint64     `json:"deadline_block,omitempty"`
	ExpiryUnix    *uint64     `json:"expiry_unix,omitempty"`
	BundleHash    string      `json:"bundle_hash,omitempty"`
	Target        string      `json:"target,omitempty"`
	ValueWei      string      `json:"value_wei,omitempty"`
	Calldata      string      `json:"calldata,omitempty"`
	RawTx         string      `json:"raw_tx,omitempty"`
	Receipt       *RPCReceipt `json:"receipt,omitempty"`

	rawOnly bool
}

func (m *txSubmissionResult) String() string {
	if output.Format != "" {
		return output.FormatString(output.Result, m)
	}
	if m.rawOnly {
		if m.RawTx != "" {
			return m.RawTx
		}
		return m.Calldata
	}
	lines := []string{
		fmt.Sprintf("PQ Account Transaction (%s / %s)", m.Operation, m.Mode),
		fmt.Sprintf("  Chain ID:       %d", m.ChainID),
		fmt.Sprintf("  Account:        %s (%s)", m.Account, m.IoAddress),
		fmt.Sprintf("  Tx Type:        %s", m.TxType),
	}
	if m.Sender != "" {
		lines = append(lines, fmt.Sprintf("  Sender:         %s", m.Sender))
	}
	if m.Payer != "" {
		lines = append(lines, fmt.Sprintf("  Payer:          %s", m.Payer))
	}
	if m.Nonce != nil {
		lines = append(lines, fmt.Sprintf("  Tx Nonce:       %d", *m.Nonce))
	}
	if m.KeyNonce != nil {
		lines = append(lines, fmt.Sprintf("  Key Nonce:      %d", *m.KeyNonce))
	}
	if m.DeadlineBlock != nil {
		lines = append(lines, fmt.Sprintf("  Deadline Block: %d", *m.DeadlineBlock))
	}
	if m.ExpiryUnix != nil {
		lines = append(lines, fmt.Sprintf("  Expiry (Unix):  %d", *m.ExpiryUnix))
	}
	if m.BundleHash != "" {
		lines = append(lines, fmt.Sprintf("  Bundle Hash:    %s", m.BundleHash))
	}
	if m.Target != "" {
		lines = append(lines, fmt.Sprintf("  Target:         %s", m.Target))
	}
	if m.ValueWei != "" && m.ValueWei != "0" {
		lines = append(lines, fmt.Sprintf("  Value (wei):    %s", m.ValueWei))
	}
	if m.SigHash != "" {
		lines = append(lines, fmt.Sprintf("  SigHash:        %s", m.SigHash))
	}
	if m.TxHash != "" {
		lines = append(lines, fmt.Sprintf("  Tx Hash:        %s", m.TxHash))
	}
	if m.RawTx != "" && m.Mode == "offline" {
		lines = append(lines, fmt.Sprintf("  Raw Tx:         %s", m.RawTx))
	} else if m.Calldata != "" && m.RawTx == "" {
		lines = append(lines, fmt.Sprintf("  Calldata:       %s", m.Calldata))
	}
	if m.Receipt != nil {
		statusLabel := "SUCCESS (0x1)"
		if m.Receipt.Status == 0 {
			statusLabel = "FAILURE (0x0)"
		}
		lines = append(lines,
			"  Receipt:",
			fmt.Sprintf("    Status:       %s", statusLabel),
			fmt.Sprintf("    Block Number: %d", m.Receipt.BlockNumber),
			fmt.Sprintf("    Gas Used:     %d", m.Receipt.GasUsed),
		)
		if m.Receipt.Payer != "" {
			lines = append(lines, fmt.Sprintf("    Payer:        %s", m.Receipt.Payer))
		}
		for _, fr := range m.Receipt.FrameReceipts {
			lines = append(lines, fmt.Sprintf("    Frame[%d]:     status=%s (%d), gasUsed=%d",
				fr.Index, fr.StatusText, fr.Status, fr.GasUsed))
		}
	}
	return strings.Join(lines, "\n")
}

// commonTxFlags groups shared online/offline fee, nonce, expiry, and receipt-wait flags.
type commonTxFlags struct {
	chainID              uint64
	nonce                uint64
	maxFee               string
	maxFeePerGas         string
	maxPriorityFeePerGas string
	proofGas             uint64
	verifyGas            uint64
	execGas              uint64
	adapter              string
	offline              bool
	rawOnly              bool
	wait                 bool
	waitTimeout          time.Duration
}

func registerCommonTxFlags(cmd *cobra.Command, f *commonTxFlags) {
	cmd.Flags().Uint64Var(&f.chainID, "chain-id", 0, "EVM chain ID (queried via eth_chainId when online; required with --offline)")
	cmd.Flags().Uint64Var(&f.nonce, "nonce", 0, "explicit sender transaction nonce (queried via eth_getTransactionCount when online)")
	cmd.Flags().StringVar(&f.maxFee, "max-fee", "", "explicit total Type 0x06 MaxFee in wei (decimal or 0x hex)")
	cmd.Flags().StringVar(&f.maxFeePerGas, "max-fee-per-gas", "", "max fee per gas in wei (decimal or 0x hex)")
	cmd.Flags().StringVar(&f.maxPriorityFeePerGas, "max-priority-fee-per-gas", "", "max priority fee per gas in wei (decimal or 0x hex)")
	cmd.Flags().Uint64Var(&f.proofGas, "proof-gas", 0, "override per-PROOF-frame execution gas limit")
	cmd.Flags().Uint64Var(&f.verifyGas, "verify-gas", 0, "override VERIFY-frame execution gas limit")
	cmd.Flags().Uint64Var(&f.execGas, "exec-gas", 0, "override SENDER execution frame gas limit")
	cmd.Flags().StringVar(&f.adapter, "adapter", CanonicalAdapterAddr.Hex(), "PQProofVerifierAdapter address")
	cmd.Flags().BoolVar(&f.offline, "offline", false, "build and sign offline without making JSON-RPC requests")
	cmd.Flags().BoolVar(&f.rawOnly, "raw-only", false, "output only raw signed transaction or calldata hex in text mode")
	cmd.Flags().BoolVar(&f.wait, "wait", false, "wait for transaction receipt via eth_getTransactionReceipt after broadcast")
	cmd.Flags().DurationVar(&f.waitTimeout, "wait-timeout", defaultWaitTimeout, "maximum duration to wait for receipt with --wait")
}

// externalPayerFlags groups optional external payer sponsorship flags for Type 0x06 FrameTxs.
type externalPayerFlags struct {
	payerECDSAKey             string
	payerECDSAKeyfile         string
	payerECDSAAccount         string
	payerECDSAPasswordFile    string
	payerPQAccount            string
	payerPQKeyfile            string
	payerPQSecondaryKeyfile   string
	payerPQPasswordFile       string
	payerPQSecondaryPasswFile string
}

func registerExternalPayerFlags(cmd *cobra.Command, f *externalPayerFlags) {
	cmd.Flags().StringVar(&f.payerECDSAKey, "payer-ecdsa-key", "", "external payer ECDSA Web3 keystore JSON or 32-byte hex key file")
	cmd.Flags().StringVar(&f.payerECDSAKeyfile, "payer-ecdsa-keyfile", "", "alias of --payer-ecdsa-key")
	cmd.Flags().StringVar(&f.payerECDSAAccount, "payer-ecdsa-account", "", "external payer ECDSA account in local ioctl wallet keystore")
	cmd.Flags().StringVar(&f.payerECDSAPasswordFile, "payer-ecdsa-password-file", "", "password file for external payer ECDSA keystore")
	cmd.Flags().StringVar(&f.payerPQAccount, "payer-pq-account", "", "external payer PQ account address (0x... or io1...)")
	cmd.Flags().StringVar(&f.payerPQKeyfile, "payer-pq-keyfile", "", "external payer PQ primary/single keyfile")
	cmd.Flags().StringVar(&f.payerPQSecondaryKeyfile, "payer-pq-secondary-keyfile", "", "external payer PQ secondary anchor keyfile (for 2-of-2 hybrid payer)")
	cmd.Flags().StringVar(&f.payerPQPasswordFile, "payer-pq-password-file", "", "password file for external payer PQ primary/single keyfile")
	cmd.Flags().StringVar(&f.payerPQSecondaryPasswFile, "payer-pq-secondary-password-file", "", "password file for external payer PQ secondary keyfile")
}

func (f externalPayerFlags) hasExternalPayer() bool {
	return f.payerECDSAKey != "" || f.payerECDSAKeyfile != "" || f.payerECDSAAccount != "" || f.payerPQAccount != "" || f.payerPQKeyfile != ""
}

func unlockExternalPayer(
	f externalPayerFlags,
	adapterAddr common.Address,
	proofGas, verifyGas uint64,
	errOut io.Writer,
	promptFn func() (string, error),
) (*FrameAuthSpec, func(), error) {
	ecdsaPath := f.payerECDSAKey
	if ecdsaPath != "" && f.payerECDSAKeyfile != "" && ecdsaPath != f.payerECDSAKeyfile {
		return nil, nil, output.NewError(output.FlagError, "conflicting --payer-ecdsa-key and --payer-ecdsa-keyfile", nil)
	}
	if ecdsaPath == "" {
		ecdsaPath = f.payerECDSAKeyfile
	}
	hasECDSA := ecdsaPath != "" || f.payerECDSAAccount != ""
	hasPQ := f.payerPQAccount != "" || f.payerPQKeyfile != "" || f.payerPQSecondaryKeyfile != ""
	if !hasECDSA && !hasPQ {
		return nil, func() {}, nil
	}
	if hasECDSA && hasPQ {
		return nil, nil, output.NewError(output.FlagError, "specify either an ECDSA external payer or a PQ external payer, not both", nil)
	}

	if hasECDSA {
		sk, addr, err := loadECDSAPrivateKey(ecdsaPath, f.payerECDSAAccount, f.payerECDSAPasswordFile, "payer", errOut, promptFn)
		if err != nil {
			return nil, nil, err
		}
		cleanup := func() { wipeECDSAPrivateKey(sk) }
		return &FrameAuthSpec{
			Addr:      addr,
			ECDSAKey:  sk,
			Adapter:   adapterAddr,
			ProofGas:  proofGas,
			VerifyGas: verifyGas,
		}, cleanup, nil
	}

	if f.payerPQAccount == "" || f.payerPQKeyfile == "" {
		return nil, nil, output.NewError(output.FlagError, "--payer-pq-account and --payer-pq-keyfile are both required for PQ payer sponsorship", nil)
	}
	payerAddr, _, err := resolveIoOrEthAddress(f.payerPQAccount)
	if err != nil {
		return nil, nil, err
	}
	k1, err := unlockPQKeyFile(f.payerPQKeyfile, f.payerPQPasswordFile, "", "payer PQ key", errOut, promptFn)
	if err != nil {
		return nil, nil, err
	}
	keys := []*unlockedPQKey{k1}
	if f.payerPQSecondaryKeyfile != "" {
		k2, err2 := unlockPQKeyFile(f.payerPQSecondaryKeyfile, f.payerPQSecondaryPasswFile, f.payerPQPasswordFile, "payer secondary PQ key", errOut, promptFn)
		if err2 != nil {
			k1.Close()
			return nil, nil, err2
		}
		keys = append(keys, k2)
	}
	cleanup := func() {
		for _, k := range keys {
			k.Close()
		}
	}
	return &FrameAuthSpec{
		Addr:      payerAddr,
		PQKeys:    keys,
		Adapter:   adapterAddr,
		ProofGas:  proofGas,
		VerifyGas: verifyGas,
	}, cleanup, nil
}

func parseWeiQuantity(s, flagName string) (*big.Int, error) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "0x") || strings.HasPrefix(trimmed, "0X") {
		n, err := parseHexBigInt(trimmed)
		if err != nil {
			return nil, output.NewError(output.InputError, fmt.Sprintf("invalid %s hex value", flagName), err)
		}
		return n, nil
	}
	n, ok := new(big.Int).SetString(trimmed, 10)
	if !ok || n.Sign() < 0 {
		return nil, output.NewError(output.InputError, fmt.Sprintf("invalid %s integer value %q", flagName, s), nil)
	}
	return n, nil
}

func parseValueFlags(iotxStr, weiStr string) (*big.Int, error) {
	if iotxStr != "" && weiStr != "" {
		return nil, output.NewError(output.FlagError, "specify only one of --value (in IOTX) or --value-wei", nil)
	}
	if weiStr != "" {
		return parseWeiQuantity(weiStr, "--value-wei")
	}
	if iotxStr == "" || iotxStr == "0" {
		return big.NewInt(0), nil
	}
	rau, err := util.StringToRau(strings.TrimSpace(iotxStr), util.IotxDecimalNum)
	if err != nil {
		return nil, err
	}
	return rau, nil
}

type resolvedChainParams struct {
	ChainID              uint64
	CurrentBlock         uint64
	LatestTimestamp      uint64
	Nonce                uint64
	MaxFee               *big.Int
	MaxFeePerGas         *big.Int
	MaxPriorityFeePerGas *big.Int
	AdapterAddr          common.Address
}

func resolveChainParams(
	ctx context.Context,
	cmd *cobra.Command,
	client *rpcClient,
	f commonTxFlags,
	senderAddr common.Address,
	needNonce bool,
	needBlock bool,
	needTimestamp bool,
) (resolvedChainParams, error) {
	var out resolvedChainParams
	if !common.IsHexAddress(f.adapter) {
		return out, output.NewError(output.AddressError, fmt.Sprintf("invalid --adapter address %q", f.adapter), nil)
	}
	out.AdapterAddr = common.HexToAddress(f.adapter)

	var err error
	if out.MaxFee, err = parseWeiQuantity(f.maxFee, "--max-fee"); err != nil {
		return out, err
	}
	if out.MaxFeePerGas, err = parseWeiQuantity(f.maxFeePerGas, "--max-fee-per-gas"); err != nil {
		return out, err
	}
	if out.MaxPriorityFeePerGas, err = parseWeiQuantity(f.maxPriorityFeePerGas, "--max-priority-fee-per-gas"); err != nil {
		return out, err
	}

	if f.offline {
		if f.wait {
			return out, output.NewError(output.FlagError, "--wait cannot be combined with --offline", nil)
		}
		if f.chainID == 0 {
			return out, output.NewError(output.FlagError, "--chain-id is required in --offline mode", nil)
		}
		if needNonce && !cmd.Flags().Changed("nonce") {
			return out, output.NewError(output.FlagError, "--nonce is required in --offline mode", nil)
		}
		out.ChainID = f.chainID
		out.Nonce = f.nonce
		if out.MaxPriorityFeePerGas == nil {
			out.MaxPriorityFeePerGas = big.NewInt(1_000_000_000)
		}
		if out.MaxFeePerGas == nil {
			out.MaxFeePerGas = big.NewInt(1_000_000_000_000)
		}
		return out, nil
	}

	if f.chainID != 0 {
		out.ChainID = f.chainID
	} else {
		cid, cidErr := client.ChainID(ctx)
		if cidErr != nil {
			return out, output.NewError(output.NetworkError, "failed to query eth_chainId", cidErr)
		}
		out.ChainID = cid
	}

	if needBlock {
		bn, bnErr := client.BlockNumber(ctx)
		if bnErr != nil {
			return out, output.NewError(output.NetworkError, "failed to query eth_blockNumber", bnErr)
		}
		out.CurrentBlock = bn
	}
	if needTimestamp {
		ts, tsErr := client.LatestBlockTimestamp(ctx)
		if tsErr != nil {
			return out, output.NewError(output.NetworkError, "failed to query latest block timestamp", tsErr)
		}
		out.LatestTimestamp = ts
	}
	if needNonce {
		if cmd.Flags().Changed("nonce") {
			out.Nonce = f.nonce
		} else {
			n, nErr := client.GetTransactionCount(ctx, senderAddr, "pending")
			if nErr != nil {
				return out, output.NewError(output.NetworkError, "failed to query eth_getTransactionCount", nErr)
			}
			out.Nonce = n
		}
	}
	if out.MaxPriorityFeePerGas == nil {
		tip, _ := client.MaxPriorityFeePerGas(ctx)
		if tip == nil || tip.Sign() <= 0 {
			tip = big.NewInt(1_000_000_000)
		}
		out.MaxPriorityFeePerGas = tip
	}
	if out.MaxFee == nil && out.MaxFeePerGas == nil {
		gp, gpErr := client.GasPrice(ctx)
		if gpErr != nil || gp.Sign() <= 0 {
			gp = big.NewInt(1_000_000_000_000)
		}
		// Add headroom for EIP-1559 baseFee + tip so the transaction admits cleanly across blocks.
		feeCap := new(big.Int).Mul(gp, big.NewInt(2))
		minCap := new(big.Int).Add(gp, out.MaxPriorityFeePerGas)
		if feeCap.Cmp(minCap) < 0 {
			feeCap = minCap
		}
		out.MaxFeePerGas = feeCap
	}
	return out, nil
}

func finalizeAndBroadcastOrPrint(
	ctx context.Context,
	cmd *cobra.Command,
	opts cmdOptions,
	client *rpcClient,
	f commonTxFlags,
	rawTx []byte,
	res *txSubmissionResult,
) error {
	res.rawOnly = f.rawOnly
	if len(rawTx) > 0 {
		res.RawTx = "0x" + hex.EncodeToString(rawTx)
	}
	if f.offline || len(rawTx) == 0 {
		res.Mode = "offline"
		return writeFormattedOutput(cmd.OutOrStdout(), res)
	}

	res.Mode = "broadcast"
	txHash, err := client.SendRawTransaction(ctx, rawTx)
	if err != nil {
		return output.NewError(output.APIError, "eth_sendRawTransaction failed", err)
	}
	res.TxHash = txHash.Hex()

	if f.wait {
		waitCtx, cancel := context.WithTimeout(ctx, f.waitTimeout)
		defer cancel()
		rcpt, waitErr := client.WaitForReceipt(waitCtx, txHash, opts.pollInterval)
		if waitErr != nil {
			return output.NewError(output.NetworkError, "failed while waiting for transaction receipt", waitErr)
		}
		res.Receipt = rcpt
		if rcpt.Payer != "" {
			res.Payer = rcpt.Payer
		}
		if rcpt.Status == 0 {
			frameSummary := ""
			for _, fr := range rcpt.FrameReceipts {
				if fr.Status != 1 {
					frameSummary = fmt.Sprintf(" (frame %d %s, gasUsed=%d)", fr.Index, fr.StatusText, fr.GasUsed)
					break
				}
			}
			return output.NewError(
				output.APIError,
				fmt.Sprintf("transaction %s reverted on-chain at block %d%s", txHash.Hex(), rcpt.BlockNumber, frameSummary),
				nil,
			)
		}
	}

	return writeFormattedOutput(cmd.OutOrStdout(), res)
}

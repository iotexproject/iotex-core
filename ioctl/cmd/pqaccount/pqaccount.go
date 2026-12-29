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
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-address/address"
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

	flagPasswordFile        = "password-file"
	usageAliasOfAccount     = "alias of --account"
	errQueryOnChainPQConfig = "failed to query on-chain PQ account config"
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
		"Ethereum/IoTeX Web3 JSON-RPC HTTPS endpoint (defaults to ioctl config or Mainnet Babel RPC)")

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

func noopCleanup() {
	// Intentional no-op cleanup when no optional secret key was unlocked.
}

func silenceCobraCommandTree(cmd *cobra.Command) {
	for cur := cmd; cur != nil; cur = cur.Parent() {
		cur.SilenceErrors = true
		cur.SilenceUsage = true
	}
}

func handleCmdError(cmd *cobra.Command, err error) error {
	if err == nil || output.Format == "" {
		return err
	}
	silenceCobraCommandTree(cmd)
	msg, ok := err.(output.ErrorMessage)
	if !ok {
		msg = output.ErrorMessage{Code: output.UndefinedError, Info: err.Error()}
	}
	_ = writeFormattedOutput(cmd.OutOrStdout(), &msg)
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

func appendOptionalStringLine(lines []string, label, val string) []string {
	if val != "" {
		return append(lines, fmt.Sprintf("  %-15s %s", label+":", val))
	}
	return lines
}

func appendOptionalUint64Line(lines []string, label string, val *uint64) []string {
	if val != nil {
		return append(lines, fmt.Sprintf("  %-15s %d", label+":", *val))
	}
	return lines
}

func formatReceiptLines(rcpt *RPCReceipt) []string {
	if rcpt == nil {
		return nil
	}
	statusLabel := "SUCCESS (0x1)"
	if rcpt.Status == 0 {
		statusLabel = "FAILURE (0x0)"
	}
	lines := []string{
		"  Receipt:",
		fmt.Sprintf("    Status:       %s", statusLabel),
		fmt.Sprintf("    Block Number: %d", rcpt.BlockNumber),
		fmt.Sprintf("    Gas Used:     %d", rcpt.GasUsed),
	}
	if rcpt.Payer != "" {
		lines = append(lines, fmt.Sprintf("    Payer:        %s", rcpt.Payer))
	}
	for _, fr := range rcpt.FrameReceipts {
		lines = append(lines, fmt.Sprintf("    Frame[%d]:     status=%s (%d), gasUsed=%d",
			fr.Index, fr.StatusText, fr.Status, fr.GasUsed))
	}
	return lines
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
	lines = appendOptionalStringLine(lines, "Sender", m.Sender)
	lines = appendOptionalStringLine(lines, "Payer", m.Payer)
	lines = appendOptionalUint64Line(lines, "Tx Nonce", m.Nonce)
	lines = appendOptionalUint64Line(lines, "Key Nonce", m.KeyNonce)
	lines = appendOptionalUint64Line(lines, "Deadline Block", m.DeadlineBlock)
	lines = appendOptionalUint64Line(lines, "Expiry (Unix)", m.ExpiryUnix)
	lines = appendOptionalStringLine(lines, "Bundle Hash", m.BundleHash)
	lines = appendOptionalStringLine(lines, "Target", m.Target)
	if m.ValueWei != "0" {
		lines = appendOptionalStringLine(lines, "Value (wei)", m.ValueWei)
	}
	lines = appendOptionalStringLine(lines, "SigHash", m.SigHash)
	lines = appendOptionalStringLine(lines, "Tx Hash", m.TxHash)
	if m.RawTx != "" && m.Mode == "offline" {
		lines = appendOptionalStringLine(lines, "Raw Tx", m.RawTx)
	} else if m.RawTx == "" {
		lines = appendOptionalStringLine(lines, "Calldata", m.Calldata)
	}
	lines = append(lines, formatReceiptLines(m.Receipt)...)
	return strings.Join(lines, "\n")
}

// commonTxFlags groups shared online/offline fee, nonce, gas, and receipt-wait flags.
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
	ecdsaPath, err := coalesceNonConflictingFlag(f.payerECDSAKey, f.payerECDSAKeyfile, "--payer-ecdsa-key / --payer-ecdsa-keyfile")
	if err != nil {
		return nil, nil, err
	}
	hasECDSA := ecdsaPath != "" || f.payerECDSAAccount != ""
	hasPQ := f.payerPQAccount != "" || f.payerPQKeyfile != "" || f.payerPQSecondaryKeyfile != ""
	if !hasECDSA && !hasPQ {
		return nil, noopCleanup, nil
	}
	if hasECDSA && hasPQ {
		return nil, nil, output.NewError(output.FlagError, "specify either an ECDSA external payer or a PQ external payer, not both", nil)
	}
	if hasECDSA {
		sk, addr, loadErr := loadECDSAPrivateKey(ecdsaPath, f.payerECDSAAccount, f.payerECDSAPasswordFile, "payer", errOut, promptFn)
		if loadErr != nil {
			return nil, nil, loadErr
		}
		return &FrameAuthSpec{
			Addr:      addr,
			ECDSAKey:  sk,
			Adapter:   adapterAddr,
			ProofGas:  proofGas,
			VerifyGas: verifyGas,
		}, func() { wipeECDSAPrivateKey(sk) }, nil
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
	return &FrameAuthSpec{
		Addr:      payerAddr,
		PQKeys:    keys,
		Adapter:   adapterAddr,
		ProofGas:  proofGas,
		VerifyGas: verifyGas,
	}, closeKeySliceFunc(keys), nil
}

func closeKeySliceFunc(keys []*unlockedPQKey) func() {
	return func() {
		for _, k := range keys {
			k.Close()
		}
	}
}

func coalesceNonConflictingFlag(primary, alias, label string) (string, error) {
	if primary != "" && alias != "" && primary != alias {
		return "", output.NewError(output.FlagError, "conflicting "+label, nil)
	}
	if primary != "" {
		return primary, nil
	}
	return alias, nil
}

// pqKeyBundleInput describes a single-key or 2-of-2 hybrid PQ keyfile flag group.
type pqKeyBundleInput struct {
	singleKeyfile         string
	singlePasswordFile    string
	primaryKeyfile        string
	primaryPasswordFile   string
	secondaryKeyfile      string
	secondaryPasswordFile string
	fallbackPasswordFile  string
	lockHybrid            bool
	enforceHybridRoles    bool
	roleLabel             string
}

func registerTargetKeyBundleFlags(cmd *cobra.Command, b *pqKeyBundleInput) {
	cmd.Flags().StringVar(&b.singleKeyfile, "keyfile", "", "path to single-key ioctl pqkey JSON keyfile")
	cmd.Flags().StringVar(&b.singlePasswordFile, flagPasswordFile, "", "password file for --keyfile (or fallback for --primary-keyfile / --secondary-keyfile)")
	cmd.Flags().StringVar(&b.primaryKeyfile, "primary-keyfile", "", "path to 2-of-2 hybrid primary lattice (ML-DSA-65/87) keyfile")
	cmd.Flags().StringVar(&b.primaryPasswordFile, "primary-password-file", "", "password file for --primary-keyfile")
	cmd.Flags().StringVar(&b.secondaryKeyfile, "secondary-keyfile", "", "path to 2-of-2 hybrid secondary Core Hash Anchor (SLH-DSA-SHA2-192s) keyfile")
	cmd.Flags().StringVar(&b.secondaryPasswordFile, "secondary-password-file", "", "password file for --secondary-keyfile")
}

func unlockPQKeyBundle(
	in pqKeyBundleInput,
	errOut io.Writer,
	promptFn func() (string, error),
) (keys []*unlockedPQKey, isHybrid bool, cleanup func(), err error) {
	hasSingle := in.singleKeyfile != ""
	hasHybrid := in.primaryKeyfile != "" || in.secondaryKeyfile != ""
	if hasSingle && hasHybrid {
		return nil, false, nil, output.NewError(output.FlagError, "specify either single-key or 2-of-2 hybrid keyfiles, not both", nil)
	}
	if !hasSingle && !hasHybrid {
		return nil, false, nil, output.NewError(output.FlagError, fmt.Sprintf("missing %s PQ keyfile(s)", in.roleLabel), nil)
	}
	if hasSingle && in.lockHybrid {
		return nil, false, nil, output.NewError(output.FlagError, "--lock-hybrid is only valid for 2-of-2 hybrid bundles", nil)
	}
	if hasHybrid && (in.primaryKeyfile == "" || in.secondaryKeyfile == "") {
		return nil, false, nil, output.NewError(output.FlagError, fmt.Sprintf("both primary and secondary keyfiles are required for %s 2-of-2 hybrid bundle", in.roleLabel), nil)
	}

	fallback := in.fallbackPasswordFile
	if fallback == "" {
		fallback = in.singlePasswordFile
	}
	if hasSingle {
		k, uErr := unlockPQKeyFile(in.singleKeyfile, in.singlePasswordFile, fallback, in.roleLabel+" PQ key", errOut, promptFn)
		if uErr != nil {
			return nil, false, nil, uErr
		}
		return []*unlockedPQKey{k}, false, func() { k.Close() }, nil
	}

	k1, err1 := unlockPQKeyFile(in.primaryKeyfile, in.primaryPasswordFile, fallback, in.roleLabel+" primary PQ key", errOut, promptFn)
	if err1 != nil {
		return nil, false, nil, err1
	}
	if in.enforceHybridRoles && !IsHybridLatticeScheme(k1.Spec.AlgID) {
		k1.Close()
		return nil, false, nil, output.NewError(output.ValidationError, fmt.Sprintf("primary hybrid key must be ML-DSA-65 or ML-DSA-87, got %s", k1.Spec.Name), nil)
	}
	k2, err2 := unlockPQKeyFile(in.secondaryKeyfile, in.secondaryPasswordFile, fallback, in.roleLabel+" secondary anchor PQ key", errOut, promptFn)
	if err2 != nil {
		k1.Close()
		return nil, false, nil, err2
	}
	if in.enforceHybridRoles && !IsRotatableHashAnchor(k2.Spec.AlgID) {
		k1.Close()
		k2.Close()
		return nil, false, nil, output.NewError(output.ValidationError, fmt.Sprintf("secondary hybrid anchor must be SLH-DSA-SHA2-192s, got %s", k2.Spec.Name), nil)
	}
	pair := []*unlockedPQKey{k1, k2}
	return pair, true, closeKeySliceFunc(pair), nil
}

func computeBundleHashForKeys(keys []*unlockedPQKey) common.Hash {
	if len(keys) == 1 {
		return SingleBundleHash(keys[0].Spec.AlgID, crypto.Keccak256Hash(keys[0].PubBytes))
	}
	return BundleHash(
		keys[0].Spec.AlgID, crypto.Keccak256Hash(keys[0].PubBytes),
		keys[1].Spec.AlgID, crypto.Keccak256Hash(keys[1].PubBytes),
	)
}

func signDigestWithKeys(signFn pqSignFunc, keys []*unlockedPQKey, digest common.Hash, ctxTag string) ([][]byte, error) {
	sigs := make([][]byte, len(keys))
	for i, k := range keys {
		sig, err := signAndVerify(signFn, k.Spec, k.PrivBytes, k.PubBytes, digest.Bytes(), []byte(ctxTag))
		if err != nil {
			return nil, output.NewError(output.CryptoError, err.Error(), nil)
		}
		sigs[i] = sig
	}
	return sigs, nil
}

// sponsorFlags groups shared external sponsor CLI flags for sponsor-driven operations (create, recover-anchor).
type sponsorFlags struct {
	sponsorECDSAKey          string
	sponsorECDSAAccount      string
	sponsorECDSAPasswordFile string
	sponsorPQAccount         string
	sponsorPQKeyfile         string
	sponsorPQSecondaryKey    string
	sponsorPQPasswordFile    string
	sponsorPQSecondaryPassw  string
	gasLimit                 uint64
	sponsorTxType            string
	payer                    externalPayerFlags
}

func registerSponsorFlags(cmd *cobra.Command, f *sponsorFlags, defaultGasLimit uint64) {
	cmd.Flags().StringVar(&f.sponsorECDSAKey, "sponsor-ecdsa-key", "", "sponsor ECDSA Web3 keystore JSON or 32-byte hex key file")
	cmd.Flags().StringVar(&f.sponsorECDSAAccount, "sponsor-ecdsa-account", "", "sponsor ECDSA account in local ioctl wallet keystore")
	cmd.Flags().StringVar(&f.sponsorECDSAPasswordFile, "sponsor-ecdsa-password-file", "", "password file for sponsor ECDSA keystore")
	cmd.Flags().StringVar(&f.sponsorPQAccount, "sponsor-pq-account", "", "sponsor PQ account address (0x... or io1...)")
	cmd.Flags().StringVar(&f.sponsorPQKeyfile, "sponsor-pq-keyfile", "", "sponsor PQ primary/single keyfile")
	cmd.Flags().StringVar(&f.sponsorPQSecondaryKey, "sponsor-pq-secondary-keyfile", "", "sponsor PQ secondary anchor keyfile (for 2-of-2 hybrid sponsor)")
	cmd.Flags().StringVar(&f.sponsorPQPasswordFile, "sponsor-pq-password-file", "", "password file for sponsor PQ primary/single keyfile")
	cmd.Flags().StringVar(&f.sponsorPQSecondaryPassw, "sponsor-pq-secondary-password-file", "", "password file for sponsor PQ secondary keyfile")
	cmd.Flags().Uint64Var(&f.gasLimit, "gas-limit", defaultGasLimit, "EVM gas limit when submitting via --sponsor-tx-type 0x02")
	cmd.Flags().StringVar(&f.sponsorTxType, "sponsor-tx-type", "0x06", "transaction type when using an ECDSA sponsor (0x06 FrameTx or 0x02 EIP-1559)")
	registerExternalPayerFlags(cmd, &f.payer)
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (f sponsorFlags) mergedPayerFlags() externalPayerFlags {
	return externalPayerFlags{
		payerECDSAKey:             firstNonEmpty(f.payer.payerECDSAKey, f.sponsorECDSAKey),
		payerECDSAKeyfile:         f.payer.payerECDSAKeyfile,
		payerECDSAAccount:         firstNonEmpty(f.payer.payerECDSAAccount, f.sponsorECDSAAccount),
		payerECDSAPasswordFile:    firstNonEmpty(f.payer.payerECDSAPasswordFile, f.sponsorECDSAPasswordFile),
		payerPQAccount:            firstNonEmpty(f.payer.payerPQAccount, f.sponsorPQAccount),
		payerPQKeyfile:            firstNonEmpty(f.payer.payerPQKeyfile, f.sponsorPQKeyfile),
		payerPQSecondaryKeyfile:   firstNonEmpty(f.payer.payerPQSecondaryKeyfile, f.sponsorPQSecondaryKey),
		payerPQPasswordFile:       firstNonEmpty(f.payer.payerPQPasswordFile, f.sponsorPQPasswordFile),
		payerPQSecondaryPasswFile: firstNonEmpty(f.payer.payerPQSecondaryPasswFile, f.sponsorPQSecondaryPassw),
	}
}

type sponsoredExecContext struct {
	ctx         context.Context
	client      *rpcClient
	sponsorAuth *FrameAuthSpec
	chainParams resolvedChainParams
	deadline    uint64
}

func prepareSponsoredExecution(
	cmd *cobra.Command,
	opts cmdOptions,
	endpointFlag string,
	sp sponsorFlags,
	commonFlags commonTxFlags,
	explicitDeadline, deadlineOffset uint64,
) (*sponsoredExecContext, func(), error) {
	merged := sp.mergedPayerFlags()
	hasSponsor := merged.hasExternalPayer()
	if !commonFlags.offline && !hasSponsor {
		return nil, nil, output.NewError(
			output.FlagError,
			"online submission requires an external sponsor (--sponsor-ecdsa-key / --payer-ecdsa-key or --sponsor-pq-account / --payer-pq-account); pass --offline to emit calldata only",
			nil,
		)
	}
	if commonFlags.offline && explicitDeadline == 0 {
		return nil, nil, output.NewError(output.FlagError, "--deadline-block is required in --offline mode", nil)
	}
	if !common.IsHexAddress(commonFlags.adapter) {
		return nil, nil, output.NewError(output.AddressError, fmt.Sprintf("invalid --adapter address %q", commonFlags.adapter), nil)
	}

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	var client *rpcClient
	if !commonFlags.offline {
		var cErr error
		client, cErr = newRPCClient(endpointFlag, opts.httpClient)
		if cErr != nil {
			return nil, nil, cErr
		}
	}

	var sponsorAuth *FrameAuthSpec
	cleanup := noopCleanup
	if hasSponsor {
		var uErr error
		sponsorAuth, cleanup, uErr = unlockExternalPayer(
			merged,
			common.HexToAddress(commonFlags.adapter),
			commonFlags.proofGas,
			commonFlags.verifyGas,
			cmd.ErrOrStderr(),
			opts.promptFn,
		)
		if uErr != nil {
			return nil, nil, uErr
		}
	}

	var sponsorAddr common.Address
	if sponsorAuth != nil {
		sponsorAddr = sponsorAuth.Addr
	}
	cp, err := resolveChainParams(ctx, cmd, client, chainParamsQuery{
		flags:      commonFlags,
		senderAddr: sponsorAddr,
		needNonce:  sponsorAuth != nil,
		needBlock:  !commonFlags.offline && explicitDeadline == 0,
	})
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	deadline := explicitDeadline
	if deadline == 0 {
		deadline = cp.CurrentBlock + deadlineOffset
	}
	return &sponsoredExecContext{
		ctx:         ctx,
		client:      client,
		sponsorAuth: sponsorAuth,
		chainParams: cp,
		deadline:    deadline,
	}, cleanup, nil
}

func submitSponsoredCall(
	cmd *cobra.Command,
	opts cmdOptions,
	sec *sponsoredExecContext,
	sp sponsorFlags,
	commonFlags commonTxFlags,
	targetAddr common.Address,
	callData []byte,
	defaultFrameExecGas uint64,
	res *txSubmissionResult,
) error {
	res.Target = targetAddr.Hex()
	res.Calldata = "0x" + hex.EncodeToString(callData)
	if sec.sponsorAuth == nil {
		res.TxType = "calldata_only"
		return finalizeAndBroadcastOrPrint(sec.ctx, cmd, opts, sec.client, commonFlags, nil, res)
	}

	res.Sender = sec.sponsorAuth.Addr.Hex()
	res.Payer = sec.sponsorAuth.Addr.Hex()
	res.Nonce = &sec.chainParams.Nonce

	if sec.sponsorAuth.ECDSAKey != nil && sp.sponsorTxType == "0x02" {
		gasLim := sp.gasLimit
		if commonFlags.execGas > 0 {
			gasLim = commonFlags.execGas
		}
		ethTx, rawBytes, signErr := BuildAndSignEIP1559Tx(EIP1559TxBuildRequest{
			ChainID:              sec.chainParams.ChainID,
			Nonce:                sec.chainParams.Nonce,
			GasLimit:             gasLim,
			To:                   targetAddr,
			Value:                big.NewInt(0),
			MaxFeePerGas:         sec.chainParams.MaxFeePerGas,
			MaxPriorityFeePerGas: sec.chainParams.MaxPriorityFeePerGas,
			Data:                 callData,
			SignerKey:            sec.sponsorAuth.ECDSAKey,
		})
		if signErr != nil {
			return output.NewError(output.CryptoError, signErr.Error(), nil)
		}
		res.TxType = "0x02"
		res.TxHash = ethTx.Hash().Hex()
		return finalizeAndBroadcastOrPrint(sec.ctx, cmd, opts, sec.client, commonFlags, rawBytes, res)
	}
	if sec.sponsorAuth.ECDSAKey != nil && sp.sponsorTxType != "0x06" {
		return output.NewError(output.FlagError, fmt.Sprintf("invalid --sponsor-tx-type %q (expected 0x06 or 0x02)", sp.sponsorTxType), nil)
	}

	execGas := commonFlags.execGas
	if execGas == 0 {
		execGas = defaultFrameExecGas
	}
	ethTx, rawBytes, sigHash, frameErr := BuildAndSignFrameTx(FrameTxBuildRequest{
		ChainID: sec.chainParams.ChainID,
		Nonce:   sec.chainParams.Nonce,
		Sender:  *sec.sponsorAuth,
		Calls: []SenderCallSpec{
			{
				Target: &targetAddr,
				Value:  big.NewInt(0),
				Data:   callData,
				Gas:    execGas,
			},
		},
		MaxFee:               sec.chainParams.MaxFee,
		MaxFeePerGas:         sec.chainParams.MaxFeePerGas,
		MaxPriorityFeePerGas: sec.chainParams.MaxPriorityFeePerGas,
		SignFn:               opts.signFn,
	})
	if frameErr != nil {
		return output.NewError(output.CryptoError, frameErr.Error(), nil)
	}
	res.TxType = "0x06"
	res.TxHash = ethTx.Hash().Hex()
	res.SigHash = sigHash.Hex()
	return finalizeAndBroadcastOrPrint(sec.ctx, cmd, opts, sec.client, commonFlags, rawBytes, res)
}

func fetchInitializedPQConfig(ctx context.Context, client *rpcClient, accountAddr common.Address) (*OnChainPQConfig, error) {
	cfg, ok, err := client.queryPQAccountConfig(ctx, accountAddr)
	if err != nil {
		return nil, output.NewError(output.NetworkError, errQueryOnChainPQConfig, err)
	}
	if !ok || !cfg.Initialized {
		return nil, output.NewError(output.ValidationError, fmt.Sprintf("account %s is not an initialized IoTeXPQAccount", accountAddr.Hex()), nil)
	}
	return cfg, nil
}

type selfFrameSubmission struct {
	accountAddr common.Address
	accountIo   address.Address
	keys        []*unlockedPQKey
	payerFlags  externalPayerFlags
	commonFlags commonTxFlags
	cp          resolvedChainParams
	expiryUnix  uint64
	calls       []SenderCallSpec
	atomicCalls bool
	result      *txSubmissionResult
}

func submitSelfAuthenticatedFrameTx(
	ctx context.Context,
	cmd *cobra.Command,
	opts cmdOptions,
	client *rpcClient,
	sub selfFrameSubmission,
) error {
	payerAuth, cleanupPayer, err := unlockExternalPayer(
		sub.payerFlags,
		sub.cp.AdapterAddr,
		sub.commonFlags.proofGas,
		sub.commonFlags.verifyGas,
		cmd.ErrOrStderr(),
		opts.promptFn,
	)
	if err != nil {
		return err
	}
	defer cleanupPayer()

	ethTx, rawBytes, sigHash, frameErr := BuildAndSignFrameTx(FrameTxBuildRequest{
		ChainID: sub.cp.ChainID,
		Nonce:   sub.cp.Nonce,
		Sender: FrameAuthSpec{
			Addr:      sub.accountAddr,
			PQKeys:    sub.keys,
			Adapter:   sub.cp.AdapterAddr,
			ProofGas:  sub.commonFlags.proofGas,
			VerifyGas: sub.commonFlags.verifyGas,
		},
		ExternalPayer:        payerAuth,
		ExpiryUnix:           sub.expiryUnix,
		Calls:                sub.calls,
		AtomicCalls:          sub.atomicCalls,
		MaxFee:               sub.cp.MaxFee,
		MaxFeePerGas:         sub.cp.MaxFeePerGas,
		MaxPriorityFeePerGas: sub.cp.MaxPriorityFeePerGas,
		SignFn:               opts.signFn,
	})
	if frameErr != nil {
		return output.NewError(output.CryptoError, frameErr.Error(), nil)
	}

	payerHex := sub.accountAddr.Hex()
	if payerAuth != nil {
		payerHex = payerAuth.Addr.Hex()
	}
	sub.result.ChainID = sub.cp.ChainID
	sub.result.Account = sub.accountAddr.Hex()
	sub.result.IoAddress = sub.accountIo.String()
	sub.result.TxType = "0x06"
	sub.result.TxHash = ethTx.Hash().Hex()
	sub.result.SigHash = sigHash.Hex()
	sub.result.Sender = sub.accountAddr.Hex()
	sub.result.Payer = payerHex
	sub.result.Nonce = &sub.cp.Nonce
	if sub.expiryUnix > 0 {
		exp := sub.expiryUnix
		sub.result.ExpiryUnix = &exp
	}
	return finalizeAndBroadcastOrPrint(ctx, cmd, opts, client, sub.commonFlags, rawBytes, sub.result)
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
	return util.StringToRau(strings.TrimSpace(iotxStr), util.IotxDecimalNum)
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

type chainParamsQuery struct {
	flags         commonTxFlags
	senderAddr    common.Address
	needNonce     bool
	needBlock     bool
	needTimestamp bool
}

func populateOnlineChainFees(ctx context.Context, client *rpcClient, out *resolvedChainParams) {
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
		feeCap := new(big.Int).Mul(gp, big.NewInt(2))
		if minCap := new(big.Int).Add(gp, out.MaxPriorityFeePerGas); feeCap.Cmp(minCap) < 0 {
			feeCap = minCap
		}
		out.MaxFeePerGas = feeCap
	}
}

func populateOnlineChainState(ctx context.Context, cmd *cobra.Command, client *rpcClient, q chainParamsQuery, out *resolvedChainParams) error {
	if q.flags.chainID != 0 {
		out.ChainID = q.flags.chainID
	} else {
		cid, err := client.ChainID(ctx)
		if err != nil {
			return output.NewError(output.NetworkError, "failed to query eth_chainId", err)
		}
		out.ChainID = cid
	}
	if q.needBlock {
		bn, err := client.BlockNumber(ctx)
		if err != nil {
			return output.NewError(output.NetworkError, "failed to query eth_blockNumber", err)
		}
		out.CurrentBlock = bn
	}
	if q.needTimestamp {
		ts, err := client.LatestBlockTimestamp(ctx)
		if err != nil {
			return output.NewError(output.NetworkError, "failed to query latest block timestamp", err)
		}
		out.LatestTimestamp = ts
	}
	if q.needNonce {
		if cmd.Flags().Changed("nonce") {
			out.Nonce = q.flags.nonce
		} else {
			n, err := client.GetTransactionCount(ctx, q.senderAddr, "pending")
			if err != nil {
				return output.NewError(output.NetworkError, "failed to query eth_getTransactionCount", err)
			}
			out.Nonce = n
		}
	}
	populateOnlineChainFees(ctx, client, out)
	return nil
}

func resolveChainParams(
	ctx context.Context,
	cmd *cobra.Command,
	client *rpcClient,
	q chainParamsQuery,
) (resolvedChainParams, error) {
	var out resolvedChainParams
	if !common.IsHexAddress(q.flags.adapter) {
		return out, output.NewError(output.AddressError, fmt.Sprintf("invalid --adapter address %q", q.flags.adapter), nil)
	}
	out.AdapterAddr = common.HexToAddress(q.flags.adapter)

	var err error
	if out.MaxFee, err = parseWeiQuantity(q.flags.maxFee, "--max-fee"); err != nil {
		return out, err
	}
	if out.MaxFeePerGas, err = parseWeiQuantity(q.flags.maxFeePerGas, "--max-fee-per-gas"); err != nil {
		return out, err
	}
	if out.MaxPriorityFeePerGas, err = parseWeiQuantity(q.flags.maxPriorityFeePerGas, "--max-priority-fee-per-gas"); err != nil {
		return out, err
	}

	if q.flags.offline {
		if q.flags.wait {
			return out, output.NewError(output.FlagError, "--wait cannot be combined with --offline", nil)
		}
		if q.flags.chainID == 0 {
			return out, output.NewError(output.FlagError, "--chain-id is required in --offline mode", nil)
		}
		if q.needNonce && !cmd.Flags().Changed("nonce") {
			return out, output.NewError(output.FlagError, "--nonce is required in --offline mode", nil)
		}
		out.ChainID = q.flags.chainID
		out.Nonce = q.flags.nonce
		if out.MaxPriorityFeePerGas == nil {
			out.MaxPriorityFeePerGas = big.NewInt(1_000_000_000)
		}
		if out.MaxFeePerGas == nil {
			out.MaxFeePerGas = big.NewInt(1_000_000_000_000)
		}
		return out, nil
	}

	if err := populateOnlineChainState(ctx, cmd, client, q, &out); err != nil {
		return out, err
	}
	return out, nil
}

func firstFailedFrameSummary(rcpt *RPCReceipt) string {
	for _, fr := range rcpt.FrameReceipts {
		if fr.Status != 1 {
			return fmt.Sprintf(" (frame %d %s, gasUsed=%d)", fr.Index, fr.StatusText, fr.GasUsed)
		}
	}
	return ""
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
			return output.NewError(
				output.APIError,
				fmt.Sprintf("transaction %s reverted on-chain at block %d%s", txHash.Hex(), rcpt.BlockNumber, firstFailedFrameSummary(rcpt)),
				nil,
			)
		}
	}
	return writeFormattedOutput(cmd.OutOrStdout(), res)
}

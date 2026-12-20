// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqkey

import (
	"encoding/hex"
	"fmt"
	"math/big"
	"path/filepath"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/iotex-address/address"
	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/systemcontracts"
)

const defaultEVMChainID = uint64(4689)

var (
	_addressCmdShorts = map[config.Language]string{
		config.English: "Derive the IIP-64 native post-quantum 0x / io1 address for a keyfile",
		config.Chinese: "从后量子密钥文件派生 IIP-64 原生 0x / io1 地址",
	}
	_registerCalldataCmdShorts = map[config.Language]string{
		config.English: "Build signed registerNativePQ calldata for PQKeyRegistry (0x640001)",
		config.Chinese: "生成 PQKeyRegistry (0x640001) 的已签名 registerNativePQ 调用数据",
	}
	_signTxCmdShorts = map[config.Language]string{
		config.English: "Sign an IIP-64 Type 0x05 post-quantum transaction into raw EIP-2718 hex",
		config.Chinese: "使用后量子密钥文件签名 IIP-64 Type 0x05 交易并输出 EIP-2718 原始十六进制",
	}
)

// --- address ---

type addressResult struct {
	Scheme        string `json:"scheme"`
	AlgID         string `json:"alg_id"`
	EVMChainID    uint64 `json:"evm_chain_id"`
	NativeAddress string `json:"native_address"`
	IoAddress     string `json:"io_address"`
	KeyHash       string `json:"key_hash"`
	BundleHash    string `json:"bundle_hash"`
}

func (m *addressResult) String() string {
	if output.Format != "" {
		return output.FormatString(output.Result, m)
	}
	return fmt.Sprintf(
		"IIP-64 Native PQ Account Address\n"+
			"  Scheme:          %s (%s)\n"+
			"  EVM Chain ID:    %d\n"+
			"  0x Address:      %s\n"+
			"  io1 Address:     %s\n"+
			"  Key Hash:        %s\n"+
			"  Bundle Hash:     %s",
		m.Scheme, m.AlgID, m.EVMChainID, m.NativeAddress, m.IoAddress, m.KeyHash, m.BundleHash,
	)
}

func newAddressCmd() *cobra.Command {
	var (
		keyPath    string
		evmChainID uint64
	)
	cmd := &cobra.Command{
		Use:   "address --key <keyfile.json> [--evm-chain-id <id>]",
		Short: config.TranslateInLang(_addressCmdShorts, config.UILanguage),
		Args:  cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return handleCmdError(cmd, runAddress(cmd, keyPath, evmChainID))
		},
	}
	cmd.Flags().StringVar(&keyPath, "key", "", "path to encrypted IIP-64 PQ keyfile (required)")
	cmd.Flags().Uint64Var(&evmChainID, "evm-chain-id", defaultEVMChainID, "EVM chain ID (4689 mainnet, 4690 testnet)")
	_ = cmd.MarkFlagRequired("key")
	return cmd
}

func runAddress(cmd *cobra.Command, keyPath string, evmChainID uint64) error {
	_, spec, pubBytes, err := ReadKeyFile(keyPath)
	if err != nil {
		return output.NewError(output.KeystoreError, err.Error(), nil)
	}
	if spec.AlgID == 0 {
		return output.NewError(output.ValidationError, fmt.Sprintf("scheme %s does not have an active IIP-64 algorithm ID", spec.Name), nil)
	}
	kHash := evm.PQKeyHash(spec.AlgID, pubBytes)
	bHash := evm.PQBundleHash(spec.AlgID, pubBytes, 0, nil)
	nativeAddr := evm.DeriveNativePQAddress(evmChainID, bHash)
	ioAddr, err := address.FromBytes(nativeAddr.Bytes())
	if err != nil {
		return output.NewError(output.AddressError, "failed to derive io1 address", err)
	}
	res := &addressResult{
		Scheme:        spec.Name,
		AlgID:         spec.AlgIDHex(),
		EVMChainID:    evmChainID,
		NativeAddress: nativeAddr.Hex(),
		IoAddress:     ioAddr.String(),
		KeyHash:       kHash.Hex(),
		BundleHash:    bHash.Hex(),
	}
	return writeFormattedOutput(cmd.OutOrStdout(), res)
}

// --- register-calldata ---

type registerCalldataResult struct {
	Scheme          string `json:"scheme"`
	AlgID           string `json:"alg_id"`
	EVMChainID      uint64 `json:"evm_chain_id"`
	RegistryAddress string `json:"registry_address"`
	NativeAddress   string `json:"native_address"`
	IoAddress       string `json:"io_address"`
	DeadlineBlock   uint64 `json:"deadline_block"`
	Digest          string `json:"digest"`
	Calldata        string `json:"calldata"`
	OutputPath      string `json:"output_path,omitempty"`
}

func (m *registerCalldataResult) String() string {
	if output.Format != "" {
		return output.FormatString(output.Result, m)
	}
	lines := []string{
		"IIP-64 registerNativePQ Calldata",
		fmt.Sprintf("  Scheme:           %s (%s)", m.Scheme, m.AlgID),
		fmt.Sprintf("  EVM Chain ID:     %d", m.EVMChainID),
		fmt.Sprintf("  PQKeyRegistry:    %s", m.RegistryAddress),
		fmt.Sprintf("  Native 0x Addr:   %s", m.NativeAddress),
		fmt.Sprintf("  Native io1 Addr:  %s", m.IoAddress),
		fmt.Sprintf("  Deadline Block:   %d", m.DeadlineBlock),
		fmt.Sprintf("  Register Digest:  %s", m.Digest),
		fmt.Sprintf("  Calldata (%d B): %s", (len(m.Calldata)-2)/2, m.Calldata),
	}
	if m.OutputPath != "" {
		lines = append(lines, fmt.Sprintf("  Saved To:         %s", m.OutputPath))
	}
	return strings.Join(lines, "\n")
}

func newRegisterCalldataCmd(opts cmdOptions) *cobra.Command {
	var (
		keyPath       string
		deadlineBlock uint64
		evmChainID    uint64
		passwordFile  string
		outPath       string
	)
	cmd := &cobra.Command{
		Use:   "register-calldata --key <keyfile.json> --deadline <block> [--evm-chain-id <id>] [--password-file <file>] [--out <file>]",
		Short: config.TranslateInLang(_registerCalldataCmdShorts, config.UILanguage),
		Args:  cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return handleCmdError(cmd, runRegisterCalldata(cmd, opts, keyPath, deadlineBlock, evmChainID, passwordFile, outPath))
		},
	}
	cmd.Flags().StringVar(&keyPath, "key", "", "path to encrypted IIP-64 PQ keyfile (required)")
	cmd.Flags().Uint64Var(&deadlineBlock, "deadline", 0, "registration expiry block height (required)")
	cmd.Flags().Uint64Var(&evmChainID, "evm-chain-id", defaultEVMChainID, "EVM chain ID (4689 mainnet, 4690 testnet)")
	cmd.Flags().StringVar(&passwordFile, "password-file", "", "path to file containing keyfile password")
	cmd.Flags().StringVar(&outPath, "out", "", "optional file path to write raw 0x-prefixed calldata")
	_ = cmd.MarkFlagRequired("key")
	_ = cmd.MarkFlagRequired("deadline")
	return cmd
}

func loadAndDecryptIIP64Key(
	cmd *cobra.Command,
	opts cmdOptions,
	keyPath, passwordFile, outPath string,
) (SchemeSpec, []byte, []byte, error) {
	if err := ensureDistinctPaths("--out", outPath, []labeledPath{
		{label: "--key", path: keyPath},
		{label: "--password-file", path: passwordFile},
	}); err != nil {
		return SchemeSpec{}, nil, nil, err
	}
	kf, keySpec, pubBytes, err := ReadKeyFile(keyPath)
	if err != nil {
		return SchemeSpec{}, nil, nil, output.NewError(output.KeystoreError, err.Error(), nil)
	}
	if keySpec.AlgID == 0 {
		return SchemeSpec{}, nil, nil, output.NewError(
			output.ValidationError,
			fmt.Sprintf("scheme %s does not have an active IIP-64 algorithm ID", keySpec.Name),
			nil,
		)
	}
	password, err := readPassword(passwordFile, keySpec.Family, false, cmd.ErrOrStderr(), opts.promptFn)
	if err != nil {
		return SchemeSpec{}, nil, nil, err
	}
	spec, priv, _, err := DecryptPrivateKey(kf, password)
	if err != nil {
		return SchemeSpec{}, nil, nil, output.NewError(output.CryptoError, err.Error(), nil)
	}
	return spec, priv, pubBytes, nil
}

func runRegisterCalldata(
	cmd *cobra.Command,
	opts cmdOptions,
	keyPath string,
	deadlineBlock, evmChainID uint64,
	passwordFile, outPath string,
) error {
	if deadlineBlock == 0 {
		return output.NewError(output.ValidationError, "--deadline must be > 0", nil)
	}
	spec, priv, pubBytes, err := loadAndDecryptIIP64Key(cmd, opts, keyPath, passwordFile, outPath)
	if err != nil {
		return err
	}
	defer clear(priv)

	bHash := evm.PQBundleHash(spec.AlgID, pubBytes, 0, nil)
	nativeAddr := evm.DeriveNativePQAddress(evmChainID, bHash)
	ioAddr, err := address.FromBytes(nativeAddr.Bytes())
	if err != nil {
		return output.NewError(output.AddressError, "failed to derive io1 address", err)
	}
	digest := evm.PQRegisterDigest(evmChainID, evm.PQKeyRegistryAddr, nativeAddr, bHash, false, true, 0, deadlineBlock)
	pqSig, err := pqcrypto.Sign(spec.AlgID, priv, digest.Bytes(), []byte(evm.PQDomainRegister))
	if err != nil {
		return output.NewError(output.CryptoError, "failed to sign registerNativePQ digest", err)
	}
	regABI, err := abi.JSON(strings.NewReader(systemcontracts.PQKeyRegistryABI))
	if err != nil {
		return output.NewError(output.SerializationError, "failed to parse PQKeyRegistry ABI", err)
	}
	calldata, err := regABI.Pack("registerNativePQ", spec.AlgID, pubBytes, deadlineBlock, pqSig)
	if err != nil {
		return output.NewError(output.SerializationError, "failed to pack registerNativePQ calldata", err)
	}
	calldataHex := "0x" + hex.EncodeToString(calldata)
	var savedPath string
	if outPath != "" {
		savedPath = filepath.Clean(outPath)
		if err := WriteFileAtomic(savedPath, []byte(calldataHex+"\n"), 0o600); err != nil {
			return output.NewError(output.WriteFileError, "failed to write calldata file", err)
		}
	}
	res := &registerCalldataResult{
		Scheme:          spec.Name,
		AlgID:           spec.AlgIDHex(),
		EVMChainID:      evmChainID,
		RegistryAddress: evm.PQKeyRegistryAddr.Hex(),
		NativeAddress:   nativeAddr.Hex(),
		IoAddress:       ioAddr.String(),
		DeadlineBlock:   deadlineBlock,
		Digest:          digest.Hex(),
		Calldata:        calldataHex,
		OutputPath:      savedPath,
	}
	return writeFormattedOutput(cmd.OutOrStdout(), res)
}

// --- sign-tx ---

type signTxResult struct {
	Scheme     string `json:"scheme"`
	AlgID      string `json:"alg_id"`
	EVMChainID uint64 `json:"evm_chain_id"`
	Nonce      uint64 `json:"nonce"`
	To         string `json:"to,omitempty"`
	Value      string `json:"value"`
	GasLimit   uint64 `json:"gas_limit"`
	MaxFee     string `json:"max_fee"`
	TxHash     string `json:"tx_hash"`
	RawTx      string `json:"raw_tx"`
	SizeBytes  int    `json:"size_bytes"`
	OutputPath string `json:"output_path,omitempty"`
}

func (m *signTxResult) String() string {
	if output.Format != "" {
		return output.FormatString(output.Result, m)
	}
	lines := []string{
		"Signed IIP-64 Type 0x05 PQ Transaction",
		fmt.Sprintf("  Scheme:        %s (%s)", m.Scheme, m.AlgID),
		fmt.Sprintf("  EVM Chain ID:  %d", m.EVMChainID),
		fmt.Sprintf("  Nonce:         %d", m.Nonce),
		fmt.Sprintf("  To:            %s", m.To),
		fmt.Sprintf("  Value (Rau):   %s", m.Value),
		fmt.Sprintf("  Gas Limit:     %d", m.GasLimit),
		fmt.Sprintf("  Max Fee (Rau): %s", m.MaxFee),
		fmt.Sprintf("  Tx Hash:       %s", m.TxHash),
		fmt.Sprintf("  Raw Size:      %d bytes", m.SizeBytes),
		fmt.Sprintf("  Raw Tx:        %s", m.RawTx),
	}
	if m.OutputPath != "" {
		lines = append(lines, fmt.Sprintf("  Saved To:      %s", m.OutputPath))
	}
	return strings.Join(lines, "\n")
}

func newSignTxCmd(opts cmdOptions) *cobra.Command {
	var (
		keyPath        string
		nonce          uint64
		toStr          string
		valueStr       string
		gasLimit       uint64
		maxFeeStr      string
		maxPriorityStr string
		dataHex        string
		evmChainID     uint64
		passwordFile   string
		outPath        string
	)
	cmd := &cobra.Command{
		Use:   "sign-tx --key <keyfile.json> --nonce <n> --to <0x...|io1...> --value <rau> --gas-limit <g> --max-fee <rau> [--max-priority-fee <rau>] [--data <0x...>] [--evm-chain-id <id>]",
		Short: config.TranslateInLang(_signTxCmdShorts, config.UILanguage),
		Args:  cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return handleCmdError(cmd, runSignTx(
				cmd, opts, keyPath, nonce, toStr, valueStr, gasLimit, maxFeeStr, maxPriorityStr, dataHex, evmChainID, passwordFile, outPath,
			))
		},
	}
	cmd.Flags().StringVar(&keyPath, "key", "", "path to encrypted IIP-64 PQ keyfile (required)")
	cmd.Flags().Uint64Var(&nonce, "nonce", 0, "account nonce")
	cmd.Flags().StringVar(&toStr, "to", "", "recipient address (0x... or io1...; omit for contract creation)")
	cmd.Flags().StringVar(&valueStr, "value", "0", "transfer value in Rau (base-10 integer)")
	cmd.Flags().Uint64Var(&gasLimit, "gas-limit", 100_000, "gas limit")
	cmd.Flags().StringVar(&maxFeeStr, "max-fee", "1000000000000", "maxFeePerGas in Rau (base-10 integer)")
	cmd.Flags().StringVar(&maxPriorityStr, "max-priority-fee", "1", "maxPriorityFeePerGas in Rau (base-10 integer, >= 1)")
	cmd.Flags().StringVar(&dataHex, "data", "", "optional calldata hex (with optional 0x prefix)")
	cmd.Flags().Uint64Var(&evmChainID, "evm-chain-id", defaultEVMChainID, "EVM chain ID (4689 mainnet, 4690 testnet)")
	cmd.Flags().StringVar(&passwordFile, "password-file", "", "path to file containing keyfile password")
	cmd.Flags().StringVar(&outPath, "out", "", "optional file path to write raw 0x05... transaction hex")
	_ = cmd.MarkFlagRequired("key")
	return cmd
}

func runSignTx(
	cmd *cobra.Command,
	opts cmdOptions,
	keyPath string,
	nonce uint64,
	toStr, valueStr string,
	gasLimit uint64,
	maxFeeStr, maxPriorityStr, dataHex string,
	evmChainID uint64,
	passwordFile, outPath string,
) error {
	if err := ensureDistinctPaths("--out", outPath, []labeledPath{
		{label: "--key", path: keyPath},
		{label: "--password-file", path: passwordFile},
	}); err != nil {
		return err
	}
	val, ok := new(big.Int).SetString(strings.TrimSpace(valueStr), 10)
	if !ok || val.Sign() < 0 {
		return output.NewError(output.ValidationError, fmt.Sprintf("invalid --value %q", valueStr), nil)
	}
	feeCap, ok := new(big.Int).SetString(strings.TrimSpace(maxFeeStr), 10)
	if !ok || feeCap.Sign() < 0 {
		return output.NewError(output.ValidationError, fmt.Sprintf("invalid --max-fee %q", maxFeeStr), nil)
	}
	tipCap, ok := new(big.Int).SetString(strings.TrimSpace(maxPriorityStr), 10)
	if !ok || tipCap.Sign() < 0 {
		return output.NewError(output.ValidationError, fmt.Sprintf("invalid --max-priority-fee %q", maxPriorityStr), nil)
	}
	if feeCap.Cmp(tipCap) < 0 {
		return output.NewError(output.ValidationError, "--max-fee must be >= --max-priority-fee", nil)
	}
	var toAddr *common.Address
	if s := strings.TrimSpace(toStr); s != "" {
		parsed, err := parseRecipientAddress(s)
		if err != nil {
			return output.NewError(output.AddressError, err.Error(), nil)
		}
		toAddr = &parsed
	}
	var data []byte
	if s := strings.TrimSpace(dataHex); s != "" {
		clean := strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
		var err error
		data, err = hex.DecodeString(clean)
		if err != nil {
			return output.NewError(output.ValidationError, "invalid --data hex", err)
		}
	}

	spec, priv, pubBytes, err := loadAndDecryptIIP64Key(cmd, opts, keyPath, passwordFile, outPath)
	if err != nil {
		return err
	}
	defer clear(priv)

	pqTx := &action.PQTx{
		ChainID:       evmChainID,
		Nonce:         nonce,
		GasTipCap:     tipCap,
		GasFeeCap:     feeCap,
		GasLimit:      gasLimit,
		To:            toAddr,
		Value:         val,
		Data:          data,
		PQAlgorithmID: spec.AlgID,
		PQPublicKey:   pubBytes,
	}
	if err := pqTx.SignPQ(priv, nil); err != nil {
		return output.NewError(output.CryptoError, "failed to sign Type 0x05 transaction", err)
	}
	raw, err := pqTx.Encode()
	if err != nil {
		return output.NewError(output.SerializationError, "failed to encode Type 0x05 transaction", err)
	}
	txHash, err := pqTx.Hash()
	if err != nil {
		return output.NewError(output.SerializationError, "failed to hash Type 0x05 transaction", err)
	}
	rawHex := "0x" + hex.EncodeToString(raw)
	var savedPath string
	if outPath != "" {
		savedPath = filepath.Clean(outPath)
		if err := WriteFileAtomic(savedPath, []byte(rawHex+"\n"), 0o600); err != nil {
			return output.NewError(output.WriteFileError, "failed to write raw transaction file", err)
		}
	}
	toOut := ""
	if toAddr != nil {
		toOut = toAddr.Hex()
	}
	res := &signTxResult{
		Scheme:     spec.Name,
		AlgID:      spec.AlgIDHex(),
		EVMChainID: evmChainID,
		Nonce:      nonce,
		To:         toOut,
		Value:      val.String(),
		GasLimit:   gasLimit,
		MaxFee:     feeCap.String(),
		TxHash:     "0x" + hex.EncodeToString(txHash[:]),
		RawTx:      rawHex,
		SizeBytes:  len(raw),
		OutputPath: savedPath,
	}
	return writeFormattedOutput(cmd.OutOrStdout(), res)
}

func parseRecipientAddress(s string) (common.Address, error) {
	if common.IsHexAddress(s) {
		return common.HexToAddress(s), nil
	}
	ioAddr, err := address.FromString(s)
	if err != nil {
		return common.Address{}, fmt.Errorf("invalid recipient address %q: must be 0x... or io1...", s)
	}
	return common.BytesToAddress(ioAddr.Bytes()), nil
}

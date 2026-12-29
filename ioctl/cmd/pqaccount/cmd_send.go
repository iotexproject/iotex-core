// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqaccount

import (
	"context"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
)

type sendFlags struct {
	from    string
	sender  string
	account string

	keys pqKeyBundleInput

	to       string
	value    string
	valueWei string
	data     string

	calls         []string
	atomic        bool
	expiry        uint64
	ttl           time.Duration
	skipPreflight bool

	payer  externalPayerFlags
	common commonTxFlags
}

func newSendCmd(opts cmdOptions, getEndpoint func() string) *cobra.Command {
	var f sendFlags
	f.keys.roleLabel = "sender"

	cmd := &cobra.Command{
		Use:   "send --from <pq-account> (--keyfile <kf> | --primary-keyfile <kf1> --secondary-keyfile <kf2>) (--to <recipient> [--value <iotx>] [--data <0x...>] | --call <to:wei:0x...>)",
		Short: config.TranslateInLang(_sendCmdShorts, config.UILanguage),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			if len(args) != 0 {
				return handleCmdError(cmd, output.NewError(output.FlagError, fmt.Sprintf("send accepts 0 positional arguments, got %d", len(args)), nil))
			}
			return handleCmdError(cmd, runSend(cmd, opts, getEndpoint(), f))
		},
	}

	cmd.Flags().StringVar(&f.from, "from", "", "sender PQ account address (0x..., io1..., or alias)")
	cmd.Flags().StringVar(&f.sender, "sender", "", "alias of --from")
	cmd.Flags().StringVar(&f.account, "account", "", "alias of --from")

	registerTargetKeyBundleFlags(cmd, &f.keys)

	cmd.Flags().StringVar(&f.to, "to", "", "target address (0x..., io1..., alias, or 'self')")
	cmd.Flags().StringVar(&f.value, "value", "", "native IOTX transfer amount (e.g. 1.5)")
	cmd.Flags().StringVar(&f.valueWei, "value-wei", "", "native transfer amount in wei (decimal or 0x hex)")
	cmd.Flags().StringVar(&f.data, "data", "", "hex-encoded contract calldata (0x...)")

	cmd.Flags().StringArrayVar(&f.calls, "call", nil, "repeatable SENDER execution frame spec '<to>:<valueWei>:<0xData>'")
	cmd.Flags().BoolVar(&f.atomic, "atomic", true, "link multiple --call SENDER frames atomically with AtomicBatchFlag")
	cmd.Flags().Uint64Var(&f.expiry, "expiry", 0, "optional EIP-8141 FrameTxExpiryVerifier unix timestamp deadline")
	cmd.Flags().DurationVar(&f.ttl, "ttl", 0, "optional relative transaction expiry duration added to latest block timestamp (e.g. 10m)")
	cmd.Flags().BoolVar(&f.skipPreflight, "skip-preflight", false, "skip online PQ key configuration preflight check before broadcasting")

	registerExternalPayerFlags(cmd, &f.payer)
	registerCommonTxFlags(cmd, &f.common)
	return cmd
}

func resolveSenderAddressFlags(a, b, c string) (string, error) {
	var chosen string
	for _, candidate := range []string{a, b, c} {
		trimmed := strings.TrimSpace(candidate)
		if trimmed == "" {
			continue
		}
		if chosen != "" && !strings.EqualFold(chosen, trimmed) {
			return "", output.NewError(output.FlagError, "conflicting --from / --sender / --account flags", nil)
		}
		chosen = trimmed
	}
	if chosen == "" {
		return "", output.NewError(output.FlagError, "PQ account address is required (--account / --from <0x-or-io-address>)", nil)
	}
	return chosen, nil
}

func verifyKeysMatchOnChainConfig(senderAddr common.Address, keys []*unlockedPQKey, cfg *OnChainPQConfig) error {
	if cfg == nil {
		return nil
	}
	if !cfg.Initialized {
		return output.NewError(output.ValidationError, fmt.Sprintf("PQ account %s is not initialized on-chain", senderAddr.Hex()), nil)
	}
	if cfg.IsHybrid != (len(keys) == 2) {
		return output.NewError(
			output.ValidationError,
			fmt.Sprintf("key bundle arity mismatch for %s (on-chain isHybrid=%t, provided %d key(s))", senderAddr.Hex(), cfg.IsHybrid, len(keys)),
			nil,
		)
	}
	pkHash1 := crypto.Keccak256Hash(keys[0].PubBytes)
	if keys[0].Spec.AlgID != cfg.PrimaryAlgID || pkHash1 != cfg.PrimaryPubKeyHash {
		return output.NewError(
			output.ValidationError,
			fmt.Sprintf("primary key mismatch for %s: keyfile has %s (%s), on-chain expects %s (%s)",
				senderAddr.Hex(), keys[0].Spec.Name, pkHash1.Hex(), cfg.PrimaryScheme, cfg.PrimaryPubKeyHash.Hex()),
			nil,
		)
	}
	if cfg.IsHybrid {
		pkHash2 := crypto.Keccak256Hash(keys[1].PubBytes)
		if keys[1].Spec.AlgID != cfg.SecondaryAlgID || pkHash2 != cfg.SecondaryPubKeyHash {
			return output.NewError(
				output.ValidationError,
				fmt.Sprintf("secondary anchor key mismatch for %s: keyfile has %s (%s), on-chain expects %s (%s)",
					senderAddr.Hex(), keys[1].Spec.Name, pkHash2.Hex(), cfg.SecondaryScheme, cfg.SecondaryPubKeyHash.Hex()),
				nil,
			)
		}
	}
	return nil
}

func resolveCallTarget(rawTo string, senderAddr common.Address) (*common.Address, string, error) {
	trimmed := strings.TrimSpace(rawTo)
	if trimmed == "" || strings.EqualFold(trimmed, "self") {
		return nil, senderAddr.Hex(), nil
	}
	toAddr, _, err := resolveIoOrEthAddress(trimmed)
	if err != nil {
		return nil, "", err
	}
	if toAddr == senderAddr {
		return nil, senderAddr.Hex(), nil
	}
	return &toAddr, toAddr.Hex(), nil
}

func parseSenderCallFlag(raw string, senderAddr common.Address, defaultExecGas uint64) (SenderCallSpec, string, error) {
	parts := strings.SplitN(strings.TrimSpace(raw), ":", 3)
	if len(parts) < 2 {
		return SenderCallSpec{}, "", output.NewError(output.FlagError, fmt.Sprintf("invalid --call %q (expected '<to>:<valueWei>:<0xData>')", raw), nil)
	}
	targetPtr, targetHex, err := resolveCallTarget(parts[0], senderAddr)
	if err != nil {
		return SenderCallSpec{}, "", err
	}
	val, err := parseWeiQuantity(parts[1], "--call valueWei")
	if err != nil {
		return SenderCallSpec{}, "", err
	}
	if val == nil {
		val = big.NewInt(0)
	}
	var data []byte
	if len(parts) == 3 {
		d, dErr := decodeHexBytes(parts[2])
		if dErr != nil {
			return SenderCallSpec{}, "", output.NewError(output.InputError, fmt.Sprintf("invalid --call data hex in %q", raw), dErr)
		}
		data = d
	}
	return SenderCallSpec{Target: targetPtr, Value: val, Data: data, Gas: defaultExecGas}, targetHex, nil
}

func buildSendCallSpecs(f sendFlags, senderAddr common.Address) ([]SenderCallSpec, string, *big.Int, []byte, error) {
	hasSingleCall := f.to != "" || f.value != "" || f.valueWei != "" || f.data != ""
	hasMultiCalls := len(f.calls) > 0
	if hasSingleCall == hasMultiCalls {
		return nil, "", nil, nil, output.NewError(output.FlagError, "specify either (--to [--value] [--data]) or repeatable --call <to>:<valueWei>:<0xData>", nil)
	}

	if hasSingleCall {
		if strings.TrimSpace(f.to) == "" {
			return nil, "", nil, nil, output.NewError(output.FlagError, "--to is required (use --to self to target the sender PQ account directly)", nil)
		}
		val, err := parseValueFlags(f.value, f.valueWei)
		if err != nil {
			return nil, "", nil, nil, err
		}
		dataBytes, err := decodeHexBytes(f.data)
		if err != nil {
			return nil, "", nil, nil, output.NewError(output.InputError, "invalid --data hex", err)
		}
		targetPtr, targetHex, err := resolveCallTarget(f.to, senderAddr)
		if err != nil {
			return nil, "", nil, nil, err
		}
		execGas := f.common.execGas
		if execGas == 0 {
			execGas = 100_000
			if len(dataBytes) > 0 {
				execGas = 500_000
			}
		}
		return []SenderCallSpec{{Target: targetPtr, Value: val, Data: dataBytes, Gas: execGas}}, targetHex, val, dataBytes, nil
	}

	calls := make([]SenderCallSpec, 0, len(f.calls))
	totalValue := big.NewInt(0)
	var primaryTarget string
	for _, rawCall := range f.calls {
		c, targetHex, err := parseSenderCallFlag(rawCall, senderAddr, f.common.execGas)
		if err != nil {
			return nil, "", nil, nil, err
		}
		if primaryTarget == "" {
			primaryTarget = targetHex
		}
		if c.Value != nil {
			totalValue.Add(totalValue, c.Value)
		}
		calls = append(calls, c)
	}
	return calls, primaryTarget, totalValue, nil, nil
}

func runSend(cmd *cobra.Command, opts cmdOptions, endpointFlag string, f sendFlags) error {
	rawSender, err := resolveSenderAddressFlags(f.from, f.sender, f.account)
	if err != nil {
		return err
	}
	senderAddr, senderIo, err := resolveIoOrEthAddress(rawSender)
	if err != nil {
		return err
	}
	calls, primaryTarget, totalValue, primaryData, err := buildSendCallSpecs(f, senderAddr)
	if err != nil {
		return err
	}

	keys, _, cleanupKeys, err := unlockPQKeyBundle(f.keys, cmd.ErrOrStderr(), opts.promptFn)
	if err != nil {
		return err
	}
	defer cleanupKeys()

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	var client *rpcClient
	if !f.common.offline {
		client, err = newRPCClient(endpointFlag, opts.httpClient)
		if err != nil {
			return err
		}
		if !f.skipPreflight {
			pqCfg, cfgErr := fetchInitializedPQConfig(ctx, client, senderAddr)
			if cfgErr != nil {
				return cfgErr
			}
			if err := verifyKeysMatchOnChainConfig(senderAddr, keys, pqCfg); err != nil {
				return err
			}
		}
	}

	cp, err := resolveChainParams(ctx, cmd, client, chainParamsQuery{
		flags:         f.common,
		senderAddr:    senderAddr,
		needNonce:     true,
		needTimestamp: !f.common.offline && f.ttl > 0,
	})
	if err != nil {
		return err
	}
	expiryUnix, err := resolveExpiryUnix(f.common.offline, f.expiry, f.ttl, cp.LatestTimestamp)
	if err != nil {
		return err
	}

	res := &txSubmissionResult{
		Operation: "send",
		Target:    primaryTarget,
		ValueWei:  totalValue.String(),
	}
	if len(primaryData) > 0 {
		res.Calldata = "0x" + hex.EncodeToString(primaryData)
	}
	return submitSelfAuthenticatedFrameTx(ctx, cmd, opts, client, selfFrameSubmission{
		accountAddr: senderAddr,
		accountIo:   senderIo,
		keys:        keys,
		payerFlags:  f.payer,
		commonFlags: f.common,
		cp:          cp,
		expiryUnix:  expiryUnix,
		calls:       calls,
		atomicCalls: f.atomic && len(calls) > 1,
		result:      res,
	})
}

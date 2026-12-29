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

	keyfile               string
	passwordFile          string
	primaryKeyfile        string
	primaryPasswordFile   string
	secondaryKeyfile      string
	secondaryPasswordFile string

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

	cmd.Flags().StringVar(&f.keyfile, "keyfile", "", "path to sender single-key ioctl pqkey JSON keyfile")
	cmd.Flags().StringVar(&f.passwordFile, "password-file", "", "password file for --keyfile (or fallback for --primary-keyfile / --secondary-keyfile)")
	cmd.Flags().StringVar(&f.primaryKeyfile, "primary-keyfile", "", "path to sender 2-of-2 hybrid primary lattice keyfile")
	cmd.Flags().StringVar(&f.primaryPasswordFile, "primary-password-file", "", "password file for --primary-keyfile")
	cmd.Flags().StringVar(&f.secondaryKeyfile, "secondary-keyfile", "", "path to sender 2-of-2 hybrid secondary Core Hash Anchor keyfile")
	cmd.Flags().StringVar(&f.secondaryPasswordFile, "secondary-password-file", "", "password file for --secondary-keyfile")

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
		return "", output.NewError(output.FlagError, "sender PQ account address is required (--from <0x-or-io-address>)", nil)
	}
	return chosen, nil
}

func unlockSenderPQKeys(
	singleKeyfile, singlePasswordFile string,
	primaryKeyfile, primaryPasswordFile string,
	secondaryKeyfile, secondaryPasswordFile string,
	errOut io.Writer,
	promptFn func() (string, error),
) ([]*unlockedPQKey, func(), error) {
	isSingle := singleKeyfile != ""
	isHybrid := primaryKeyfile != "" || secondaryKeyfile != ""
	if isSingle && isHybrid {
		return nil, nil, output.NewError(output.FlagError, "specify either --keyfile (single-key) or --primary-keyfile + --secondary-keyfile (2-of-2 hybrid)", nil)
	}
	if !isSingle && !isHybrid {
		return nil, nil, output.NewError(output.FlagError, "specify --keyfile (single-key) or --primary-keyfile + --secondary-keyfile (2-of-2 hybrid)", nil)
	}
	if isHybrid && (primaryKeyfile == "" || secondaryKeyfile == "") {
		return nil, nil, output.NewError(output.FlagError, "both --primary-keyfile and --secondary-keyfile are required for 2-of-2 hybrid authentication", nil)
	}

	if isSingle {
		k, err := unlockPQKeyFile(singleKeyfile, singlePasswordFile, "", "sender PQ key", errOut, promptFn)
		if err != nil {
			return nil, nil, err
		}
		return []*unlockedPQKey{k}, func() { k.Close() }, nil
	}

	k1, err1 := unlockPQKeyFile(primaryKeyfile, primaryPasswordFile, singlePasswordFile, "sender primary PQ key", errOut, promptFn)
	if err1 != nil {
		return nil, nil, err1
	}
	k2, err2 := unlockPQKeyFile(secondaryKeyfile, secondaryPasswordFile, singlePasswordFile, "sender secondary anchor PQ key", errOut, promptFn)
	if err2 != nil {
		k1.Close()
		return nil, nil, err2
	}
	keys := []*unlockedPQKey{k1, k2}
	cleanup := func() {
		for _, k := range keys {
			k.Close()
		}
	}
	return keys, cleanup, nil
}

func verifyKeysMatchOnChainConfig(senderAddr common.Address, keys []*unlockedPQKey, cfg *OnChainPQConfig) error {
	if cfg == nil {
		return nil
	}
	if !cfg.Initialized {
		return output.NewError(output.ValidationError, fmt.Sprintf("PQ account %s is not initialized on-chain", senderAddr.Hex()), nil)
	}
	if cfg.IsHybrid && len(keys) != 2 {
		return output.NewError(
			output.ValidationError,
			fmt.Sprintf("account %s is a 2-of-2 hybrid PQ account (%s + %s); provide both --primary-keyfile and --secondary-keyfile",
				senderAddr.Hex(), cfg.PrimaryScheme, cfg.SecondaryScheme),
			nil,
		)
	}
	if !cfg.IsHybrid && len(keys) != 1 {
		return output.NewError(
			output.ValidationError,
			fmt.Sprintf("account %s is a single-key PQ account (%s); provide --keyfile instead of hybrid keyfiles",
				senderAddr.Hex(), cfg.PrimaryScheme),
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

func parseSenderCallFlag(raw string, senderAddr common.Address, defaultExecGas uint64) (SenderCallSpec, error) {
	parts := strings.SplitN(strings.TrimSpace(raw), ":", 3)
	if len(parts) < 2 {
		return SenderCallSpec{}, output.NewError(output.FlagError, fmt.Sprintf("invalid --call %q (expected '<to>:<valueWei>:<0xData>')", raw), nil)
	}
	var targetPtr *common.Address
	toPart := strings.TrimSpace(parts[0])
	if toPart != "" && !strings.EqualFold(toPart, "self") {
		tAddr, _, addrErr := resolveIoOrEthAddress(toPart)
		if addrErr != nil {
			return SenderCallSpec{}, addrErr
		}
		if tAddr != senderAddr {
			targetPtr = &tAddr
		}
	}
	val, valErr := parseWeiQuantity(parts[1], "--call valueWei")
	if valErr != nil {
		return SenderCallSpec{}, valErr
	}
	if val == nil {
		val = big.NewInt(0)
	}
	var data []byte
	if len(parts) == 3 {
		d, dErr := decodeHexBytes(parts[2])
		if dErr != nil {
			return SenderCallSpec{}, output.NewError(output.InputError, fmt.Sprintf("invalid --call data hex in %q", raw), dErr)
		}
		data = d
	}
	return SenderCallSpec{
		Target: targetPtr,
		Value:  val,
		Data:   data,
		Gas:    defaultExecGas,
	}, nil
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

	hasSingleCall := f.to != "" || f.value != "" || f.valueWei != "" || f.data != ""
	hasMultiCalls := len(f.calls) > 0
	if hasSingleCall && hasMultiCalls {
		return output.NewError(output.FlagError, "specify either (--to / --value / --data) or repeatable --call flags, not both", nil)
	}
	if !hasSingleCall && !hasMultiCalls {
		return output.NewError(output.FlagError, "specify --to (with optional --value / --data) or repeatable --call <to>:<valueWei>:<0xData>", nil)
	}
	if hasSingleCall && strings.TrimSpace(f.to) == "" {
		return output.NewError(output.FlagError, "--to is required (use --to self to target the sender PQ account directly)", nil)
	}

	var (
		calls         []SenderCallSpec
		primaryTarget string
		totalValue    = big.NewInt(0)
		primaryData   []byte
	)

	if hasSingleCall {
		val, valErr := parseValueFlags(f.value, f.valueWei)
		if valErr != nil {
			return valErr
		}
		dataBytes, dataErr := decodeHexBytes(f.data)
		if dataErr != nil {
			return output.NewError(output.InputError, "invalid --data hex", dataErr)
		}
		var targetPtr *common.Address
		if strings.EqualFold(strings.TrimSpace(f.to), "self") {
			primaryTarget = senderAddr.Hex()
		} else {
			toAddr, _, toErr := resolveIoOrEthAddress(f.to)
			if toErr != nil {
				return toErr
			}
			primaryTarget = toAddr.Hex()
			if toAddr != senderAddr {
				targetPtr = &toAddr
			}
		}
		execGas := f.common.execGas
		if execGas == 0 {
			execGas = 100_000
			if len(dataBytes) > 0 {
				execGas = 500_000
			}
		}
		calls = append(calls, SenderCallSpec{
			Target: targetPtr,
			Value:  val,
			Data:   dataBytes,
			Gas:    execGas,
		})
		totalValue.Add(totalValue, val)
		primaryData = dataBytes
	} else {
		for _, rawCall := range f.calls {
			c, cErr := parseSenderCallFlag(rawCall, senderAddr, f.common.execGas)
			if cErr != nil {
				return cErr
			}
			if primaryTarget == "" {
				if c.Target == nil {
					primaryTarget = senderAddr.Hex()
				} else {
					primaryTarget = c.Target.Hex()
				}
			}
			if c.Value != nil {
				totalValue.Add(totalValue, c.Value)
			}
			calls = append(calls, c)
		}
	}

	keys, cleanupKeys, err := unlockSenderPQKeys(
		f.keyfile, f.passwordFile,
		f.primaryKeyfile, f.primaryPasswordFile,
		f.secondaryKeyfile, f.secondaryPasswordFile,
		cmd.ErrOrStderr(), opts.promptFn,
	)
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
			pqCfg, ok, qErr := client.queryPQAccountConfig(ctx, senderAddr)
			if qErr != nil {
				return output.NewError(output.NetworkError, "failed to query sender PQ account config", qErr)
			}
			if !ok {
				return output.NewError(
					output.ValidationError,
					fmt.Sprintf("sender %s does not expose IoTeXPQAccount.getAccountConfig() (pass --skip-preflight to override)", senderAddr.Hex()),
					nil,
				)
			}
			if matchErr := verifyKeysMatchOnChainConfig(senderAddr, keys, pqCfg); matchErr != nil {
				return matchErr
			}
		}
	}

	cp, err := resolveChainParams(
		ctx, cmd, client, f.common,
		senderAddr,
		true,
		false,
		!f.common.offline && f.ttl > 0,
	)
	if err != nil {
		return err
	}
	expiryUnix, err := resolveExpiryUnix(f.common.offline, f.expiry, f.ttl, cp.LatestTimestamp)
	if err != nil {
		return err
	}

	payerAuth, cleanupPayer, err := unlockExternalPayer(
		f.payer,
		cp.AdapterAddr,
		f.common.proofGas,
		f.common.verifyGas,
		cmd.ErrOrStderr(),
		opts.promptFn,
	)
	if err != nil {
		return err
	}
	defer cleanupPayer()

	ethTx, rawBytes, sigHash, frameErr := BuildAndSignFrameTx(FrameTxBuildRequest{
		ChainID: cp.ChainID,
		Nonce:   cp.Nonce,
		Sender: FrameAuthSpec{
			Addr:      senderAddr,
			PQKeys:    keys,
			Adapter:   cp.AdapterAddr,
			ProofGas:  f.common.proofGas,
			VerifyGas: f.common.verifyGas,
		},
		ExternalPayer:        payerAuth,
		ExpiryUnix:           expiryUnix,
		Calls:                calls,
		AtomicCalls:          f.atomic && len(calls) > 1,
		MaxFee:               cp.MaxFee,
		MaxFeePerGas:         cp.MaxFeePerGas,
		MaxPriorityFeePerGas: cp.MaxPriorityFeePerGas,
		SignFn:               opts.signFn,
	})
	if frameErr != nil {
		return output.NewError(output.CryptoError, frameErr.Error(), nil)
	}

	payerHex := senderAddr.Hex()
	if payerAuth != nil {
		payerHex = payerAuth.Addr.Hex()
	}
	res := &txSubmissionResult{
		Operation: "send",
		ChainID:   cp.ChainID,
		Account:   senderAddr.Hex(),
		IoAddress: senderIo.String(),
		TxType:    "0x06",
		TxHash:    ethTx.Hash().Hex(),
		SigHash:   sigHash.Hex(),
		Sender:    senderAddr.Hex(),
		Payer:     payerHex,
		Nonce:     &cp.Nonce,
		Target:    primaryTarget,
		ValueWei:  totalValue.String(),
	}
	if len(primaryData) > 0 {
		res.Calldata = "0x" + hex.EncodeToString(primaryData)
	}
	if expiryUnix > 0 {
		res.ExpiryUnix = &expiryUnix
	}
	return finalizeAndBroadcastOrPrint(ctx, cmd, opts, client, f.common, rawBytes, res)
}

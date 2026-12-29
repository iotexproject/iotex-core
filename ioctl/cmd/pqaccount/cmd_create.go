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

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-address/address"
	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
)

type createFlags struct {
	keyfile               string
	passwordFile          string
	primaryKeyfile        string
	primaryPasswordFile   string
	secondaryKeyfile      string
	secondaryPasswordFile string
	lockHybrid            bool
	salt                  string
	factory               string
	initCodeHash          string
	deadlineBlock         uint64
	deadlineBlocks        uint64
	gasLimit              uint64
	sponsorTxType         string

	// Sponsor flags (supports both --sponsor-* and --payer-* naming)
	sponsorECDSAKey          string
	sponsorECDSAAccount      string
	sponsorECDSAPasswordFile string
	sponsorPQAccount         string
	sponsorPQKeyfile         string
	sponsorPQSecondaryKey    string
	sponsorPQPasswordFile    string
	sponsorPQSecondaryPassw  string

	payer  externalPayerFlags
	common commonTxFlags
}

func newCreateCmd(opts cmdOptions, getEndpoint func() string) *cobra.Command {
	var f createFlags

	cmd := &cobra.Command{
		Use:   "create (--keyfile <kf> | --primary-keyfile <kf1> --secondary-keyfile <kf2>) [--sponsor-ecdsa-key <key> | --sponsor-pq-account <addr>]",
		Short: config.TranslateInLang(_createCmdShorts, config.UILanguage),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			if len(args) != 0 {
				return handleCmdError(cmd, output.NewError(output.FlagError, fmt.Sprintf("create accepts 0 positional arguments, got %d", len(args)), nil))
			}
			return handleCmdError(cmd, runCreate(cmd, opts, getEndpoint(), f))
		},
	}

	cmd.Flags().StringVar(&f.keyfile, "keyfile", "", "path to single-key ioctl pqkey JSON keyfile")
	cmd.Flags().StringVar(&f.passwordFile, "password-file", "", "password file for --keyfile (or fallback for --primary-keyfile / --secondary-keyfile)")
	cmd.Flags().StringVar(&f.primaryKeyfile, "primary-keyfile", "", "path to 2-of-2 hybrid primary lattice (ML-DSA-65/87) keyfile")
	cmd.Flags().StringVar(&f.primaryPasswordFile, "primary-password-file", "", "password file for --primary-keyfile")
	cmd.Flags().StringVar(&f.secondaryKeyfile, "secondary-keyfile", "", "path to 2-of-2 hybrid secondary Core Hash Anchor (SLH-DSA-SHA2-192s) keyfile")
	cmd.Flags().StringVar(&f.secondaryPasswordFile, "secondary-password-file", "", "password file for --secondary-keyfile")
	cmd.Flags().BoolVar(&f.lockHybrid, "lock-hybrid", false, "permanently lock 2-of-2 hybrid policy (isHybridRequired = true)")
	cmd.Flags().StringVar(&f.salt, "salt", "0x0000000000000000000000000000000000000000000000000000000000000000", "32-byte user salt (0x hex or decimal uint256)")
	cmd.Flags().StringVar(&f.factory, "factory", CanonicalFactoryAddr.Hex(), "IoTeXPQAccountFactory contract address")
	cmd.Flags().StringVar(&f.initCodeHash, "init-code-hash", CanonicalAccountInitCodeHash.Hex(), "pinned IoTeXPQAccount factory accountInitCodeHash")
	cmd.Flags().Uint64Var(&f.deadlineBlock, "deadline-block", 0, "explicit PoP deadline block height (required with --offline)")
	cmd.Flags().Uint64Var(&f.deadlineBlocks, "deadline-blocks", defaultDeadlineBlocks, "number of blocks ahead of current head for PoP deadline when online")
	cmd.Flags().Uint64Var(&f.gasLimit, "gas-limit", 3_500_000, "EVM gas limit when deploying via --sponsor-tx-type 0x02")
	cmd.Flags().StringVar(&f.sponsorTxType, "sponsor-tx-type", "0x06", "transaction type when using an ECDSA sponsor (0x06 FrameTx or 0x02 EIP-1559)")

	cmd.Flags().StringVar(&f.sponsorECDSAKey, "sponsor-ecdsa-key", "", "sponsor ECDSA Web3 keystore JSON or 32-byte hex key file")
	cmd.Flags().StringVar(&f.sponsorECDSAAccount, "sponsor-ecdsa-account", "", "sponsor ECDSA account in local ioctl wallet keystore")
	cmd.Flags().StringVar(&f.sponsorECDSAPasswordFile, "sponsor-ecdsa-password-file", "", "password file for sponsor ECDSA keystore")
	cmd.Flags().StringVar(&f.sponsorPQAccount, "sponsor-pq-account", "", "sponsor PQ account address (0x... or io1...)")
	cmd.Flags().StringVar(&f.sponsorPQKeyfile, "sponsor-pq-keyfile", "", "sponsor PQ primary/single keyfile")
	cmd.Flags().StringVar(&f.sponsorPQSecondaryKey, "sponsor-pq-secondary-keyfile", "", "sponsor PQ secondary anchor keyfile (for 2-of-2 hybrid sponsor)")
	cmd.Flags().StringVar(&f.sponsorPQPasswordFile, "sponsor-pq-password-file", "", "password file for sponsor PQ primary/single keyfile")
	cmd.Flags().StringVar(&f.sponsorPQSecondaryPassw, "sponsor-pq-secondary-password-file", "", "password file for sponsor PQ secondary keyfile")

	registerExternalPayerFlags(cmd, &f.payer)
	registerCommonTxFlags(cmd, &f.common)
	return cmd
}

func mergeCreateSponsorFlags(f createFlags) externalPayerFlags {
	merged := f.payer
	if merged.payerECDSAKey == "" {
		merged.payerECDSAKey = f.sponsorECDSAKey
	}
	if merged.payerECDSAAccount == "" {
		merged.payerECDSAAccount = f.sponsorECDSAAccount
	}
	if merged.payerECDSAPasswordFile == "" {
		merged.payerECDSAPasswordFile = f.sponsorECDSAPasswordFile
	}
	if merged.payerPQAccount == "" {
		merged.payerPQAccount = f.sponsorPQAccount
	}
	if merged.payerPQKeyfile == "" {
		merged.payerPQKeyfile = f.sponsorPQKeyfile
	}
	if merged.payerPQSecondaryKeyfile == "" {
		merged.payerPQSecondaryKeyfile = f.sponsorPQSecondaryKey
	}
	if merged.payerPQPasswordFile == "" {
		merged.payerPQPasswordFile = f.sponsorPQPasswordFile
	}
	if merged.payerPQSecondaryPasswFile == "" {
		merged.payerPQSecondaryPasswFile = f.sponsorPQSecondaryPassw
	}
	return merged
}

func runCreate(cmd *cobra.Command, opts cmdOptions, endpointFlag string, f createFlags) error {
	if !common.IsHexAddress(f.factory) {
		return output.NewError(output.AddressError, fmt.Sprintf("invalid --factory address %q", f.factory), nil)
	}
	factoryAddr := common.HexToAddress(f.factory)
	initHashBytes, err := decodeHexBytes(f.initCodeHash)
	if err != nil || len(initHashBytes) != common.HashLength {
		return output.NewError(output.ValidationError, fmt.Sprintf("invalid --init-code-hash %q", f.initCodeHash), err)
	}
	initCodeHash := common.BytesToHash(initHashBytes)
	userSalt, err := ParseUserSalt(f.salt)
	if err != nil {
		return output.NewError(output.ValidationError, err.Error(), nil)
	}

	isSingle := f.keyfile != ""
	isHybrid := f.primaryKeyfile != "" || f.secondaryKeyfile != ""
	if isSingle && isHybrid {
		return output.NewError(output.FlagError, "specify either --keyfile (single-key) or --primary-keyfile + --secondary-keyfile (2-of-2 hybrid)", nil)
	}
	if !isSingle && !isHybrid {
		return output.NewError(output.FlagError, "specify --keyfile (single-key) or --primary-keyfile + --secondary-keyfile (2-of-2 hybrid)", nil)
	}
	if isSingle && f.lockHybrid {
		return output.NewError(output.FlagError, "--lock-hybrid is only valid for 2-of-2 hybrid accounts", nil)
	}
	if isHybrid && (f.primaryKeyfile == "" || f.secondaryKeyfile == "") {
		return output.NewError(output.FlagError, "both --primary-keyfile and --secondary-keyfile are required for 2-of-2 hybrid accounts", nil)
	}

	sponsorFlags := mergeCreateSponsorFlags(f)
	hasSponsor := sponsorFlags.hasExternalPayer()
	if !f.common.offline && !hasSponsor {
		return output.NewError(
			output.FlagError,
			"online create requires a sponsor (--sponsor-ecdsa-key / --payer-ecdsa-key or --sponsor-pq-account / --payer-pq-account); pass --offline to emit factory calldata only",
			nil,
		)
	}
	if f.common.offline && f.deadlineBlock == 0 {
		return output.NewError(output.FlagError, "--deadline-block is required in --offline mode", nil)
	}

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
	}

	// Unlock sponsor (if provided) so we know sponsorAddr for nonce resolution.
	var sponsorAuth *FrameAuthSpec
	cleanupSponsor := func() {}
	if hasSponsor {
		if !common.IsHexAddress(f.common.adapter) {
			return output.NewError(output.AddressError, fmt.Sprintf("invalid --adapter address %q", f.common.adapter), nil)
		}
		sponsorAuth, cleanupSponsor, err = unlockExternalPayer(
			sponsorFlags,
			common.HexToAddress(f.common.adapter),
			f.common.proofGas,
			f.common.verifyGas,
			cmd.ErrOrStderr(),
			opts.promptFn,
		)
		if err != nil {
			return err
		}
	}
	defer cleanupSponsor()

	var sponsorAddr common.Address
	if sponsorAuth != nil {
		sponsorAddr = sponsorAuth.Addr
	}

	cp, err := resolveChainParams(
		ctx, cmd, client, f.common,
		sponsorAddr,
		sponsorAuth != nil,
		!f.common.offline && f.deadlineBlock == 0,
		false,
	)
	if err != nil {
		return err
	}
	deadline := f.deadlineBlock
	if deadline == 0 {
		deadline = cp.CurrentBlock + f.deadlineBlocks
	}

	factoryABI := pq.IoTeXPQAccountFactoryABI()
	var (
		predictedAddr common.Address
		bundleHash    common.Hash
		factoryData   []byte
		opName        string
	)

	if isSingle {
		opName = "create_single"
		k, unlockErr := unlockPQKeyFile(f.keyfile, f.passwordFile, "", "new PQ account key", cmd.ErrOrStderr(), opts.promptFn)
		if unlockErr != nil {
			return unlockErr
		}
		defer k.Close()

		pkHash := crypto.Keccak256Hash(k.PubBytes)
		fSalt := SingleFactorySalt(k.Spec.AlgID, pkHash, userSalt)
		predictedAddr = PredictCreate2Address(factoryAddr, fSalt, initCodeHash)
		bundleHash = SingleBundleHash(k.Spec.AlgID, pkHash)
		digest := InitDigest(cp.ChainID, predictedAddr, bundleHash, false, 0, deadline)
		popSig, sigErr := signAndVerify(opts.signFn, k.Spec, k.PrivBytes, k.PubBytes, digest.Bytes(), []byte(CtxInit))
		if sigErr != nil {
			return output.NewError(output.CryptoError, sigErr.Error(), nil)
		}
		factoryData, err = factoryABI.Pack("deploySingle", k.Spec.AlgID, k.PubBytes, deadline, popSig, userSalt)
		if err != nil {
			return output.NewError(output.SerializationError, "failed to pack deploySingle calldata", err)
		}
	} else {
		opName = "create_hybrid"
		k1, err1 := unlockPQKeyFile(f.primaryKeyfile, f.primaryPasswordFile, f.passwordFile, "new primary PQ key", cmd.ErrOrStderr(), opts.promptFn)
		if err1 != nil {
			return err1
		}
		defer k1.Close()
		if !IsHybridLatticeScheme(k1.Spec.AlgID) {
			return output.NewError(output.ValidationError, fmt.Sprintf("primary hybrid key must be ML-DSA-65 or ML-DSA-87, got %s", k1.Spec.Name), nil)
		}

		k2, err2 := unlockPQKeyFile(f.secondaryKeyfile, f.secondaryPasswordFile, f.passwordFile, "new secondary anchor PQ key", cmd.ErrOrStderr(), opts.promptFn)
		if err2 != nil {
			return err2
		}
		defer k2.Close()
		if !IsRotatableHashAnchor(k2.Spec.AlgID) {
			return output.NewError(output.ValidationError, fmt.Sprintf("secondary hybrid anchor must be SLH-DSA-SHA2-192s, got %s", k2.Spec.Name), nil)
		}

		pkHash1 := crypto.Keccak256Hash(k1.PubBytes)
		pkHash2 := crypto.Keccak256Hash(k2.PubBytes)
		fSalt := HybridFactorySalt(k1.Spec.AlgID, pkHash1, k2.Spec.AlgID, pkHash2, f.lockHybrid, userSalt)
		predictedAddr = PredictCreate2Address(factoryAddr, fSalt, initCodeHash)
		bundleHash = BundleHash(k1.Spec.AlgID, pkHash1, k2.Spec.AlgID, pkHash2)
		digest := InitDigest(cp.ChainID, predictedAddr, bundleHash, f.lockHybrid, 0, deadline)

		pop1, sigErr1 := signAndVerify(opts.signFn, k1.Spec, k1.PrivBytes, k1.PubBytes, digest.Bytes(), []byte(CtxInit))
		if sigErr1 != nil {
			return output.NewError(output.CryptoError, sigErr1.Error(), nil)
		}
		pop2, sigErr2 := signAndVerify(opts.signFn, k2.Spec, k2.PrivBytes, k2.PubBytes, digest.Bytes(), []byte(CtxInit))
		if sigErr2 != nil {
			return output.NewError(output.CryptoError, sigErr2.Error(), nil)
		}
		factoryData, err = factoryABI.Pack(
			"deployHybrid",
			k1.Spec.AlgID, k1.PubBytes,
			k2.Spec.AlgID, k2.PubBytes,
			f.lockHybrid, deadline,
			pop1, pop2,
			userSalt,
		)
		if err != nil {
			return output.NewError(output.SerializationError, "failed to pack deployHybrid calldata", err)
		}
	}

	predIo, err := address.FromBytes(predictedAddr.Bytes())
	if err != nil {
		return output.NewError(output.AddressError, "failed to convert predicted address", err)
	}
	zeroNonce := uint64(0)
	res := &txSubmissionResult{
		Operation:     opName,
		ChainID:       cp.ChainID,
		Account:       predictedAddr.Hex(),
		IoAddress:     predIo.String(),
		KeyNonce:      &zeroNonce,
		DeadlineBlock: &deadline,
		BundleHash:    bundleHash.Hex(),
		Target:        factoryAddr.Hex(),
		Calldata:      "0x" + hex.EncodeToString(factoryData),
	}

	if sponsorAuth == nil {
		res.TxType = "calldata_only"
		return finalizeAndBroadcastOrPrint(ctx, cmd, opts, client, f.common, nil, res)
	}

	res.Sender = sponsorAuth.Addr.Hex()
	res.Payer = sponsorAuth.Addr.Hex()
	res.Nonce = &cp.Nonce

	if sponsorAuth.ECDSAKey != nil && f.sponsorTxType == "0x02" {
		gasLim := f.gasLimit
		if f.common.execGas > 0 {
			gasLim = f.common.execGas
		}
		ethTx, rawBytes, signErr := BuildAndSignEIP1559Tx(
			cp.ChainID,
			cp.Nonce,
			factoryAddr,
			big.NewInt(0),
			gasLim,
			cp.MaxFeePerGas,
			cp.MaxPriorityFeePerGas,
			factoryData,
			sponsorAuth.ECDSAKey,
		)
		if signErr != nil {
			return output.NewError(output.CryptoError, signErr.Error(), nil)
		}
		res.TxType = "0x02"
		res.TxHash = ethTx.Hash().Hex()
		return finalizeAndBroadcastOrPrint(ctx, cmd, opts, client, f.common, rawBytes, res)
	}
	if sponsorAuth.ECDSAKey != nil && f.sponsorTxType != "0x06" {
		return output.NewError(output.FlagError, fmt.Sprintf("invalid --sponsor-tx-type %q (expected 0x06 or 0x02)", f.sponsorTxType), nil)
	}

	execGas := f.common.execGas
	if execGas == 0 {
		execGas = 5_000_000
	}
	ethTx, rawBytes, sigHash, frameErr := BuildAndSignFrameTx(FrameTxBuildRequest{
		ChainID: cp.ChainID,
		Nonce:   cp.Nonce,
		Sender:  *sponsorAuth,
		Calls: []SenderCallSpec{
			{
				Target: &factoryAddr,
				Value:  big.NewInt(0),
				Data:   factoryData,
				Gas:    execGas,
			},
		},
		MaxFee:               cp.MaxFee,
		MaxFeePerGas:         cp.MaxFeePerGas,
		MaxPriorityFeePerGas: cp.MaxPriorityFeePerGas,
		SignFn:               opts.signFn,
	})
	if frameErr != nil {
		return output.NewError(output.CryptoError, frameErr.Error(), nil)
	}
	res.TxType = "0x06"
	res.TxHash = ethTx.Hash().Hex()
	res.SigHash = sigHash.Hex()
	return finalizeAndBroadcastOrPrint(ctx, cmd, opts, client, f.common, rawBytes, res)
}

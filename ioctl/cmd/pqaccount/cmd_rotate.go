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
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
)

// -----------------------------------------------------------------------------
// 1. ioctl pqaccount rotate
// -----------------------------------------------------------------------------

type rotateFlags struct {
	account      string
	from         string
	passwordFile string

	curKeys pqKeyBundleInput
	newKeys pqKeyBundleInput

	currentlyLocked bool
	keyNonce        uint64
	deadlineBlock   uint64
	deadlineBlocks  uint64
	expiry          uint64
	ttl             time.Duration
	calldataOnly    bool

	sponsorECDSAKey          string
	sponsorECDSAAccount      string
	sponsorECDSAPasswordFile string
	sponsorTxType            string
	gasLimit                 uint64

	payer  externalPayerFlags
	common commonTxFlags
}

func newRotateCmd(opts cmdOptions, getEndpoint func() string) *cobra.Command {
	var f rotateFlags
	f.curKeys.roleLabel = "current"
	f.newKeys.roleLabel = "new"
	f.newKeys.enforceHybridRoles = true

	cmd := &cobra.Command{
		Use:   "rotate --account <pq-account> (--current-keyfile <cur> | --current-primary-keyfile <cp> --current-secondary-keyfile <cs>) (--new-keyfile <new> | --new-primary-keyfile <np> --new-secondary-keyfile <ns>)",
		Short: config.TranslateInLang(_rotateCmdShorts, config.UILanguage),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			if len(args) != 0 {
				return handleCmdError(cmd, output.NewError(output.FlagError, fmt.Sprintf("rotate accepts 0 positional arguments, got %d", len(args)), nil))
			}
			return handleCmdError(cmd, runRotate(cmd, opts, getEndpoint(), f))
		},
	}

	cmd.Flags().StringVar(&f.account, "account", "", "target IoTeXPQAccount address (0x..., io1..., or alias)")
	cmd.Flags().StringVar(&f.from, "from", "", usageAliasOfAccount)
	cmd.Flags().StringVar(&f.passwordFile, flagPasswordFile, "", "fallback password file for any PQ keyfile without an explicit *-password-file flag")

	cmd.Flags().StringVar(&f.curKeys.singleKeyfile, "current-keyfile", "", "current single-key ioctl pqkey JSON keyfile")
	cmd.Flags().StringVar(&f.curKeys.singlePasswordFile, "current-password-file", "", "password file for --current-keyfile")
	cmd.Flags().StringVar(&f.curKeys.primaryKeyfile, "current-primary-keyfile", "", "current 2-of-2 hybrid primary lattice keyfile")
	cmd.Flags().StringVar(&f.curKeys.primaryPasswordFile, "current-primary-password-file", "", "password file for --current-primary-keyfile")
	cmd.Flags().StringVar(&f.curKeys.secondaryKeyfile, "current-secondary-keyfile", "", "current 2-of-2 hybrid secondary Core Hash Anchor keyfile")
	cmd.Flags().StringVar(&f.curKeys.secondaryPasswordFile, "current-secondary-password-file", "", "password file for --current-secondary-keyfile")

	cmd.Flags().StringVar(&f.newKeys.singleKeyfile, "new-keyfile", "", "successor single-key ioctl pqkey JSON keyfile")
	cmd.Flags().StringVar(&f.newKeys.singlePasswordFile, "new-password-file", "", "password file for --new-keyfile")
	cmd.Flags().StringVar(&f.newKeys.primaryKeyfile, "new-primary-keyfile", "", "successor 2-of-2 hybrid primary lattice (ML-DSA-65/87) keyfile")
	cmd.Flags().StringVar(&f.newKeys.primaryPasswordFile, "new-primary-password-file", "", "password file for --new-primary-keyfile")
	cmd.Flags().StringVar(&f.newKeys.secondaryKeyfile, "new-secondary-keyfile", "", "successor 2-of-2 hybrid secondary Core Hash Anchor (SLH-DSA-SHA2-192s) keyfile")
	cmd.Flags().StringVar(&f.newKeys.secondaryPasswordFile, "new-secondary-password-file", "", "password file for --new-secondary-keyfile")

	cmd.Flags().BoolVar(&f.newKeys.lockHybrid, "lock-hybrid", false, "permanently lock 2-of-2 hybrid policy (isHybridRequired = true)")
	cmd.Flags().BoolVar(&f.currentlyLocked, "currently-locked", false, "indicate existing account already has isHybridRequired = true in --offline mode")
	cmd.Flags().Uint64Var(&f.keyNonce, "key-nonce", 0, "explicit IoTeXPQAccount keyNonce (queried on-chain when online; required > 0 with --offline)")
	cmd.Flags().Uint64Var(&f.deadlineBlock, "deadline-block", 0, "explicit rotation deadline block height (required with --offline)")
	cmd.Flags().Uint64Var(&f.deadlineBlocks, "deadline-blocks", defaultDeadlineBlocks, "number of blocks ahead of current head for rotation deadline when online")
	cmd.Flags().Uint64Var(&f.expiry, "expiry", 0, "optional EIP-8141 FrameTxExpiryVerifier unix timestamp deadline")
	cmd.Flags().DurationVar(&f.ttl, "ttl", 0, "optional relative transaction expiry duration added to latest block timestamp")
	cmd.Flags().BoolVar(&f.calldataOnly, "calldata-only", false, "emit only signed rotation calldata hex (requires --offline)")

	cmd.Flags().StringVar(&f.sponsorECDSAKey, "sponsor-ecdsa-key", "", "submit rotation directly via an external ECDSA sponsor transaction")
	cmd.Flags().StringVar(&f.sponsorECDSAAccount, "sponsor-ecdsa-account", "", "submit rotation directly via a local ioctl wallet ECDSA sponsor account")
	cmd.Flags().StringVar(&f.sponsorECDSAPasswordFile, "sponsor-ecdsa-password-file", "", "password file for --sponsor-ecdsa-key / --sponsor-ecdsa-account")
	cmd.Flags().StringVar(&f.sponsorTxType, "sponsor-tx-type", "0x06", "transaction type when using --sponsor-ecdsa-key (0x06 FrameTx or 0x02 EIP-1559)")
	cmd.Flags().Uint64Var(&f.gasLimit, "gas-limit", 3_000_000, "EVM gas limit when submitting via --sponsor-tx-type 0x02")

	registerExternalPayerFlags(cmd, &f.payer)
	registerCommonTxFlags(cmd, &f.common)
	return cmd
}

type rotationPackParams struct {
	signFn              pqSignFunc
	accountAddr         common.Address
	curKeys             []*unlockedPQKey
	newKeys             []*unlockedPQKey
	curHybrid           bool
	newHybrid           bool
	lockHybridFlag      bool
	curIsHybridRequired bool
	chainID             uint64
	keyNonce            uint64
	deadline            uint64
}

func packRotationCalldata(p rotationPackParams) (opName string, newBundleHash common.Hash, calldata []byte, err error) {
	acctABI := pq.IoTeXPQAccountABI()
	curBHash := computeBundleHashForKeys(p.curKeys)
	newBundleHash = computeBundleHashForKeys(p.newKeys)
	effectiveLock := p.newHybrid && (p.curIsHybridRequired || p.lockHybridFlag)
	digest := RotateDigest(p.chainID, p.accountAddr, curBHash, newBundleHash, effectiveLock, p.keyNonce, p.deadline)

	curSigs, err := signDigestWithKeys(p.signFn, p.curKeys, digest, CtxRotate)
	if err != nil {
		return "", common.Hash{}, nil, err
	}
	newPops, err := signDigestWithKeys(p.signFn, p.newKeys, digest, CtxRotate)
	if err != nil {
		return "", common.Hash{}, nil, err
	}

	switch {
	case !p.curHybrid && !p.newHybrid:
		opName = "rotate_key"
		calldata, err = acctABI.Pack("rotateKey", p.newKeys[0].Spec.AlgID, p.newKeys[0].PubBytes, p.deadline, p.curKeys[0].PubBytes, curSigs[0], newPops[0])
	case !p.curHybrid && p.newHybrid:
		opName = "upgrade_to_hybrid_bundle"
		calldata, err = acctABI.Pack(
			"upgradeToHybridBundle",
			p.newKeys[0].Spec.AlgID, p.newKeys[0].PubBytes,
			p.newKeys[1].Spec.AlgID, p.newKeys[1].PubBytes,
			p.lockHybridFlag, p.deadline,
			p.curKeys[0].PubBytes, curSigs[0],
			newPops[0], newPops[1],
		)
	case p.curHybrid && p.newHybrid:
		opName = "rotate_hybrid_bundle"
		calldata, err = acctABI.Pack(
			"rotateHybridBundle",
			ABIKeySpec{AlgID: p.newKeys[0].Spec.AlgID, PubKey: p.newKeys[0].PubBytes},
			ABIKeySpec{AlgID: p.newKeys[1].Spec.AlgID, PubKey: p.newKeys[1].PubBytes},
			p.lockHybridFlag, p.deadline,
			p.curKeys[0].PubBytes, p.curKeys[1].PubBytes,
			curSigs[0], curSigs[1],
			newPops[0], newPops[1],
		)
	default:
		opName = "downgrade_to_single_key"
		calldata, err = acctABI.Pack(
			"downgradeToSingleKey",
			p.newKeys[0].Spec.AlgID, p.newKeys[0].PubBytes,
			p.deadline,
			p.curKeys[0].PubBytes, p.curKeys[1].PubBytes,
			curSigs[0], curSigs[1],
			newPops[0],
		)
	}
	if err != nil {
		return "", common.Hash{}, nil, output.NewError(output.SerializationError, "failed to pack rotation calldata", err)
	}
	return opName, newBundleHash, calldata, nil
}

func validateRotateFlags(f rotateFlags) (hasDirectSponsor bool, err error) {
	if f.calldataOnly && !f.common.offline {
		return false, output.NewError(output.FlagError, "--calldata-only requires --offline", nil)
	}
	hasDirectSponsor = f.sponsorECDSAKey != "" || f.sponsorECDSAAccount != ""
	if hasDirectSponsor && f.payer.hasExternalPayer() {
		return false, output.NewError(output.FlagError, "specify either direct ECDSA sponsor (--sponsor-ecdsa-key) or Type 0x06 external payer (--payer-*), not both", nil)
	}
	if f.common.offline && (f.deadlineBlock == 0 || f.keyNonce == 0) {
		return false, output.NewError(output.FlagError, "--deadline-block and --key-nonce (> 0) are required in --offline mode", nil)
	}
	return hasDirectSponsor, nil
}

func submitDirectSponsorRotation(
	ctx context.Context,
	cmd *cobra.Command,
	opts cmdOptions,
	client *rpcClient,
	f rotateFlags,
	cp resolvedChainParams,
	expiryUnix uint64,
	sponsorAuth FrameAuthSpec,
	accountAddr common.Address,
	rotateData []byte,
	res *txSubmissionResult,
) error {
	res.Sender = sponsorAuth.Addr.Hex()
	res.Payer = sponsorAuth.Addr.Hex()
	res.Nonce = &cp.Nonce

	if f.sponsorTxType == "0x02" {
		gasLim := f.gasLimit
		if f.common.execGas > 0 {
			gasLim = f.common.execGas
		}
		ethTx, rawBytes, signErr := BuildAndSignEIP1559Tx(EIP1559TxBuildRequest{
			ChainID:              cp.ChainID,
			Nonce:                cp.Nonce,
			GasLimit:             gasLim,
			To:                   accountAddr,
			Value:                big.NewInt(0),
			MaxFeePerGas:         cp.MaxFeePerGas,
			MaxPriorityFeePerGas: cp.MaxPriorityFeePerGas,
			Data:                 rotateData,
			SignerKey:            sponsorAuth.ECDSAKey,
		})
		if signErr != nil {
			return output.NewError(output.CryptoError, signErr.Error(), nil)
		}
		res.TxType = "0x02"
		res.TxHash = ethTx.Hash().Hex()
		return finalizeAndBroadcastOrPrint(ctx, cmd, opts, client, f.common, rawBytes, res)
	}
	if f.sponsorTxType != "0x06" {
		return output.NewError(output.FlagError, fmt.Sprintf("invalid --sponsor-tx-type %q (expected 0x06 or 0x02)", f.sponsorTxType), nil)
	}

	execGas := f.common.execGas
	if execGas == 0 {
		execGas = 2_500_000
	}
	ethTx, rawBytes, sigHash, frameErr := BuildAndSignFrameTx(FrameTxBuildRequest{
		ChainID: cp.ChainID,
		Nonce:   cp.Nonce,
		Sender: FrameAuthSpec{
			Addr:      sponsorAuth.Addr,
			ECDSAKey:  sponsorAuth.ECDSAKey,
			Adapter:   cp.AdapterAddr,
			ProofGas:  f.common.proofGas,
			VerifyGas: f.common.verifyGas,
		},
		ExpiryUnix: expiryUnix,
		Calls:      []SenderCallSpec{{Target: &accountAddr, Value: big.NewInt(0), Data: rotateData, Gas: execGas}},
		MaxFee:     cp.MaxFee, MaxFeePerGas: cp.MaxFeePerGas, MaxPriorityFeePerGas: cp.MaxPriorityFeePerGas,
		SignFn: opts.signFn,
	})
	if frameErr != nil {
		return output.NewError(output.CryptoError, frameErr.Error(), nil)
	}
	res.TxType = "0x06"
	res.TxHash = ethTx.Hash().Hex()
	res.SigHash = sigHash.Hex()
	if expiryUnix > 0 {
		res.ExpiryUnix = &expiryUnix
	}
	return finalizeAndBroadcastOrPrint(ctx, cmd, opts, client, f.common, rawBytes, res)
}

func runRotate(cmd *cobra.Command, opts cmdOptions, endpointFlag string, f rotateFlags) error {
	rawAcct, err := resolveSenderAddressFlags(f.account, f.from, "")
	if err != nil {
		return err
	}
	accountAddr, accountIo, err := resolveIoOrEthAddress(rawAcct)
	if err != nil {
		return err
	}
	hasDirectSponsor, err := validateRotateFlags(f)
	if err != nil {
		return err
	}

	f.curKeys.fallbackPasswordFile = f.passwordFile
	f.newKeys.fallbackPasswordFile = f.passwordFile
	curKeys, curHybrid, cleanupCur, err := unlockPQKeyBundle(f.curKeys, cmd.ErrOrStderr(), opts.promptFn)
	if err != nil {
		return err
	}
	defer cleanupCur()

	newKeys, newHybrid, cleanupNew, err := unlockPQKeyBundle(f.newKeys, cmd.ErrOrStderr(), opts.promptFn)
	if err != nil {
		return err
	}
	defer cleanupNew()

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		client              *rpcClient
		curIsHybridRequired = f.currentlyLocked
		keyNonce            = f.keyNonce
	)
	if !f.common.offline {
		client, err = newRPCClient(endpointFlag, opts.httpClient)
		if err != nil {
			return err
		}
		onChainCfg, cfgErr := fetchInitializedPQConfig(ctx, client, accountAddr)
		if cfgErr != nil {
			return cfgErr
		}
		if err := verifyKeysMatchOnChainConfig(accountAddr, curKeys, onChainCfg); err != nil {
			return err
		}
		curIsHybridRequired = onChainCfg.IsHybridRequired
		if keyNonce == 0 {
			keyNonce = onChainCfg.KeyNonce
		}
	}

	var directSponsor *FrameAuthSpec
	cleanupSponsor := noopCleanup
	txSenderAddr := accountAddr
	if hasDirectSponsor {
		sk, sAddr, sErr := loadECDSAPrivateKey(f.sponsorECDSAKey, f.sponsorECDSAAccount, f.sponsorECDSAPasswordFile, "sponsor", cmd.ErrOrStderr(), opts.promptFn)
		if sErr != nil {
			return sErr
		}
		directSponsor = &FrameAuthSpec{Addr: sAddr, ECDSAKey: sk}
		cleanupSponsor = func() { wipeECDSAPrivateKey(sk) }
		txSenderAddr = sAddr
	}
	defer cleanupSponsor()

	cp, err := resolveChainParams(ctx, cmd, client, chainParamsQuery{
		flags:         f.common,
		senderAddr:    txSenderAddr,
		needNonce:     !f.calldataOnly,
		needBlock:     !f.common.offline && f.deadlineBlock == 0,
		needTimestamp: !f.common.offline && f.ttl > 0,
	})
	if err != nil {
		return err
	}
	expiryUnix, err := resolveExpiryUnix(f.common.offline, f.expiry, f.ttl, cp.LatestTimestamp)
	if err != nil {
		return err
	}
	deadline := f.deadlineBlock
	if deadline == 0 {
		deadline = cp.CurrentBlock + f.deadlineBlocks
	}

	opName, newBundleHash, rotateData, err := packRotationCalldata(rotationPackParams{
		signFn:              opts.signFn,
		accountAddr:         accountAddr,
		curKeys:             curKeys,
		newKeys:             newKeys,
		curHybrid:           curHybrid,
		newHybrid:           newHybrid,
		lockHybridFlag:      f.newKeys.lockHybrid,
		curIsHybridRequired: curIsHybridRequired,
		chainID:             cp.ChainID,
		keyNonce:            keyNonce,
		deadline:            deadline,
	})
	if err != nil {
		return err
	}

	res := &txSubmissionResult{
		Operation:     opName,
		ChainID:       cp.ChainID,
		Account:       accountAddr.Hex(),
		IoAddress:     accountIo.String(),
		KeyNonce:      &keyNonce,
		DeadlineBlock: &deadline,
		BundleHash:    newBundleHash.Hex(),
		Target:        accountAddr.Hex(),
		Calldata:      "0x" + hex.EncodeToString(rotateData),
	}
	if f.calldataOnly {
		res.TxType = "calldata_only"
		return finalizeAndBroadcastOrPrint(ctx, cmd, opts, client, f.common, nil, res)
	}
	if directSponsor != nil {
		return submitDirectSponsorRotation(ctx, cmd, opts, client, f, cp, expiryUnix, *directSponsor, accountAddr, rotateData, res)
	}

	execGas := f.common.execGas
	if execGas == 0 {
		execGas = 2_500_000
	}
	return submitSelfAuthenticatedFrameTx(ctx, cmd, opts, client, selfFrameSubmission{
		accountAddr: accountAddr,
		accountIo:   accountIo,
		keys:        curKeys,
		payerFlags:  f.payer,
		commonFlags: f.common,
		cp:          cp,
		expiryUnix:  expiryUnix,
		calls:       []SenderCallSpec{{Target: nil, Value: big.NewInt(0), Data: rotateData, Gas: execGas}},
		result:      res,
	})
}

// -----------------------------------------------------------------------------
// 2. ioctl pqaccount bump-nonce
// -----------------------------------------------------------------------------

type bumpNonceFlags struct {
	account       string
	from          string
	keys          pqKeyBundleInput
	expiry        uint64
	ttl           time.Duration
	skipPreflight bool
	payer         externalPayerFlags
	common        commonTxFlags
}

func newBumpNonceCmd(opts cmdOptions, getEndpoint func() string) *cobra.Command {
	var f bumpNonceFlags
	f.keys.roleLabel = "sender"

	cmd := &cobra.Command{
		Use:   "bump-nonce --account <pq-account> (--keyfile <kf> | --primary-keyfile <kf1> --secondary-keyfile <kf2>)",
		Short: config.TranslateInLang(_bumpNonceCmdShorts, config.UILanguage),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			if len(args) != 0 {
				return handleCmdError(cmd, output.NewError(output.FlagError, fmt.Sprintf("bump-nonce accepts 0 positional arguments, got %d", len(args)), nil))
			}
			return handleCmdError(cmd, runBumpNonce(cmd, opts, getEndpoint(), f))
		},
	}

	cmd.Flags().StringVar(&f.account, "account", "", "IoTeXPQAccount address (0x..., io1..., or alias)")
	cmd.Flags().StringVar(&f.from, "from", "", usageAliasOfAccount)
	registerTargetKeyBundleFlags(cmd, &f.keys)

	cmd.Flags().Uint64Var(&f.expiry, "expiry", 0, "optional EIP-8141 FrameTxExpiryVerifier unix timestamp deadline")
	cmd.Flags().DurationVar(&f.ttl, "ttl", 0, "optional relative transaction expiry duration added to latest block timestamp")
	cmd.Flags().BoolVar(&f.skipPreflight, "skip-preflight", false, "skip online PQ key configuration preflight check")

	registerExternalPayerFlags(cmd, &f.payer)
	registerCommonTxFlags(cmd, &f.common)
	return cmd
}

func runBumpNonce(cmd *cobra.Command, opts cmdOptions, endpointFlag string, f bumpNonceFlags) error {
	rawAcct, err := resolveSenderAddressFlags(f.account, f.from, "")
	if err != nil {
		return err
	}
	accountAddr, accountIo, err := resolveIoOrEthAddress(rawAcct)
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
	var (
		client      *rpcClient
		curKeyNonce *uint64
	)
	if !f.common.offline {
		client, err = newRPCClient(endpointFlag, opts.httpClient)
		if err != nil {
			return err
		}
		if !f.skipPreflight {
			onChainCfg, cfgErr := fetchInitializedPQConfig(ctx, client, accountAddr)
			if cfgErr != nil {
				return cfgErr
			}
			if err := verifyKeysMatchOnChainConfig(accountAddr, keys, onChainCfg); err != nil {
				return err
			}
			kn := onChainCfg.KeyNonce
			curKeyNonce = &kn
		}
	}

	cp, err := resolveChainParams(ctx, cmd, client, chainParamsQuery{
		flags:         f.common,
		senderAddr:    accountAddr,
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

	bumpData, err := pq.IoTeXPQAccountABI().Pack("bumpKeyNonce")
	if err != nil {
		return output.NewError(output.SerializationError, "failed to pack bumpKeyNonce calldata", err)
	}
	execGas := f.common.execGas
	if execGas == 0 {
		execGas = 150_000
	}
	res := &txSubmissionResult{
		Operation: "bump_key_nonce",
		KeyNonce:  curKeyNonce,
		Target:    accountAddr.Hex(),
		Calldata:  "0x" + hex.EncodeToString(bumpData),
	}
	return submitSelfAuthenticatedFrameTx(ctx, cmd, opts, client, selfFrameSubmission{
		accountAddr: accountAddr,
		accountIo:   accountIo,
		keys:        keys,
		payerFlags:  f.payer,
		commonFlags: f.common,
		cp:          cp,
		expiryUnix:  expiryUnix,
		calls:       []SenderCallSpec{{Target: nil, Value: big.NewInt(0), Data: bumpData, Gas: execGas}},
		result:      res,
	})
}

// -----------------------------------------------------------------------------
// 3. ioctl pqaccount recover-anchor
// -----------------------------------------------------------------------------

type recoverAnchorFlags struct {
	account      string
	from         string
	passwordFile string

	anchorKeyfile         string
	currentSecondaryKey   string
	anchorPasswordFile    string
	currentPrimaryKeyfile string
	currentPrimaryScheme  string
	currentPrimaryPkHash  string
	currentlyLocked       bool
	keyNonce              uint64
	deadlineBlock         uint64
	deadlineBlocks        uint64

	newKeys pqKeyBundleInput
	sponsor sponsorFlags
	common  commonTxFlags
}

func newRecoverAnchorCmd(opts cmdOptions, getEndpoint func() string) *cobra.Command {
	var f recoverAnchorFlags
	f.newKeys.roleLabel = "recovery successor"
	f.newKeys.enforceHybridRoles = true

	cmd := &cobra.Command{
		Use:   "recover-anchor --account <pq-account> --anchor-keyfile <slh-kf> (--new-primary-keyfile <np> --new-secondary-keyfile <ns> | --new-keyfile <new-anchor>)",
		Short: config.TranslateInLang(_recoverAnchorCmdShorts, config.UILanguage),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			if len(args) != 0 {
				return handleCmdError(cmd, output.NewError(output.FlagError, fmt.Sprintf("recover-anchor accepts 0 positional arguments, got %d", len(args)), nil))
			}
			return handleCmdError(cmd, runRecoverAnchor(cmd, opts, getEndpoint(), f))
		},
	}

	cmd.Flags().StringVar(&f.account, "account", "", "2-of-2 hybrid IoTeXPQAccount address to recover (0x..., io1..., or alias)")
	cmd.Flags().StringVar(&f.from, "from", "", usageAliasOfAccount)
	cmd.Flags().StringVar(&f.passwordFile, flagPasswordFile, "", "fallback password file for any PQ keyfile without an explicit *-password-file flag")

	cmd.Flags().StringVar(&f.anchorKeyfile, "anchor-keyfile", "", "surviving Core Hash Anchor (SLH-DSA-SHA2-192s) keyfile")
	cmd.Flags().StringVar(&f.currentSecondaryKey, "current-secondary-keyfile", "", "alias of --anchor-keyfile")
	cmd.Flags().StringVar(&f.anchorPasswordFile, "anchor-password-file", "", "password file for --anchor-keyfile")

	cmd.Flags().StringVar(&f.currentPrimaryKeyfile, "current-primary-keyfile", "", "disabled current primary keyfile (only needed in --offline mode)")
	cmd.Flags().StringVar(&f.currentPrimaryScheme, "current-primary-scheme", "", "disabled current primary scheme name/algID (alternative to --current-primary-keyfile in --offline mode)")
	cmd.Flags().StringVar(&f.currentPrimaryPkHash, "current-primary-pubkey-hash", "", "disabled current primary pubKeyHash hex (alternative to --current-primary-keyfile in --offline mode)")
	cmd.Flags().BoolVar(&f.currentlyLocked, "currently-locked", false, "indicate existing account already has isHybridRequired = true in --offline mode")
	cmd.Flags().Uint64Var(&f.keyNonce, "key-nonce", 0, "explicit IoTeXPQAccount keyNonce (queried on-chain when online; required > 0 with --offline)")
	cmd.Flags().Uint64Var(&f.deadlineBlock, "deadline-block", 0, "explicit recovery deadline block height (required with --offline)")
	cmd.Flags().Uint64Var(&f.deadlineBlocks, "deadline-blocks", defaultDeadlineBlocks, "number of blocks ahead of current head for recovery deadline when online")

	cmd.Flags().StringVar(&f.newKeys.singleKeyfile, "new-keyfile", "", "emergency anchor-only single successor keyfile (permitted only when all hybrid lattice schemes are disabled)")
	cmd.Flags().StringVar(&f.newKeys.singlePasswordFile, "new-password-file", "", "password file for --new-keyfile")
	cmd.Flags().StringVar(&f.newKeys.primaryKeyfile, "new-primary-keyfile", "", "successor 2-of-2 hybrid primary lattice keyfile")
	cmd.Flags().StringVar(&f.newKeys.primaryPasswordFile, "new-primary-password-file", "", "password file for --new-primary-keyfile")
	cmd.Flags().StringVar(&f.newKeys.secondaryKeyfile, "new-secondary-keyfile", "", "successor 2-of-2 hybrid secondary Core Hash Anchor keyfile")
	cmd.Flags().StringVar(&f.newKeys.secondaryPasswordFile, "new-secondary-password-file", "", "password file for --new-secondary-keyfile")
	cmd.Flags().BoolVar(&f.newKeys.lockHybrid, "lock-hybrid", false, "permanently lock 2-of-2 hybrid policy (isHybridRequired = true)")

	registerSponsorFlags(cmd, &f.sponsor, 3_000_000)
	registerCommonTxFlags(cmd, &f.common)
	return cmd
}

func resolveOfflineRecoverBundle(f recoverAnchorFlags, anchorKey *unlockedPQKey, anchorPkHash common.Hash) (common.Hash, error) {
	if f.currentPrimaryKeyfile != "" {
		_, pSpec, pPub, err := ReadAccountKeyFilePublic(f.currentPrimaryKeyfile)
		if err != nil {
			return common.Hash{}, output.NewError(output.KeystoreError, err.Error(), nil)
		}
		return BundleHash(pSpec.AlgID, crypto.Keccak256Hash(pPub), anchorKey.Spec.AlgID, anchorPkHash), nil
	}
	if f.currentPrimaryScheme != "" && f.currentPrimaryPkHash != "" {
		pSpec, err := ParseAccountScheme(f.currentPrimaryScheme)
		if err != nil {
			return common.Hash{}, output.NewError(output.ValidationError, err.Error(), nil)
		}
		hBytes, err := decodeHexBytes(f.currentPrimaryPkHash)
		if err != nil || len(hBytes) != common.HashLength {
			return common.Hash{}, output.NewError(output.ValidationError, "invalid --current-primary-pubkey-hash (expected 32-byte hex)", err)
		}
		return BundleHash(pSpec.AlgID, common.BytesToHash(hBytes), anchorKey.Spec.AlgID, anchorPkHash), nil
	}
	return common.Hash{}, output.NewError(
		output.FlagError,
		"offline recover-anchor requires --current-primary-keyfile or (--current-primary-scheme + --current-primary-pubkey-hash) to compute curBundleHash",
		nil,
	)
}

func resolveRecoverCurrentState(
	ctx context.Context,
	client *rpcClient,
	f recoverAnchorFlags,
	accountAddr common.Address,
	anchorKey *unlockedPQKey,
) (curBundleHash common.Hash, curIsHybridRequired bool, keyNonce uint64, err error) {
	anchorPkHash := crypto.Keccak256Hash(anchorKey.PubBytes)
	if f.common.offline {
		if f.keyNonce == 0 {
			return common.Hash{}, false, 0, output.NewError(output.FlagError, "--key-nonce (> 0) is required in --offline mode", nil)
		}
		bHash, bErr := resolveOfflineRecoverBundle(f, anchorKey, anchorPkHash)
		if bErr != nil {
			return common.Hash{}, false, 0, bErr
		}
		return bHash, f.currentlyLocked, f.keyNonce, nil
	}

	onChainCfg, err := fetchInitializedPQConfig(ctx, client, accountAddr)
	if err != nil {
		return common.Hash{}, false, 0, err
	}
	if !onChainCfg.IsHybrid {
		return common.Hash{}, false, 0, output.NewError(output.ValidationError, fmt.Sprintf("account %s is a single-key PQ account; recover-anchor applies only to 2-of-2 hybrid accounts", accountAddr.Hex()), nil)
	}
	if onChainCfg.SecondaryAlgID != anchorKey.Spec.AlgID || onChainCfg.SecondaryPubKeyHash != anchorPkHash {
		return common.Hash{}, false, 0, output.NewError(
			output.ValidationError,
			fmt.Sprintf("anchor key mismatch for %s: keyfile has %s (%s), on-chain expects %s (%s)",
				accountAddr.Hex(), anchorKey.Spec.Name, anchorPkHash.Hex(), onChainCfg.SecondaryScheme, onChainCfg.SecondaryPubKeyHash.Hex()),
			nil,
		)
	}
	kn := f.keyNonce
	if kn == 0 {
		kn = onChainCfg.KeyNonce
	}
	return onChainCfg.BundleHash, onChainCfg.IsHybridRequired, kn, nil
}

func packRecoverCalldata(
	signFn pqSignFunc,
	accountAddr common.Address,
	anchorKey *unlockedPQKey,
	newKeys []*unlockedPQKey,
	newHybrid, lockHybridFlag, curIsHybridRequired bool,
	curBundleHash common.Hash,
	chainID, keyNonce, deadline uint64,
) (opName string, newBundleHash common.Hash, calldata []byte, err error) {
	if !newHybrid && !IsRotatableHashAnchor(newKeys[0].Spec.AlgID) {
		return "", common.Hash{}, nil, output.NewError(output.ValidationError, fmt.Sprintf("single-key emergency recovery target must be SLH-DSA-SHA2-192s, got %s", newKeys[0].Spec.Name), nil)
	}
	newBundleHash = computeBundleHashForKeys(newKeys)
	effectiveLock := newHybrid && (curIsHybridRequired || lockHybridFlag)
	digest := RecoverDigest(chainID, accountAddr, curBundleHash, newBundleHash, effectiveLock, keyNonce, deadline)

	anchorSigs, err := signDigestWithKeys(signFn, []*unlockedPQKey{anchorKey}, digest, CtxRecover)
	if err != nil {
		return "", common.Hash{}, nil, err
	}
	newPops, err := signDigestWithKeys(signFn, newKeys, digest, CtxRecover)
	if err != nil {
		return "", common.Hash{}, nil, err
	}

	var secSpec ABIKeySpec
	var secPop []byte
	opName = "recover_disabled_lattice_to_anchor"
	if newHybrid {
		opName = "recover_disabled_lattice_hybrid"
		secSpec = ABIKeySpec{AlgID: newKeys[1].Spec.AlgID, PubKey: newKeys[1].PubBytes}
		secPop = newPops[1]
	}
	calldata, err = pq.IoTeXPQAccountABI().Pack(
		"recoverDisabledLattice",
		ABIKeySpec{AlgID: newKeys[0].Spec.AlgID, PubKey: newKeys[0].PubBytes},
		secSpec,
		newHybrid && lockHybridFlag,
		deadline,
		anchorKey.PubBytes,
		anchorSigs[0],
		newPops[0],
		secPop,
	)
	if err != nil {
		return "", common.Hash{}, nil, output.NewError(output.SerializationError, "failed to pack recoverDisabledLattice calldata", err)
	}
	return opName, newBundleHash, calldata, nil
}

func runRecoverAnchor(cmd *cobra.Command, opts cmdOptions, endpointFlag string, f recoverAnchorFlags) error {
	rawAcct, err := resolveSenderAddressFlags(f.account, f.from, "")
	if err != nil {
		return err
	}
	accountAddr, accountIo, err := resolveIoOrEthAddress(rawAcct)
	if err != nil {
		return err
	}

	anchorPath, err := coalesceNonConflictingFlag(f.anchorKeyfile, f.currentSecondaryKey, "--anchor-keyfile / --current-secondary-keyfile")
	if err != nil {
		return err
	}
	if anchorPath == "" {
		return output.NewError(output.FlagError, "--anchor-keyfile is required", nil)
	}

	anchorKey, err := unlockPQKeyFile(anchorPath, f.anchorPasswordFile, f.passwordFile, "surviving Core Hash Anchor", cmd.ErrOrStderr(), opts.promptFn)
	if err != nil {
		return err
	}
	defer anchorKey.Close()
	if !IsRotatableHashAnchor(anchorKey.Spec.AlgID) {
		return output.NewError(output.ValidationError, fmt.Sprintf("--anchor-keyfile must be SLH-DSA-SHA2-192s, got %s", anchorKey.Spec.Name), nil)
	}

	f.newKeys.fallbackPasswordFile = f.passwordFile
	newKeys, newHybrid, cleanupNew, err := unlockPQKeyBundle(f.newKeys, cmd.ErrOrStderr(), opts.promptFn)
	if err != nil {
		return err
	}
	defer cleanupNew()

	sec, cleanupSponsor, err := prepareSponsoredExecution(cmd, opts, endpointFlag, f.sponsor, f.common, f.deadlineBlock, f.deadlineBlocks)
	if err != nil {
		return err
	}
	defer cleanupSponsor()

	curBundleHash, curIsHybridRequired, keyNonce, err := resolveRecoverCurrentState(sec.ctx, sec.client, f, accountAddr, anchorKey)
	if err != nil {
		return err
	}
	opName, newBundleHash, recoverData, err := packRecoverCalldata(
		opts.signFn, accountAddr, anchorKey, newKeys,
		newHybrid, f.newKeys.lockHybrid, curIsHybridRequired,
		curBundleHash, sec.chainParams.ChainID, keyNonce, sec.deadline,
	)
	if err != nil {
		return err
	}

	res := &txSubmissionResult{
		Operation:     opName,
		ChainID:       sec.chainParams.ChainID,
		Account:       accountAddr.Hex(),
		IoAddress:     accountIo.String(),
		KeyNonce:      &keyNonce,
		DeadlineBlock: &sec.deadline,
		BundleHash:    newBundleHash.Hex(),
	}
	return submitSponsoredCall(cmd, opts, sec, f.sponsor, f.common, accountAddr, recoverData, 2_500_000, res)
}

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
	account string
	from    string

	passwordFile string

	currentKeyfile               string
	currentPasswordFile          string
	currentPrimaryKeyfile        string
	currentPrimaryPasswordFile   string
	currentSecondaryKeyfile      string
	currentSecondaryPasswordFile string

	newKeyfile               string
	newPasswordFile          string
	newPrimaryKeyfile        string
	newPrimaryPasswordFile   string
	newSecondaryKeyfile      string
	newSecondaryPasswordFile string

	lockHybrid      bool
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
	cmd.Flags().StringVar(&f.from, "from", "", "alias of --account")
	cmd.Flags().StringVar(&f.passwordFile, "password-file", "", "fallback password file for any PQ keyfile without an explicit *-password-file flag")

	cmd.Flags().StringVar(&f.currentKeyfile, "current-keyfile", "", "current single-key ioctl pqkey JSON keyfile")
	cmd.Flags().StringVar(&f.currentPasswordFile, "current-password-file", "", "password file for --current-keyfile")
	cmd.Flags().StringVar(&f.currentPrimaryKeyfile, "current-primary-keyfile", "", "current 2-of-2 hybrid primary lattice keyfile")
	cmd.Flags().StringVar(&f.currentPrimaryPasswordFile, "current-primary-password-file", "", "password file for --current-primary-keyfile")
	cmd.Flags().StringVar(&f.currentSecondaryKeyfile, "current-secondary-keyfile", "", "current 2-of-2 hybrid secondary Core Hash Anchor keyfile")
	cmd.Flags().StringVar(&f.currentSecondaryPasswordFile, "current-secondary-password-file", "", "password file for --current-secondary-keyfile")

	cmd.Flags().StringVar(&f.newKeyfile, "new-keyfile", "", "successor single-key ioctl pqkey JSON keyfile")
	cmd.Flags().StringVar(&f.newPasswordFile, "new-password-file", "", "password file for --new-keyfile")
	cmd.Flags().StringVar(&f.newPrimaryKeyfile, "new-primary-keyfile", "", "successor 2-of-2 hybrid primary lattice (ML-DSA-65/87) keyfile")
	cmd.Flags().StringVar(&f.newPrimaryPasswordFile, "new-primary-password-file", "", "password file for --new-primary-keyfile")
	cmd.Flags().StringVar(&f.newSecondaryKeyfile, "new-secondary-keyfile", "", "successor 2-of-2 hybrid secondary Core Hash Anchor (SLH-DSA-SHA2-192s) keyfile")
	cmd.Flags().StringVar(&f.newSecondaryPasswordFile, "new-secondary-password-file", "", "password file for --new-secondary-keyfile")

	cmd.Flags().BoolVar(&f.lockHybrid, "lock-hybrid", false, "permanently lock 2-of-2 hybrid policy (isHybridRequired = true)")
	cmd.Flags().BoolVar(&f.currentlyLocked, "currently-locked", false, "indicate existing account already has isHybridRequired = true in --offline mode")
	cmd.Flags().Uint64Var(&f.keyNonce, "key-nonce", 0, "explicit IoTeXPQAccount keyNonce (queried on-chain when online; required > 0 with --offline)")
	cmd.Flags().Uint64Var(&f.deadlineBlock, "deadline-block", 0, "explicit rotation deadline block height (required with --offline)")
	cmd.Flags().Uint64Var(&f.deadlineBlocks, "deadline-blocks", defaultDeadlineBlocks, "number of blocks ahead of current head for rotation deadline when online")
	cmd.Flags().Uint64Var(&f.expiry, "expiry", 0, "optional EIP-8141 FrameTxExpiryVerifier unix timestamp deadline")
	cmd.Flags().DurationVar(&f.ttl, "ttl", 0, "optional relative transaction expiry duration added to latest block timestamp")
	cmd.Flags().BoolVar(&f.calldataOnly, "calldata-only", false, "emit only signed rotation calldata hex (requires --offline)")

	cmd.Flags().StringVar(&f.sponsorECDSAKey, "sponsor-ecdsa-key", "", "submit rotation directly via an external ECDSA sponsor EIP-1559 transaction")
	cmd.Flags().StringVar(&f.sponsorECDSAAccount, "sponsor-ecdsa-account", "", "submit rotation directly via a local ioctl wallet ECDSA sponsor account")
	cmd.Flags().StringVar(&f.sponsorECDSAPasswordFile, "sponsor-ecdsa-password-file", "", "password file for --sponsor-ecdsa-key / --sponsor-ecdsa-account")
	cmd.Flags().StringVar(&f.sponsorTxType, "sponsor-tx-type", "0x06", "transaction type when using --sponsor-ecdsa-key (0x06 FrameTx or 0x02 EIP-1559)")
	cmd.Flags().Uint64Var(&f.gasLimit, "gas-limit", 3_000_000, "EVM gas limit when submitting via --sponsor-tx-type 0x02")

	registerExternalPayerFlags(cmd, &f.payer)
	registerCommonTxFlags(cmd, &f.common)
	return cmd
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
	if f.calldataOnly && !f.common.offline {
		return output.NewError(output.FlagError, "--calldata-only requires --offline", nil)
	}

	curSingle := f.currentKeyfile != ""
	curHybrid := f.currentPrimaryKeyfile != "" || f.currentSecondaryKeyfile != ""
	if curSingle && curHybrid {
		return output.NewError(output.FlagError, "specify either --current-keyfile or (--current-primary-keyfile + --current-secondary-keyfile)", nil)
	}
	if !curSingle && !curHybrid {
		return output.NewError(output.FlagError, "missing current PQ keyfile(s)", nil)
	}
	if curHybrid && (f.currentPrimaryKeyfile == "" || f.currentSecondaryKeyfile == "") {
		return output.NewError(output.FlagError, "both --current-primary-keyfile and --current-secondary-keyfile are required for hybrid rotation", nil)
	}

	newSingle := f.newKeyfile != ""
	newHybrid := f.newPrimaryKeyfile != "" || f.newSecondaryKeyfile != ""
	if newSingle && newHybrid {
		return output.NewError(output.FlagError, "specify either --new-keyfile or (--new-primary-keyfile + --new-secondary-keyfile)", nil)
	}
	if !newSingle && !newHybrid {
		return output.NewError(output.FlagError, "missing successor PQ keyfile(s)", nil)
	}
	if newHybrid && (f.newPrimaryKeyfile == "" || f.newSecondaryKeyfile == "") {
		return output.NewError(output.FlagError, "both --new-primary-keyfile and --new-secondary-keyfile are required when rotating to a 2-of-2 hybrid bundle", nil)
	}
	if newSingle && f.lockHybrid {
		return output.NewError(output.FlagError, "--lock-hybrid is only valid when rotating to a 2-of-2 hybrid bundle", nil)
	}

	hasDirectSponsor := f.sponsorECDSAKey != "" || f.sponsorECDSAAccount != ""
	if hasDirectSponsor && f.payer.hasExternalPayer() {
		return output.NewError(output.FlagError, "specify either direct ECDSA sponsor (--sponsor-ecdsa-key) or Type 0x06 external payer (--payer-*), not both", nil)
	}

	if f.common.offline {
		if f.deadlineBlock == 0 {
			return output.NewError(output.FlagError, "--deadline-block is required in --offline mode", nil)
		}
		if f.keyNonce == 0 {
			return output.NewError(output.FlagError, "--key-nonce (> 0) is required in --offline mode", nil)
		}
	}

	// Unlock current & successor PQ keys and zeroize all private keys on exit.
	var curKeys []*unlockedPQKey
	defer func() {
		for _, k := range curKeys {
			k.Close()
		}
	}()
	if curSingle {
		k, uErr := unlockPQKeyFile(f.currentKeyfile, f.currentPasswordFile, f.passwordFile, "current PQ key", cmd.ErrOrStderr(), opts.promptFn)
		if uErr != nil {
			return uErr
		}
		curKeys = append(curKeys, k)
	} else {
		k1, err1 := unlockPQKeyFile(f.currentPrimaryKeyfile, f.currentPrimaryPasswordFile, f.passwordFile, "current primary PQ key", cmd.ErrOrStderr(), opts.promptFn)
		if err1 != nil {
			return err1
		}
		curKeys = append(curKeys, k1)
		k2, err2 := unlockPQKeyFile(f.currentSecondaryKeyfile, f.currentSecondaryPasswordFile, f.passwordFile, "current secondary anchor PQ key", cmd.ErrOrStderr(), opts.promptFn)
		if err2 != nil {
			return err2
		}
		curKeys = append(curKeys, k2)
	}

	var newKeys []*unlockedPQKey
	defer func() {
		for _, k := range newKeys {
			k.Close()
		}
	}()
	if newSingle {
		k, uErr := unlockPQKeyFile(f.newKeyfile, f.newPasswordFile, f.passwordFile, "new PQ key", cmd.ErrOrStderr(), opts.promptFn)
		if uErr != nil {
			return uErr
		}
		newKeys = append(newKeys, k)
	} else {
		k1, err1 := unlockPQKeyFile(f.newPrimaryKeyfile, f.newPrimaryPasswordFile, f.passwordFile, "new primary PQ key", cmd.ErrOrStderr(), opts.promptFn)
		if err1 != nil {
			return err1
		}
		newKeys = append(newKeys, k1)
		if !IsHybridLatticeScheme(k1.Spec.AlgID) {
			return output.NewError(output.ValidationError, fmt.Sprintf("new primary hybrid key must be ML-DSA-65 or ML-DSA-87, got %s", k1.Spec.Name), nil)
		}
		k2, err2 := unlockPQKeyFile(f.newSecondaryKeyfile, f.newSecondaryPasswordFile, f.passwordFile, "new secondary anchor PQ key", cmd.ErrOrStderr(), opts.promptFn)
		if err2 != nil {
			return err2
		}
		newKeys = append(newKeys, k2)
		if !IsRotatableHashAnchor(k2.Spec.AlgID) {
			return output.NewError(output.ValidationError, fmt.Sprintf("new secondary hybrid anchor must be SLH-DSA-SHA2-192s, got %s", k2.Spec.Name), nil)
		}
	}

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
		onChainCfg, ok, qErr := client.queryPQAccountConfig(ctx, accountAddr)
		if qErr != nil {
			return output.NewError(output.NetworkError, "failed to query on-chain PQ account config", qErr)
		}
		if !ok || !onChainCfg.Initialized {
			return output.NewError(output.ValidationError, fmt.Sprintf("account %s is not an initialized IoTeXPQAccount", accountAddr.Hex()), nil)
		}
		if matchErr := verifyKeysMatchOnChainConfig(accountAddr, curKeys, onChainCfg); matchErr != nil {
			return matchErr
		}
		curIsHybridRequired = onChainCfg.IsHybridRequired
		if keyNonce == 0 {
			keyNonce = onChainCfg.KeyNonce
		}
	}

	// Unlock direct ECDSA sponsor if specified so we resolve its tx nonce.
	var (
		directSponsorKey  = (*FrameAuthSpec)(nil)
		cleanupDirectSpon = func() {}
	)
	if hasDirectSponsor {
		sk, sAddr, sErr := loadECDSAPrivateKey(f.sponsorECDSAKey, f.sponsorECDSAAccount, f.sponsorECDSAPasswordFile, "sponsor", cmd.ErrOrStderr(), opts.promptFn)
		if sErr != nil {
			return sErr
		}
		directSponsorKey = &FrameAuthSpec{Addr: sAddr, ECDSAKey: sk}
		cleanupDirectSpon = func() { wipeECDSAPrivateKey(sk) }
	}
	defer cleanupDirectSpon()

	txSenderAddr := accountAddr
	if directSponsorKey != nil {
		txSenderAddr = directSponsorKey.Addr
	}
	cp, err := resolveChainParams(
		ctx, cmd, client, f.common,
		txSenderAddr,
		!f.calldataOnly,
		!f.common.offline && f.deadlineBlock == 0,
		!f.common.offline && f.ttl > 0,
	)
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

	acctABI := pq.IoTeXPQAccountABI()
	var (
		opName        string
		newBundleHash common.Hash
		rotateData    []byte
	)

	switch {
	case curSingle && newSingle:
		opName = "rotate_key"
		curBHash := SingleBundleHash(curKeys[0].Spec.AlgID, crypto.Keccak256Hash(curKeys[0].PubBytes))
		newBundleHash = SingleBundleHash(newKeys[0].Spec.AlgID, crypto.Keccak256Hash(newKeys[0].PubBytes))
		digest := RotateDigest(cp.ChainID, accountAddr, curBHash, newBundleHash, false, keyNonce, deadline)

		curSig, err1 := signAndVerify(opts.signFn, curKeys[0].Spec, curKeys[0].PrivBytes, curKeys[0].PubBytes, digest.Bytes(), []byte(CtxRotate))
		if err1 != nil {
			return output.NewError(output.CryptoError, err1.Error(), nil)
		}
		newPop, err2 := signAndVerify(opts.signFn, newKeys[0].Spec, newKeys[0].PrivBytes, newKeys[0].PubBytes, digest.Bytes(), []byte(CtxRotate))
		if err2 != nil {
			return output.NewError(output.CryptoError, err2.Error(), nil)
		}
		rotateData, err = acctABI.Pack("rotateKey", newKeys[0].Spec.AlgID, newKeys[0].PubBytes, deadline, curKeys[0].PubBytes, curSig, newPop)
		if err != nil {
			return output.NewError(output.SerializationError, "failed to pack rotateKey calldata", err)
		}

	case curSingle && newHybrid:
		opName = "upgrade_to_hybrid_bundle"
		curBHash := SingleBundleHash(curKeys[0].Spec.AlgID, crypto.Keccak256Hash(curKeys[0].PubBytes))
		newBundleHash = BundleHash(
			newKeys[0].Spec.AlgID, crypto.Keccak256Hash(newKeys[0].PubBytes),
			newKeys[1].Spec.AlgID, crypto.Keccak256Hash(newKeys[1].PubBytes),
		)
		effectiveLock := curIsHybridRequired || f.lockHybrid
		digest := RotateDigest(cp.ChainID, accountAddr, curBHash, newBundleHash, effectiveLock, keyNonce, deadline)

		curSig, err1 := signAndVerify(opts.signFn, curKeys[0].Spec, curKeys[0].PrivBytes, curKeys[0].PubBytes, digest.Bytes(), []byte(CtxRotate))
		if err1 != nil {
			return output.NewError(output.CryptoError, err1.Error(), nil)
		}
		newPop1, err2 := signAndVerify(opts.signFn, newKeys[0].Spec, newKeys[0].PrivBytes, newKeys[0].PubBytes, digest.Bytes(), []byte(CtxRotate))
		if err2 != nil {
			return output.NewError(output.CryptoError, err2.Error(), nil)
		}
		newPop2, err3 := signAndVerify(opts.signFn, newKeys[1].Spec, newKeys[1].PrivBytes, newKeys[1].PubBytes, digest.Bytes(), []byte(CtxRotate))
		if err3 != nil {
			return output.NewError(output.CryptoError, err3.Error(), nil)
		}
		rotateData, err = acctABI.Pack(
			"upgradeToHybridBundle",
			newKeys[0].Spec.AlgID, newKeys[0].PubBytes,
			newKeys[1].Spec.AlgID, newKeys[1].PubBytes,
			f.lockHybrid, deadline,
			curKeys[0].PubBytes, curSig,
			newPop1, newPop2,
		)
		if err != nil {
			return output.NewError(output.SerializationError, "failed to pack upgradeToHybridBundle calldata", err)
		}

	case curHybrid && newHybrid:
		opName = "rotate_hybrid_bundle"
		curBHash := BundleHash(
			curKeys[0].Spec.AlgID, crypto.Keccak256Hash(curKeys[0].PubBytes),
			curKeys[1].Spec.AlgID, crypto.Keccak256Hash(curKeys[1].PubBytes),
		)
		newBundleHash = BundleHash(
			newKeys[0].Spec.AlgID, crypto.Keccak256Hash(newKeys[0].PubBytes),
			newKeys[1].Spec.AlgID, crypto.Keccak256Hash(newKeys[1].PubBytes),
		)
		effectiveLock := curIsHybridRequired || f.lockHybrid
		digest := RotateDigest(cp.ChainID, accountAddr, curBHash, newBundleHash, effectiveLock, keyNonce, deadline)

		curSig1, err1 := signAndVerify(opts.signFn, curKeys[0].Spec, curKeys[0].PrivBytes, curKeys[0].PubBytes, digest.Bytes(), []byte(CtxRotate))
		if err1 != nil {
			return output.NewError(output.CryptoError, err1.Error(), nil)
		}
		curSig2, err2 := signAndVerify(opts.signFn, curKeys[1].Spec, curKeys[1].PrivBytes, curKeys[1].PubBytes, digest.Bytes(), []byte(CtxRotate))
		if err2 != nil {
			return output.NewError(output.CryptoError, err2.Error(), nil)
		}
		newPop1, err3 := signAndVerify(opts.signFn, newKeys[0].Spec, newKeys[0].PrivBytes, newKeys[0].PubBytes, digest.Bytes(), []byte(CtxRotate))
		if err3 != nil {
			return output.NewError(output.CryptoError, err3.Error(), nil)
		}
		newPop2, err4 := signAndVerify(opts.signFn, newKeys[1].Spec, newKeys[1].PrivBytes, newKeys[1].PubBytes, digest.Bytes(), []byte(CtxRotate))
		if err4 != nil {
			return output.NewError(output.CryptoError, err4.Error(), nil)
		}
		rotateData, err = acctABI.Pack(
			"rotateHybridBundle",
			ABIKeySpec{AlgID: newKeys[0].Spec.AlgID, PubKey: newKeys[0].PubBytes},
			ABIKeySpec{AlgID: newKeys[1].Spec.AlgID, PubKey: newKeys[1].PubBytes},
			f.lockHybrid, deadline,
			curKeys[0].PubBytes, curKeys[1].PubBytes,
			curSig1, curSig2,
			newPop1, newPop2,
		)
		if err != nil {
			return output.NewError(output.SerializationError, "failed to pack rotateHybridBundle calldata", err)
		}

	default: // curHybrid && newSingle
		opName = "downgrade_to_single_key"
		curBHash := BundleHash(
			curKeys[0].Spec.AlgID, crypto.Keccak256Hash(curKeys[0].PubBytes),
			curKeys[1].Spec.AlgID, crypto.Keccak256Hash(curKeys[1].PubBytes),
		)
		newBundleHash = SingleBundleHash(newKeys[0].Spec.AlgID, crypto.Keccak256Hash(newKeys[0].PubBytes))
		digest := RotateDigest(cp.ChainID, accountAddr, curBHash, newBundleHash, false, keyNonce, deadline)

		curSig1, err1 := signAndVerify(opts.signFn, curKeys[0].Spec, curKeys[0].PrivBytes, curKeys[0].PubBytes, digest.Bytes(), []byte(CtxRotate))
		if err1 != nil {
			return output.NewError(output.CryptoError, err1.Error(), nil)
		}
		curSig2, err2 := signAndVerify(opts.signFn, curKeys[1].Spec, curKeys[1].PrivBytes, curKeys[1].PubBytes, digest.Bytes(), []byte(CtxRotate))
		if err2 != nil {
			return output.NewError(output.CryptoError, err2.Error(), nil)
		}
		newPop, err3 := signAndVerify(opts.signFn, newKeys[0].Spec, newKeys[0].PrivBytes, newKeys[0].PubBytes, digest.Bytes(), []byte(CtxRotate))
		if err3 != nil {
			return output.NewError(output.CryptoError, err3.Error(), nil)
		}
		rotateData, err = acctABI.Pack(
			"downgradeToSingleKey",
			newKeys[0].Spec.AlgID, newKeys[0].PubBytes,
			deadline,
			curKeys[0].PubBytes, curKeys[1].PubBytes,
			curSig1, curSig2,
			newPop,
		)
		if err != nil {
			return output.NewError(output.SerializationError, "failed to pack downgradeToSingleKey calldata", err)
		}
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

	if directSponsorKey != nil {
		if f.sponsorTxType == "0x02" {
			gasLim := f.gasLimit
			if f.common.execGas > 0 {
				gasLim = f.common.execGas
			}
			ethTx, rawBytes, signErr := BuildAndSignEIP1559Tx(
				cp.ChainID,
				cp.Nonce,
				accountAddr,
				big.NewInt(0),
				gasLim,
				cp.MaxFeePerGas,
				cp.MaxPriorityFeePerGas,
				rotateData,
				directSponsorKey.ECDSAKey,
			)
			if signErr != nil {
				return output.NewError(output.CryptoError, signErr.Error(), nil)
			}
			res.TxType = "0x02"
			res.TxHash = ethTx.Hash().Hex()
			res.Sender = directSponsorKey.Addr.Hex()
			res.Payer = directSponsorKey.Addr.Hex()
			res.Nonce = &cp.Nonce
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
				Addr:      directSponsorKey.Addr,
				ECDSAKey:  directSponsorKey.ECDSAKey,
				Adapter:   cp.AdapterAddr,
				ProofGas:  f.common.proofGas,
				VerifyGas: f.common.verifyGas,
			},
			ExpiryUnix: expiryUnix,
			Calls: []SenderCallSpec{
				{
					Target: &accountAddr,
					Value:  big.NewInt(0),
					Data:   rotateData,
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
		res.Sender = directSponsorKey.Addr.Hex()
		res.Payer = directSponsorKey.Addr.Hex()
		res.Nonce = &cp.Nonce
		if expiryUnix > 0 {
			res.ExpiryUnix = &expiryUnix
		}
		return finalizeAndBroadcastOrPrint(ctx, cmd, opts, client, f.common, rawBytes, res)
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

	execGas := f.common.execGas
	if execGas == 0 {
		execGas = 2_500_000
	}
	ethTx, rawBytes, sigHash, frameErr := BuildAndSignFrameTx(FrameTxBuildRequest{
		ChainID: cp.ChainID,
		Nonce:   cp.Nonce,
		Sender: FrameAuthSpec{
			Addr:      accountAddr,
			PQKeys:    curKeys,
			Adapter:   cp.AdapterAddr,
			ProofGas:  f.common.proofGas,
			VerifyGas: f.common.verifyGas,
		},
		ExternalPayer: payerAuth,
		ExpiryUnix:    expiryUnix,
		Calls: []SenderCallSpec{
			{
				Target: nil,
				Value:  big.NewInt(0),
				Data:   rotateData,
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

	payerHex := accountAddr.Hex()
	if payerAuth != nil {
		payerHex = payerAuth.Addr.Hex()
	}
	res.TxType = "0x06"
	res.TxHash = ethTx.Hash().Hex()
	res.SigHash = sigHash.Hex()
	res.Sender = accountAddr.Hex()
	res.Payer = payerHex
	res.Nonce = &cp.Nonce
	if expiryUnix > 0 {
		res.ExpiryUnix = &expiryUnix
	}
	return finalizeAndBroadcastOrPrint(ctx, cmd, opts, client, f.common, rawBytes, res)
}

// -----------------------------------------------------------------------------
// 2. ioctl pqaccount bump-nonce
// -----------------------------------------------------------------------------

type bumpNonceFlags struct {
	account string
	from    string

	keyfile               string
	passwordFile          string
	primaryKeyfile        string
	primaryPasswordFile   string
	secondaryKeyfile      string
	secondaryPasswordFile string

	expiry        uint64
	ttl           time.Duration
	skipPreflight bool

	payer  externalPayerFlags
	common commonTxFlags
}

func newBumpNonceCmd(opts cmdOptions, getEndpoint func() string) *cobra.Command {
	var f bumpNonceFlags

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
	cmd.Flags().StringVar(&f.from, "from", "", "alias of --account")
	cmd.Flags().StringVar(&f.keyfile, "keyfile", "", "single-key ioctl pqkey JSON keyfile")
	cmd.Flags().StringVar(&f.passwordFile, "password-file", "", "password file for --keyfile (or fallback for --primary-keyfile / --secondary-keyfile)")
	cmd.Flags().StringVar(&f.primaryKeyfile, "primary-keyfile", "", "2-of-2 hybrid primary lattice keyfile")
	cmd.Flags().StringVar(&f.primaryPasswordFile, "primary-password-file", "", "password file for --primary-keyfile")
	cmd.Flags().StringVar(&f.secondaryKeyfile, "secondary-keyfile", "", "2-of-2 hybrid secondary Core Hash Anchor keyfile")
	cmd.Flags().StringVar(&f.secondaryPasswordFile, "secondary-password-file", "", "password file for --secondary-keyfile")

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
			onChainCfg, ok, qErr := client.queryPQAccountConfig(ctx, accountAddr)
			if qErr != nil {
				return output.NewError(output.NetworkError, "failed to query on-chain PQ account config", qErr)
			}
			if !ok {
				return output.NewError(output.ValidationError, fmt.Sprintf("account %s does not implement IoTeXPQAccount.getAccountConfig()", accountAddr.Hex()), nil)
			}
			if matchErr := verifyKeysMatchOnChainConfig(accountAddr, keys, onChainCfg); matchErr != nil {
				return matchErr
			}
			kn := onChainCfg.KeyNonce
			curKeyNonce = &kn
		}
	}

	cp, err := resolveChainParams(
		ctx, cmd, client, f.common,
		accountAddr,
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

	bumpData, err := pq.IoTeXPQAccountABI().Pack("bumpKeyNonce")
	if err != nil {
		return output.NewError(output.SerializationError, "failed to pack bumpKeyNonce calldata", err)
	}
	execGas := f.common.execGas
	if execGas == 0 {
		execGas = 150_000
	}

	ethTx, rawBytes, sigHash, frameErr := BuildAndSignFrameTx(FrameTxBuildRequest{
		ChainID: cp.ChainID,
		Nonce:   cp.Nonce,
		Sender: FrameAuthSpec{
			Addr:      accountAddr,
			PQKeys:    keys,
			Adapter:   cp.AdapterAddr,
			ProofGas:  f.common.proofGas,
			VerifyGas: f.common.verifyGas,
		},
		ExternalPayer: payerAuth,
		ExpiryUnix:    expiryUnix,
		Calls: []SenderCallSpec{
			{
				Target: nil,
				Value:  big.NewInt(0),
				Data:   bumpData,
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

	payerHex := accountAddr.Hex()
	if payerAuth != nil {
		payerHex = payerAuth.Addr.Hex()
	}
	res := &txSubmissionResult{
		Operation: "bump_key_nonce",
		ChainID:   cp.ChainID,
		Account:   accountAddr.Hex(),
		IoAddress: accountIo.String(),
		TxType:    "0x06",
		TxHash:    ethTx.Hash().Hex(),
		SigHash:   sigHash.Hex(),
		Sender:    accountAddr.Hex(),
		Payer:     payerHex,
		Nonce:     &cp.Nonce,
		KeyNonce:  curKeyNonce,
		Target:    accountAddr.Hex(),
		Calldata:  "0x" + hex.EncodeToString(bumpData),
	}
	if expiryUnix > 0 {
		res.ExpiryUnix = &expiryUnix
	}
	return finalizeAndBroadcastOrPrint(ctx, cmd, opts, client, f.common, rawBytes, res)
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
	gasLimit              uint64
	sponsorTxType         string

	newKeyfile               string
	newPasswordFile          string
	newPrimaryKeyfile        string
	newPrimaryPasswordFile   string
	newSecondaryKeyfile      string
	newSecondaryPasswordFile string
	lockHybrid               bool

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

func newRecoverAnchorCmd(opts cmdOptions, getEndpoint func() string) *cobra.Command {
	var f recoverAnchorFlags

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
	cmd.Flags().StringVar(&f.from, "from", "", "alias of --account")
	cmd.Flags().StringVar(&f.passwordFile, "password-file", "", "fallback password file for any PQ keyfile without an explicit *-password-file flag")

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
	cmd.Flags().Uint64Var(&f.gasLimit, "gas-limit", 3_000_000, "EVM gas limit when submitting via --sponsor-tx-type 0x02")
	cmd.Flags().StringVar(&f.sponsorTxType, "sponsor-tx-type", "0x06", "transaction type when using an ECDSA sponsor (0x06 FrameTx or 0x02 EIP-1559)")

	cmd.Flags().StringVar(&f.newKeyfile, "new-keyfile", "", "emergency anchor-only single successor keyfile (permitted only when all hybrid lattice schemes are disabled)")
	cmd.Flags().StringVar(&f.newPasswordFile, "new-password-file", "", "password file for --new-keyfile")
	cmd.Flags().StringVar(&f.newPrimaryKeyfile, "new-primary-keyfile", "", "successor 2-of-2 hybrid primary lattice keyfile")
	cmd.Flags().StringVar(&f.newPrimaryPasswordFile, "new-primary-password-file", "", "password file for --new-primary-keyfile")
	cmd.Flags().StringVar(&f.newSecondaryKeyfile, "new-secondary-keyfile", "", "successor 2-of-2 hybrid secondary Core Hash Anchor keyfile")
	cmd.Flags().StringVar(&f.newSecondaryPasswordFile, "new-secondary-password-file", "", "password file for --new-secondary-keyfile")
	cmd.Flags().BoolVar(&f.lockHybrid, "lock-hybrid", false, "permanently lock 2-of-2 hybrid policy (isHybridRequired = true)")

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

func mergeRecoverSponsorFlags(f recoverAnchorFlags) externalPayerFlags {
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

func runRecoverAnchor(cmd *cobra.Command, opts cmdOptions, endpointFlag string, f recoverAnchorFlags) error {
	rawAcct, err := resolveSenderAddressFlags(f.account, f.from, "")
	if err != nil {
		return err
	}
	accountAddr, accountIo, err := resolveIoOrEthAddress(rawAcct)
	if err != nil {
		return err
	}

	anchorPath := f.anchorKeyfile
	if anchorPath != "" && f.currentSecondaryKey != "" && anchorPath != f.currentSecondaryKey {
		return output.NewError(output.FlagError, "conflicting --anchor-keyfile and --current-secondary-keyfile", nil)
	}
	if anchorPath == "" {
		anchorPath = f.currentSecondaryKey
	}
	if anchorPath == "" {
		return output.NewError(output.FlagError, "--anchor-keyfile is required", nil)
	}

	newSingle := f.newKeyfile != ""
	newHybrid := f.newPrimaryKeyfile != "" || f.newSecondaryKeyfile != ""
	if newSingle && newHybrid {
		return output.NewError(output.FlagError, "specify either (--new-primary-keyfile + --new-secondary-keyfile) or --new-keyfile, not both", nil)
	}
	if !newSingle && !newHybrid {
		return output.NewError(output.FlagError, "specify successor keys: (--new-primary-keyfile + --new-secondary-keyfile) or --new-keyfile", nil)
	}
	if newHybrid && (f.newPrimaryKeyfile == "" || f.newSecondaryKeyfile == "") {
		return output.NewError(output.FlagError, "both --new-primary-keyfile and --new-secondary-keyfile are required for 2-of-2 hybrid recovery", nil)
	}
	if newSingle && f.lockHybrid {
		return output.NewError(output.FlagError, "--lock-hybrid cannot be combined with single-key anchor emergency fallback (--new-keyfile)", nil)
	}

	sponsorFlags := mergeRecoverSponsorFlags(f)
	hasSponsor := sponsorFlags.hasExternalPayer()
	if !f.common.offline && !hasSponsor {
		return output.NewError(
			output.FlagError,
			"online recover-anchor requires an external sponsor (--sponsor-ecdsa-key / --payer-ecdsa-key or --sponsor-pq-account / --payer-pq-account); pass --offline to emit recovery calldata only",
			nil,
		)
	}
	if f.common.offline {
		if f.deadlineBlock == 0 {
			return output.NewError(output.FlagError, "--deadline-block is required in --offline mode", nil)
		}
		if f.keyNonce == 0 {
			return output.NewError(output.FlagError, "--key-nonce (> 0) is required in --offline mode", nil)
		}
	}

	anchorKey, err := unlockPQKeyFile(anchorPath, f.anchorPasswordFile, f.passwordFile, "surviving Core Hash Anchor", cmd.ErrOrStderr(), opts.promptFn)
	if err != nil {
		return err
	}
	defer anchorKey.Close()
	if !IsRotatableHashAnchor(anchorKey.Spec.AlgID) {
		return output.NewError(output.ValidationError, fmt.Sprintf("--anchor-keyfile must be SLH-DSA-SHA2-192s, got %s", anchorKey.Spec.Name), nil)
	}
	anchorPkHash := crypto.Keccak256Hash(anchorKey.PubBytes)

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		client              *rpcClient
		curBundleHash       common.Hash
		curIsHybridRequired = f.currentlyLocked
		keyNonce            = f.keyNonce
	)

	if !f.common.offline {
		client, err = newRPCClient(endpointFlag, opts.httpClient)
		if err != nil {
			return err
		}
		onChainCfg, ok, qErr := client.queryPQAccountConfig(ctx, accountAddr)
		if qErr != nil {
			return output.NewError(output.NetworkError, "failed to query on-chain PQ account config", qErr)
		}
		if !ok || !onChainCfg.Initialized {
			return output.NewError(output.ValidationError, fmt.Sprintf("account %s is not an initialized IoTeXPQAccount", accountAddr.Hex()), nil)
		}
		if !onChainCfg.IsHybrid {
			return output.NewError(output.ValidationError, fmt.Sprintf("account %s is a single-key PQ account; recover-anchor applies only to 2-of-2 hybrid accounts", accountAddr.Hex()), nil)
		}
		if onChainCfg.SecondaryAlgID != anchorKey.Spec.AlgID || onChainCfg.SecondaryPubKeyHash != anchorPkHash {
			return output.NewError(
				output.ValidationError,
				fmt.Sprintf("anchor key mismatch for %s: keyfile has %s (%s), on-chain expects %s (%s)",
					accountAddr.Hex(), anchorKey.Spec.Name, anchorPkHash.Hex(), onChainCfg.SecondaryScheme, onChainCfg.SecondaryPubKeyHash.Hex()),
				nil,
			)
		}
		curBundleHash = onChainCfg.BundleHash
		curIsHybridRequired = onChainCfg.IsHybridRequired
		if keyNonce == 0 {
			keyNonce = onChainCfg.KeyNonce
		}
	} else {
		// Offline current-primary resolution (either public portion of keyfile OR scheme + pubkey hash).
		var (
			curPrimAlgID  uint16
			curPrimPkHash common.Hash
		)
		if f.currentPrimaryKeyfile != "" {
			_, pSpec, pPub, readErr := ReadAccountKeyFilePublic(f.currentPrimaryKeyfile)
			if readErr != nil {
				return output.NewError(output.KeystoreError, readErr.Error(), nil)
			}
			curPrimAlgID = pSpec.AlgID
			curPrimPkHash = crypto.Keccak256Hash(pPub)
		} else if f.currentPrimaryScheme != "" && f.currentPrimaryPkHash != "" {
			pSpec, sErr := ParseAccountScheme(f.currentPrimaryScheme)
			if sErr != nil {
				return output.NewError(output.ValidationError, sErr.Error(), nil)
			}
			hBytes, hErr := decodeHexBytes(f.currentPrimaryPkHash)
			if hErr != nil || len(hBytes) != common.HashLength {
				return output.NewError(output.ValidationError, "invalid --current-primary-pubkey-hash (expected 32-byte hex)", hErr)
			}
			curPrimAlgID = pSpec.AlgID
			curPrimPkHash = common.BytesToHash(hBytes)
		} else {
			return output.NewError(
				output.FlagError,
				"offline recover-anchor requires --current-primary-keyfile or (--current-primary-scheme + --current-primary-pubkey-hash) to compute curBundleHash",
				nil,
			)
		}
		curBundleHash = BundleHash(curPrimAlgID, curPrimPkHash, anchorKey.Spec.AlgID, anchorPkHash)
	}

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

	acctABI := pq.IoTeXPQAccountABI()
	var (
		opName        string
		newBundleHash common.Hash
		recoverData   []byte
	)

	if newSingle {
		opName = "recover_disabled_lattice_to_anchor"
		newAnchor, uErr := unlockPQKeyFile(f.newKeyfile, f.newPasswordFile, f.passwordFile, "new Core Hash Anchor", cmd.ErrOrStderr(), opts.promptFn)
		if uErr != nil {
			return uErr
		}
		defer newAnchor.Close()
		if !IsRotatableHashAnchor(newAnchor.Spec.AlgID) {
			return output.NewError(output.ValidationError, fmt.Sprintf("single-key emergency recovery target must be SLH-DSA-SHA2-192s, got %s", newAnchor.Spec.Name), nil)
		}
		newBundleHash = SingleBundleHash(newAnchor.Spec.AlgID, crypto.Keccak256Hash(newAnchor.PubBytes))
		digest := RecoverDigest(cp.ChainID, accountAddr, curBundleHash, newBundleHash, false, keyNonce, deadline)

		anchorSig, err1 := signAndVerify(opts.signFn, anchorKey.Spec, anchorKey.PrivBytes, anchorKey.PubBytes, digest.Bytes(), []byte(CtxRecover))
		if err1 != nil {
			return output.NewError(output.CryptoError, err1.Error(), nil)
		}
		newPop, err2 := signAndVerify(opts.signFn, newAnchor.Spec, newAnchor.PrivBytes, newAnchor.PubBytes, digest.Bytes(), []byte(CtxRecover))
		if err2 != nil {
			return output.NewError(output.CryptoError, err2.Error(), nil)
		}
		recoverData, err = acctABI.Pack(
			"recoverDisabledLattice",
			ABIKeySpec{AlgID: newAnchor.Spec.AlgID, PubKey: newAnchor.PubBytes},
			ABIKeySpec{},
			false,
			deadline,
			anchorKey.PubBytes,
			anchorSig,
			newPop,
			[]byte{},
		)
		if err != nil {
			return output.NewError(output.SerializationError, "failed to pack recoverDisabledLattice calldata", err)
		}
	} else {
		opName = "recover_disabled_lattice_hybrid"
		newPrim, err1 := unlockPQKeyFile(f.newPrimaryKeyfile, f.newPrimaryPasswordFile, f.passwordFile, "new primary PQ key", cmd.ErrOrStderr(), opts.promptFn)
		if err1 != nil {
			return err1
		}
		defer newPrim.Close()
		if !IsHybridLatticeScheme(newPrim.Spec.AlgID) {
			return output.NewError(output.ValidationError, fmt.Sprintf("new primary hybrid key must be ML-DSA-65 or ML-DSA-87, got %s", newPrim.Spec.Name), nil)
		}
		newSec, err2 := unlockPQKeyFile(f.newSecondaryKeyfile, f.newSecondaryPasswordFile, f.passwordFile, "new secondary anchor PQ key", cmd.ErrOrStderr(), opts.promptFn)
		if err2 != nil {
			return err2
		}
		defer newSec.Close()
		if !IsRotatableHashAnchor(newSec.Spec.AlgID) {
			return output.NewError(output.ValidationError, fmt.Sprintf("new secondary hybrid anchor must be SLH-DSA-SHA2-192s, got %s", newSec.Spec.Name), nil)
		}

		newBundleHash = BundleHash(
			newPrim.Spec.AlgID, crypto.Keccak256Hash(newPrim.PubBytes),
			newSec.Spec.AlgID, crypto.Keccak256Hash(newSec.PubBytes),
		)
		effectiveLock := curIsHybridRequired || f.lockHybrid
		digest := RecoverDigest(cp.ChainID, accountAddr, curBundleHash, newBundleHash, effectiveLock, keyNonce, deadline)

		anchorSig, sErr1 := signAndVerify(opts.signFn, anchorKey.Spec, anchorKey.PrivBytes, anchorKey.PubBytes, digest.Bytes(), []byte(CtxRecover))
		if sErr1 != nil {
			return output.NewError(output.CryptoError, sErr1.Error(), nil)
		}
		newPop1, sErr2 := signAndVerify(opts.signFn, newPrim.Spec, newPrim.PrivBytes, newPrim.PubBytes, digest.Bytes(), []byte(CtxRecover))
		if sErr2 != nil {
			return output.NewError(output.CryptoError, sErr2.Error(), nil)
		}
		newPop2, sErr3 := signAndVerify(opts.signFn, newSec.Spec, newSec.PrivBytes, newSec.PubBytes, digest.Bytes(), []byte(CtxRecover))
		if sErr3 != nil {
			return output.NewError(output.CryptoError, sErr3.Error(), nil)
		}
		recoverData, err = acctABI.Pack(
			"recoverDisabledLattice",
			ABIKeySpec{AlgID: newPrim.Spec.AlgID, PubKey: newPrim.PubBytes},
			ABIKeySpec{AlgID: newSec.Spec.AlgID, PubKey: newSec.PubBytes},
			f.lockHybrid,
			deadline,
			anchorKey.PubBytes,
			anchorSig,
			newPop1,
			newPop2,
		)
		if err != nil {
			return output.NewError(output.SerializationError, "failed to pack recoverDisabledLattice calldata", err)
		}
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
		Calldata:      "0x" + hex.EncodeToString(recoverData),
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
			accountAddr,
			big.NewInt(0),
			gasLim,
			cp.MaxFeePerGas,
			cp.MaxPriorityFeePerGas,
			recoverData,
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
		execGas = 2_500_000
	}
	ethTx, rawBytes, sigHash, frameErr := BuildAndSignFrameTx(FrameTxBuildRequest{
		ChainID: cp.ChainID,
		Nonce:   cp.Nonce,
		Sender:  *sponsorAuth,
		Calls: []SenderCallSpec{
			{
				Target: &accountAddr,
				Value:  big.NewInt(0),
				Data:   recoverData,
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

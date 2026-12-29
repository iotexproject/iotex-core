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
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-address/address"
	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
)

type upgradeFlags struct {
	ecdsaKey          string
	ecdsaKeyfile      string
	ecdsaAccount      string
	ecdsaPasswordFile string

	keyfile               string
	passwordFile          string
	primaryKeyfile        string
	primaryPasswordFile   string
	secondaryKeyfile      string
	secondaryPasswordFile string
	lockHybrid            bool

	singleton            string
	allowCustomSingleton bool
	deadlineBlock        uint64
	deadlineBlocks       uint64
	expiry               uint64
	ttl                  time.Duration

	payer  externalPayerFlags
	common commonTxFlags
}

func newUpgradeCmd(opts cmdOptions, getEndpoint func() string) *cobra.Command {
	var f upgradeFlags

	cmd := &cobra.Command{
		Use:   "upgrade (--ecdsa-key <key> | --ecdsa-account <acct>) (--keyfile <kf> | --primary-keyfile <kf1> --secondary-keyfile <kf2>)",
		Short: config.TranslateInLang(_upgradeCmdShorts, config.UILanguage),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			if len(args) != 0 {
				return handleCmdError(cmd, output.NewError(output.FlagError, fmt.Sprintf("upgrade accepts 0 positional arguments, got %d", len(args)), nil))
			}
			return handleCmdError(cmd, runUpgrade(cmd, opts, getEndpoint(), f))
		},
	}

	cmd.Flags().StringVar(&f.ecdsaKey, "ecdsa-key", "", "EOA ECDSA Web3 keystore JSON or 32-byte hex key file to upgrade and permanently lock")
	cmd.Flags().StringVar(&f.ecdsaKeyfile, "ecdsa-keyfile", "", "alias of --ecdsa-key")
	cmd.Flags().StringVar(&f.ecdsaAccount, "ecdsa-account", "", "EOA ECDSA account in local ioctl wallet keystore (0x..., io1..., or alias)")
	cmd.Flags().StringVar(&f.ecdsaPasswordFile, "ecdsa-password-file", "", "password file for EOA ECDSA keystore")

	cmd.Flags().StringVar(&f.keyfile, "keyfile", "", "path to target single-key ioctl pqkey JSON keyfile")
	cmd.Flags().StringVar(&f.passwordFile, "password-file", "", "password file for --keyfile (or fallback for --primary-keyfile / --secondary-keyfile)")
	cmd.Flags().StringVar(&f.primaryKeyfile, "primary-keyfile", "", "path to target 2-of-2 hybrid primary lattice (ML-DSA-65/87) keyfile")
	cmd.Flags().StringVar(&f.primaryPasswordFile, "primary-password-file", "", "password file for --primary-keyfile")
	cmd.Flags().StringVar(&f.secondaryKeyfile, "secondary-keyfile", "", "path to target 2-of-2 hybrid secondary Core Hash Anchor (SLH-DSA-SHA2-192s) keyfile")
	cmd.Flags().StringVar(&f.secondaryPasswordFile, "secondary-password-file", "", "password file for --secondary-keyfile")
	cmd.Flags().BoolVar(&f.lockHybrid, "lock-hybrid", false, "permanently lock 2-of-2 hybrid policy (isHybridRequired = true)")

	cmd.Flags().StringVar(&f.singleton, "singleton", CanonicalSingletonAddr.Hex(), "IoTeXPQAccount singleton implementation address for permanent 0xef0101 delegation")
	cmd.Flags().BoolVar(&f.allowCustomSingleton, "allow-custom-singleton", false, "allow delegating to a non-canonical IoTeXPQAccount singleton implementation")
	cmd.Flags().Uint64Var(&f.deadlineBlock, "deadline-block", 0, "explicit PoP deadline block height (required with --offline)")
	cmd.Flags().Uint64Var(&f.deadlineBlocks, "deadline-blocks", defaultDeadlineBlocks, "number of blocks ahead of current head for PoP deadline when online")
	cmd.Flags().Uint64Var(&f.expiry, "expiry", 0, "optional EIP-8141 FrameTxExpiryVerifier unix timestamp deadline")
	cmd.Flags().DurationVar(&f.ttl, "ttl", 0, "optional relative transaction expiry duration added to latest block timestamp (e.g. 10m)")

	registerExternalPayerFlags(cmd, &f.payer)
	registerCommonTxFlags(cmd, &f.common)
	return cmd
}

func resolveExpiryUnix(offline bool, explicitExpiry uint64, ttl time.Duration, latestTimestamp uint64) (uint64, error) {
	if explicitExpiry > 0 && ttl > 0 {
		return 0, output.NewError(output.FlagError, "specify only one of --expiry or --ttl", nil)
	}
	if ttl < 0 {
		return 0, output.NewError(output.ValidationError, "--ttl must be non-negative", nil)
	}
	if ttl > 0 {
		if offline {
			return 0, output.NewError(output.FlagError, "use explicit --expiry <unix-seconds> with --offline instead of --ttl", nil)
		}
		sec := uint64(ttl / time.Second)
		if sec == 0 {
			sec = 1
		}
		return latestTimestamp + sec, nil
	}
	return explicitExpiry, nil
}

func runUpgrade(cmd *cobra.Command, opts cmdOptions, endpointFlag string, f upgradeFlags) error {
	if !common.IsHexAddress(f.singleton) {
		return output.NewError(output.AddressError, fmt.Sprintf("invalid --singleton address %q", f.singleton), nil)
	}
	singletonAddr := common.HexToAddress(f.singleton)
	if singletonAddr == (common.Address{}) {
		return output.NewError(output.ValidationError, "--singleton address must be non-zero", nil)
	}
	if singletonAddr != CanonicalSingletonAddr && !f.allowCustomSingleton {
		return output.NewError(
			output.ValidationError,
			fmt.Sprintf("refusing permanent 0xef0101 lock to non-canonical singleton %s without --allow-custom-singleton", singletonAddr.Hex()),
			nil,
		)
	}

	ecdsaPath := f.ecdsaKey
	if ecdsaPath != "" && f.ecdsaKeyfile != "" && ecdsaPath != f.ecdsaKeyfile {
		return output.NewError(output.FlagError, "conflicting --ecdsa-key and --ecdsa-keyfile", nil)
	}
	if ecdsaPath == "" {
		ecdsaPath = f.ecdsaKeyfile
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
		return output.NewError(output.FlagError, "--lock-hybrid is only valid for 2-of-2 hybrid upgrades", nil)
	}
	if isHybrid && (f.primaryKeyfile == "" || f.secondaryKeyfile == "") {
		return output.NewError(output.FlagError, "both --primary-keyfile and --secondary-keyfile are required for 2-of-2 hybrid upgrades", nil)
	}
	if f.common.offline && f.deadlineBlock == 0 {
		return output.NewError(output.FlagError, "--deadline-block is required in --offline mode", nil)
	}

	eoaKey, eoaAddr, err := loadECDSAPrivateKey(ecdsaPath, f.ecdsaAccount, f.ecdsaPasswordFile, "EOA", cmd.ErrOrStderr(), opts.promptFn)
	if err != nil {
		return err
	}
	defer wipeECDSAPrivateKey(eoaKey)

	eoaIo, err := address.FromBytes(eoaAddr.Bytes())
	if err != nil {
		return output.NewError(output.AddressError, "failed to convert EOA address", err)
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

		// Preflight 1: confirm EOA has empty code (codeless SET_DELEGATE requires empty code).
		eoaCode, codeErr := client.GetCode(ctx, eoaAddr)
		if codeErr != nil {
			return output.NewError(output.NetworkError, "failed to query EOA code via eth_getCode", codeErr)
		}
		if len(eoaCode) > 0 {
			switch {
			case types.IsEIP7851Delegation(eoaCode):
				target := common.BytesToAddress(eoaCode[3:23])
				return output.NewError(
					output.ValidationError,
					fmt.Sprintf("account %s is already permanently locked (0xef0101 -> %s)", eoaAddr.Hex(), target.Hex()),
					nil,
				)
			case types.IsEIP7702Delegation(eoaCode):
				target := common.BytesToAddress(eoaCode[3:23])
				return output.NewError(
					output.ValidationError,
					fmt.Sprintf("account %s currently has mutable EIP-7702 delegation (0xef0100 -> %s); clear delegation to empty code before running codeless SET_DELEGATE upgrade", eoaAddr.Hex(), target.Hex()),
					nil,
				)
			default:
				return output.NewError(
					output.ValidationError,
					fmt.Sprintf("account %s is a deployed smart contract (%d bytes), not a codeless EOA", eoaAddr.Hex(), len(eoaCode)),
					nil,
				)
			}
		}

		// Preflight 2: confirm singleton implementation is deployed and matches canonical runtime codehash.
		singletonCode, sCodeErr := client.GetCode(ctx, singletonAddr)
		if sCodeErr != nil {
			return output.NewError(output.NetworkError, "failed to query singleton code via eth_getCode", sCodeErr)
		}
		if len(singletonCode) == 0 || types.IsEIP7702Delegation(singletonCode) || types.IsEIP7851Delegation(singletonCode) {
			return output.NewError(
				output.ValidationError,
				fmt.Sprintf("singleton %s does not contain deployed contract bytecode", singletonAddr.Hex()),
				nil,
			)
		}
		if !f.allowCustomSingleton {
			gotCodeHash := crypto.Keccak256Hash(singletonCode)
			if gotCodeHash != CanonicalSingletonRuntimeCodeHsh {
				return output.NewError(
					output.ValidationError,
					fmt.Sprintf("singleton %s runtime codehash %s does not match canonical IIP-64 singleton codehash %s",
						singletonAddr.Hex(), gotCodeHash.Hex(), CanonicalSingletonRuntimeCodeHsh.Hex()),
					nil,
				)
			}
		}
	}

	cp, err := resolveChainParams(
		ctx, cmd, client, f.common,
		eoaAddr,
		true,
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

	acctABI := pq.IoTeXPQAccountABI()
	var (
		bundleHash   common.Hash
		initCalldata []byte
		opName       string
		defaultGas   uint64
	)

	if isSingle {
		opName = "upgrade_single"
		defaultGas = 2_000_000
		k, unlockErr := unlockPQKeyFile(f.keyfile, f.passwordFile, "", "target PQ key", cmd.ErrOrStderr(), opts.promptFn)
		if unlockErr != nil {
			return unlockErr
		}
		defer k.Close()

		pkHash := crypto.Keccak256Hash(k.PubBytes)
		bundleHash = SingleBundleHash(k.Spec.AlgID, pkHash)
		digest := InitDigest(cp.ChainID, eoaAddr, bundleHash, false, 0, deadline)
		popSig, sigErr := signAndVerify(opts.signFn, k.Spec, k.PrivBytes, k.PubBytes, digest.Bytes(), []byte(CtxInit))
		if sigErr != nil {
			return output.NewError(output.CryptoError, sigErr.Error(), nil)
		}
		initCalldata, err = acctABI.Pack("initializeSingle", k.Spec.AlgID, k.PubBytes, deadline, popSig)
		if err != nil {
			return output.NewError(output.SerializationError, "failed to pack initializeSingle calldata", err)
		}
	} else {
		opName = "upgrade_hybrid"
		defaultGas = 2_500_000
		k1, err1 := unlockPQKeyFile(f.primaryKeyfile, f.primaryPasswordFile, f.passwordFile, "target primary PQ key", cmd.ErrOrStderr(), opts.promptFn)
		if err1 != nil {
			return err1
		}
		defer k1.Close()
		if !IsHybridLatticeScheme(k1.Spec.AlgID) {
			return output.NewError(output.ValidationError, fmt.Sprintf("primary hybrid key must be ML-DSA-65 or ML-DSA-87, got %s", k1.Spec.Name), nil)
		}

		k2, err2 := unlockPQKeyFile(f.secondaryKeyfile, f.secondaryPasswordFile, f.passwordFile, "target secondary anchor PQ key", cmd.ErrOrStderr(), opts.promptFn)
		if err2 != nil {
			return err2
		}
		defer k2.Close()
		if !IsRotatableHashAnchor(k2.Spec.AlgID) {
			return output.NewError(output.ValidationError, fmt.Sprintf("secondary hybrid anchor must be SLH-DSA-SHA2-192s, got %s", k2.Spec.Name), nil)
		}

		pkHash1 := crypto.Keccak256Hash(k1.PubBytes)
		pkHash2 := crypto.Keccak256Hash(k2.PubBytes)
		bundleHash = BundleHash(k1.Spec.AlgID, pkHash1, k2.Spec.AlgID, pkHash2)
		digest := InitDigest(cp.ChainID, eoaAddr, bundleHash, f.lockHybrid, 0, deadline)

		pop1, sigErr1 := signAndVerify(opts.signFn, k1.Spec, k1.PrivBytes, k1.PubBytes, digest.Bytes(), []byte(CtxInit))
		if sigErr1 != nil {
			return output.NewError(output.CryptoError, sigErr1.Error(), nil)
		}
		pop2, sigErr2 := signAndVerify(opts.signFn, k2.Spec, k2.PrivBytes, k2.PubBytes, digest.Bytes(), []byte(CtxInit))
		if sigErr2 != nil {
			return output.NewError(output.CryptoError, sigErr2.Error(), nil)
		}
		initCalldata, err = acctABI.Pack(
			"initializeHybrid",
			k1.Spec.AlgID, k1.PubBytes,
			k2.Spec.AlgID, k2.PubBytes,
			f.lockHybrid, deadline,
			pop1, pop2,
		)
		if err != nil {
			return output.NewError(output.SerializationError, "failed to pack initializeHybrid calldata", err)
		}
	}

	execGas := f.common.execGas
	if execGas == 0 {
		execGas = defaultGas
	}
	setDelegateData := BuildSetDelegateCalldata(singletonAddr)

	ethTx, rawBytes, sigHash, frameErr := BuildAndSignFrameTx(FrameTxBuildRequest{
		ChainID: cp.ChainID,
		Nonce:   cp.Nonce,
		Sender: FrameAuthSpec{
			Addr:      eoaAddr,
			ECDSAKey:  eoaKey,
			Adapter:   cp.AdapterAddr,
			ProofGas:  f.common.proofGas,
			VerifyGas: f.common.verifyGas,
		},
		ExternalPayer: payerAuth,
		ExpiryUnix:    expiryUnix,
		AtomicCalls:   true,
		Calls: []SenderCallSpec{
			{
				Target: nil,
				Value:  big.NewInt(0),
				Data:   setDelegateData,
				Gas:    50_000,
			},
			{
				Target: nil,
				Value:  big.NewInt(0),
				Data:   initCalldata,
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

	payerHex := eoaAddr.Hex()
	if payerAuth != nil {
		payerHex = payerAuth.Addr.Hex()
	}
	zeroKeyNonce := uint64(0)
	res := &txSubmissionResult{
		Operation:     opName,
		ChainID:       cp.ChainID,
		Account:       eoaAddr.Hex(),
		IoAddress:     eoaIo.String(),
		TxType:        "0x06",
		TxHash:        ethTx.Hash().Hex(),
		SigHash:       sigHash.Hex(),
		Sender:        eoaAddr.Hex(),
		Payer:         payerHex,
		Nonce:         &cp.Nonce,
		KeyNonce:      &zeroKeyNonce,
		DeadlineBlock: &deadline,
		BundleHash:    bundleHash.Hex(),
		Target:        singletonAddr.Hex(),
		Calldata:      "0x" + hex.EncodeToString(initCalldata),
	}
	if expiryUnix > 0 {
		res.ExpiryUnix = &expiryUnix
	}
	return finalizeAndBroadcastOrPrint(ctx, cmd, opts, client, f.common, rawBytes, res)
}

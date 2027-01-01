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

	keys pqKeyBundleInput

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
	f.keys.enforceHybridRoles = true
	f.keys.roleLabel = "target upgrade"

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

	registerTargetKeyBundleFlags(cmd, &f.keys)
	cmd.Flags().BoolVar(&f.keys.lockHybrid, "lock-hybrid", false, "permanently lock 2-of-2 hybrid policy (isHybridRequired = true)")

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

func parseUpgradeSingletonFlag(singletonHex string, allowCustom bool) (common.Address, error) {
	if !common.IsHexAddress(singletonHex) {
		return common.Address{}, output.NewError(output.AddressError, fmt.Sprintf("invalid --singleton address %q", singletonHex), nil)
	}
	singletonAddr := common.HexToAddress(singletonHex)
	if singletonAddr == (common.Address{}) {
		return common.Address{}, output.NewError(output.ValidationError, "--singleton address must be non-zero", nil)
	}
	if singletonAddr != CanonicalSingletonAddr && !allowCustom {
		return common.Address{}, output.NewError(
			output.ValidationError,
			fmt.Sprintf("refusing permanent 0xef0101 lock to non-canonical singleton %s without --allow-custom-singleton", singletonAddr.Hex()),
			nil,
		)
	}
	return singletonAddr, nil
}

func preflightEOAUpgradeOnChain(ctx context.Context, client *rpcClient, eoaAddr, singletonAddr common.Address, allowCustom bool) error {
	eoaCode, err := client.GetCode(ctx, eoaAddr)
	if err != nil {
		return output.NewError(output.NetworkError, "failed to query EOA code via eth_getCode", err)
	}
	if len(eoaCode) > 0 {
		if types.IsEIP7851Delegation(eoaCode) {
			return output.NewError(output.ValidationError, fmt.Sprintf("account %s is already permanently locked (0xef0101 -> %s)", eoaAddr.Hex(), common.BytesToAddress(eoaCode[3:23]).Hex()), nil)
		}
		if types.IsEIP7702Delegation(eoaCode) {
			return output.NewError(output.ValidationError, fmt.Sprintf("account %s has mutable EIP-7702 delegation (0xef0100 -> %s); clear delegation to empty code first", eoaAddr.Hex(), common.BytesToAddress(eoaCode[3:23]).Hex()), nil)
		}
		return output.NewError(output.ValidationError, fmt.Sprintf("account %s is a deployed smart contract (%d bytes), not a codeless EOA", eoaAddr.Hex(), len(eoaCode)), nil)
	}

	singletonCode, err := client.GetCode(ctx, singletonAddr)
	if err != nil {
		return output.NewError(output.NetworkError, "failed to query singleton code via eth_getCode", err)
	}
	if len(singletonCode) == 0 || types.IsEIP7702Delegation(singletonCode) || types.IsEIP7851Delegation(singletonCode) {
		return output.NewError(output.ValidationError, fmt.Sprintf("singleton %s does not contain deployed contract bytecode", singletonAddr.Hex()), nil)
	}
	if !allowCustom {
		if gotHash := crypto.Keccak256Hash(singletonCode); gotHash != CanonicalSingletonRuntimeCodeHsh {
			return output.NewError(
				output.ValidationError,
				fmt.Sprintf("singleton %s runtime codehash %s does not match canonical IIP-64 singleton codehash %s",
					singletonAddr.Hex(), gotHash.Hex(), CanonicalSingletonRuntimeCodeHsh.Hex()),
				nil,
			)
		}
	}
	return nil
}

func buildAccountInitCalldata(
	signFn pqSignFunc,
	keys []*unlockedPQKey,
	isHybrid, lockHybrid bool,
	eoaAddr common.Address,
	chainID, deadline uint64,
) (bundleHash common.Hash, calldata []byte, opName string, defaultGas uint64, err error) {
	acctABI := pq.IoTeXPQAccountABI()
	bundleHash = computeBundleHashForKeys(keys)
	digest := InitDigest(chainID, eoaAddr, bundleHash, isHybrid && lockHybrid, 0, deadline)
	pops, sigErr := signDigestWithKeys(signFn, keys, digest, CtxInit)
	if sigErr != nil {
		return common.Hash{}, nil, "", 0, sigErr
	}
	if !isHybrid {
		opName = "upgrade_single"
		defaultGas = 2_000_000
		calldata, err = acctABI.Pack("initializeSingle", keys[0].Spec.AlgID, keys[0].PubBytes, deadline, pops[0])
	} else {
		opName = "upgrade_hybrid"
		defaultGas = 2_500_000
		calldata, err = acctABI.Pack(
			"initializeHybrid",
			keys[0].Spec.AlgID, keys[0].PubBytes,
			keys[1].Spec.AlgID, keys[1].PubBytes,
			lockHybrid, deadline,
			pops[0], pops[1],
		)
	}
	if err != nil {
		return common.Hash{}, nil, "", 0, output.NewError(output.SerializationError, "failed to pack IoTeXPQAccount initialize calldata", err)
	}
	return bundleHash, calldata, opName, defaultGas, nil
}

func runUpgrade(cmd *cobra.Command, opts cmdOptions, endpointFlag string, f upgradeFlags) error {
	singletonAddr, err := parseUpgradeSingletonFlag(f.singleton, f.allowCustomSingleton)
	if err != nil {
		return err
	}
	ecdsaPath, err := coalesceNonConflictingFlag(f.ecdsaKey, f.ecdsaKeyfile, "--ecdsa-key / --ecdsa-keyfile")
	if err != nil {
		return err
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

	keys, isHybrid, cleanupKeys, err := unlockPQKeyBundle(f.keys, cmd.ErrOrStderr(), opts.promptFn)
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
		if err := preflightEOAUpgradeOnChain(ctx, client, eoaAddr, singletonAddr, f.allowCustomSingleton); err != nil {
			return err
		}
	}

	cp, err := resolveChainParams(ctx, cmd, client, chainParamsQuery{
		flags:         f.common,
		senderAddr:    eoaAddr,
		needNonce:     true,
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

	payerAuth, cleanupPayer, err := unlockExternalPayer(f.payer, cp.AdapterAddr, f.common.proofGas, f.common.verifyGas, cmd.ErrOrStderr(), opts.promptFn)
	if err != nil {
		return err
	}
	defer cleanupPayer()

	bundleHash, initCalldata, opName, defaultGas, err := buildAccountInitCalldata(
		opts.signFn, keys, isHybrid, f.keys.lockHybrid, eoaAddr, cp.ChainID, deadline,
	)
	if err != nil {
		return err
	}
	execGas := f.common.execGas
	if execGas == 0 {
		execGas = defaultGas
	}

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
			{Target: nil, Value: big.NewInt(0), Data: BuildSetDelegateCalldata(singletonAddr), Gas: 50_000},
			{Target: nil, Value: big.NewInt(0), Data: initCalldata, Gas: execGas},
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

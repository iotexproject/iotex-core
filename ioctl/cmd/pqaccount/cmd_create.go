// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqaccount

import (
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-address/address"
	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
)

type createFlags struct {
	keys           pqKeyBundleInput
	salt           string
	factory        string
	initCodeHash   string
	deadlineBlock  uint64
	deadlineBlocks uint64
	sponsor        sponsorFlags
	common         commonTxFlags
}

func newCreateCmd(opts cmdOptions, getEndpoint func() string) *cobra.Command {
	var f createFlags
	f.keys.enforceHybridRoles = true
	f.keys.roleLabel = "new account"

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

	registerTargetKeyBundleFlags(cmd, &f.keys)
	cmd.Flags().BoolVar(&f.keys.lockHybrid, "lock-hybrid", false, "permanently lock 2-of-2 hybrid policy (isHybridRequired = true)")
	cmd.Flags().StringVar(&f.salt, "salt", "0x0000000000000000000000000000000000000000000000000000000000000000", "32-byte user salt (0x hex or decimal uint256)")
	cmd.Flags().StringVar(&f.factory, "factory", CanonicalFactoryAddr.Hex(), "IoTeXPQAccountFactory contract address")
	cmd.Flags().StringVar(&f.initCodeHash, "init-code-hash", CanonicalAccountInitCodeHash.Hex(), "pinned IoTeXPQAccount factory accountInitCodeHash")
	cmd.Flags().Uint64Var(&f.deadlineBlock, "deadline-block", 0, "explicit PoP deadline block height (required with --offline)")
	cmd.Flags().Uint64Var(&f.deadlineBlocks, "deadline-blocks", defaultDeadlineBlocks, "number of blocks ahead of current head for PoP deadline when online")

	registerSponsorFlags(cmd, &f.sponsor, 3_500_000)
	registerCommonTxFlags(cmd, &f.common)
	return cmd
}

func buildFactoryDeployCalldata(
	signFn pqSignFunc,
	keys []*unlockedPQKey,
	isHybrid, lockHybrid bool,
	factoryAddr common.Address,
	initCodeHash, userSalt common.Hash,
	chainID, deadline uint64,
) (predictedAddr common.Address, bundleHash common.Hash, calldata []byte, opName string, err error) {
	factoryABI := pq.IoTeXPQAccountFactoryABI()
	bundleHash = computeBundleHashForKeys(keys)

	var fSalt common.Hash
	if !isHybrid {
		opName = "create_single"
		fSalt = SingleFactorySalt(keys[0].Spec.AlgID, crypto.Keccak256Hash(keys[0].PubBytes), userSalt)
	} else {
		opName = "create_hybrid"
		fSalt = HybridFactorySalt(
			keys[0].Spec.AlgID, crypto.Keccak256Hash(keys[0].PubBytes),
			keys[1].Spec.AlgID, crypto.Keccak256Hash(keys[1].PubBytes),
			lockHybrid, userSalt,
		)
	}
	predictedAddr = PredictCreate2Address(factoryAddr, fSalt, initCodeHash)
	digest := InitDigest(chainID, predictedAddr, bundleHash, isHybrid && lockHybrid, 0, deadline)
	pops, sigErr := signDigestWithKeys(signFn, keys, digest, CtxInit)
	if sigErr != nil {
		return common.Address{}, common.Hash{}, nil, "", sigErr
	}

	if !isHybrid {
		calldata, err = factoryABI.Pack("deploySingle", keys[0].Spec.AlgID, keys[0].PubBytes, deadline, pops[0], userSalt)
	} else {
		calldata, err = factoryABI.Pack(
			"deployHybrid",
			keys[0].Spec.AlgID, keys[0].PubBytes,
			keys[1].Spec.AlgID, keys[1].PubBytes,
			lockHybrid, deadline,
			pops[0], pops[1],
			userSalt,
		)
	}
	if err != nil {
		return common.Address{}, common.Hash{}, nil, "", output.NewError(output.SerializationError, "failed to pack factory deploy calldata", err)
	}
	return predictedAddr, bundleHash, calldata, opName, nil
}

func runCreate(cmd *cobra.Command, opts cmdOptions, endpointFlag string, f createFlags) error {
	factoryAddr, initCodeHash, userSalt, err := parseFactoryAndSalt(f.factory, f.initCodeHash, f.salt)
	if err != nil {
		return err
	}
	keys, isHybrid, cleanupKeys, err := unlockPQKeyBundle(f.keys, cmd.ErrOrStderr(), opts.promptFn)
	if err != nil {
		return err
	}
	defer cleanupKeys()

	sec, cleanupSponsor, err := prepareSponsoredExecution(cmd, opts, endpointFlag, f.sponsor, f.common, f.deadlineBlock, f.deadlineBlocks)
	if err != nil {
		return err
	}
	defer cleanupSponsor()

	predictedAddr, bundleHash, factoryData, opName, err := buildFactoryDeployCalldata(
		opts.signFn, keys, isHybrid, f.keys.lockHybrid,
		factoryAddr, initCodeHash, userSalt,
		sec.chainParams.ChainID, sec.deadline,
	)
	if err != nil {
		return err
	}
	predIo, err := address.FromBytes(predictedAddr.Bytes())
	if err != nil {
		return output.NewError(output.AddressError, "failed to convert predicted address", err)
	}

	zeroNonce := uint64(0)
	res := &txSubmissionResult{
		Operation:     opName,
		ChainID:       sec.chainParams.ChainID,
		Account:       predictedAddr.Hex(),
		IoAddress:     predIo.String(),
		KeyNonce:      &zeroNonce,
		DeadlineBlock: &sec.deadline,
		BundleHash:    bundleHash.Hex(),
	}
	return submitSponsoredCall(cmd, opts, sec, f.sponsor, f.common, factoryAddr, factoryData, 5_000_000, res)
}

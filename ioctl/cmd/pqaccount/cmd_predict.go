// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqaccount

import (
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-address/address"
	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
)

type predictResult struct {
	Mode                string `json:"mode"`
	PredictedAddress    string `json:"predicted_address"`
	IoAddress           string `json:"io_address"`
	FactoryAddress      string `json:"factory_address"`
	AccountInitCodeHash string `json:"account_init_code_hash"`
	UserSalt            string `json:"user_salt"`
	FactorySalt         string `json:"factory_salt"`
	BundleHash          string `json:"bundle_hash"`
	IsHybrid            bool   `json:"is_hybrid"`
	IsHybridRequired    bool   `json:"is_hybrid_required"`
	PrimaryAlgID        string `json:"primary_alg_id"`
	PrimaryScheme       string `json:"primary_scheme"`
	PrimaryPubKeyHash   string `json:"primary_pubkey_hash"`
	PrimaryKeyHash      string `json:"primary_key_hash"`
	SecondaryAlgID      string `json:"secondary_alg_id,omitempty"`
	SecondaryScheme     string `json:"secondary_scheme,omitempty"`
	SecondaryPubKeyHash string `json:"secondary_pubkey_hash,omitempty"`
	SecondaryKeyHash    string `json:"secondary_key_hash,omitempty"`
}

func (m *predictResult) String() string {
	if output.Format != "" {
		return output.FormatString(output.Result, m)
	}
	lines := []string{
		fmt.Sprintf("Predicted IoTeXPQAccount (%s)", m.Mode),
		fmt.Sprintf("  Predicted Address:    %s", m.PredictedAddress),
		fmt.Sprintf("  IoTeX Address:        %s", m.IoAddress),
		fmt.Sprintf("  Factory Address:      %s", m.FactoryAddress),
		fmt.Sprintf("  Account InitCodeHash: %s", m.AccountInitCodeHash),
		fmt.Sprintf("  User Salt:            %s", m.UserSalt),
		fmt.Sprintf("  Factory CREATE2 Salt: %s", m.FactorySalt),
		fmt.Sprintf("  Primary Scheme:       %s (%s)", m.PrimaryScheme, m.PrimaryAlgID),
		fmt.Sprintf("  Primary PubKeyHash:   %s", m.PrimaryPubKeyHash),
		fmt.Sprintf("  Primary KeyHash:      %s", m.PrimaryKeyHash),
	}
	if m.IsHybrid {
		lines = append(lines,
			fmt.Sprintf("  Secondary Scheme:     %s (%s)", m.SecondaryScheme, m.SecondaryAlgID),
			fmt.Sprintf("  Secondary PubKeyHash: %s", m.SecondaryPubKeyHash),
			fmt.Sprintf("  Secondary KeyHash:    %s", m.SecondaryKeyHash),
			fmt.Sprintf("  Hybrid Policy Locked: %t", m.IsHybridRequired),
		)
	}
	lines = append(lines, fmt.Sprintf("  Bundle Hash:          %s", m.BundleHash))
	return strings.Join(lines, "\n")
}

type predictFlags struct {
	keyfile             string
	pubkeyFile          string
	pubkeyHex           string
	scheme              string
	alg                 string
	primaryKeyfile      string
	primaryPubkeyFile   string
	primaryPubkeyHex    string
	primaryScheme       string
	secondaryKeyfile    string
	secondaryPubkeyFile string
	secondaryPubkeyHex  string
	secondaryScheme     string
	lockHybrid          bool
	salt                string
	factory             string
	initCodeHash        string
}

func newPredictCmd(_ cmdOptions) *cobra.Command {
	var f predictFlags

	cmd := &cobra.Command{
		Use:   "predict (--keyfile <kf> | --pubkey-file <pk> --scheme <alg> | --primary-keyfile <kf1> --secondary-keyfile <kf2>) [--salt <bytes32>]",
		Short: config.TranslateInLang(_predictCmdShorts, config.UILanguage),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			if len(args) != 0 {
				return handleCmdError(cmd, output.NewError(output.FlagError, fmt.Sprintf("predict accepts 0 positional arguments, got %d", len(args)), nil))
			}
			return handleCmdError(cmd, runPredict(cmd, f))
		},
	}

	cmd.Flags().StringVar(&f.keyfile, "keyfile", "", "path to single-key ioctl pqkey JSON keyfile")
	cmd.Flags().StringVar(&f.pubkeyFile, "pubkey-file", "", "path to single-key raw or hex public key file (requires --scheme)")
	cmd.Flags().StringVar(&f.pubkeyHex, "pubkey", "", "hex-encoded single-key public key (requires --scheme)")
	cmd.Flags().StringVar(&f.scheme, "scheme", "", "IIP-64 scheme name or hex algID for --pubkey-file / --pubkey")
	cmd.Flags().StringVar(&f.alg, "alg", "", "alias of --scheme")

	cmd.Flags().StringVar(&f.primaryKeyfile, "primary-keyfile", "", "path to 2-of-2 hybrid primary lattice (ML-DSA-65/87) keyfile")
	cmd.Flags().StringVar(&f.primaryPubkeyFile, "primary-pubkey-file", "", "path to 2-of-2 hybrid primary public key file")
	cmd.Flags().StringVar(&f.primaryPubkeyHex, "primary-pubkey", "", "hex-encoded 2-of-2 hybrid primary public key")
	cmd.Flags().StringVar(&f.primaryScheme, "primary-scheme", "", "scheme name for --primary-pubkey-file / --primary-pubkey")

	cmd.Flags().StringVar(&f.secondaryKeyfile, "secondary-keyfile", "", "path to 2-of-2 hybrid secondary Core Hash Anchor (SLH-DSA-SHA2-192s) keyfile")
	cmd.Flags().StringVar(&f.secondaryPubkeyFile, "secondary-pubkey-file", "", "path to 2-of-2 hybrid secondary public key file")
	cmd.Flags().StringVar(&f.secondaryPubkeyHex, "secondary-pubkey", "", "hex-encoded 2-of-2 hybrid secondary public key")
	cmd.Flags().StringVar(&f.secondaryScheme, "secondary-scheme", "", "scheme name for --secondary-pubkey-file / --secondary-pubkey")

	cmd.Flags().BoolVar(&f.lockHybrid, "lock-hybrid", false, "permanently lock 2-of-2 hybrid policy (isHybridRequired = true)")
	cmd.Flags().StringVar(&f.salt, "salt", "0x0000000000000000000000000000000000000000000000000000000000000000", "32-byte user salt (0x hex or decimal uint256)")
	cmd.Flags().StringVar(&f.factory, "factory", CanonicalFactoryAddr.Hex(), "IoTeXPQAccountFactory contract address")
	cmd.Flags().StringVar(&f.initCodeHash, "init-code-hash", CanonicalAccountInitCodeHash.Hex(), "pinned IoTeXPQAccount factory accountInitCodeHash")

	return cmd
}

func runPredict(cmd *cobra.Command, f predictFlags) error {
	if !common.IsHexAddress(f.factory) {
		return output.NewError(output.AddressError, fmt.Sprintf("invalid --factory address %q", f.factory), nil)
	}
	factoryAddr := common.HexToAddress(f.factory)

	initHashBytes, err := decodeHexBytes(f.initCodeHash)
	if err != nil || len(initHashBytes) != common.HashLength {
		return output.NewError(output.ValidationError, fmt.Sprintf("invalid --init-code-hash %q (expected 32-byte hex)", f.initCodeHash), err)
	}
	initCodeHash := common.BytesToHash(initHashBytes)

	userSalt, err := ParseUserSalt(f.salt)
	if err != nil {
		return output.NewError(output.ValidationError, err.Error(), nil)
	}

	hasSingle := f.keyfile != "" || f.pubkeyFile != "" || f.pubkeyHex != ""
	hasHybrid := f.primaryKeyfile != "" || f.primaryPubkeyFile != "" || f.primaryPubkeyHex != "" ||
		f.secondaryKeyfile != "" || f.secondaryPubkeyFile != "" || f.secondaryPubkeyHex != ""

	if hasSingle && hasHybrid {
		return output.NewError(output.FlagError, "cannot mix single-key flags (--keyfile/--pubkey-file) with hybrid flags (--primary-*/--secondary-*)", nil)
	}
	if !hasSingle && !hasHybrid {
		return output.NewError(output.FlagError, "specify either single-key (--keyfile or --pubkey-file + --scheme) or 2-of-2 hybrid (--primary-keyfile + --secondary-keyfile)", nil)
	}

	if hasSingle {
		if f.lockHybrid {
			return output.NewError(output.FlagError, "--lock-hybrid is only valid for 2-of-2 hybrid accounts", nil)
		}
		schemeName := f.scheme
		if cmd.Flags().Changed("alg") {
			if cmd.Flags().Changed("scheme") && !strings.EqualFold(f.scheme, f.alg) {
				return output.NewError(output.FlagError, "--scheme and --alg do not match", nil)
			}
			schemeName = f.alg
		}
		spec, pubBytes, keyErr := resolvePublicKeyInput(f.keyfile, f.pubkeyFile, f.pubkeyHex, schemeName)
		if keyErr != nil {
			return keyErr
		}
		pkHash := crypto.Keccak256Hash(pubBytes)
		kHash := KeyHashFromPubKeyHash(spec.AlgID, pkHash)
		bHash := SingleBundleHash(spec.AlgID, pkHash)
		fSalt := SingleFactorySalt(spec.AlgID, pkHash, userSalt)
		predAddr := PredictCreate2Address(factoryAddr, fSalt, initCodeHash)
		ioAddr, addrErr := address.FromBytes(predAddr.Bytes())
		if addrErr != nil {
			return output.NewError(output.AddressError, "failed to convert predicted address", addrErr)
		}
		return writeFormattedOutput(cmd.OutOrStdout(), &predictResult{
			Mode:                "single",
			PredictedAddress:    predAddr.Hex(),
			IoAddress:           ioAddr.String(),
			FactoryAddress:      factoryAddr.Hex(),
			AccountInitCodeHash: initCodeHash.Hex(),
			UserSalt:            userSalt.Hex(),
			FactorySalt:         fSalt.Hex(),
			BundleHash:          bHash.Hex(),
			IsHybrid:            false,
			IsHybridRequired:    false,
			PrimaryAlgID:        spec.AlgIDHex(),
			PrimaryScheme:       spec.Name,
			PrimaryPubKeyHash:   pkHash.Hex(),
			PrimaryKeyHash:      kHash.Hex(),
		})
	}

	primSpec, primPub, err := resolvePublicKeyInput(f.primaryKeyfile, f.primaryPubkeyFile, f.primaryPubkeyHex, f.primaryScheme)
	if err != nil {
		return err
	}
	if !IsHybridLatticeScheme(primSpec.AlgID) {
		return output.NewError(
			output.ValidationError,
			fmt.Sprintf("primary hybrid key must be ML-DSA-65 (0x0002) or ML-DSA-87 (0x0003), got %s (%s)", primSpec.Name, primSpec.AlgIDHex()),
			nil,
		)
	}

	secSpec, secPub, err := resolvePublicKeyInput(f.secondaryKeyfile, f.secondaryPubkeyFile, f.secondaryPubkeyHex, f.secondaryScheme)
	if err != nil {
		return err
	}
	if !IsRotatableHashAnchor(secSpec.AlgID) {
		return output.NewError(
			output.ValidationError,
			fmt.Sprintf("secondary hybrid anchor must be SLH-DSA-SHA2-192s (0x0012), got %s (%s)", secSpec.Name, secSpec.AlgIDHex()),
			nil,
		)
	}

	pkHash1 := crypto.Keccak256Hash(primPub)
	pkHash2 := crypto.Keccak256Hash(secPub)
	kHash1 := KeyHashFromPubKeyHash(primSpec.AlgID, pkHash1)
	kHash2 := KeyHashFromPubKeyHash(secSpec.AlgID, pkHash2)
	bHash := BundleHash(primSpec.AlgID, pkHash1, secSpec.AlgID, pkHash2)
	fSalt := HybridFactorySalt(primSpec.AlgID, pkHash1, secSpec.AlgID, pkHash2, f.lockHybrid, userSalt)
	predAddr := PredictCreate2Address(factoryAddr, fSalt, initCodeHash)
	ioAddr, addrErr := address.FromBytes(predAddr.Bytes())
	if addrErr != nil {
		return output.NewError(output.AddressError, "failed to convert predicted address", addrErr)
	}

	return writeFormattedOutput(cmd.OutOrStdout(), &predictResult{
		Mode:                "hybrid",
		PredictedAddress:    predAddr.Hex(),
		IoAddress:           ioAddr.String(),
		FactoryAddress:      factoryAddr.Hex(),
		AccountInitCodeHash: initCodeHash.Hex(),
		UserSalt:            userSalt.Hex(),
		FactorySalt:         fSalt.Hex(),
		BundleHash:          bHash.Hex(),
		IsHybrid:            true,
		IsHybridRequired:    f.lockHybrid,
		PrimaryAlgID:        primSpec.AlgIDHex(),
		PrimaryScheme:       primSpec.Name,
		PrimaryPubKeyHash:   pkHash1.Hex(),
		PrimaryKeyHash:      kHash1.Hex(),
		SecondaryAlgID:      secSpec.AlgIDHex(),
		SecondaryScheme:     secSpec.Name,
		SecondaryPubKeyHash: pkHash2.Hex(),
		SecondaryKeyHash:    kHash2.Hex(),
	})
}

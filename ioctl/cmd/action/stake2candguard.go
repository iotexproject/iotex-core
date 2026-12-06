// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/iotexproject/iotex-address/address"
	"github.com/spf13/cobra"

	candguardpkg "github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/ioctl/candguard"
	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/bc"
	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
)

var (
	_stake2CandGuardCmdShorts = map[config.Language]string{
		config.English: "Quantum-safe candidate guard & consensus keys (IIP-66)",
		config.Chinese: "抗量子候选人守护与共识密钥管理（IIP-66）",
	}
	_stake2CandGuardCmdLongs = map[config.Language]string{
		config.English: `Quantum-safe candidate guard & consensus keys (IIP-66).

Manage cold SLH-DSA-SHA2-192s Root and ConsensusSubRoot keys, generate
XMSS-SHA2_16_192 validator consensus subtrees and certificates, bind candidate
guards, and execute root-authorized validator lifecycle operations online or
via air-gapped offline JSON request files.`,
		config.Chinese: `抗量子候选人守护与共识密钥管理（IIP-66）。`,
	}
)

var _stake2CandGuardCmd = &cobra.Command{
	Use:   "candguard",
	Short: config.TranslateInLang(_stake2CandGuardCmdShorts, config.UILanguage),
	Long:  config.TranslateInLang(_stake2CandGuardCmdLongs, config.UILanguage),
}

func init() {
	_stake2CandGuardCmd.AddCommand(
		newCandGuardKeygenCmd(),
		newCandGuardGenSubtreeCmd(),
		newCandGuardBindCmd(),
		newCandGuardPublishCertCmd(),
		newCandGuardSetSubRootCmd(),
		newCandGuardRotateRootCmd(),
		newCandGuardUpdateProfileCmd(),
		newCandGuardSetRoutingCmd(),
		newCandGuardDeactivateCmd(),
		newCandGuardActivateSelfStakeCmd(),
		newCandGuardSignCmd(),
		newCandGuardSubmitCmd(),
		newCandGuardInspectCmd(),
	)
}

type candGuardCommonOpts struct {
	candidateID    string
	rootKeyFile    string
	rootPKHex      string
	subRootKeyFile string
	subRootPKHex   string
	newRootKeyFile string
	newRootPKHex   string
	sponsor        string
	deadline       uint64
	deadlineBlocks uint64
	outFile        string
	offlineFile    string
}

func (o *candGuardCommonOpts) outputPath() string {
	if o.outFile != "" {
		return o.outFile
	}
	return o.offlineFile
}

func registerCandGuardOpFlags(cmd *cobra.Command, o *candGuardCommonOpts, requireCand bool) {
	RegisterWriteCommand(cmd)
	f := cmd.Flags()
	f.StringVar(&o.candidateID, "candidate-id", "", "candidate ID (io1..., 0x..., or candidate name)")
	if requireCand {
		_ = cmd.MarkFlagRequired("candidate-id")
	}
	f.StringVar(&o.rootKeyFile, "root-key", "", "path to cold root SLH-DSA secret key (.sk)")
	f.StringVar(&o.sponsor, "sponsor", "", "optional sponsor address/alias allowed to submit the op")
	f.Uint64Var(&o.deadlineBlocks, "deadline-blocks", _defaultDeadlineBlocks, "deadline in blocks after tip")
	f.Uint64Var(&o.deadline, "deadline", 0, "absolute deadline block height")
	f.StringVar(&o.outFile, "out", "", "write offline JSON request to FILE instead of broadcasting")
	f.StringVar(&o.offlineFile, "offline", "", "alias for --out: write offline JSON request to FILE")
}

func newCandGuardKeygenCmd() *cobra.Command {
	var (
		outDir string
		force  bool
	)
	cmd := &cobra.Command{
		Use:   "keygen --out-dir DIR [--force]",
		Short: "Generate cold SLH-DSA-SHA2-192s Root and ConsensusSubRoot keypairs (0600 perms)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			meta, err := candguard.GenerateOperatorKeys(outDir, force)
			if err != nil {
				return output.PrintError(output.NewError(output.CryptoError, "failed to generate operator keys", err))
			}
			if output.Format != "" {
				printGuardResult("", meta)
				return nil
			}
			raw, err := json.MarshalIndent(meta, "", "  ")
			if err != nil {
				return output.PrintError(err)
			}
			fmt.Println(string(raw))
			return nil
		},
	}
	cmd.Flags().StringVar(&outDir, "out-dir", "", "directory to write root.{sk,pk}, subroot.{sk,pk}, and keygen-meta.json")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite existing key files in --out-dir")
	_ = cmd.MarkFlagRequired("out-dir")
	return cmd
}

func newCandGuardGenSubtreeCmd() *cobra.Command {
	var (
		candIDStr    string
		subRootPath  string
		rootPKStr    string
		signerRole   string
		generation   uint64
		seq          uint64
		startEpoch   uint64
		expiresEpoch uint64
		chainID      uint32
		genesisHex   string
		outPath      string
		certOutPath  string
	)
	cmd := &cobra.Command{
		Use:   "gen-subtree --candidate-id ID --subroot-key FILE --generation G --seq S --start-epoch E1 --expires-epoch E2 --out BUNDLE_JSON",
		Short: "Generate XMSS-SHA2_16_192 subtree, sign SubtreeCert, and write validator-qcon-bundle.json (0600)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			err := func() error {
				cid, _, err := candguard.ParseCandidateID(candIDStr)
				if err != nil {
					return output.NewError(output.AddressError, "invalid --candidate-id", err)
				}
				sk, _, err := candguard.LoadPrivateKey(subRootPath)
				if err != nil {
					return output.NewError(output.ReadFileError, "failed to load --subroot-key", err)
				}
				var role uint8 = qcon.SignerRoleSubroot
				switch strings.ToLower(strings.TrimSpace(signerRole)) {
				case "", "subroot":
					role = qcon.SignerRoleSubroot
				case "root":
					role = qcon.SignerRoleRoot
				default:
					return output.NewError(output.FlagError, fmt.Sprintf("invalid --signer-role %q", signerRole), nil)
				}
				var rootPKBytes []byte
				if rootPKStr != "" {
					pk, err := candguard.LoadPublicKey(rootPKStr)
					if err != nil {
						return output.NewError(output.InputError, "invalid --root-pk", err)
					}
					rootPKBytes = pk.Bytes()
				}
				if !cmd.Flags().Changed("chain-id") {
					meta, err := bc.GetChainMeta()
					if err != nil {
						return output.NewError(0, "failed to get chain meta (or pass --chain-id)", err)
					}
					chainID = meta.GetChainID()
				}
				var genesisHash [32]byte
				if genesisHex != "" {
					genesisHash, err = candguard.ParseHash32(genesisHex)
					if err != nil {
						return output.NewError(output.InputError, "invalid --genesis-hash", err)
					}
				} else {
					genesisHash, err = bc.GetGenesisHash()
					if err != nil {
						return output.NewError(0, "failed to get genesis hash (or pass --genesis-hash)", err)
					}
				}
				bundle, certBytes, err := candguard.GenerateSubtreeBundle(candguard.SubtreeGenParams{
					CandidateID:  cid,
					SubRootKey:   sk,
					RootPubKey:   rootPKBytes,
					SignerRole:   role,
					Generation:   generation,
					Seq:          seq,
					StartEpoch:   startEpoch,
					ExpiresEpoch: expiresEpoch,
					ChainID:      chainID,
					GenesisHash:  genesisHash,
				})
				if err != nil {
					return output.NewError(output.CryptoError, "failed to generate subtree bundle", err)
				}
				if err := candguard.WriteSubtreeOutputs(outPath, certOutPath, bundle, certBytes); err != nil {
					return output.NewError(output.WriteFileError, "failed to write subtree outputs", err)
				}
				summary := map[string]any{
					"bundleFile":   outPath,
					"candidateId":  bundle.CandidateID,
					"generation":   bundle.Generation,
					"subtreeSeq":   bundle.SubtreeSeq,
					"startEpoch":   bundle.StartEpoch,
					"expiresEpoch": bundle.ExpiresEpoch,
					"certId":       bundle.CertID,
					"xmssPubKey":   bundle.XMSSPubKeyHex,
				}
				printGuardResult(fmt.Sprintf("Wrote validator QCon bundle %s (certID %s, epochs %d..%d, seq %d)",
					outPath, bundle.CertID, bundle.StartEpoch, bundle.ExpiresEpoch, bundle.SubtreeSeq), summary)
				return nil
			}()
			return output.PrintError(err)
		},
	}
	f := cmd.Flags()
	f.StringVar(&candIDStr, "candidate-id", "", "candidate ID (io1... or 0x...)")
	f.StringVar(&subRootPath, "subroot-key", "", "path to consensus subroot SLH-DSA secret key (.sk)")
	f.StringVar(&rootPKStr, "root-pk", "", "optional root public key hex or path (when --signer-role root)")
	f.StringVar(&signerRole, "signer-role", "subroot", "signing key role: subroot or root")
	f.Uint64Var(&generation, "generation", 1, "candidate guard generation")
	f.Uint64Var(&seq, "seq", 1, "monotonically increasing subtree sequence number")
	f.Uint64Var(&startEpoch, "start-epoch", 0, "first valid epoch")
	f.Uint64Var(&expiresEpoch, "expires-epoch", 0, "last valid epoch (inclusive; expires-epoch - start-epoch < 8)")
	f.Uint32Var(&chainID, "chain-id", 0, "chain ID (queried from endpoint if omitted)")
	f.StringVar(&genesisHex, "genesis-hash", "", "genesis block hash hex (queried from endpoint if omitted)")
	f.StringVar(&outPath, "out", "", "output path for validator-qcon-bundle.json (written with 0600 perms)")
	f.StringVar(&certOutPath, "cert-out", "", "optional output path for standalone subtree.cert (default: <out-dir>/subtree.cert)")
	for _, req := range []string{"candidate-id", "subroot-key", "seq", "start-epoch", "expires-epoch", "out"} {
		_ = cmd.MarkFlagRequired(req)
	}
	return cmd
}

func newCandGuardBindCmd() *cobra.Command {
	o := &candGuardCommonOpts{}
	var lockRouting bool
	cmd := &cobra.Command{
		Use:   "bind --candidate-id ID [--root-key FILE | --root-pk HEX] [--subroot-key FILE | --subroot-pk HEX] [--lock-routing] [--offline FILE]",
		Short: "Bind a cold SLH-DSA Root and optional ConsensusSubRoot guard to a candidate",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return output.PrintError(runCandGuardBind(cmd, o, lockRouting))
		},
	}
	RegisterWriteCommand(cmd)
	f := cmd.Flags()
	f.StringVar(&o.candidateID, "candidate-id", "", "candidate ID (io1..., 0x..., or candidate name)")
	f.StringVar(&o.rootKeyFile, "root-key", "", "path to cold root SLH-DSA secret key (.sk)")
	f.StringVar(&o.rootPKHex, "root-pk", "", "root SLH-DSA public key hex/file (when preparing unsigned --offline)")
	f.StringVar(&o.subRootKeyFile, "subroot-key", "", "optional path to consensus subroot SLH-DSA secret key (.sk)")
	f.StringVar(&o.subRootPKHex, "subroot-pk", "", "optional subroot SLH-DSA public key hex/file (for unsigned --offline)")
	f.BoolVar(&lockRouting, "lock-routing", false, "lock candidate reward routing at bind height")
	f.StringVar(&o.outFile, "out", "", "write bind request JSON to FILE instead of broadcasting")
	f.StringVar(&o.offlineFile, "offline", "", "alias for --out: write bind request JSON to FILE")
	_ = cmd.MarkFlagRequired("candidate-id")
	return cmd
}

func runCandGuardBind(cmd *cobra.Command, o *candGuardCommonOpts, lockRouting bool) error {
	offlineOut := o.outputPath()
	if offlineOut == "" && o.rootKeyFile == "" {
		return output.NewError(output.FlagError, "--root-key is required for online bind (or pass --offline FILE)", nil)
	}
	var rootSK, subSK *signer.PrivateKey
	var rootPK, subPK *pqcrypto.PublicKey
	var err error
	if o.rootKeyFile != "" {
		if rootSK, _, err = candguard.LoadPrivateKey(o.rootKeyFile); err != nil {
			return output.NewError(output.ReadFileError, "failed to load --root-key", err)
		}
		rootPK = rootSK.PublicKey()
	} else if o.rootPKHex != "" {
		if rootPK, err = candguard.LoadPublicKey(o.rootPKHex); err != nil {
			return output.NewError(output.InputError, "invalid --root-pk", err)
		}
	}
	if o.subRootKeyFile != "" {
		if subSK, _, err = candguard.LoadPrivateKey(o.subRootKeyFile); err != nil {
			return output.NewError(output.ReadFileError, "failed to load --subroot-key", err)
		}
		subPK = subSK.PublicKey()
	} else if o.subRootPKHex != "" {
		if subPK, err = candguard.LoadPublicKey(o.subRootPKHex); err != nil {
			return output.NewError(output.InputError, "invalid --subroot-pk", err)
		}
	}

	s, err := loadCandidateChainState(o.candidateID)
	if err != nil {
		return err
	}
	req, err := candguard.NewBindRequest(s, rootPK, subPK, lockRouting)
	if err != nil {
		return output.NewError(output.ValidationError, "failed to prepare bind request", err)
	}
	if rootSK != nil || subSK != nil {
		if err := candguard.SignRequest(req, rootSK, nil, subSK); err != nil {
			return output.NewError(output.CryptoError, "failed to sign bind request", err)
		}
	}
	if offlineOut != "" {
		if err := candguard.WriteRequestFile(offlineOut, req); err != nil {
			return output.NewError(output.WriteFileError, "failed to write bind request", err)
		}
		printGuardResult(fmt.Sprintf("Wrote candidate guard bind request to %s (complete=%v)", offlineOut, req.Complete()), map[string]any{
			"file":     offlineOut,
			"complete": req.Complete(),
		})
		return nil
	}
	return submitCandGuardRequest(cmd, req, false)
}

func newCandGuardPublishCertCmd() *cobra.Command {
	o := &candGuardCommonOpts{}
	var (
		bundlePath string
		certPath   string
	)
	cmd := &cobra.Command{
		Use:   "publish-cert [--candidate-id ID] (--bundle BUNDLE_JSON | --cert FILE_OR_HEX) [--root-key FILE]",
		Short: "Publish a signed XMSS SubtreeCert on-chain via GuardedCandidateOp",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return output.PrintError(func() error {
				if (bundlePath == "") == (certPath == "") {
					return output.NewError(output.FlagError, "specify exactly one of --bundle or --cert", nil)
				}
				var certBytes []byte
				var err error
				if bundlePath != "" {
					b, err := candguard.ReadValidatorBundle(bundlePath)
					if err != nil {
						return output.NewError(output.ReadFileError, "failed to read --bundle", err)
					}
					if o.candidateID == "" {
						o.candidateID = b.CandidateID
					}
					certBytes, err = candguard.LoadCertBytes(b.CertHex)
					if err != nil {
						return output.NewError(output.ValidationError, "invalid certHex in bundle", err)
					}
				} else {
					certBytes, err = candguard.LoadCertBytes(certPath)
					if err != nil {
						return output.NewError(output.ReadFileError, "failed to load --cert", err)
					}
				}
				if o.candidateID == "" {
					return output.NewError(output.FlagError, "--candidate-id is required", nil)
				}
				return runCandGuardOp(cmd, o, func(*candguard.ChainState) (*candguardpkg.GuardedCandidateOp, error) {
					return &candguardpkg.GuardedCandidateOp{
						Op:          candguardpkg.OpPublishSubtreeCert,
						SubtreeCert: certBytes,
					}, nil
				}, nil, nil)
			}())
		},
	}
	registerCandGuardOpFlags(cmd, o, false)
	cmd.Flags().StringVar(&bundlePath, "bundle", "", "path to validator-qcon-bundle.json")
	cmd.Flags().StringVar(&certPath, "cert", "", "path to subtree.cert file or hex string")
	return cmd
}

func newCandGuardSetSubRootCmd() *cobra.Command {
	o := &candGuardCommonOpts{}
	var (
		newSubKey   string
		newSubPK    string
		clearSub    bool
		minSeqFloor uint64
	)
	cmd := &cobra.Command{
		Use:   "set-subroot --candidate-id ID [--root-key FILE] (--new-subroot-key FILE | --new-subroot-pk HEX | --clear) [--min-seq-floor N]",
		Short: "Set, rotate, or clear the candidate's ConsensusSubRoot key",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return output.PrintError(func() error {
				modes := 0
				for _, m := range []bool{newSubKey != "", newSubPK != "", clearSub} {
					if m {
						modes++
					}
				}
				if modes != 1 {
					return output.NewError(output.FlagError, "specify exactly one of --new-subroot-key, --new-subroot-pk, or --clear", nil)
				}
				var subSK *signer.PrivateKey
				var subPKBytes []byte
				var alg pqcrypto.AlgID
				if !clearSub {
					if newSubKey != "" {
						var err error
						subSK, _, err = candguard.LoadPrivateKey(newSubKey)
						if err != nil {
							return output.NewError(output.ReadFileError, "failed to load --new-subroot-key", err)
						}
						alg = subSK.PublicKey().Alg()
						subPKBytes = subSK.PublicKey().Bytes()
					} else {
						pk, err := candguard.LoadPublicKey(newSubPK)
						if err != nil {
							return output.NewError(output.InputError, "invalid --new-subroot-pk", err)
						}
						alg = pk.Alg()
						subPKBytes = pk.Bytes()
					}
				}
				return runCandGuardOp(cmd, o, func(s *candguard.ChainState) (*candguardpkg.GuardedCandidateOp, error) {
					floor := minSeqFloor
					if !cmd.Flags().Changed("min-seq-floor") && s.Guard != nil {
						floor = s.Guard.MinSubtreeSeqFloor
					}
					return &candguardpkg.GuardedCandidateOp{
						Op:                 candguardpkg.OpSetConsensusSubRoot,
						SubRootAlgID:       alg,
						ConsensusSubRootPK: subPKBytes,
						MinSubtreeSeqFloor: floor,
					}, nil
				}, nil, subSK)
			}())
		},
	}
	registerCandGuardOpFlags(cmd, o, true)
	cmd.Flags().StringVar(&newSubKey, "new-subroot-key", "", "path to incoming consensus subroot secret key (.sk)")
	cmd.Flags().StringVar(&newSubPK, "new-subroot-pk", "", "incoming consensus subroot public key hex/file (for offline accept)")
	cmd.Flags().BoolVar(&clearSub, "clear", false, "clear the consensus subroot key")
	cmd.Flags().Uint64Var(&minSeqFloor, "min-seq-floor", 0, "new minimum subtree sequence floor (must be >= current floor)")
	return cmd
}

func newCandGuardRotateRootCmd() *cobra.Command {
	o := &candGuardCommonOpts{}
	cmd := &cobra.Command{
		Use:   "rotate-root --candidate-id ID [--root-key OLD_SK] (--new-root-key NEW_SK | --new-root-pk HEX)",
		Short: "Rotate the candidate's cold Root SLH-DSA key (clears ConsensusSubRootPK)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return output.PrintError(func() error {
				if (o.newRootKeyFile == "") == (o.newRootPKHex == "") {
					return output.NewError(output.FlagError, "specify exactly one of --new-root-key or --new-root-pk", nil)
				}
				var newRootSK *signer.PrivateKey
				var newRootPK *pqcrypto.PublicKey
				var err error
				if o.newRootKeyFile != "" {
					newRootSK, _, err = candguard.LoadPrivateKey(o.newRootKeyFile)
					if err != nil {
						return output.NewError(output.ReadFileError, "failed to load --new-root-key", err)
					}
					newRootPK = newRootSK.PublicKey()
				} else {
					newRootPK, err = candguard.LoadPublicKey(o.newRootPKHex)
					if err != nil {
						return output.NewError(output.InputError, "invalid --new-root-pk", err)
					}
				}
				return runCandGuardOp(cmd, o, func(*candguard.ChainState) (*candguardpkg.GuardedCandidateOp, error) {
					return &candguardpkg.GuardedCandidateOp{
						Op: candguardpkg.OpRotateRoot,
						NewRootGuard: &candguardpkg.NewRootGuard{
							RootAlgID:  newRootPK.Alg(),
							RootPubKey: newRootPK.Bytes(),
						},
					}, nil
				}, newRootSK, nil)
			}())
		},
	}
	registerCandGuardOpFlags(cmd, o, true)
	cmd.Flags().StringVar(&o.newRootKeyFile, "new-root-key", "", "path to incoming root SLH-DSA secret key (.sk)")
	cmd.Flags().StringVar(&o.newRootPKHex, "new-root-pk", "", "incoming root public key hex/file (for offline accept)")
	return cmd
}

func newCandGuardUpdateProfileCmd() *cobra.Command {
	o := &candGuardCommonOpts{}
	var (
		name      string
		opAddr    string
		rewAddr   string
		blsPubHex string
		blsPopHex string
	)
	cmd := &cobra.Command{
		Use:   "update-profile --candidate-id ID [--root-key FILE] [--name NAME] [--operator ADDR] [--reward ADDR] [--bls-pubkey HEX --bls-pop HEX]",
		Short: "Update candidate profile via cold root authorization",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return output.PrintError(runCandGuardOp(cmd, o, func(*candguard.ChainState) (*candguardpkg.GuardedCandidateOp, error) {
				op := &candguardpkg.GuardedCandidateOp{
					Op:   candguardpkg.OpUpdateProfile,
					Name: name,
				}
				if opAddr != "" {
					a, err := resolveAddress("operator", opAddr)
					if err != nil {
						return nil, err
					}
					op.OperatorAddress = a.Bytes()
				}
				if rewAddr != "" {
					a, err := resolveAddress("reward", rewAddr)
					if err != nil {
						return nil, err
					}
					op.RewardAddress = a.Bytes()
				}
				if blsPubHex != "" {
					pk, err := hex.DecodeString(util.TrimHexPrefix(blsPubHex))
					if err != nil {
						return nil, output.NewError(output.InputError, "invalid --bls-pubkey hex", err)
					}
					op.BLSPubKey = pk
				}
				if blsPopHex != "" {
					pop, err := hex.DecodeString(util.TrimHexPrefix(blsPopHex))
					if err != nil {
						return nil, output.NewError(output.InputError, "invalid --bls-pop hex", err)
					}
					op.BLSPop = pop
				}
				return op, nil
			}, nil, nil))
		},
	}
	registerCandGuardOpFlags(cmd, o, true)
	f := cmd.Flags()
	f.StringVar(&name, "name", "", "new candidate name")
	f.StringVar(&opAddr, "operator", "", "new operator address or alias")
	f.StringVar(&rewAddr, "reward", "", "new reward address or alias")
	f.StringVar(&blsPubHex, "bls-pubkey", "", "new BLS public key hex (pre-QConPure only)")
	f.StringVar(&blsPopHex, "bls-pop", "", "BLS proof-of-possession hex")
	return cmd
}

func newCandGuardSetRoutingCmd() *cobra.Command {
	o := &candGuardCommonOpts{}
	var (
		rewAddr           string
		blockBps          uint32
		epochBps          uint32
		autoDeposit       bool
		autoDepositBucket uint64
	)
	cmd := &cobra.Command{
		Use:   "set-routing --candidate-id ID [--root-key FILE] --reward ADDR --block-bps N --epoch-bps N [--auto-deposit --auto-deposit-bucket IDX]",
		Short: "Lock or update candidate reward routing via cold root authorization",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return output.PrintError(runCandGuardOp(cmd, o, func(*candguard.ChainState) (*candguardpkg.GuardedCandidateOp, error) {
				a, err := resolveAddress("reward", rewAddr)
				if err != nil {
					return nil, err
				}
				if blockBps > 10000 || epochBps > 10000 {
					return nil, output.NewError(output.FlagError, "commission bps must be in 0..10000", nil)
				}
				if autoDeposit && autoDepositBucket == 0 {
					return nil, output.NewError(output.FlagError, "--auto-deposit requires --auto-deposit-bucket > 0", nil)
				}
				return &candguardpkg.GuardedCandidateOp{
					Op: candguardpkg.OpSetRewardRouting,
					RewardRouting: &candguardpkg.RewardRouting{
						RewardAddress:          a.Bytes(),
						BlockCommissionBps:     blockBps,
						EpochCommissionBps:     epochBps,
						AutoDeposit:            autoDeposit,
						AutoDepositBucketIndex: autoDepositBucket,
					},
				}, nil
			}, nil, nil))
		},
	}
	registerCandGuardOpFlags(cmd, o, true)
	f := cmd.Flags()
	f.StringVar(&rewAddr, "reward", "", "reward address or alias")
	f.Uint32Var(&blockBps, "block-bps", 10000, "block reward commission basis points (0..10000)")
	f.Uint32Var(&epochBps, "epoch-bps", 10000, "epoch reward commission basis points (0..10000)")
	f.BoolVar(&autoDeposit, "auto-deposit", false, "enable reward auto-deposit")
	f.Uint64Var(&autoDepositBucket, "auto-deposit-bucket", 0, "auto-deposit bucket index")
	_ = cmd.MarkFlagRequired("reward")
	return cmd
}

func newCandGuardDeactivateCmd() *cobra.Command {
	o := &candGuardCommonOpts{}
	var deactOp string
	cmd := &cobra.Command{
		Use:   "deactivate --candidate-id ID [--root-key FILE] --op request|confirm",
		Short: "Request or confirm candidate deactivation via cold root authorization",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return output.PrintError(runCandGuardOp(cmd, o, func(*candguard.ChainState) (*candguardpkg.GuardedCandidateOp, error) {
				var code uint32
				switch strings.ToLower(strings.TrimSpace(deactOp)) {
				case "request", "0":
					code = 0
				case "confirm", "1":
					code = 1
				default:
					return nil, output.NewError(output.FlagError, "--op must be request or confirm", nil)
				}
				return &candguardpkg.GuardedCandidateOp{
					Op:           candguardpkg.OpDeactivate,
					DeactivateOp: code,
				}, nil
			}, nil, nil))
		},
	}
	registerCandGuardOpFlags(cmd, o, true)
	cmd.Flags().StringVar(&deactOp, "op", "request", "deactivation step: request or confirm")
	return cmd
}

func newCandGuardActivateSelfStakeCmd() *cobra.Command {
	o := &candGuardCommonOpts{}
	var bucketIdx uint64
	cmd := &cobra.Command{
		Use:   "activate-selfstake --candidate-id ID [--root-key FILE] --bucket-index IDX",
		Short: "Activate a self-stake bucket for a guarded candidate via cold root authorization",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return output.PrintError(runCandGuardOp(cmd, o, func(*candguard.ChainState) (*candguardpkg.GuardedCandidateOp, error) {
				return &candguardpkg.GuardedCandidateOp{
					Op:                   candguardpkg.OpActivateSelfStake,
					SelfStakeBucketIndex: bucketIdx,
				}, nil
			}, nil, nil))
		},
	}
	registerCandGuardOpFlags(cmd, o, true)
	cmd.Flags().Uint64Var(&bucketIdx, "bucket-index", 0, "native bucket index to activate as self-stake")
	_ = cmd.MarkFlagRequired("bucket-index")
	return cmd
}

func newCandGuardSignCmd() *cobra.Command {
	o := &candGuardCommonOpts{}
	cmd := &cobra.Command{
		Use:   "sign FILE [--root-key FILE] [--new-root-key FILE] [--subroot-key FILE] [--out FILE]",
		Short: "Sign an offline candidate guard JSON request file",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			return output.PrintError(func() error {
				req, err := candguard.ReadRequestFile(args[0])
				if err != nil {
					return output.NewError(output.ReadFileError, "failed to read request file", err)
				}
				var rootSK, newRootSK, subSK *signer.PrivateKey
				if o.rootKeyFile != "" {
					if rootSK, _, err = candguard.LoadPrivateKey(o.rootKeyFile); err != nil {
						return output.NewError(output.ReadFileError, "failed to load --root-key", err)
					}
				}
				if o.newRootKeyFile != "" {
					if newRootSK, _, err = candguard.LoadPrivateKey(o.newRootKeyFile); err != nil {
						return output.NewError(output.ReadFileError, "failed to load --new-root-key", err)
					}
				}
				if o.subRootKeyFile != "" {
					if subSK, _, err = candguard.LoadPrivateKey(o.subRootKeyFile); err != nil {
						return output.NewError(output.ReadFileError, "failed to load --subroot-key", err)
					}
				}
				if rootSK == nil && newRootSK == nil && subSK == nil {
					return output.NewError(output.FlagError, "specify at least one of --root-key, --new-root-key, or --subroot-key", nil)
				}
				if err := candguard.SignRequest(req, rootSK, newRootSK, subSK); err != nil {
					return output.NewError(output.CryptoError, "failed to sign request", err)
				}
				if req.Complete() {
					if err := candguard.VerifyRequest(req); err != nil {
						return output.NewError(output.CryptoError, "signed request verification failed", err)
					}
				}
				out := o.outputPath()
				if out == "" {
					out = args[0]
				}
				if err := candguard.WriteRequestFile(out, req); err != nil {
					return output.NewError(output.WriteFileError, "failed to write signed request", err)
				}
				printGuardResult(fmt.Sprintf("Wrote %s (complete=%v)", out, req.Complete()), map[string]any{
					"file":     out,
					"complete": req.Complete(),
				})
				return nil
			}())
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.rootKeyFile, "root-key", "", "path to current root SLH-DSA secret key (.sk)")
	f.StringVar(&o.newRootKeyFile, "new-root-key", "", "path to incoming root SLH-DSA secret key (.sk)")
	f.StringVar(&o.subRootKeyFile, "subroot-key", "", "path to consensus subroot SLH-DSA secret key (.sk)")
	f.StringVar(&o.outFile, "out", "", "output file (default: overwrite input)")
	return cmd
}

func newCandGuardSubmitCmd() *cobra.Command {
	var skipChecks bool
	cmd := &cobra.Command{
		Use:   "submit FILE" + _guardWriteFlags,
		Short: "Verify and submit a signed candidate guard JSON request file",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			return output.PrintError(func() error {
				req, err := candguard.ReadRequestFile(args[0])
				if err != nil {
					return output.NewError(output.ReadFileError, "failed to read request file", err)
				}
				return submitCandGuardRequest(cmd, req, skipChecks)
			}())
		},
	}
	RegisterWriteCommand(cmd)
	cmd.Flags().BoolVar(&skipChecks, "skip-checks", false, "skip chain pre-checks")
	_ = cmd.Flags().MarkHidden("skip-checks")
	return cmd
}

func newCandGuardInspectCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "inspect FILE",
		Short: "Display and verify a candidate guard JSON request file",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			return output.PrintError(func() error {
				req, err := candguard.ReadRequestFile(args[0])
				if err != nil {
					return output.NewError(output.ReadFileError, "failed to read request file", err)
				}
				var verifyErr string
				if req.Complete() {
					if err := candguard.VerifyRequest(req); err != nil {
						verifyErr = err.Error()
					}
				}
				out := req.Summary()
				if req.Complete() {
					if verifyErr == "" {
						out += "\nstatus: complete and verified"
					} else {
						out += "\nstatus: INVALID SIGNATURE: " + verifyErr
					}
				} else {
					out += "\nstatus: incomplete (awaiting signatures)"
				}
				printGuardResult(out, map[string]any{
					"summary":  req.Summary(),
					"complete": req.Complete(),
					"error":    verifyErr,
				})
				if verifyErr != "" {
					return errors.New(verifyErr)
				}
				return nil
			}())
		},
	}
	return cmd
}

func candGuardDeadline(cmd *cobra.Command, o *candGuardCommonOpts, tipHeight uint64, offline bool) (uint64, error) {
	abs := cmd.Flags().Changed("deadline")
	rel := cmd.Flags().Changed("deadline-blocks")
	window := candguardpkg.MaxDeadlineWindow
	if abs && rel {
		return 0, output.NewError(output.FlagError, "specify --deadline or --deadline-blocks, not both", nil)
	}
	if abs {
		if o.deadline <= tipHeight {
			return 0, output.NewError(output.FlagError, fmt.Sprintf("--deadline %d must be > tip %d", o.deadline, tipHeight), nil)
		}
		if o.deadline-tipHeight > window {
			return 0, output.NewError(output.FlagError, fmt.Sprintf("--deadline %d exceeds max window %d after tip %d", o.deadline, window, tipHeight), nil)
		}
		return o.deadline, nil
	}
	blocks := o.deadlineBlocks
	if !rel {
		blocks = _defaultDeadlineBlocks
		if offline {
			blocks = _defaultOfflineDeadlineBlocks
		}
	}
	if blocks == 0 || blocks > window {
		return 0, output.NewError(output.FlagError, fmt.Sprintf("--deadline-blocks must be in 1..%d", window), nil)
	}
	return tipHeight + blocks, nil
}

func runCandGuardOp(
	cmd *cobra.Command,
	o *candGuardCommonOpts,
	buildOp func(*candguard.ChainState) (*candguardpkg.GuardedCandidateOp, error),
	newRootSK, subRootSK *signer.PrivateKey,
) error {
	offlineOut := o.outputPath()
	if offlineOut == "" && o.rootKeyFile == "" {
		return output.NewError(output.FlagError, "--root-key is required for online ops (or pass --offline FILE)", nil)
	}
	var rootSK *signer.PrivateKey
	if o.rootKeyFile != "" {
		var err error
		if rootSK, _, err = candguard.LoadPrivateKey(o.rootKeyFile); err != nil {
			return output.NewError(output.ReadFileError, "failed to load --root-key", err)
		}
	}
	s, err := loadCandidateChainState(o.candidateID)
	if err != nil {
		return err
	}
	op, err := buildOp(s)
	if err != nil {
		return err
	}
	if o.sponsor != "" {
		sp, err := resolveAddress("sponsor", o.sponsor)
		if err != nil {
			return err
		}
		op.Sponsor = sp.Bytes()
	}
	deadline, err := candGuardDeadline(cmd, o, s.Height, offlineOut != "")
	if err != nil {
		return err
	}
	op.Deadline = deadline

	req, err := candguard.NewOpRequest(s, op)
	if err != nil {
		return output.NewError(output.ValidationError, "failed to prepare op request", err)
	}
	if rootSK != nil || newRootSK != nil || subRootSK != nil {
		if err := candguard.SignRequest(req, rootSK, newRootSK, subRootSK); err != nil {
			return output.NewError(output.CryptoError, "failed to sign op request", err)
		}
	}
	if offlineOut != "" {
		if err := candguard.WriteRequestFile(offlineOut, req); err != nil {
			return output.NewError(output.WriteFileError, "failed to write offline request", err)
		}
		printGuardResult(fmt.Sprintf("Wrote candidate guard op request to %s (complete=%v)", offlineOut, req.Complete()), map[string]any{
			"file":     offlineOut,
			"complete": req.Complete(),
		})
		return nil
	}
	return submitCandGuardRequest(cmd, req, false)
}

func loadCandidateChainState(query string) (*candguard.ChainState, error) {
	meta, err := bc.GetChainMeta()
	if err != nil {
		return nil, output.NewError(0, "failed to get chain meta", err)
	}
	gh, err := bc.GetGenesisHash()
	if err != nil {
		return nil, output.NewError(0, "failed to get genesis hash", err)
	}
	for attempt := 0; ; attempt++ {
		cand, h1, err := bc.GetCandidateByQuery(query, 0)
		if err != nil {
			return nil, err
		}
		idStr := cand.GetId()
		if idStr == "" {
			idStr = cand.GetOwnerAddress()
		}
		cid, _, err := candguard.ParseCandidateID(idStr)
		if err != nil {
			return nil, output.NewError(output.AddressError, "invalid candidate ID from chain", err)
		}
		owner, err := address.FromString(cand.GetOwnerAddress())
		if err != nil {
			return nil, output.NewError(output.AddressError, "invalid candidate owner from chain", err)
		}
		guardRec, h2, found, err := bc.GetCandidateGuard(idStr, 0)
		if err != nil {
			return nil, err
		}
		if h2 != 0 && h1 != h2 && attempt < 3 {
			continue
		}
		tipHeight := h1
		if h2 > tipHeight {
			tipHeight = h2
		}
		anchor, err := bc.GetBlockHash(tipHeight)
		if err != nil {
			return nil, output.NewError(0, fmt.Sprintf("failed to get hash of block %d", tipHeight), err)
		}
		var guard *candguardpkg.Guard
		if found && guardRec != nil {
			g := guardRec.Guard
			guard = &g
		}
		return &candguard.ChainState{
			ChainID:     meta.GetChainID(),
			GenesisHash: gh,
			Height:      tipHeight,
			HeightHash:  anchor,
			CandidateID: cid,
			Owner:       owner,
			Name:        cand.GetName(),
			Guard:       guard,
		}, nil
	}
}

func submitCandGuardRequest(cmd *cobra.Command, r *candguard.Request, skipChecks bool) error {
	if !r.Complete() {
		return output.NewError(output.ValidationError, "the request is missing required signatures", nil)
	}
	if err := candguard.VerifyRequest(r); err != nil {
		return output.NewError(output.ValidationError, "request signature verification failed", err)
	}
	payload, err := r.ActionPayload()
	if err != nil {
		return output.NewError(output.ValidationError, "invalid request payload", err)
	}
	sender, err := Signer()
	if err != nil {
		return output.NewError(output.AddressError, "failed to get signer address", err)
	}
	if !skipChecks {
		s, err := loadCandidateChainState(r.CandidateID)
		if err != nil {
			return err
		}
		if s.ChainID != r.ChainID || hex.EncodeToString(s.GenesisHash[:]) != r.GenesisHash {
			return output.NewError(output.ValidationError, "request chainID/genesisHash does not match endpoint", nil)
		}
		switch r.Kind {
		case candguard.KindBind:
			if s.Guard != nil && s.Guard.IsGuarded() {
				return output.NewError(output.ValidationError, "candidate is already guarded", nil)
			}
			if !util.AliasIsHdwalletKey(sender) && sender != s.Owner.String() {
				return output.NewError(output.ValidationError, fmt.Sprintf("bind must be sent by candidate owner %s, not %s", s.Owner, sender), nil)
			}
		case candguard.KindOp:
			if s.Guard == nil || !s.Guard.IsGuarded() {
				return output.NewError(output.ValidationError, "candidate is not guarded", nil)
			}
			op := r.OpAction().Guard()
			if s.Guard.Generation != op.Generation || s.Guard.Nonce != op.Nonce {
				return output.NewError(output.ValidationError, fmt.Sprintf("guard generation/nonce is %d/%d, request has %d/%d",
					s.Guard.Generation, s.Guard.Nonce, op.Generation, op.Nonce), nil)
			}
			if s.Height+1 > op.Deadline {
				return output.NewError(output.ValidationError, fmt.Sprintf("deadline %d has passed (tip %d)", op.Deadline, s.Height), nil)
			}
			ah, err := bc.GetBlockHash(op.AnchorHeight)
			if err != nil {
				return output.NewError(0, fmt.Sprintf("failed to verify anchor block %d", op.AnchorHeight), err)
			}
			if ah != op.AnchorHash {
				return output.NewError(output.ValidationError, "anchor hash mismatch", nil)
			}
			if len(op.Sponsor) > 0 {
				sp, _ := address.FromBytes(op.Sponsor)
				if !util.AliasIsHdwalletKey(sender) && sender != sp.String() {
					return output.NewError(output.ValidationError, fmt.Sprintf("op must be sent by bound sponsor %s, not %s", sp, sender), nil)
				}
			}
			if !bytes.Equal(s.Guard.RootPubKey, opPubKeyFromWire(r)) {
				return output.NewError(output.ValidationError, "candidate root public key changed since request was prepared", nil)
			}
		}
	}

	gasLimit, err := guardGasLimit(cmd, payload)
	if err != nil {
		return output.NewError(0, "failed to compute gas limit", err)
	}
	gasPriceRau, err := gasPriceInRau()
	if err != nil {
		return output.NewError(0, "failed to get gas price", err)
	}
	nonceVal, err := nonce(sender)
	if err != nil {
		return output.NewError(0, "failed to get nonce", err)
	}
	elp, err := r.BuildEnvelope(nonceVal, gasLimit, gasPriceRau)
	if err != nil {
		return output.NewError(output.ValidationError, "failed to build envelope", err)
	}
	resp, err := SendActionAndResponse(elp, sender)
	if err != nil || resp == nil {
		return err
	}
	return outputActionInfo(resp.ActionHash)
}

func opPubKeyFromWire(r *candguard.Request) []byte {
	if r == nil || r.CurGuard == nil {
		return nil
	}
	pk, err := candguard.LoadPublicKey(r.CurGuard.RootPubKey)
	if err != nil {
		return nil
	}
	return pk.Bytes()
}

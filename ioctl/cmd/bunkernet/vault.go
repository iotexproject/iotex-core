// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"fmt"

	"github.com/spf13/cobra"

	bncli "github.com/iotexproject/iotex-core/v2/ioctl/bunkernet"
	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/action"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	bn "github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
)

func newCreateVaultCmd() *cobra.Command {
	var (
		phase           string
		schemeIDRaw     string
		witnessMode     string
		bountyStr       string
		duration        uint64
		lockUntil       uint64
		currentBlock    uint64
		anchor          uint64
		pubkeyHex       string
		sigAHex         string
		sigBHex         string
		seedHex         string
		oracleRootHex   string
		corpusURI       string
		creatorOverride string
		offline         bool
		dryRun          bool
	)

	cmd := &cobra.Command{
		Use:   "create-vault",
		Short: "Reserve or create a BunkerNet bounty vault on BountyVaultRegistry (0x670002)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			isOffline := offline || dryRun

			sid, err := bncli.ParseSchemeID(schemeIDRaw)
			if err != nil {
				return output.PrintError(output.NewError(output.FlagError, err.Error(), nil))
			}

			var (
				client      bncli.Client
				closeClient = func() {}
			)
			if !isOffline {
				waitFlag, _ := cmd.Flags().GetBool("wait")
				client, closeClient, err = openClient(waitFlag)
				if err != nil {
					return output.PrintError(err)
				}
				defer closeClient()
			}

			creator, err := resolveCallerAddress(creatorOverride, isOffline, client)
			if err != nil {
				return output.PrintError(output.NewError(output.AddressError, err.Error(), nil))
			}

			bountyRau, err := bncli.ParseIOTXToRau(bountyStr)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --bounty", err))
			}
			pk, err := bncli.DecodeHex(pubkeyHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --pubkey", err))
			}
			sigA, err := bncli.DecodeHex(sigAHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --sig-a", err))
			}
			sigB, err := bncli.DecodeHex(sigBHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --sig-b", err))
			}
			seed, err := bncli.DecodeHex(seedHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --seed", err))
			}
			var oracleRoot [32]byte
			if oracleRootHex != "" {
				oracleRoot, err = bncli.DecodeHex32(oracleRootHex)
				if err != nil {
					return output.PrintError(output.NewError(output.ConvertError, "invalid --oracle-root", err))
				}
			}

			res, err := bncli.CreateVault(bncli.CreateVaultParams{
				Phase:            phase,
				SchemeID:         sid,
				WitnessMode:      witnessMode,
				Creator:          creator,
				BountyRau:        bountyRau,
				DurationBlocks:   duration,
				LockUntilBlock:   lockUntil,
				CurrentBlock:     currentBlock,
				AnchorBlock:      anchor,
				PubKey:           pk,
				SigA:             sigA,
				SigB:             sigB,
				Seed:             seed,
				OracleCorpusRoot: oracleRoot,
				CorpusURI:        corpusURI,
				Offline:          isOffline,
			}, client)
			if err != nil {
				return output.PrintError(output.NewError(output.ValidationError, err.Error(), nil))
			}
			printCmdResult(cmd, res)
			return nil
		},
	}

	action.RegisterWriteCommand(cmd)
	cmd.Flags().StringVar(&phase, "phase", "auto", "vault creation phase: auto, reserve, or create")
	cmd.Flags().StringVar(&schemeIDRaw, "scheme-id", "", "registered cipher scheme ID")
	cmd.Flags().StringVar(&witnessMode, "witness-mode", "forgery", "challenge mode: forgery, collision, second-preimage, or canonical-preimage")
	cmd.Flags().StringVar(&bountyStr, "bounty", "10000", "initial bounty principal in IOTX (minimum 10000)")
	cmd.Flags().Uint64Var(&duration, "duration", 0, fmt.Sprintf("lock duration in blocks (default %d for reserve, %d for create)", bncli.DefaultReserveDurationBlocks, bn.MinLockBlocks))
	cmd.Flags().Uint64Var(&lockUntil, "lock-until", 0, "explicit lockUntilBlock height (overrides --duration)")
	cmd.Flags().Uint64Var(&currentBlock, "current-block", 0, "current block height (used in --offline mode)")
	cmd.Flags().Uint64Var(&anchor, "anchor", 0, "reserved anchor block height for --phase create")
	cmd.Flags().StringVar(&pubkeyHex, "pubkey", "", "challenge public key hex (signature vaults)")
	cmd.Flags().StringVar(&sigAHex, "sig-a", "", "self-test signature A hex (create phase)")
	cmd.Flags().StringVar(&sigBHex, "sig-b", "", "self-test signature B hex (create phase)")
	cmd.Flags().StringVar(&seedHex, "seed", "", "seed input hex (hash vaults)")
	cmd.Flags().StringVar(&oracleRootHex, "oracle-root", "", "optional 32-byte oracle corpus root hex")
	cmd.Flags().StringVar(&corpusURI, "corpus-uri", "", "content-addressed artifact commitment (sha256:<64hex>)")
	cmd.Flags().StringVar(&creatorOverride, "creator", "", "creator address override (0x or io1) for offline ChallengeConfigHash")
	registerOfflineFlags(cmd, &offline, &dryRun)
	_ = cmd.MarkFlagRequired("scheme-id")

	return cmd
}

func newPoolCmd(side, short string) *cobra.Command {
	var (
		vaultID   uint64
		amountStr string
		offline   bool
		dryRun    bool
	)

	cmd := &cobra.Command{
		Use:   "back-" + side,
		Short: short,
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			isOffline := offline || dryRun

			amountRau, err := bncli.ParseIOTXToRau(amountStr)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --amount", err))
			}

			var (
				client      bncli.Client
				closeClient = func() {}
			)
			if !isOffline {
				waitFlag, _ := cmd.Flags().GetBool("wait")
				client, closeClient, err = openClient(waitFlag)
				if err != nil {
					return output.PrintError(err)
				}
				defer closeClient()
			}

			res, err := bncli.BackPool(vaultID, side, amountRau, isOffline, client)
			if err != nil {
				return output.PrintError(output.NewError(output.ValidationError, err.Error(), nil))
			}
			printCmdResult(cmd, res)
			return nil
		},
	}

	action.RegisterWriteCommand(cmd)
	cmd.Flags().Uint64Var(&vaultID, "vault-id", 0, "target bounty vault ID")
	cmd.Flags().StringVar(&amountStr, "amount", "", "stake amount in IOTX")
	registerOfflineFlags(cmd, &offline, &dryRun)
	_ = cmd.MarkFlagRequired("vault-id")
	_ = cmd.MarkFlagRequired("amount")
	return cmd
}

func newBackShieldCmd() *cobra.Command {
	return newPoolCmd("shield", "Stake IOTX into a vault's Shield (defender) pool on 0x670002")
}

func newBackSwordCmd() *cobra.Command {
	return newPoolCmd("sword", "Stake IOTX into a vault's Sword (challenger) pool on 0x670002")
}

func newCommitBreakCmd() *cobra.Command {
	var (
		vaultID            uint64
		proofHex           string
		collisionAHex      string
		collisionBHex      string
		saltHex            string
		bondStr            string
		challengerOverride string
		chainID            uint64
		schemeIDRaw        string
		witnessMode        string
		activeCommits      uint32
		skipPrune          bool
		offline            bool
		dryRun             bool
	)

	cmd := &cobra.Command{
		Use:   "commit-break",
		Short: "Submit an anti-frontrunning break commitment (commitBreak) on 0x670002",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			isOffline := offline || dryRun

			proof, err := bncli.ResolveProofBytes(proofHex, collisionAHex, collisionBHex)
			if err != nil {
				return output.PrintError(output.NewError(output.FlagError, err.Error(), nil))
			}

			var (
				client      bncli.Client
				closeClient = func() {}
			)
			if !isOffline {
				waitFlag, _ := cmd.Flags().GetBool("wait")
				client, closeClient, err = openClient(waitFlag)
				if err != nil {
					return output.PrintError(err)
				}
				defer closeClient()
			}

			caller, err := resolveCallerAddress(challengerOverride, isOffline, client)
			if err != nil {
				return output.PrintError(output.NewError(output.AddressError, err.Error(), nil))
			}

			var salt [32]byte
			hasSalt := false
			if saltHex != "" {
				salt, err = bncli.DecodeHex32(saltHex)
				if err != nil {
					return output.PrintError(output.NewError(output.ConvertError, "invalid --salt", err))
				}
				hasSalt = true
			} else {
				salt, err = bncli.NewRandomSalt()
				if err != nil {
					return output.PrintError(output.NewError(output.RuntimeError, err.Error(), nil))
				}
				hasSalt = true
				if !isOffline {
					fmt.Fprintf(cmd.ErrOrStderr(), "Generated commit salt (SAVE FOR reveal-break): %s\n", bncli.EncodeHex(salt[:]))
				}
			}

			params := bncli.CommitBreakParams{
				VaultID:       vaultID,
				Caller:        caller,
				Proof:         proof,
				Salt:          salt,
				HasSalt:       hasSalt,
				SkipPrune:     skipPrune,
				ExplicitNonce: cmd.Flags().Changed("nonce"),
				ChainID:       chainID,
				ActiveCommits: activeCommits,
				Offline:       isOffline,
			}
			if bondStr != "" {
				bondRau, err := bncli.ParseIOTXToRau(bondStr)
				if err != nil {
					return output.PrintError(output.NewError(output.ConvertError, "invalid --bond", err))
				}
				params.BondRau = bondRau
			}
			if schemeIDRaw != "" {
				sid, err := bncli.ParseSchemeID(schemeIDRaw)
				if err != nil {
					return output.PrintError(output.NewError(output.FlagError, err.Error(), nil))
				}
				params.SchemeID = sid
			}
			if witnessMode != "" {
				_, mode, err := bncli.ParseWitnessMode(witnessMode)
				if err != nil {
					return output.PrintError(output.NewError(output.FlagError, err.Error(), nil))
				}
				params.Mode = mode
			}

			res, err := bncli.CommitBreak(params, client)
			if err != nil {
				return output.PrintError(output.NewError(output.ValidationError, err.Error(), nil))
			}
			printCmdResult(cmd, res)
			return nil
		},
	}

	action.RegisterWriteCommand(cmd)
	cmd.Flags().Uint64Var(&vaultID, "vault-id", 0, "target bounty vault ID")
	cmd.Flags().StringVar(&proofHex, "proof", "", "break proof bytes hex (signature forgery or preimage)")
	cmd.Flags().StringVar(&collisionAHex, "collision-a", "", "first colliding input hex (HashCollision mode)")
	cmd.Flags().StringVar(&collisionBHex, "collision-b", "", "second colliding input hex (HashCollision mode)")
	cmd.Flags().StringVar(&saltHex, "salt", "", "32-byte commitment salt hex (random if omitted)")
	cmd.Flags().StringVar(&bondStr, "bond", "", "explicit quadratic bond in IOTX (auto-computed if omitted)")
	cmd.Flags().StringVar(&challengerOverride, "challenger", "", "challenger address override (0x or io1) for offline CommitHash")
	cmd.Flags().Uint64Var(&chainID, "chain-id", 0, "EVM chain ID override")
	cmd.Flags().StringVar(&schemeIDRaw, "scheme-id", "", "scheme ID (required in --offline mode)")
	cmd.Flags().StringVar(&witnessMode, "witness-mode", "", "witness mode (required in --offline mode)")
	cmd.Flags().Uint32Var(&activeCommits, "active-commits", 0, "current active unrevealed commits (offline bond calc)")
	cmd.Flags().BoolVar(&skipPrune, "skip-prune", false, "skip automatic pruneExpiredCommits before bond calculation")
	registerOfflineFlags(cmd, &offline, &dryRun)
	_ = cmd.MarkFlagRequired("vault-id")

	return cmd
}

func newRevealBreakCmd() *cobra.Command {
	var (
		vaultID       uint64
		commitID      uint64
		saltHex       string
		proofHex      string
		collisionAHex string
		collisionBHex string
		offline       bool
		dryRun        bool
	)

	cmd := &cobra.Command{
		Use:   "reveal-break",
		Short: "Reveal (salt, proof) to claim the jackpot and auto-quarantine broken cipher on 0x670002",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			isOffline := offline || dryRun

			salt, err := bncli.DecodeHex32(saltHex)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --salt", err))
			}
			proof, err := bncli.ResolveProofBytes(proofHex, collisionAHex, collisionBHex)
			if err != nil {
				return output.PrintError(output.NewError(output.FlagError, err.Error(), nil))
			}

			var (
				client      bncli.Client
				closeClient = func() {}
			)
			if !isOffline {
				waitFlag, _ := cmd.Flags().GetBool("wait")
				client, closeClient, err = openClient(waitFlag)
				if err != nil {
					return output.PrintError(err)
				}
				defer closeClient()
			}

			res, err := bncli.RevealBreak(vaultID, commitID, salt, proof, isOffline, client)
			if err != nil {
				return output.PrintError(output.NewError(output.ValidationError, err.Error(), nil))
			}
			printCmdResult(cmd, res)
			return nil
		},
	}

	action.RegisterWriteCommand(cmd)
	cmd.Flags().Uint64Var(&vaultID, "vault-id", 0, "target bounty vault ID")
	cmd.Flags().Uint64Var(&commitID, "commit-id", 0, "commit ID returned by commit-break")
	cmd.Flags().StringVar(&saltHex, "salt", "", "32-byte salt hex used in commit-break")
	cmd.Flags().StringVar(&proofHex, "proof", "", "break proof bytes hex")
	cmd.Flags().StringVar(&collisionAHex, "collision-a", "", "first colliding input hex (HashCollision mode)")
	cmd.Flags().StringVar(&collisionBHex, "collision-b", "", "second colliding input hex (HashCollision mode)")
	registerOfflineFlags(cmd, &offline, &dryRun)
	_ = cmd.MarkFlagRequired("vault-id")
	_ = cmd.MarkFlagRequired("commit-id")
	_ = cmd.MarkFlagRequired("salt")

	return cmd
}

func newSubmitBreakCmd() *cobra.Command {
	var (
		vaultID       uint64
		feeStr        string
		proofHex      string
		collisionAHex string
		collisionBHex string
		offline       bool
		dryRun        bool
	)

	cmd := &cobra.Command{
		Use:   "submit-break",
		Short: "Submit a direct attack ticket (40% jackpot / 40% shield yield / 20% burn) on 0x670002",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			isOffline := offline || dryRun

			feeRau, err := bncli.ParseIOTXToRau(feeStr)
			if err != nil {
				return output.PrintError(output.NewError(output.ConvertError, "invalid --fee", err))
			}
			proof, err := bncli.ResolveProofBytes(proofHex, collisionAHex, collisionBHex)
			if err != nil {
				return output.PrintError(output.NewError(output.FlagError, err.Error(), nil))
			}

			var (
				client      bncli.Client
				closeClient = func() {}
			)
			if !isOffline {
				waitFlag, _ := cmd.Flags().GetBool("wait")
				client, closeClient, err = openClient(waitFlag)
				if err != nil {
					return output.PrintError(err)
				}
				defer closeClient()
			}

			res, err := bncli.SubmitBreak(vaultID, feeRau, proof, isOffline, client)
			if err != nil {
				return output.PrintError(output.NewError(output.ValidationError, err.Error(), nil))
			}
			printCmdResult(cmd, res)
			return nil
		},
	}

	action.RegisterWriteCommand(cmd)
	cmd.Flags().Uint64Var(&vaultID, "vault-id", 0, "target bounty vault ID")
	cmd.Flags().StringVar(&feeStr, "fee", "10", "attack ticket fee in IOTX (minimum 10)")
	cmd.Flags().StringVar(&proofHex, "proof", "", "break proof bytes hex")
	cmd.Flags().StringVar(&collisionAHex, "collision-a", "", "first colliding input hex (HashCollision mode)")
	cmd.Flags().StringVar(&collisionBHex, "collision-b", "", "second colliding input hex (HashCollision mode)")
	registerOfflineFlags(cmd, &offline, &dryRun)
	_ = cmd.MarkFlagRequired("vault-id")

	return cmd
}

func newReleaseAwardCmd() *cobra.Command {
	var (
		vaultID uint64
		offline bool
		dryRun  bool
	)
	cmd := &cobra.Command{
		Use:   "release-award",
		Short: "Release locked WinnerEscrow to claimable credits after vault LockUntilBlock",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			isOffline := offline || dryRun
			var (
				client      bncli.Client
				closeClient = func() {}
				err         error
			)
			if !isOffline {
				waitFlag, _ := cmd.Flags().GetBool("wait")
				client, closeClient, err = openClient(waitFlag)
				if err != nil {
					return output.PrintError(err)
				}
				defer closeClient()
			}
			res, err := bncli.ReleaseAward(vaultID, isOffline, client)
			if err != nil {
				return output.PrintError(output.NewError(output.ValidationError, err.Error(), nil))
			}
			printCmdResult(cmd, res)
			return nil
		},
	}
	action.RegisterWriteCommand(cmd)
	cmd.Flags().Uint64Var(&vaultID, "vault-id", 0, "broken vault ID")
	registerOfflineFlags(cmd, &offline, &dryRun)
	_ = cmd.MarkFlagRequired("vault-id")
	return cmd
}

func newClaimCreditCmd() *cobra.Command {
	var (
		offline bool
		dryRun  bool
	)
	cmd := &cobra.Command{
		Use:   "claim-credit",
		Short: "Withdraw unlocked pull credits (bounty awards / shield yield) from 0x670002",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			isOffline := offline || dryRun
			var (
				client      bncli.Client
				closeClient = func() {}
				err         error
			)
			if !isOffline {
				waitFlag, _ := cmd.Flags().GetBool("wait")
				client, closeClient, err = openClient(waitFlag)
				if err != nil {
					return output.PrintError(err)
				}
				defer closeClient()
			}
			res, err := bncli.ClaimCredit(isOffline, client)
			if err != nil {
				return output.PrintError(output.NewError(output.ValidationError, err.Error(), nil))
			}
			printCmdResult(cmd, res)
			return nil
		},
	}
	action.RegisterWriteCommand(cmd)
	registerOfflineFlags(cmd, &offline, &dryRun)
	return cmd
}

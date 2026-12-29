// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	"github.com/iotexproject/iotex-core/v2/ioctl/cmd/bc"
	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/qsb"
	"github.com/iotexproject/iotex-core/v2/ioctl/util"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/util/fileutil"
)

// Multi-language support
var (
	_guardWalletCmdShorts = map[config.Language]string{
		config.English: "Manage the encrypted QSB-KDF-v1 guard wallet mnemonic",
		config.Chinese: "管理守护密钥钱包（派生守护密钥的助记词）",
	}
	_guardWalletCreateCmdShorts = map[config.Language]string{
		config.English: "Create a guard wallet with a new BIP-39 mnemonic",
		config.Chinese: "用新助记词创建守护密钥钱包",
	}
	_guardWalletImportCmdShorts = map[config.Language]string{
		config.English: "Import a guard wallet from a BIP-39 mnemonic",
		config.Chinese: "从助记词导入守护密钥钱包",
	}
	_guardWalletExportCmdShorts = map[config.Language]string{
		config.English: "Print the mnemonic of the guard wallet",
		config.Chinese: "显示守护密钥钱包的助记词",
	}
	_guardWalletDeleteCmdShorts = map[config.Language]string{
		config.English: "Delete the guard wallet file",
		config.Chinese: "删除守护密钥钱包文件",
	}
	_guardWalletKeyCmdShorts = map[config.Language]string{
		config.English: "Print guard public keys (for transfers or Scenario 2 co-signing)",
		config.Chinese: "显示守护公钥",
	}
	_guardWalletFindCmdUses = map[config.Language]string{
		config.English: "find (PUBLIC_KEY | --bucket BUCKET_INDEX) [--scan-window N]",
		config.Chinese: "find (公钥 | --bucket 票索引) [--scan-window N]",
	}
	_guardWalletFindCmdShorts = map[config.Language]string{
		config.English: "Find the key index of a guard public key or of a bucket's guard",
		config.Chinese: "查找守护公钥或质押桶守护密钥的索引",
	}
)

var (
	_guardWalletWords      int
	_guardWalletPassphrase bool
	_guardKeyIndex         uint32
	_guardKeyCount         uint32
	_guardFindBucket       uint64
	_guardFindFirst        uint32
	_guardFindWindow       uint32
)

var _guardWalletCmd = &cobra.Command{
	Use:   "wallet",
	Short: config.TranslateInLang(_guardWalletCmdShorts, config.UILanguage),
}

var _guardWalletCreateCmd = &cobra.Command{
	Use:   "create [--words 24] [--passphrase]",
	Short: config.TranslateInLang(_guardWalletCreateCmdShorts, config.UILanguage),
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		return output.PrintError(guardWalletCreate(""))
	},
}

var _guardWalletImportCmd = &cobra.Command{
	Use:   "import [--passphrase]",
	Short: config.TranslateInLang(_guardWalletImportCmdShorts, config.UILanguage),
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		err := func() error {
			m, err := readSecret("Enter the mnemonic of the guard wallet:")
			if err != nil {
				return err
			}
			return guardWalletCreate(m)
		}()
		return output.PrintError(err)
	},
}

var _guardWalletExportCmd = &cobra.Command{
	Use:   "export",
	Short: config.TranslateInLang(_guardWalletExportCmdShorts, config.UILanguage),
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		err := func() error {
			w, err := openGuardWallet(guardWalletFilePath(), _guardWalletPassword)
			if err != nil {
				return err
			}
			text := "Mnemonic: " + w.Mnemonic
			if w.HasPassphrase {
				text += "\nThe guard wallet also requires its BIP-39 passphrase, which is not stored."
			}
			printGuardResult(text, map[string]any{"mnemonic": w.Mnemonic, "hasPassphrase": w.HasPassphrase})
			return nil
		}()
		return output.PrintError(err)
	},
}

var _guardWalletDeleteCmd = &cobra.Command{
	Use:   "delete [-y]",
	Short: config.TranslateInLang(_guardWalletDeleteCmdShorts, config.UILanguage),
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		err := func() error {
			path := guardWalletFilePath()
			if !fileutil.FileExists(path) {
				return output.NewError(output.ReadFileError, "no guard wallet at "+path, nil)
			}
			if _yesFlag.Value() == false {
				ok, err := output.Confirm(fmt.Sprintf("Delete guard wallet %s? Buckets guarded by its keys are "+
					"locked permanently unless the mnemonic is backed up.", path))
				if err != nil {
					return output.NewError(output.InputError, "use -y to skip confirmation", err)
				}
				if !ok {
					return nil
				}
			}
			if err := os.Remove(path); err != nil {
				return output.NewError(output.WriteFileError, "failed to delete guard wallet", err)
			}
			output.PrintResult("Deleted " + path)
			return nil
		}()
		return output.PrintError(err)
	},
}

var _guardWalletKeyCmd = &cobra.Command{
	Use:   "key [--key-index 0] [--count 1]",
	Short: config.TranslateInLang(_guardWalletKeyCmdShorts, config.UILanguage),
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		return output.PrintError(guardWalletKey())
	},
}

var _guardWalletFindCmd = &cobra.Command{
	Use:   config.TranslateInLang(_guardWalletFindCmdUses, config.UILanguage),
	Short: config.TranslateInLang(_guardWalletFindCmdShorts, config.UILanguage),
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		return output.PrintError(guardWalletFind(cmd, args))
	},
}

func init() {
	_guardWalletCmd.AddCommand(_guardWalletCreateCmd, _guardWalletImportCmd, _guardWalletExportCmd,
		_guardWalletDeleteCmd, _guardWalletKeyCmd, _guardWalletFindCmd)
	_guardWalletCreateCmd.Flags().IntVar(&_guardWalletWords, "words", qsb.DefaultWords, "number of mnemonic words (12, 15, 18, 21 or 24; 24 recommended)")
	_guardWalletCreateCmd.Flags().BoolVar(&_guardWalletPassphrase, "passphrase", false, "prompt for an optional BIP-39 passphrase (not stored in the file)")
	_guardWalletImportCmd.Flags().BoolVar(&_guardWalletPassphrase, "passphrase", false, "prompt for the mnemonic's BIP-39 passphrase (not stored in the file)")
	_yesFlag.RegisterCommand(_guardWalletDeleteCmd)
	_guardWalletKeyCmd.Flags().Uint32Var(&_guardKeyIndex, "key-index", 0, "first key index to derive")
	_guardWalletKeyCmd.Flags().Uint32Var(&_guardKeyCount, "count", 1, "number of keys to derive")
	_guardWalletFindCmd.Flags().Uint64Var(&_guardFindBucket, "bucket", 0, "bucket index whose on-chain guard key to find")
	_guardWalletFindCmd.Flags().Uint32Var(&_guardFindFirst, "first", 0, "first key index to search")
	_guardWalletFindCmd.Flags().Uint32Var(&_guardFindWindow, "scan-window", signer.DefaultQSBScanWindow, "number of key indices to search")
}

func guardWalletCreate(mnemonic string) error {
	path := guardWalletFilePath()
	if fileutil.FileExists(path) {
		return output.NewError(output.WriteFileError,
			fmt.Sprintf("guard wallet already exists at %s; use --wallet-file or 'wallet delete'", path), nil)
	}
	created := mnemonic == ""
	if created {
		var err error
		if mnemonic, err = qsb.NewMnemonic(_guardWalletWords); err != nil {
			return output.NewError(output.FlagError, "", err)
		}
		if _guardWalletWords < qsb.DefaultWords {
			output.PrintInfo("Warning: a mnemonic shorter than 24 words caps the guard below the category-3 target of SLH-DSA-SHA2-192s (IIP-65 §12.2).")
		}
	}
	passphrase := ""
	if _guardWalletPassphrase {
		var err error
		if passphrase, err = readNewSecret("BIP-39 passphrase (not stored; needed every time you sign)", ""); err != nil {
			return err
		}
	}
	password, err := readNewSecret("guard wallet password", _guardWalletPassword)
	if err != nil {
		return err
	}
	data, err := qsb.EncryptWallet(mnemonic, passphrase, password)
	if err != nil {
		return output.NewError(output.ValidationError, "", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return output.NewError(output.WriteFileError, "failed to create guard wallet directory", err)
	}
	if err := qsb.WriteFileAtomic(path, append(data, '\n')); err != nil {
		return output.NewError(output.WriteFileError, "failed to write guard wallet", err)
	}
	seed, err := qsb.Seed(mnemonic, passphrase)
	if err != nil {
		return output.NewError(output.ValidationError, "", err)
	}
	kr := qsb.NewKeyring(seed, _guardVaultIndex)
	clear(seed)
	defer kr.Zero()
	k, err := kr.Key(0)
	if err != nil {
		return output.NewError(output.CryptoError, "", err)
	}
	defer k.Close()
	pub := hex.EncodeToString(k.PublicKey().Bytes())
	kid := bucketguard.GuardKeyID(k.PublicKey().AlgU32(), k.PublicKey().Bytes())
	data2 := map[string]any{
		"walletFile": path,
		"vaultIndex": _guardVaultIndex,
		"key0":       pub,
		"keyID0":     hex.EncodeToString(kid[:]),
	}
	text := fmt.Sprintf("Guard wallet written to %s\nVault index %d, key 0: %s\nKey ID 0: %x", path, _guardVaultIndex, pub, kid)
	if created {
		data2["mnemonic"] = qsb.NormalizeMnemonic(mnemonic)
		text += "\n\nMnemonic: " + qsb.NormalizeMnemonic(mnemonic) +
			"\nWrite it down and keep it offline, apart from your account keys. Without it (and the passphrase," +
			" if set) a guarded bucket cannot be recovered."
	}
	printGuardResult(text, data2)
	return nil
}

type guardKeyInfo struct {
	VaultIndex uint32 `json:"vaultIndex"`
	KeyIndex   uint32 `json:"keyIndex"`
	Alg        string `json:"alg"`
	AlgID      uint32 `json:"algID"`
	PublicKey  string `json:"publicKey"`
	GuardKeyID string `json:"guardKeyID"`
}

func guardWalletKey() error {
	if _guardKeyCount == 0 || uint64(_guardKeyIndex)+uint64(_guardKeyCount)-1 > math.MaxUint32 {
		return output.NewError(output.FlagError, "invalid --key-index/--count", nil)
	}
	kr, err := unlockGuardWallet(guardWalletFilePath(), _guardWalletPassword, _guardVaultIndex)
	if err != nil {
		return err
	}
	defer kr.Zero()
	var (
		keys  []guardKeyInfo
		lines []string
	)
	for i := uint64(0); i < uint64(_guardKeyCount); i++ {
		idx := _guardKeyIndex + uint32(i)
		k, err := kr.Key(idx)
		if err != nil {
			return output.NewError(output.CryptoError, "", err)
		}
		pub := k.PublicKey()
		kid := bucketguard.GuardKeyID(pub.AlgU32(), pub.Bytes())
		k.Close()
		algName := bucketguard.AlgName(pub.AlgU32())
		keys = append(keys, guardKeyInfo{
			VaultIndex: kr.VaultIndex(),
			KeyIndex:   idx,
			Alg:        algName,
			AlgID:      pub.AlgU32(),
			PublicKey:  hex.EncodeToString(pub.Bytes()),
			GuardKeyID: hex.EncodeToString(kid[:]),
		})
		lines = append(lines, fmt.Sprintf("key %d: %s (keyID %x)", idx, hex.EncodeToString(pub.Bytes()), kid))
	}
	text := fmt.Sprintf("Guard keys of vaultIndex %d (%s):\n%s", kr.VaultIndex(), bucketguard.AlgName(bucketguard.AlgSLHDSA192s), strings.Join(lines, "\n"))
	printGuardResult(text, keys)
	return nil
}

func parseGuardPublicKey(s string) (*signer.PublicKey, error) {
	b, err := hex.DecodeString(util.TrimHexPrefix(s))
	if err != nil {
		return nil, output.NewError(output.ConvertError, "invalid guard public key", err)
	}
	pk, err := signer.ParsePublicKey(bucketguard.AlgSLHDSA192s, b)
	if err != nil {
		return nil, output.NewError(output.ConvertError, "invalid guard public key", err)
	}
	return pk, nil
}

func guardWalletFind(cmd *cobra.Command, args []string) error {
	byBucket := cmd.Flags().Changed("bucket")
	if byBucket == (len(args) == 1) {
		return output.NewError(output.InputError, "give either a public key or --bucket", nil)
	}
	if _guardFindWindow == 0 || uint64(_guardFindFirst)+uint64(_guardFindWindow)-1 > math.MaxUint32 {
		return output.NewError(output.FlagError, "invalid --first/--scan-window", nil)
	}
	var pub *signer.PublicKey
	if byBucket {
		g, _, err := bc.GetBucketGuard(_guardFindBucket, 0)
		if err != nil {
			return output.NewError(0, "failed to read the bucket guard", err)
		}
		if len(g.GetPublicKey()) == 0 {
			return output.NewError(output.ValidationError, fmt.Sprintf("bucket %d is not guarded", _guardFindBucket), nil)
		}
		if pub, err = signer.ParsePublicKey(g.GetAlgID(), g.GetPublicKey()); err != nil {
			return output.NewError(output.ConvertError, "", err)
		}
	} else {
		var err error
		if pub, err = parseGuardPublicKey(args[0]); err != nil {
			return err
		}
	}
	idx, ok, err := findGuardKey(pub, _guardFindFirst, _guardFindWindow)
	if err != nil {
		return err
	}
	last := _guardFindFirst + _guardFindWindow - 1
	if !ok {
		return output.NewError(output.ValidationError, fmt.Sprintf(
			"the key is not in key indices %d..%d of vaultIndex %d; try another --vault-index, --first or --scan-window",
			_guardFindFirst, last, _guardVaultIndex), nil)
	}
	printGuardResult(fmt.Sprintf("Found: vaultIndex %d, keyIndex %d", _guardVaultIndex, idx),
		map[string]any{"vaultIndex": _guardVaultIndex, "keyIndex": idx})
	return nil
}

func findGuardKey(pub *signer.PublicKey, first, window uint32) (uint32, bool, error) {
	kr, err := unlockGuardWallet(guardWalletFilePath(), _guardWalletPassword, _guardVaultIndex)
	if err != nil {
		return 0, false, err
	}
	defer kr.Zero()
	return scanKeyring(kr, pub, first, window)
}

func scanKeyring(kr *qsb.Keyring, pub *signer.PublicKey, first, window uint32) (uint32, bool, error) {
	last := first + window - 1
	start := time.Now()
	idx, ok, err := kr.Find(context.Background(), pub, first, last)
	if err != nil {
		return 0, false, output.NewError(output.CryptoError, "", err)
	}
	if !output.Quiet && output.Format == "" && window > 64 {
		fmt.Printf("Key search (indices %d..%d) took %v\n", first, last, time.Since(start).Round(time.Millisecond))
	}
	return idx, ok, nil
}

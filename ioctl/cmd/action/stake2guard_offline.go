// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"encoding/hex"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/ioctl/qsb"
)

type offlineSignMode int

const (
	offlineSignPrimary offlineSignMode = iota
	offlineSignAccept
	offlineSignCoSign
	offlineSignCoAccept
)

// Multi-language support
var (
	_guardSignCmdShorts = map[config.Language]string{
		config.English: "Sign a request file offline with the guard wallet (CALL, plus ACCEPT/COSIGN/CO_ACCEPT when flags supplied)",
		config.Chinese: "用守护密钥钱包离线签署请求文件",
	}
	_guardAcceptCmdShorts = map[config.Language]string{
		config.English: "Accept a new primary guard key offline: sign ACCEPT of a request file",
		config.Chinese: "离线用新守护密钥签署请求文件的 ACCEPT",
	}
	_guardCoSignCmdShorts = map[config.Language]string{
		config.English: "Co-sign a 2-of-2 guarded op request file offline with the active Scenario 2 co-signer",
		config.Chinese: "离线用协同签名密钥签署 2-of-2 请求文件",
	}
	_guardCoAcceptCmdShorts = map[config.Language]string{
		config.English: "Accept a Scenario 2 co-signer attachment offline: sign CO_ACCEPT of a bind or set-cosigner request",
		config.Chinese: "离线签署协同签名密钥的 CO_ACCEPT",
	}
	_guardInspectCmdShorts = map[config.Language]string{
		config.English: "Show and verify a request file",
		config.Chinese: "显示并验证请求文件",
	}
	_guardSubmitCmdShorts = map[config.Language]string{
		config.English: "Submit a signed request file from any account (the owner for a bind)",
		config.Chinese: "从任意账户提交已签署的请求文件",
	}
)

var (
	_guardEthData    bool
	_guardSkipChecks bool
)

var _guardSignCmd = &cobra.Command{
	Use:   "sign FILE [--key-index N] [--new-key-index N] [--cosigner-key-index N] [--out FILE] [-y]",
	Short: config.TranslateInLang(_guardSignCmdShorts, config.UILanguage),
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		return output.PrintError(guardSignFile(cmd, args[0], offlineSignPrimary))
	},
}

var _guardAcceptCmd = &cobra.Command{
	Use:   "accept FILE [--key-index N] [--out FILE] [-y]",
	Short: config.TranslateInLang(_guardAcceptCmdShorts, config.UILanguage),
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		return output.PrintError(guardSignFile(cmd, args[0], offlineSignAccept))
	},
}

var _guardCoSignCmd = &cobra.Command{
	Use:   "cosign FILE [--key-index N] [--out FILE] [-y]",
	Short: config.TranslateInLang(_guardCoSignCmdShorts, config.UILanguage),
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		return output.PrintError(guardSignFile(cmd, args[0], offlineSignCoSign))
	},
}

var _guardCoAcceptCmd = &cobra.Command{
	Use:   "coaccept FILE [--key-index N] [--out FILE] [-y]",
	Short: config.TranslateInLang(_guardCoAcceptCmdShorts, config.UILanguage),
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		return output.PrintError(guardSignFile(cmd, args[0], offlineSignCoAccept))
	},
}

var _guardInspectCmd = &cobra.Command{
	Use:   "inspect FILE [--eth-data]",
	Short: config.TranslateInLang(_guardInspectCmdShorts, config.UILanguage),
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		return output.PrintError(guardInspect(args[0]))
	},
}

var _guardSubmitCmd = &cobra.Command{
	Use:   "submit FILE" + _guardWriteFlags,
	Short: config.TranslateInLang(_guardSubmitCmdShorts, config.UILanguage),
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cmd.SilenceUsage = true
		err := func() error {
			r, err := readGuardRequest(args[0])
			if err != nil {
				return err
			}
			sum := qsb.Summary(r)
			printGuardResult(sum.String(), sum)
			return submitRequest(cmd, r, _guardSkipChecks)
		}()
		return output.PrintError(err)
	},
}

func init() {
	_stake2GuardCmd.AddCommand(_guardSignCmd, _guardAcceptCmd, _guardCoSignCmd, _guardCoAcceptCmd, _guardInspectCmd, _guardSubmitCmd)
	registerKeyFlags(_guardSignCmd, true, true)
	registerKeyFlags(_guardAcceptCmd, false, false)
	registerKeyFlags(_guardCoSignCmd, false, false)
	registerKeyFlags(_guardCoAcceptCmd, false, false)
	for _, c := range []*cobra.Command{_guardSignCmd, _guardAcceptCmd, _guardCoSignCmd, _guardCoAcceptCmd} {
		c.Flags().StringVar(&_guardOut, "out", "", "write the signed request to FILE (default: overwrite the input)")
		_yesFlag.RegisterCommand(c)
	}
	_guardInspectCmd.Flags().BoolVar(&_guardEthData, "eth-data", false, "print the web3 call data of a complete request")
	RegisterWriteCommand(_guardSubmitCmd)
	_guardSubmitCmd.Flags().BoolVar(&_guardSkipChecks, "skip-checks", false, "send without comparing the request with the chain (tests)")
	if err := _guardSubmitCmd.Flags().MarkHidden("skip-checks"); err != nil {
		panic(err)
	}
}

func readGuardRequest(path string) (*qsb.Request, error) {
	r, err := qsb.ReadRequest(path)
	if err != nil {
		return nil, output.NewError(output.ReadFileError, "invalid request file", err)
	}
	return r, nil
}

func guardSignFile(cmd *cobra.Command, path string, mode offlineSignMode) error {
	r, err := readGuardRequest(path)
	if err != nil {
		return err
	}
	if err := qsb.Verify(r); err != nil {
		return output.NewError(output.ValidationError, "the request carries an invalid signature", err)
	}
	switch mode {
	case offlineSignAccept:
		if !r.NeedsAccept() {
			return output.NewError(output.InputError, "the request installs no new primary guard key; nothing to accept", nil)
		}
		if r.AcceptSigned() {
			output.PrintResult("Nothing to sign: ACCEPT is already signed.")
			return nil
		}
	case offlineSignCoSign:
		if !r.NeedsCoSign() {
			return output.NewError(output.InputError, "the request has no active co-signer; nothing to cosign", nil)
		}
		if r.CoSignSigned() {
			output.PrintResult("Nothing to sign: COSIGN is already signed.")
			return nil
		}
	case offlineSignCoAccept:
		if !r.NeedsCoAccept() {
			return output.NewError(output.InputError, "the request installs no co-signer key; nothing to coaccept", nil)
		}
		if r.CoAcceptSigned() {
			output.PrintResult("Nothing to sign: CO_ACCEPT is already signed.")
			return nil
		}
	default:
		if r.Complete() {
			output.PrintResult("Nothing to sign: the request already carries all required signatures.")
			return nil
		}
	}
	sum := qsb.Summary(r)
	printGuardResult(sum.String(), sum)
	if _yesFlag.Value() == false {
		what := "Sign this operation?"
		switch {
		case mode == offlineSignAccept || r.Kind == qsb.KindBind:
			what = fmt.Sprintf("Accept guard ownership of bucket %d for owner %s with this guard wallet?", r.Bucket.Index, sum.ResultingOwner)
		case mode == offlineSignCoSign:
			what = fmt.Sprintf("Co-sign operation %s on bucket %d with this co-signer wallet?", r.Op.Op, r.Bucket.Index)
		case mode == offlineSignCoAccept:
			what = fmt.Sprintf("Accept Scenario 2 co-signer role on bucket %d with this wallet?", r.Bucket.Index)
		}
		ok, err := output.Confirm(what)
		if err != nil {
			return output.NewError(output.InputError, "use -y to skip confirmation", err)
		}
		if !ok {
			return nil
		}
	}
	kr, err := unlockGuardWallet(guardWalletFilePath(), _guardWalletPassword, _guardVaultIndex)
	if err != nil {
		return err
	}
	defer kr.Zero()
	keyIndex := keyIndexFlag(cmd, "key-index", _guardOpKeyIndex)
	switch mode {
	case offlineSignAccept:
		err = signAcceptWith(r, kr, keyIndex, _guardScanWindow)
	case offlineSignCoSign:
		err = signCoSignWith(r, kr, keyIndex, _guardScanWindow)
	case offlineSignCoAccept:
		err = signCoAcceptWith(r, kr, keyIndex, _guardScanWindow)
	default:
		err = signRequest(r, kr, &guardSignOptions{
			keyIndex:           keyIndex,
			scanWindow:         _guardScanWindow,
			newKeyIndex:        keyIndexFlag(cmd, "new-key-index", _guardNewKeyIndex),
			newWallet:          _guardNewWalletFile,
			newVaultIndex:      _guardNewVaultIndex,
			newWalletPass:      _guardNewWalletPassword,
			coSignerKeyIndex:   keyIndexFlag(cmd, "cosigner-key-index", _guardCoSignerKeyIndex),
			coSignerWallet:     _guardCoSignerWalletFile,
			coSignerVaultIndex: _guardCoSignerVaultIndex,
			coSignerWalletPass: _guardCoSignerWalletPassword,
			signCall:           true,
		})
	}
	if err != nil {
		return err
	}
	if err := qsb.Verify(r); err != nil {
		return output.NewError(output.CryptoError, "the signed request does not verify", err)
	}
	out := path
	if _guardOut != "" {
		out = _guardOut
	}
	if err := qsb.WriteRequestFile(out, r); err != nil {
		return output.NewError(output.WriteFileError, "failed to write the request", err)
	}
	call, accept, cosign, coaccept := qsb.Signatures(r)
	status := fmt.Sprintf("Wrote %s (CALL: %s, ACCEPT: %s, COSIGN: %s, CO_ACCEPT: %s)", out, call, accept, cosign, coaccept)
	if r.Complete() {
		switch sp := r.Sponsor(); {
		case r.Kind == qsb.KindBind:
			status += "\nComplete. Submit as the owner: ioctl stake2 guard submit " + out + " -s " + r.Bucket.Owner.String()
		case sp != nil:
			status += "\nComplete. Submit as the sponsor: ioctl stake2 guard submit " + out + " -s " + sp.String()
		default:
			status += "\nComplete. Submit from any account: ioctl stake2 guard submit " + out + " -s SPONSOR"
		}
	}
	printGuardResult(status, map[string]any{
		"file":     out,
		"call":     call,
		"accept":   accept,
		"cosign":   cosign,
		"coaccept": coaccept,
		"complete": r.Complete(),
	})
	return nil
}

type guardInspectMessage struct {
	*qsb.SummaryMessage
	Verified     bool   `json:"verified"`
	Error        string `json:"error,omitempty"`
	IntrinsicGas uint64 `json:"intrinsicGas,omitempty"`
	EthTo        string `json:"ethTo,omitempty"`
	EthData      string `json:"ethData,omitempty"`
}

func guardInspect(path string) error {
	r, err := readGuardRequest(path)
	if err != nil {
		return err
	}
	m := &guardInspectMessage{SummaryMessage: qsb.Summary(r)}
	verr := qsb.Verify(r)
	m.Verified = verr == nil
	if verr != nil {
		m.Error = verr.Error()
	}
	text := m.SummaryMessage.String()
	if r.Complete() && verr == nil {
		a, err := qsb.Payload(r)
		if err != nil {
			return output.NewError(output.ValidationError, "", err)
		}
		if m.IntrinsicGas, err = a.IntrinsicGas(); err != nil {
			return output.NewError(output.ValidationError, "", err)
		}
		text += fmt.Sprintf("\n  %-20s %d (gas limit %d by default)", "intrinsic gas:", m.IntrinsicGas, m.IntrinsicGas+_guardGasMargin)
		if _guardEthData {
			to, err := a.EthTo()
			if err != nil {
				return output.NewError(output.ValidationError, "", err)
			}
			data, err := a.EthData()
			if err != nil {
				return output.NewError(output.ValidationError, "", err)
			}
			m.EthTo, m.EthData = to.Hex(), "0x"+hex.EncodeToString(data)
			text += fmt.Sprintf("\n  %-20s %s\n  %-20s %s", "eth to:", m.EthTo, "eth data:", m.EthData)
		}
	}
	switch {
	case verr != nil:
		text += "\n  verification:        FAILED: " + verr.Error()
	case r.Complete():
		text += "\n  verification:        complete and valid"
	default:
		text += "\n  verification:        present signatures are valid; not complete"
	}
	printGuardResult(text, m)
	if verr != nil {
		return output.NewError(output.ValidationError, "the request does not verify", verr)
	}
	return nil
}

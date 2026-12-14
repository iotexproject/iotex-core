// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqkey

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/cloudflare/circl/sign/slhdsa"
	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
)

// Multi-language support
var (
	_pqkeyCmdShorts = map[config.Language]string{
		config.English: "Manage offline NIST FIPS 205 SLH-DSA post-quantum keys and signatures",
		config.Chinese: "管理离线 NIST FIPS 205 SLH-DSA 后量子密钥与签名",
	}
	_generateCmdShorts = map[config.Language]string{
		config.English: "Generate an encrypted offline FIPS 205 SLH-DSA keyfile",
		config.Chinese: "生成加密的离线 FIPS 205 SLH-DSA 密钥文件",
	}
	_inspectCmdShorts = map[config.Language]string{
		config.English: "Inspect an offline FIPS 205 SLH-DSA keyfile",
		config.Chinese: "查看离线 FIPS 205 SLH-DSA 密钥文件信息",
	}
	_signCmdShorts = map[config.Language]string{
		config.English: "Sign a file or hex payload offline with an SLH-DSA keyfile",
		config.Chinese: "使用 SLH-DSA 密钥文件离线签名文件或十六进制数据",
	}
	_verifyCmdShorts = map[config.Language]string{
		config.English: "Verify a detached FIPS 205 SLH-DSA signature offline",
		config.Chinese: "离线验证 FIPS 205 SLH-DSA 分离签名",
	}
)

// PQKeyCmd represents the top-level `ioctl pqkey` command.
var PQKeyCmd = NewPQKeyCmd()

// cmdOptions allows tests to inject lightweight scrypt parameters or password readers
// without exposing insecure flags on the CLI.
type cmdOptions struct {
	scrypt   ScryptConfig
	promptFn func() (string, error)
}

// NewPQKeyCmd constructs a fresh `pqkey` command tree with isolated flag state.
func NewPQKeyCmd() *cobra.Command {
	return newPQKeyCmdWithOptions(cmdOptions{
		scrypt: DefaultScryptConfig(),
	})
}

func newPQKeyCmdWithOptions(opts cmdOptions) *cobra.Command {
	root := &cobra.Command{
		Use:   "pqkey",
		Short: config.TranslateInLang(_pqkeyCmdShorts, config.UILanguage),
	}
	root.AddCommand(
		newGenerateCmd(opts),
		newInspectCmd(opts),
		newSignCmd(opts),
		newVerifyCmd(),
	)
	return root
}

func handleCmdError(cmd *cobra.Command, err error) error {
	if err == nil {
		return nil
	}
	if output.Format != "" {
		cmd.SilenceErrors = true
		msg := output.NewError(0, "", err).(output.ErrorMessage)
		if _, writeErr := fmt.Fprintln(cmd.OutOrStdout(), msg.String()); writeErr != nil {
			return fmt.Errorf("%w (failed to write formatted error: %w)", err, writeErr)
		}
		return err
	}
	return err
}

func writeFormattedOutput(w io.Writer, msg output.Message) error {
	if _, err := fmt.Fprintln(w, msg.String()); err != nil {
		return output.NewError(output.WriteFileError, "failed to write output", err)
	}
	return nil
}

// --- generate ---

type generateResult struct {
	Path              string `json:"path"`
	Scheme            string `json:"scheme"`
	PublicKey         string `json:"public_key"`
	FingerprintSHA256 string `json:"fingerprint_sha256"`
	FingerprintSHA512 string `json:"fingerprint_sha512"`
	PublicKeyBytes    int    `json:"public_key_bytes"`
	PrivateKeyBytes   int    `json:"private_key_bytes"`
	SignatureBytes    int    `json:"signature_bytes"`
}

func (m *generateResult) String() string {
	if output.Format != "" {
		return output.FormatString(output.Result, m)
	}
	return fmt.Sprintf(
		"Generated FIPS 205 SLH-DSA keyfile\n"+
			"  File:               %s\n"+
			"  Scheme:             %s\n"+
			"  Public Key (%d B):  %s\n"+
			"  SHA-256 Fingerprint:%s\n"+
			"  SHA-512 Fingerprint:%s\n"+
			"  Private Key Size:   %d bytes\n"+
			"  Signature Size:     %d bytes",
		m.Path, m.Scheme, m.PublicKeyBytes, m.PublicKey,
		" "+m.FingerprintSHA256, " "+m.FingerprintSHA512,
		m.PrivateKeyBytes, m.SignatureBytes,
	)
}

func newGenerateCmd(opts cmdOptions) *cobra.Command {
	var (
		schemeName   string
		outPath      string
		passwordFile string
		force        bool
	)

	cmd := &cobra.Command{
		Use:   "generate --out <keyfile.json> [--scheme <scheme>] [--password-file <file>]",
		Short: config.TranslateInLang(_generateCmdShorts, config.UILanguage),
		Args:  cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return handleCmdError(cmd, runGenerate(cmd, opts, schemeName, outPath, passwordFile, force))
		},
	}

	cmd.Flags().StringVar(&schemeName, "scheme", DefaultSchemeName,
		fmt.Sprintf("FIPS 205 SLH-DSA scheme (%s)", strings.Join(SupportedSchemeNames(), ", ")))
	cmd.Flags().StringVar(&outPath, "out", "", "output path for the encrypted JSON keyfile (required)")
	cmd.Flags().StringVar(&passwordFile, "password-file", "", "path to file containing keyfile encryption password")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite existing keyfile if present")
	_ = cmd.MarkFlagRequired("out")

	return cmd
}

func runGenerate(cmd *cobra.Command, opts cmdOptions, schemeName, outPath, passwordFile string, force bool) error {
	spec, err := ParseScheme(schemeName)
	if err != nil {
		return output.NewError(output.ValidationError, err.Error(), nil)
	}

	if err := ensureDistinctPaths("--out", outPath, []labeledPath{
		{label: "--password-file", path: passwordFile},
	}); err != nil {
		return err
	}

	cleanOut := filepath.Clean(outPath)
	if !force {
		if _, statErr := os.Stat(cleanOut); statErr == nil {
			return output.NewError(
				output.WriteFileError,
				fmt.Sprintf("keyfile %q already exists (pass --force to overwrite)", cleanOut),
				nil,
			)
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return output.NewError(output.WriteFileError, fmt.Sprintf("failed to inspect %q", cleanOut), statErr)
		}
	}

	password, err := readPassword(passwordFile, true, cmd.ErrOrStderr(), opts.promptFn)
	if err != nil {
		return err
	}

	kf, err := GenerateKeyFile(spec, password, opts.scrypt)
	if err != nil {
		return output.NewError(output.CryptoError, "failed to generate encrypted SLH-DSA keyfile", err)
	}

	raw, err := json.MarshalIndent(kf, "", "  ")
	if err != nil {
		return output.NewError(output.SerializationError, "failed to encode keyfile JSON", err)
	}
	raw = append(raw, '\n')

	if err := WriteFileAtomic(cleanOut, raw, 0o600); err != nil {
		return output.NewError(output.WriteFileError, "failed to write keyfile", err)
	}

	res := &generateResult{
		Path:              cleanOut,
		Scheme:            spec.Name,
		PublicKey:         kf.PublicKey,
		FingerprintSHA256: kf.FingerprintSHA256,
		FingerprintSHA512: kf.FingerprintSHA512,
		PublicKeyBytes:    spec.PublicKeySize,
		PrivateKeyBytes:   spec.PrivateKeySize,
		SignatureBytes:    spec.SignatureSize,
	}
	return writeFormattedOutput(cmd.OutOrStdout(), res)
}

// --- inspect ---

type inspectResult struct {
	Path              string `json:"path"`
	Scheme            string `json:"scheme"`
	HashFamily        string `json:"hash_family"`
	SecurityCategory  int    `json:"security_category"`
	PublicKeyBytes    int    `json:"public_key_bytes"`
	PrivateKeyBytes   int    `json:"private_key_bytes"`
	SignatureBytes    int    `json:"signature_bytes"`
	PublicKey         string `json:"public_key"`
	FingerprintSHA256 string `json:"fingerprint_sha256"`
	FingerprintSHA512 string `json:"fingerprint_sha512"`
	KDF               string `json:"kdf"`
	Cipher            string `json:"cipher"`
	PrivateVerified   *bool  `json:"private_verified,omitempty"`
}

func (m *inspectResult) String() string {
	if output.Format != "" {
		return output.FormatString(output.Result, m)
	}
	lines := []string{
		"FIPS 205 SLH-DSA Keyfile",
		fmt.Sprintf("  File:                %s", m.Path),
		fmt.Sprintf("  Scheme:              %s (NIST Category %d, %s)", m.Scheme, m.SecurityCategory, m.HashFamily),
		fmt.Sprintf("  Parameter Sizes:     public=%d B, private=%d B, signature=%d B",
			m.PublicKeyBytes, m.PrivateKeyBytes, m.SignatureBytes),
		fmt.Sprintf("  Public Key:          %s", m.PublicKey),
		fmt.Sprintf("  SHA-256 Fingerprint: %s", m.FingerprintSHA256),
		fmt.Sprintf("  SHA-512 Fingerprint: %s", m.FingerprintSHA512),
		fmt.Sprintf("  Encryption:          %s / %s", m.KDF, m.Cipher),
	}
	if m.PrivateVerified != nil {
		lines = append(lines, fmt.Sprintf("  Private Key Check:   verified=%t", *m.PrivateVerified))
	}
	return strings.Join(lines, "\n")
}

func newInspectCmd(opts cmdOptions) *cobra.Command {
	var (
		verifyPrivate bool
		passwordFile  string
	)

	cmd := &cobra.Command{
		Use:   "inspect <keyfile.json> [--verify-private] [--password-file <file>]",
		Short: config.TranslateInLang(_inspectCmdShorts, config.UILanguage),
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			return handleCmdError(cmd, runInspect(cmd, opts, args[0], verifyPrivate, passwordFile))
		},
	}

	cmd.Flags().BoolVar(&verifyPrivate, "verify-private", false,
		"decrypt the private key and verify cryptographic consistency with the public key")
	cmd.Flags().StringVar(&passwordFile, "password-file", "",
		"path to file containing keyfile password (used with --verify-private)")

	return cmd
}

func runInspect(cmd *cobra.Command, opts cmdOptions, path string, verifyPrivate bool, passwordFile string) error {
	kf, spec, _, pubBytes, err := ReadKeyFile(path)
	if err != nil {
		return output.NewError(output.KeystoreError, err.Error(), nil)
	}

	fp256, fp512 := Fingerprints(pubBytes)
	res := &inspectResult{
		Path:              filepath.Clean(path),
		Scheme:            spec.Name,
		HashFamily:        spec.HashFamily,
		SecurityCategory:  spec.SecurityCategory,
		PublicKeyBytes:    spec.PublicKeySize,
		PrivateKeyBytes:   spec.PrivateKeySize,
		SignatureBytes:    spec.SignatureSize,
		PublicKey:         hex.EncodeToString(pubBytes),
		FingerprintSHA256: fp256,
		FingerprintSHA512: fp512,
		KDF: fmt.Sprintf("%s (N=%d, r=%d, p=%d)",
			kf.Crypto.KDF, kf.Crypto.KDFParams.N, kf.Crypto.KDFParams.R, kf.Crypto.KDFParams.P),
		Cipher: kf.Crypto.Cipher,
	}

	if verifyPrivate {
		password, pwErr := readPassword(passwordFile, false, cmd.ErrOrStderr(), opts.promptFn)
		if pwErr != nil {
			return pwErr
		}
		_, priv, pub, decErr := DecryptPrivateKey(kf, password)
		if decErr != nil {
			return output.NewError(output.CryptoError, decErr.Error(), nil)
		}
		if checkErr := VerifyKeyPairConsistency(priv, pub); checkErr != nil {
			return output.NewError(output.CryptoError, checkErr.Error(), nil)
		}
		verified := true
		res.PrivateVerified = &verified
	}

	return writeFormattedOutput(cmd.OutOrStdout(), res)
}

// --- sign ---

type signResult struct {
	SignatureFile
	OutputPath string `json:"output_path,omitempty"`
}

func (m *signResult) String() string {
	if output.Format != "" {
		return output.FormatString(output.Result, m)
	}
	lines := []string{
		"FIPS 205 SLH-DSA Signature",
		fmt.Sprintf("  Scheme:              %s", m.Scheme),
		fmt.Sprintf("  Public Key:          %s", m.PublicKey),
		fmt.Sprintf("  SHA-256 Fingerprint: %s", m.FingerprintSHA256),
		fmt.Sprintf("  Context:             %q", m.Context),
		fmt.Sprintf("  Message SHA-256:     %s", m.MessageSHA256),
		fmt.Sprintf("  Signature:           %s", m.Signature),
	}
	if m.OutputPath != "" {
		lines = append(lines, fmt.Sprintf("  Saved To:            %s", m.OutputPath))
	}
	return strings.Join(lines, "\n")
}

func newSignCmd(opts cmdOptions) *cobra.Command {
	var (
		keyPath       string
		inPath        string
		hexMsg        string
		ctxStr        string
		outPath       string
		passwordFile  string
		deterministic bool
	)

	cmd := &cobra.Command{
		Use:   "sign --key <keyfile.json> (--in <file> | --hex <0x...>) [--ctx <domain>] [--out <sig.json>]",
		Short: config.TranslateInLang(_signCmdShorts, config.UILanguage),
		Args:  cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return handleCmdError(cmd, runSign(cmd, opts, keyPath, inPath, hexMsg, ctxStr, outPath, passwordFile, deterministic))
		},
	}

	cmd.Flags().StringVar(&keyPath, "key", "", "path to encrypted SLH-DSA keyfile (required)")
	cmd.Flags().StringVar(&inPath, "in", "", "path to message file to sign")
	cmd.Flags().StringVar(&hexMsg, "hex", "", "hex-encoded message bytes to sign (with optional 0x prefix)")
	cmd.Flags().StringVar(&ctxStr, "ctx", "", "optional FIPS 205 context string (up to 255 bytes)")
	cmd.Flags().StringVar(&outPath, "out", "", "optional output path to write detached signature JSON")
	cmd.Flags().StringVar(&passwordFile, "password-file", "", "path to file containing keyfile password")
	cmd.Flags().BoolVar(&deterministic, "deterministic", false, "use FIPS 205 deterministic signing instead of hedged randomized signing")
	_ = cmd.MarkFlagRequired("key")

	return cmd
}

func runSign(
	cmd *cobra.Command,
	opts cmdOptions,
	keyPath, inPath, hexMsg, ctxStr, outPath, passwordFile string,
	deterministic bool,
) error {
	ctxBytes, err := validateContext(ctxStr)
	if err != nil {
		return err
	}
	if err := ensureDistinctPaths("--out", outPath, []labeledPath{
		{label: "--key", path: keyPath},
		{label: "--in", path: inPath},
		{label: "--password-file", path: passwordFile},
	}); err != nil {
		return err
	}
	msgBytes, err := loadMessage(inPath, hexMsg)
	if err != nil {
		return err
	}

	kf, _, _, pubBytes, err := ReadKeyFile(keyPath)
	if err != nil {
		return output.NewError(output.KeystoreError, err.Error(), nil)
	}

	password, err := readPassword(passwordFile, false, cmd.ErrOrStderr(), opts.promptFn)
	if err != nil {
		return err
	}

	spec, priv, pub, err := DecryptPrivateKey(kf, password)
	if err != nil {
		return output.NewError(output.CryptoError, err.Error(), nil)
	}

	msg := slhdsa.NewMessage(msgBytes)
	var sig []byte
	if deterministic {
		sig, err = slhdsa.SignDeterministic(priv, msg, ctxBytes)
	} else {
		sig, err = slhdsa.SignRandomized(priv, rand.Reader, msg, ctxBytes)
	}
	if err != nil {
		return output.NewError(output.CryptoError, "failed to sign message with SLH-DSA", err)
	}

	// Self-verify before emitting the signature to guard against faulted signing or corrupted keys.
	if !slhdsa.Verify(pub, slhdsa.NewMessage(msgBytes), sig, ctxBytes) {
		return output.NewError(output.CryptoError, "generated SLH-DSA signature failed self-verification", nil)
	}

	fp256, _ := Fingerprints(pubBytes)
	msgHash := sha256.Sum256(msgBytes)
	sigDoc := SignatureFile{
		Version:           signatureFileVersion,
		Scheme:            spec.Name,
		PublicKey:         hex.EncodeToString(pubBytes),
		FingerprintSHA256: fp256,
		Context:           ctxStr,
		MessageSHA256:     hex.EncodeToString(msgHash[:]),
		Signature:         hex.EncodeToString(sig),
	}

	var savedPath string
	if outPath != "" {
		savedPath = filepath.Clean(outPath)
		raw, marshalErr := json.MarshalIndent(sigDoc, "", "  ")
		if marshalErr != nil {
			return output.NewError(output.SerializationError, "failed to encode signature JSON", marshalErr)
		}
		raw = append(raw, '\n')
		if writeErr := WriteFileAtomic(savedPath, raw, 0o644); writeErr != nil {
			return output.NewError(output.WriteFileError, "failed to write signature file", writeErr)
		}
	}

	res := &signResult{
		SignatureFile: sigDoc,
		OutputPath:    savedPath,
	}
	return writeFormattedOutput(cmd.OutOrStdout(), res)
}

// --- verify ---

type verifyResult struct {
	Valid             bool   `json:"valid"`
	Scheme            string `json:"scheme"`
	PublicKey         string `json:"public_key"`
	FingerprintSHA256 string `json:"fingerprint_sha256"`
	Context           string `json:"context,omitempty"`
	MessageSHA256     string `json:"message_sha256"`
}

func (m *verifyResult) String() string {
	if output.Format != "" {
		return output.FormatString(output.Result, m)
	}
	return fmt.Sprintf(
		"FIPS 205 SLH-DSA Signature Valid\n"+
			"  Scheme:              %s\n"+
			"  Public Key:          %s\n"+
			"  SHA-256 Fingerprint: %s\n"+
			"  Context:             %q\n"+
			"  Message SHA-256:     %s",
		m.Scheme, m.PublicKey, m.FingerprintSHA256, m.Context, m.MessageSHA256,
	)
}

type verifyFlags struct {
	pubKeyHex  string
	keyPath    string
	sigFile    string
	schemeName string
	inPath     string
	hexMsg     string
	sigHex     string
	ctxStr     string
}

func newVerifyCmd() *cobra.Command {
	var f verifyFlags

	cmd := &cobra.Command{
		Use:   "verify (--pubkey <hex> | --key <keyfile.json> | --sig-file <sig.json>) (--in <file> | --hex <0x...>) [--sig <hex>] [--ctx <domain>]",
		Short: config.TranslateInLang(_verifyCmdShorts, config.UILanguage),
		Args:  cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return handleCmdError(cmd, runVerify(cmd, f))
		},
	}

	cmd.Flags().StringVar(&f.pubKeyHex, "pubkey", "", "hex-encoded FIPS 205 SLH-DSA public key")
	cmd.Flags().StringVar(&f.keyPath, "key", "", "path to SLH-DSA keyfile (reads public key only, no password needed)")
	cmd.Flags().StringVar(&f.sigFile, "sig-file", "", "path to detached signature JSON file produced by `ioctl pqkey sign`")
	cmd.Flags().StringVar(&f.schemeName, "scheme", "",
		fmt.Sprintf("FIPS 205 SLH-DSA scheme (%s)", strings.Join(SupportedSchemeNames(), ", ")))
	cmd.Flags().StringVar(&f.inPath, "in", "", "path to message file to verify")
	cmd.Flags().StringVar(&f.hexMsg, "hex", "", "hex-encoded message bytes to verify (with optional 0x prefix)")
	cmd.Flags().StringVar(&f.sigHex, "sig", "", "hex-encoded SLH-DSA signature")
	cmd.Flags().StringVar(&f.ctxStr, "ctx", "", "optional FIPS 205 context string (up to 255 bytes)")

	return cmd
}

func runVerify(cmd *cobra.Command, f verifyFlags) error {
	msgBytes, err := loadMessage(f.inPath, f.hexMsg)
	if err != nil {
		return err
	}

	spec, pub, pubBytes, sigBytes, effectiveCtx, err := resolveVerifyInputs(cmd, f)
	if err != nil {
		return err
	}

	ctxBytes, err := validateContext(effectiveCtx)
	if err != nil {
		return err
	}
	if len(sigBytes) != spec.SignatureSize {
		return output.NewError(
			output.ValidationError,
			fmt.Sprintf("invalid signature length %d for %s (expected %d bytes)", len(sigBytes), spec.Name, spec.SignatureSize),
			nil,
		)
	}

	if !slhdsa.Verify(pub, slhdsa.NewMessage(msgBytes), sigBytes, ctxBytes) {
		return output.NewError(output.CryptoError, "SLH-DSA signature verification failed", nil)
	}

	fp256, _ := Fingerprints(pubBytes)
	msgHash := sha256.Sum256(msgBytes)
	res := &verifyResult{
		Valid:             true,
		Scheme:            spec.Name,
		PublicKey:         hex.EncodeToString(pubBytes),
		FingerprintSHA256: fp256,
		Context:           effectiveCtx,
		MessageSHA256:     hex.EncodeToString(msgHash[:]),
	}
	return writeFormattedOutput(cmd.OutOrStdout(), res)
}

type loadedVerifyKey struct {
	spec     SchemeSpec
	pubBytes []byte
}

func loadSignatureFile(path string) (*SignatureFile, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, output.NewError(
			output.ReadFileError, fmt.Sprintf("failed to read signature file %q", path), err,
		)
	}
	var doc SignatureFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, output.NewError(output.SerializationError, "failed to parse signature JSON", err)
	}
	if doc.Version != 0 && doc.Version != signatureFileVersion {
		return nil, output.NewError(
			output.ValidationError, fmt.Sprintf("unsupported signature file version %d", doc.Version), nil,
		)
	}
	return &doc, nil
}

func resolveVerifyContext(cmd *cobra.Command, f verifyFlags, sigDoc *SignatureFile) (string, error) {
	if sigDoc == nil {
		return f.ctxStr, nil
	}
	if !cmd.Flags().Changed("ctx") {
		return sigDoc.Context, nil
	}
	if sigDoc.Context != "" && sigDoc.Context != f.ctxStr {
		return "", output.NewError(
			output.ValidationError,
			fmt.Sprintf("context mismatch: --ctx %q does not match signature file context %q", f.ctxStr, sigDoc.Context),
			nil,
		)
	}
	return f.ctxStr, nil
}

func resolveVerifyInputs(
	cmd *cobra.Command,
	f verifyFlags,
) (SchemeSpec, *slhdsa.PublicKey, []byte, []byte, string, error) {
	if f.pubKeyHex != "" && f.keyPath != "" {
		return SchemeSpec{}, nil, nil, nil, "", output.NewError(output.FlagError, "specify only one of --pubkey or --key", nil)
	}
	if f.sigFile != "" && f.sigHex != "" {
		return SchemeSpec{}, nil, nil, nil, "", output.NewError(output.FlagError, "specify only one of --sig-file or --sig", nil)
	}

	sigDoc, err := loadSignatureFile(f.sigFile)
	if err != nil {
		return SchemeSpec{}, nil, nil, nil, "", err
	}

	var loadedKey *loadedVerifyKey
	if f.keyPath != "" {
		_, keySpec, _, keyPubBytes, keyErr := ReadKeyFile(f.keyPath)
		if keyErr != nil {
			return SchemeSpec{}, nil, nil, nil, "", output.NewError(output.KeystoreError, keyErr.Error(), nil)
		}
		loadedKey = &loadedVerifyKey{spec: keySpec, pubBytes: keyPubBytes}
	}

	spec, err := resolveVerifyScheme(f, sigDoc, loadedKey)
	if err != nil {
		return SchemeSpec{}, nil, nil, nil, "", err
	}

	pub, pubBytes, err := resolveVerifyPublicKey(spec, f, sigDoc, loadedKey)
	if err != nil {
		return SchemeSpec{}, nil, nil, nil, "", err
	}

	sigHex := f.sigHex
	if sigDoc != nil {
		sigHex = sigDoc.Signature
	}
	if sigHex == "" {
		return SchemeSpec{}, nil, nil, nil, "", output.NewError(output.FlagError, "either --sig or --sig-file is required", nil)
	}
	sigBytes, err := decodeHexString(sigHex)
	if err != nil {
		return SchemeSpec{}, nil, nil, nil, "", output.NewError(output.InputError, "invalid signature hex", err)
	}

	effectiveCtx, err := resolveVerifyContext(cmd, f, sigDoc)
	if err != nil {
		return SchemeSpec{}, nil, nil, nil, "", err
	}

	return spec, pub, pubBytes, sigBytes, effectiveCtx, nil
}

func resolveVerifyScheme(f verifyFlags, sigDoc *SignatureFile, loadedKey *loadedVerifyKey) (SchemeSpec, error) {
	var (
		resolved bool
		spec     SchemeSpec
	)
	bindScheme := func(source, name string) error {
		parsed, err := ParseScheme(name)
		if err != nil {
			return output.NewError(output.ValidationError, fmt.Sprintf("invalid %s scheme: %v", source, err), nil)
		}
		if resolved && parsed.ID != spec.ID {
			return output.NewError(
				output.ValidationError,
				fmt.Sprintf("scheme mismatch: %s specifies %s, expected %s", source, parsed.Name, spec.Name),
				nil,
			)
		}
		spec = parsed
		resolved = true
		return nil
	}

	if f.schemeName != "" {
		if err := bindScheme("--scheme", f.schemeName); err != nil {
			return SchemeSpec{}, err
		}
	}
	if loadedKey != nil {
		if err := bindScheme("--key", loadedKey.spec.Name); err != nil {
			return SchemeSpec{}, err
		}
	}
	if sigDoc != nil && sigDoc.Scheme != "" {
		if err := bindScheme("--sig-file", sigDoc.Scheme); err != nil {
			return SchemeSpec{}, err
		}
	}
	if !resolved {
		return SchemeSpec{}, output.NewError(
			output.FlagError,
			"unable to determine SLH-DSA scheme; provide --scheme, --key, or --sig-file",
			nil,
		)
	}
	return spec, nil
}

func resolveVerifyPublicKey(
	spec SchemeSpec,
	f verifyFlags,
	sigDoc *SignatureFile,
	loadedKey *loadedVerifyKey,
) (*slhdsa.PublicKey, []byte, error) {
	var pubBytes []byte
	switch {
	case loadedKey != nil:
		pubBytes = loadedKey.pubBytes
	case f.pubKeyHex != "":
		decoded, err := decodeHexString(f.pubKeyHex)
		if err != nil {
			return nil, nil, output.NewError(output.InputError, "invalid --pubkey hex", err)
		}
		pubBytes = decoded
	case sigDoc != nil && sigDoc.PublicKey != "":
		decoded, err := decodeHexString(sigDoc.PublicKey)
		if err != nil {
			return nil, nil, output.NewError(output.InputError, "invalid public key hex in signature file", err)
		}
		pubBytes = decoded
	default:
		return nil, nil, output.NewError(output.FlagError, "one of --pubkey, --key, or --sig-file (with public_key) is required", nil)
	}

	if len(pubBytes) != spec.PublicKeySize {
		return nil, nil, output.NewError(
			output.ValidationError,
			fmt.Sprintf("invalid public key length %d for %s (expected %d bytes)", len(pubBytes), spec.Name, spec.PublicKeySize),
			nil,
		)
	}

	// If caller pinned a public key (--key or --pubkey) AND provided --sig-file with a public_key, enforce match.
	if sigDoc != nil && sigDoc.PublicKey != "" && (f.keyPath != "" || f.pubKeyHex != "") {
		sigPubBytes, err := decodeHexString(sigDoc.PublicKey)
		if err != nil {
			return nil, nil, output.NewError(output.InputError, "invalid public key hex in signature file", err)
		}
		if !bytes.Equal(pubBytes, sigPubBytes) {
			return nil, nil, output.NewError(
				output.ValidationError,
				"public key in --sig-file does not match provided --key/--pubkey",
				nil,
			)
		}
	}

	pub := slhdsa.PublicKey{ID: spec.ID}
	if err := pub.UnmarshalBinary(pubBytes); err != nil {
		return nil, nil, output.NewError(output.ValidationError, "failed to unmarshal SLH-DSA public key", err)
	}
	return &pub, pubBytes, nil
}

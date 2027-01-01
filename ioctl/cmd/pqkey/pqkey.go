// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqkey

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/iotexproject/iotex-core/v2/ioctl/config"
	"github.com/iotexproject/iotex-core/v2/ioctl/output"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

// Multi-language support
var (
	_pqkeyCmdShorts = map[config.Language]string{
		config.English: "Manage offline NIST FIPS 204 ML-DSA / FIPS 205 SLH-DSA post-quantum keys and signatures",
		config.Chinese: "管理离线 NIST FIPS 204 ML-DSA / FIPS 205 SLH-DSA 后量子密钥与签名",
	}
	_generateCmdShorts = map[config.Language]string{
		config.English: "Generate an encrypted offline ML-DSA or SLH-DSA keyfile",
		config.Chinese: "生成加密的离线 ML-DSA 或 SLH-DSA 密钥文件",
	}
	_inspectCmdShorts = map[config.Language]string{
		config.English: "Inspect an offline ML-DSA or SLH-DSA keyfile",
		config.Chinese: "查看离线 ML-DSA 或 SLH-DSA 密钥文件信息",
	}
	_signCmdShorts = map[config.Language]string{
		config.English: "Sign a file or hex payload offline with an ML-DSA or SLH-DSA keyfile",
		config.Chinese: "使用 ML-DSA 或 SLH-DSA 密钥文件离线签名文件或十六进制数据",
	}
	_verifyCmdShorts = map[config.Language]string{
		config.English: "Verify a detached ML-DSA or SLH-DSA signature offline",
		config.Chinese: "离线验证 ML-DSA 或 SLH-DSA 分离签名",
	}
)

// PQKeyCmd represents the top-level `ioctl pqkey` command.
var PQKeyCmd = NewPQKeyCmd()

// cmdOptions allows tests to inject lightweight scrypt parameters, password readers
// or a faulty signer without exposing insecure flags on the CLI.
type cmdOptions struct {
	scrypt    ScryptConfig
	promptFn  func() (string, error)
	signFn    signFunc       // nil means SchemeSpec.Sign
	hostCheck hostCheckHooks // zero value means real CPU detection and signing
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
		newHostCheckCmd(opts),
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

// schemeFlagUsage describes the --scheme / --alg flag values.
func schemeFlagUsage(prefix string) string {
	return fmt.Sprintf("%s (%s; IIP-64 IDs 0x0002, 0x0012, 0x0022 also accepted)",
		prefix, strings.Join(SupportedSchemeNames(), ", "))
}

// resolveSchemeFlag returns the scheme named by --scheme or its alias --alg,
// rejecting the two if they name different schemes.
func resolveSchemeFlag(cmd *cobra.Command, scheme, alg string) (string, error) {
	if !cmd.Flags().Changed("alg") {
		return scheme, nil
	}
	if cmd.Flags().Changed("scheme") {
		s, sErr := ParseScheme(scheme)
		a, aErr := ParseScheme(alg)
		if sErr != nil || aErr != nil || s.Name != a.Name {
			return "", output.NewError(
				output.FlagError,
				fmt.Sprintf("--scheme %q and --alg %q do not name the same scheme", clip(scheme, 64), clip(alg, 64)),
				nil,
			)
		}
	}
	return alg, nil
}

// --- generate ---

type generateResult struct {
	Path              string `json:"path"`
	Scheme            string `json:"scheme"`
	AlgID             string `json:"alg_id,omitempty"`
	PublicKey         string `json:"public_key"`
	FingerprintSHA256 string `json:"fingerprint_sha256"`
	FingerprintSHA512 string `json:"fingerprint_sha512"`
	PublicKeyBytes    int    `json:"public_key_bytes"`
	PrivateKeyBytes   int    `json:"private_key_bytes"`
	SignatureBytes    int    `json:"signature_bytes"`

	label string
}

func (m *generateResult) String() string {
	if output.Format != "" {
		return output.FormatString(output.Result, m)
	}
	return fmt.Sprintf(
		"Generated %s keyfile\n"+
			"  File:               %s\n"+
			"  Scheme:             %s\n"+
			"  Public Key (%d B):  %s\n"+
			"  SHA-256 Fingerprint:%s\n"+
			"  SHA-512 Fingerprint:%s\n"+
			"  Private Key Size:   %d bytes\n"+
			"  Signature Size:     %d bytes",
		m.label, m.Path, m.Scheme, m.PublicKeyBytes, m.PublicKey,
		" "+m.FingerprintSHA256, " "+m.FingerprintSHA512,
		m.PrivateKeyBytes, m.SignatureBytes,
	)
}

func newGenerateCmd(opts cmdOptions) *cobra.Command {
	var (
		schemeName   string
		algName      string
		outPath      string
		passwordFile string
		force        bool
	)

	cmd := &cobra.Command{
		Use:     "generate --out <keyfile.json> [--scheme <scheme>] [--password-file <file>]",
		Aliases: []string{"new"},
		Short:   config.TranslateInLang(_generateCmdShorts, config.UILanguage),
		Args:    cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			name, err := resolveSchemeFlag(cmd, schemeName, algName)
			if err != nil {
				return handleCmdError(cmd, err)
			}
			return handleCmdError(cmd, runGenerate(cmd, opts, name, outPath, passwordFile, force))
		},
	}

	cmd.Flags().StringVar(&schemeName, "scheme", DefaultSchemeName, schemeFlagUsage("signature scheme"))
	cmd.Flags().StringVar(&algName, "alg", "", "alias of --scheme")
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

	password, err := readPassword(passwordFile, spec.Family, true, cmd.ErrOrStderr(), opts.promptFn)
	if err != nil {
		return err
	}

	kf, err := GenerateKeyFile(spec, password, opts.scrypt)
	if err != nil {
		return output.NewError(output.CryptoError, fmt.Sprintf("failed to generate encrypted %s keyfile", spec.Family), err)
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
		AlgID:             spec.AlgIDHex(),
		PublicKey:         kf.PublicKey,
		FingerprintSHA256: kf.FingerprintSHA256,
		FingerprintSHA512: kf.FingerprintSHA512,
		PublicKeyBytes:    spec.PublicKeySize,
		PrivateKeyBytes:   spec.PrivateKeySize,
		SignatureBytes:    spec.SignatureSize,
		label:             spec.Label(),
	}
	return writeFormattedOutput(cmd.OutOrStdout(), res)
}

// --- inspect ---

type inspectResult struct {
	Path              string `json:"path"`
	Scheme            string `json:"scheme"`
	AlgID             string `json:"alg_id,omitempty"`
	Family            string `json:"family"`
	HashFamily        string `json:"hash_family"`
	SecurityCategory  int    `json:"security_category"`
	PublicKeyBytes    int    `json:"public_key_bytes"`
	PrivateKeyBytes   int    `json:"private_key_bytes"`
	SignatureBytes    int    `json:"signature_bytes"`
	PublicKey         string `json:"public_key"`
	FingerprintSHA256 string `json:"fingerprint_sha256"`
	FingerprintSHA512 string `json:"fingerprint_sha512"`
	// Keccak256Pubkey is keccak256(pk): IIP-66 authKeyHash, issue #5122 wording.
	Keccak256Pubkey string `json:"keccak256_pubkey"`
	// KeyHash is keccak256(uint16_be(algID) || keccak256(pk)): IIP-64 keyHash.
	// Empty for schemes without an IIP-64 algorithm ID.
	KeyHash         string `json:"key_hash,omitempty"`
	KDF             string `json:"kdf,omitempty"`
	Cipher          string `json:"cipher,omitempty"`
	PrivateVerified *bool  `json:"private_verified,omitempty"`

	label       string
	description string
	fromPubKey  bool // input was a raw public-key file, not a keyfile
}

// printablePath returns p, or its quoted form when it contains control or
// non-printable characters that could forge terminal output.
func printablePath(p string) string {
	for _, r := range p {
		if !unicode.IsPrint(r) {
			return strconv.QuoteToASCII(p)
		}
	}
	return p
}

func (m *inspectResult) String() string {
	if output.Format != "" {
		return output.FormatString(output.Result, m)
	}
	title := "Keyfile"
	if m.fromPubKey {
		title = "Public Key"
	}
	lines := []string{
		m.label + " " + title,
		fmt.Sprintf("  File:                %s", printablePath(m.Path)),
		fmt.Sprintf("  Scheme:              %s (NIST Category %d, %s)", m.Scheme, m.SecurityCategory, m.description),
		fmt.Sprintf("  Algorithm ID:        %s (IIP-64)", algIDOrNone(m.AlgID)),
		fmt.Sprintf("  Parameter Sizes:     public=%d B, private=%d B, signature=%d B",
			m.PublicKeyBytes, m.PrivateKeyBytes, m.SignatureBytes),
		fmt.Sprintf("  Public Key:          %s", m.PublicKey),
		fmt.Sprintf("  SHA-256 Fingerprint: %s", m.FingerprintSHA256),
		fmt.Sprintf("  SHA-512 Fingerprint: %s", m.FingerprintSHA512),
		fmt.Sprintf("  keccak256(pubkey):   %s", m.Keccak256Pubkey),
		"                       = keccak256(pk); IIP-66 authKeyHash, issue #5122 (iips@" + iipsRefCommit + ")",
	}
	if m.KeyHash != "" {
		lines = append(lines,
			fmt.Sprintf("  IIP-64 keyHash:      %s", m.KeyHash),
			"                       = keccak256(uint16_be(algID) || keccak256(pk)); IIP-64 (iips@"+iipsRefCommit+")",
		)
	}
	if m.KDF != "" {
		lines = append(lines, fmt.Sprintf("  Encryption:          %s / %s", m.KDF, m.Cipher))
	}
	if m.PrivateVerified != nil {
		lines = append(lines, fmt.Sprintf("  Private Key Check:   verified=%t", *m.PrivateVerified))
	}
	return strings.Join(lines, "\n")
}

// describeCrypto summarises the keyfile encryption for display. Only the
// recognised fixed names and validated scrypt cost parameters are shown; any
// other value from the file is reported as "unrecognized" and never echoed.
func describeCrypto(kf *KeyFile) (kdf, cipher string) {
	kdf, cipher = "unrecognized", "unrecognized"
	p := kf.Crypto.KDFParams
	if kf.Crypto.KDF == kdfScrypt && validateScryptParams(p.N, p.R, p.P) == nil {
		kdf = fmt.Sprintf("%s (N=%d, r=%d, p=%d)", kdfScrypt, p.N, p.R, p.P)
	}
	if kf.Crypto.Cipher == cipherAESGCM {
		cipher = cipherAESGCM
	}
	return kdf, cipher
}

func algIDOrNone(id string) string {
	if id == "" {
		return "none"
	}
	return id
}

func newInspectCmd(opts cmdOptions) *cobra.Command {
	var (
		verifyPrivate bool
		passwordFile  string
		pubKeyFile    string
		schemeName    string
		algName       string
	)

	cmd := &cobra.Command{
		Use: "inspect (<keyfile.json> | --pubkey-file <pub.hex> --scheme <scheme>) [--verify-private] [--password-file <file>]",
		Long: "Inspect an offline keyfile or a raw public key without decrypting anything.\n\n" +
			"Only the public fields of a keyfile are read; no password is needed unless --verify-private is given.\n" +
			"A --pubkey-file holds one hex-encoded public key (optional 0x prefix) and needs --scheme, because the\n" +
			"key bytes alone do not identify the algorithm. Inputs must be regular files (or a named pipe) and are\n" +
			"size-limited.",
		Short: config.TranslateInLang(_inspectCmdShorts, config.UILanguage),
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			name, err := resolveSchemeFlag(cmd, schemeName, algName)
			if err != nil {
				return handleCmdError(cmd, err)
			}
			return handleCmdError(cmd, runInspect(cmd, opts, args, pubKeyFile, name, verifyPrivate, passwordFile))
		},
	}

	cmd.Flags().StringVar(&pubKeyFile, "pubkey-file", "",
		"file containing a hex-encoded public key to inspect (requires --scheme)")
	cmd.Flags().StringVar(&schemeName, "scheme", "", schemeFlagUsage("signature scheme of --pubkey-file"))
	cmd.Flags().StringVar(&algName, "alg", "", "alias of --scheme")

	cmd.Flags().BoolVar(&verifyPrivate, "verify-private", false,
		"decrypt the private key and verify cryptographic consistency with the public key")
	cmd.Flags().StringVar(&passwordFile, "password-file", "",
		"path to file containing keyfile password (used with --verify-private)")

	return cmd
}

// readPubKeyFile loads a hex-encoded raw public key for the given scheme.
func readPubKeyFile(path, schemeName string) (SchemeSpec, []byte, error) {
	if schemeName == "" {
		return SchemeSpec{}, nil, output.NewError(output.FlagError, "--pubkey-file requires --scheme", nil)
	}
	spec, err := ParseScheme(schemeName)
	if err != nil {
		return SchemeSpec{}, nil, output.NewError(output.ValidationError, err.Error(), nil)
	}
	data, err := readBoundedFile(path, maxPubKeyFileBytes)
	if err != nil {
		return SchemeSpec{}, nil, output.NewError(output.ReadFileError, fmt.Sprintf("failed to read public key file %q: %v", path, err), nil)
	}
	pub, err := decodeHexString(string(data))
	if err != nil {
		return SchemeSpec{}, nil, output.NewError(output.InputError, "public key file is not valid hex", nil)
	}
	if len(pub) != spec.PublicKeySize {
		return SchemeSpec{}, nil, output.NewError(output.ValidationError,
			fmt.Sprintf("invalid public key length %d for %s (expected %d bytes)", len(pub), spec.Name, spec.PublicKeySize), nil)
	}
	if err := spec.checkPublicKey(pub); err != nil {
		return SchemeSpec{}, nil, output.NewError(output.ValidationError,
			fmt.Sprintf("failed to unmarshal %s public key", spec.Name), nil)
	}
	return spec, pub, nil
}

func runInspect(
	cmd *cobra.Command,
	opts cmdOptions,
	args []string,
	pubKeyFile, schemeName string,
	verifyPrivate bool,
	passwordFile string,
) error {
	var (
		kf       *KeyFile
		spec     SchemeSpec
		pubBytes []byte
		path     string
		err      error
	)
	switch {
	case pubKeyFile != "" && len(args) > 0:
		return output.NewError(output.FlagError, "specify either a keyfile argument or --pubkey-file, not both", nil)
	case pubKeyFile != "":
		if verifyPrivate {
			return output.NewError(output.FlagError, "--verify-private requires a keyfile, not --pubkey-file", nil)
		}
		path = pubKeyFile
		spec, pubBytes, err = readPubKeyFile(pubKeyFile, schemeName)
		if err != nil {
			return err
		}
	case len(args) == 1:
		if schemeName != "" {
			return output.NewError(output.FlagError, "--scheme/--alg apply only to --pubkey-file; a keyfile names its own scheme", nil)
		}
		path = args[0]
		kf, spec, pubBytes, err = ReadKeyFile(path)
		if err != nil {
			return output.NewError(output.KeystoreError, err.Error(), nil)
		}
	default:
		return output.NewError(output.FlagError, "provide a keyfile argument or --pubkey-file", nil)
	}

	fp256, fp512 := Fingerprints(pubBytes)
	res := &inspectResult{
		Path:              filepath.Clean(path),
		Keccak256Pubkey:   PubKeyKeccak(pubBytes),
		Scheme:            spec.Name,
		AlgID:             spec.AlgIDHex(),
		Family:            spec.Family,
		HashFamily:        spec.HashFamily,
		SecurityCategory:  spec.SecurityCategory,
		PublicKeyBytes:    spec.PublicKeySize,
		PrivateKeyBytes:   spec.PrivateKeySize,
		SignatureBytes:    spec.SignatureSize,
		PublicKey:         hex.EncodeToString(pubBytes),
		FingerprintSHA256: fp256,
		FingerprintSHA512: fp512,
		label:             spec.Label(),
		description:       spec.description(),
	}
	if spec.AlgID != 0 {
		res.KeyHash = KeyHash(spec.AlgID, pubBytes)
	}
	if kf != nil {
		res.KDF, res.Cipher = describeCrypto(kf)
	} else {
		res.fromPubKey = true
	}

	if verifyPrivate && kf != nil {
		password, pwErr := readPassword(passwordFile, spec.Family, false, cmd.ErrOrStderr(), opts.promptFn)
		if pwErr != nil {
			return pwErr
		}
		_, priv, pub, decErr := DecryptPrivateKey(kf, password)
		if decErr != nil {
			return output.NewError(output.CryptoError, decErr.Error(), nil)
		}
		defer clear(priv)
		if checkErr := VerifyKeyPairConsistency(spec, priv, pub); checkErr != nil {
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

	label string
}

func (m *signResult) String() string {
	if output.Format != "" {
		return output.FormatString(output.Result, m)
	}
	lines := []string{
		m.label + " Signature",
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

	cmd.Flags().StringVar(&keyPath, "key", "", "path to encrypted ML-DSA or SLH-DSA keyfile (required)")
	cmd.Flags().StringVar(&inPath, "in", "", "path to message file to sign")
	cmd.Flags().StringVar(&hexMsg, "hex", "", "hex-encoded message bytes to sign (with optional 0x prefix)")
	cmd.Flags().StringVar(&ctxStr, "ctx", "", "optional FIPS 204/205 context string (up to 255 bytes)")
	cmd.Flags().StringVar(&outPath, "out", "", "optional output path to write detached signature JSON")
	cmd.Flags().StringVar(&passwordFile, "password-file", "", "path to file containing keyfile password")
	cmd.Flags().BoolVar(&deterministic, "deterministic", false,
		"use FIPS 204/205 deterministic signing instead of hedged randomized signing")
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

	kf, keySpec, pubBytes, err := ReadKeyFile(keyPath)
	if err != nil {
		return output.NewError(output.KeystoreError, err.Error(), nil)
	}

	password, err := readPassword(passwordFile, keySpec.Family, false, cmd.ErrOrStderr(), opts.promptFn)
	if err != nil {
		return err
	}

	spec, priv, _, err := DecryptPrivateKey(kf, password)
	if err != nil {
		return output.NewError(output.CryptoError, err.Error(), nil)
	}
	defer clear(priv)

	// Verify-before-release: the signature is only written or printed once it
	// verifies against the keyfile public key, message and context.
	sig, err := signAndVerify(opts.signFn, spec, priv, pubBytes, msgBytes, ctxBytes, deterministic)
	if err != nil {
		return output.NewError(output.CryptoError, err.Error(), nil)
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
		label:         spec.Label(),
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

	label string
}

func (m *verifyResult) String() string {
	if output.Format != "" {
		return output.FormatString(output.Result, m)
	}
	return fmt.Sprintf(
		"%s Signature Valid\n"+
			"  Scheme:              %s\n"+
			"  Public Key:          %s\n"+
			"  SHA-256 Fingerprint: %s\n"+
			"  Context:             %q\n"+
			"  Message SHA-256:     %s",
		m.label, m.Scheme, m.PublicKey, m.FingerprintSHA256, m.Context, m.MessageSHA256,
	)
}

type verifyFlags struct {
	pubKeyHex  string
	keyPath    string
	sigFile    string
	schemeName string
	algName    string
	inPath     string
	hexMsg     string
	sigHex     string
	ctxStr     string
}

func newVerifyCmd() *cobra.Command {
	var f verifyFlags

	cmd := &cobra.Command{
		Use:   "verify (--key <keyfile> | --pubkey <hex>) (--sig-file <sig.json> | --sig <hex>) (--in <file> | --hex <0x...>) [--ctx <domain>]",
		Short: config.TranslateInLang(_verifyCmdShorts, config.UILanguage),
		Long: "Verify a detached ML-DSA or SLH-DSA signature offline.\n\n" +
			"The expected signer must always be pinned with --key or --pubkey (with --scheme),\n" +
			"and any non-empty domain context must be pinned with --ctx, including when\n" +
			"--sig-file is used. Metadata embedded in a signature file (public_key, scheme,\n" +
			"context, hashes) is self-asserted by whoever produced the file and is never\n" +
			"trusted on its own; when present, it must match the pinned inputs or verification fails.",
		Example: "  ioctl pqkey verify --key signer.pqkey.json --sig-file sig.json --in msg.bin\n" +
			"  ioctl pqkey verify --pubkey 0x<hex> --scheme ML-DSA-65 --sig-file sig.json --in msg.bin\n" +
			"  ioctl pqkey verify --pubkey 0x<hex> --scheme ML-DSA-65 --sig 0x<hex> --hex 0xdeadbeef --ctx iotex:validator:v1",
		Args: cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			name, err := resolveSchemeFlag(cmd, f.schemeName, f.algName)
			if err != nil {
				return handleCmdError(cmd, err)
			}
			resolved := f
			resolved.schemeName = name
			return handleCmdError(cmd, runVerify(cmd, resolved))
		},
	}

	cmd.Flags().StringVar(&f.pubKeyHex, "pubkey", "",
		"hex-encoded ML-DSA or SLH-DSA public key of the expected signer (this or --key is required)")
	cmd.Flags().StringVar(&f.keyPath, "key", "",
		"path to the expected signer's ML-DSA or SLH-DSA keyfile (reads public key only, no password needed; this or --pubkey is required)")
	cmd.Flags().StringVar(&f.sigFile, "sig-file", "",
		"detached `sig.json` produced by ioctl pqkey sign (still requires --key or --pubkey; its embedded public_key must match)")
	cmd.Flags().StringVar(&f.schemeName, "scheme", "", schemeFlagUsage("signature scheme"))
	cmd.Flags().StringVar(&f.algName, "alg", "", "alias of --scheme")
	cmd.Flags().StringVar(&f.inPath, "in", "", "path to message file to verify")
	cmd.Flags().StringVar(&f.hexMsg, "hex", "", "hex-encoded message bytes to verify (with optional 0x prefix)")
	cmd.Flags().StringVar(&f.sigHex, "sig", "", "hex-encoded ML-DSA or SLH-DSA signature")
	cmd.Flags().StringVar(&f.ctxStr, "ctx", "", "optional FIPS 204/205 context string (up to 255 bytes)")

	return cmd
}

func runVerify(cmd *cobra.Command, f verifyFlags) error {
	msgBytes, err := loadMessage(f.inPath, f.hexMsg)
	if err != nil {
		return err
	}

	spec, pubBytes, sigBytes, effectiveCtx, sigDoc, err := resolveVerifyInputs(cmd, f)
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

	if verr := spec.Verify(pubBytes, msgBytes, ctxBytes, sigBytes); verr != nil {
		if errors.Is(verr, pqcrypto.ErrVerifyFailed) {
			return output.NewError(output.CryptoError, fmt.Sprintf("%s signature verification failed", spec.Family), nil)
		}
		return output.NewError(output.ValidationError, fmt.Sprintf("%s signature rejected", spec.Family), verr)
	}

	fp256, _ := Fingerprints(pubBytes)
	msgHash := sha256.Sum256(msgBytes)
	msgHashHex := hex.EncodeToString(msgHash[:])
	if sigDoc != nil && sigDoc.MessageSHA256 != "" && !strings.EqualFold(sigDoc.MessageSHA256, msgHashHex) {
		return output.NewError(
			output.ValidationError,
			"message_sha256 in --sig-file does not match verified message",
			nil,
		)
	}
	res := &verifyResult{
		Valid:             true,
		Scheme:            spec.Name,
		PublicKey:         hex.EncodeToString(pubBytes),
		FingerprintSHA256: fp256,
		Context:           effectiveCtx,
		MessageSHA256:     msgHashHex,
		label:             spec.Label(),
	}
	return writeFormattedOutput(cmd.OutOrStdout(), res)
}

// missingPinnedKeyError is returned when verify is called without --key or
// --pubkey. withSigFile selects the message that explains why the public_key
// embedded in a signature file cannot stand in for a pinned key.
func missingPinnedKeyError(withSigFile bool) error {
	if withSigFile {
		return output.NewError(
			output.FlagError,
			"--key or --pubkey is required with --sig-file to authenticate the signer; "+
				"the public_key embedded in the signature file is self-asserted and is not trusted on its own",
			nil,
		)
	}
	return output.NewError(
		output.FlagError,
		"one of --key or --pubkey is required to specify the expected signer's public key",
		nil,
	)
}

type loadedVerifyKey struct {
	spec     SchemeSpec
	pubBytes []byte
}

func loadSignatureFile(path string) (*SignatureFile, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := readBoundedFile(path, maxSigFileBytes)
	if err != nil {
		return nil, output.NewError(
			output.ReadFileError, fmt.Sprintf("failed to read signature file %q", printablePath(path)), err,
		)
	}
	var doc SignatureFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, output.NewError(output.SerializationError, "failed to parse signature JSON", jsonShapeErrorFor("signature file", err))
	}
	if doc.Version != 0 && doc.Version != signatureFileVersion {
		return nil, output.NewError(
			output.ValidationError, fmt.Sprintf("unsupported signature file version %d", doc.Version), nil,
		)
	}
	return &doc, nil
}

func resolveVerifyContext(_ *cobra.Command, f verifyFlags, sigDoc *SignatureFile) (string, error) {
	if sigDoc == nil {
		return f.ctxStr, nil
	}
	// Never adopt sigDoc.Context from an untrusted signature file when --ctx is
	// omitted: FIPS 204/205 domain separation requires the verifier to pin the
	// expected context (default "").
	if sigDoc.Context != f.ctxStr {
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
) (SchemeSpec, []byte, []byte, string, *SignatureFile, error) {
	if f.pubKeyHex != "" && f.keyPath != "" {
		return SchemeSpec{}, nil, nil, "", nil, output.NewError(output.FlagError, "specify only one of --pubkey or --key", nil)
	}
	if f.sigFile != "" && f.sigHex != "" {
		return SchemeSpec{}, nil, nil, "", nil, output.NewError(output.FlagError, "specify only one of --sig-file or --sig", nil)
	}
	// Fail closed: the expected signer must always be pinned by the caller.
	// A signature file's public_key is self-asserted by whoever produced the
	// file, so trusting it would let anyone "verify" their own signature.
	if f.pubKeyHex == "" && f.keyPath == "" {
		return SchemeSpec{}, nil, nil, "", nil, missingPinnedKeyError(f.sigFile != "")
	}

	sigDoc, err := loadSignatureFile(f.sigFile)
	if err != nil {
		return SchemeSpec{}, nil, nil, "", nil, err
	}

	var loadedKey *loadedVerifyKey
	if f.keyPath != "" {
		_, keySpec, keyPubBytes, keyErr := ReadKeyFile(f.keyPath)
		if keyErr != nil {
			return SchemeSpec{}, nil, nil, "", nil, output.NewError(output.KeystoreError, keyErr.Error(), nil)
		}
		loadedKey = &loadedVerifyKey{spec: keySpec, pubBytes: keyPubBytes}
	}

	spec, err := resolveVerifyScheme(f, sigDoc, loadedKey)
	if err != nil {
		return SchemeSpec{}, nil, nil, "", nil, err
	}

	pubBytes, err := resolveVerifyPublicKey(spec, f, sigDoc, loadedKey)
	if err != nil {
		return SchemeSpec{}, nil, nil, "", nil, err
	}

	sigHex := f.sigHex
	if sigDoc != nil {
		sigHex = sigDoc.Signature
	}
	if sigHex == "" {
		return SchemeSpec{}, nil, nil, "", nil, output.NewError(output.FlagError, "either --sig or --sig-file is required", nil)
	}
	sigBytes, err := decodeHexString(sigHex)
	if err != nil {
		return SchemeSpec{}, nil, nil, "", nil, output.NewError(output.InputError, "invalid signature hex", err)
	}

	effectiveCtx, err := resolveVerifyContext(cmd, f, sigDoc)
	if err != nil {
		return SchemeSpec{}, nil, nil, "", nil, err
	}

	return spec, pubBytes, sigBytes, effectiveCtx, sigDoc, nil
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
		if resolved && parsed.Name != spec.Name {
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
	// Fail closed: never adopt the scheme solely from an untrusted --sig-file.
	// Raw --pubkey bytes (e.g. 48-byte SLH-DSA-192s) can match multiple schemes,
	// so the caller must pin the scheme via --scheme or --key.
	if !resolved {
		return SchemeSpec{}, output.NewError(
			output.FlagError,
			"--scheme is required with --pubkey; the scheme in --sig-file is self-asserted and is not trusted on its own",
			nil,
		)
	}
	if sigDoc != nil && sigDoc.Scheme != "" {
		if err := bindScheme("--sig-file", sigDoc.Scheme); err != nil {
			return SchemeSpec{}, err
		}
	}
	return spec, nil
}

func resolveVerifyPublicKey(
	spec SchemeSpec,
	f verifyFlags,
	sigDoc *SignatureFile,
	loadedKey *loadedVerifyKey,
) ([]byte, error) {
	var pubBytes []byte
	switch {
	case loadedKey != nil:
		pubBytes = loadedKey.pubBytes
	case f.pubKeyHex != "":
		decoded, err := decodeHexString(f.pubKeyHex)
		if err != nil {
			return nil, output.NewError(output.InputError, "invalid --pubkey hex", err)
		}
		pubBytes = decoded
	default:
		// Never fall back to the signature file's self-asserted public_key.
		return nil, missingPinnedKeyError(sigDoc != nil)
	}

	if len(pubBytes) != spec.PublicKeySize {
		return nil, output.NewError(
			output.ValidationError,
			fmt.Sprintf("invalid public key length %d for %s (expected %d bytes)", len(pubBytes), spec.Name, spec.PublicKeySize),
			nil,
		)
	}

	// The pinned key (--key or --pubkey) is authoritative; if --sig-file also
	// carries a public_key, it must match the pinned key.
	if sigDoc != nil && sigDoc.PublicKey != "" {
		sigPubBytes, err := decodeHexString(sigDoc.PublicKey)
		if err != nil {
			return nil, output.NewError(output.InputError, "invalid public key hex in signature file", err)
		}
		if !bytes.Equal(pubBytes, sigPubBytes) {
			return nil, output.NewError(
				output.ValidationError,
				"public key in --sig-file does not match provided --key/--pubkey",
				nil,
			)
		}
	}

	if sigDoc != nil && sigDoc.FingerprintSHA256 != "" {
		fp256, _ := Fingerprints(pubBytes)
		if !strings.EqualFold(sigDoc.FingerprintSHA256, fp256) {
			return nil, output.NewError(
				output.ValidationError,
				"fingerprint_sha256 in --sig-file does not match provided --key/--pubkey",
				nil,
			)
		}
	}

	if err := spec.checkPublicKey(pubBytes); err != nil {
		return nil, output.NewError(output.ValidationError, fmt.Sprintf("failed to unmarshal %s public key", spec.Name), err)
	}
	return pubBytes, nil
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	bn "github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/account"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/arsenal"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
)

const (
	// CipherABC identifies the WOTS-w16-SHA256 supplier template cipher.
	CipherABC = "abc"
	// CipherMLDSA44 identifies the ML-DSA-44 RV64IM arsenal cipher.
	CipherMLDSA44 = string(arsenal.CipherMLDSA44)
	// CipherXMSS10192 identifies the XMSS-SHA2_10_192 RV64IM arsenal cipher.
	CipherXMSS10192 = string(arsenal.CipherXMSS10192)
	// CipherLamportOTS256 identifies the Lamport-HORS-SHA256 RV64IM arsenal cipher.
	CipherLamportOTS256 = string(arsenal.CipherLamportOTS256)
	// CipherSLHDSA192s identifies native IIP-65 SLH-DSA-SHA2-192s (0x0012).
	CipherSLHDSA192s = "slh_dsa_192s"
)

// ABCPublicKey derives the 32-byte WOTS-w16-SHA256 public key root for the supplier template cipher.
func ABCPublicKey(secret []byte) []byte {
	return account.ABCPublicKey(secret)
}

// ABCSign signs a 32-byte digest with the WOTS-w16-SHA256 supplier template cipher.
func ABCSign(secret []byte, digest [32]byte) []byte {
	return account.ABCSign(secret, digest)
}

// NormalizeCipherName normalizes user-supplied cipher names and aliases to canonical IDs.
func NormalizeCipherName(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", nil
	case "abc", "wots", "wots_sha256", "wots-sha256":
		return CipherABC, nil
	case "ml_dsa_44", "ml-dsa-44", "mldsa44":
		return CipherMLDSA44, nil
	case "xmss_10_192", "xmss-sha2_10_192", "xmss":
		return CipherXMSS10192, nil
	case "lamport_ots_256", "lamport-ots-256", "lamport", "lamport-hors":
		return CipherLamportOTS256, nil
	case "slh_dsa_192s", "slh-dsa-192s", "slh-dsa-sha2-192s", "slh", "0x0012":
		return CipherSLHDSA192s, nil
	default:
		return "", fmt.Errorf("unsupported cipher %q (expected abc, ml_dsa_44, xmss_10_192, lamport_ots_256, or slh_dsa_192s)", raw)
	}
}

// ResolveCipherForScheme resolves the canonical signer name from an explicit cipher override
// or by inspecting on-chain CipherRegistry (0x670001) metadata for schemeID.
func ResolveCipherForScheme(explicitCipher string, schemeID uint16, client Client) (string, error) {
	if norm, err := NormalizeCipherName(explicitCipher); err != nil {
		return "", err
	} else if norm != "" {
		return norm, nil
	}
	if schemeID == bn.SchemeSLHDSA192s {
		return CipherSLHDSA192s, nil
	}
	if schemeID == 0 || client == nil {
		return "", fmt.Errorf("--cipher is required (or supply RPC connection to auto-detect from scheme %d)", schemeID)
	}
	rec, err := QueryScheme(client, schemeID)
	if err != nil {
		return "", fmt.Errorf("query scheme %d for cipher auto-detection: %w", schemeID, err)
	}
	if rec.CodeHash == account.ABCTemplateCodeHash {
		return CipherABC, nil
	}
	all, err := arsenal.Day1Arsenal()
	if err == nil {
		for _, d := range all {
			if d.IsCanary {
				continue
			}
			if rec.CodeHash == d.CodeHash {
				return string(d.ID), nil
			}
		}
	}
	metaLower := strings.ToLower(rec.MetadataURI)
	if rec.PubKeyMinBytes == account.ABCPubKeySize && rec.PubKeyMaxBytes == account.ABCPubKeySize &&
		rec.SigMaxBytes == account.ABCSigSize && (strings.Contains(metaLower, "abc") || strings.Contains(metaLower, "wots")) {
		return CipherABC, nil
	}
	return "", fmt.Errorf("cannot auto-detect local signer for scheme %d (codeHash=%s); specify --cipher or --sig explicitly", schemeID, EncodeHex(rec.CodeHash[:]))
}

func readAccountSchemeID(acct common.Address, method string, client Client) (uint16, error) {
	if client == nil {
		return 0, fmt.Errorf("RPC client required to query %s on %s", method, acct.Hex())
	}
	call, err := account.PackAccountView(method)
	if err != nil {
		return 0, err
	}
	raw, err := client.ReadContract(acct, call)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", method, err)
	}
	sid, err := account.UnpackUint16Output(method, raw)
	if err != nil {
		return 0, fmt.Errorf("decode %s: %w", method, err)
	}
	return sid, nil
}

// CipherPublicKey derives the public key bytes for any supported BunkerNet cipher from seed.
func CipherPublicKey(cipherName string, seed []byte) ([]byte, error) {
	norm, err := NormalizeCipherName(cipherName)
	if err != nil {
		return nil, err
	}
	if len(seed) == 0 {
		return nil, fmt.Errorf("non-empty seed is required for cipher %s", norm)
	}
	switch norm {
	case CipherABC:
		return account.ABCPublicKey(seed), nil
	case CipherSLHDSA192s:
		expected := signer.SeedSize(pqcrypto.AlgSLHDSA192s)
		if len(seed) != expected {
			return nil, fmt.Errorf("%s seed must be %d bytes, got %d", CipherSLHDSA192s, expected, len(seed))
		}
		k, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, seed)
		if err != nil {
			return nil, fmt.Errorf("load %s key: %w", CipherSLHDSA192s, err)
		}
		return k.PublicKey().Bytes(), nil
	case CipherMLDSA44, CipherXMSS10192, CipherLamportOTS256:
		desc, err := arsenal.GetCipher(arsenal.CipherID(norm))
		if err != nil {
			return nil, err
		}
		return desc.PublicKey(seed)
	default:
		return nil, fmt.Errorf("unsupported cipher %q", cipherName)
	}
}

// CipherSign signs a 32-byte digest using any supported BunkerNet cipher from seed,
// enforcing durable atomic one-time key-use guards for OTS ciphers (abc, lamport_ots_256),
// and returning both the public key and signature bytes.
func CipherSign(cipherName string, seed []byte, digest [32]byte) (pubKey, sig []byte, err error) {
	return CipherSignWithStateDir(cipherName, seed, digest, "")
}

// CipherSignWithStateDir signs a 32-byte digest using any supported BunkerNet cipher
// while storing durable OTS burn records in otsStateDir (or GetOTSStateDir() if empty).
func CipherSignWithStateDir(cipherName string, seed []byte, digest [32]byte, otsStateDir string) (pubKey, sig []byte, err error) {
	norm, err := NormalizeCipherName(cipherName)
	if err != nil {
		return nil, nil, err
	}
	if len(seed) == 0 {
		return nil, nil, fmt.Errorf("non-empty seed is required for cipher %s", norm)
	}
	switch norm {
	case CipherABC:
		pk := account.ABCPublicKey(seed)
		if err := reserveOTSUse(otsStateDir, CipherABC, pk, digest); err != nil {
			return nil, nil, err
		}
		return pk, account.ABCSign(seed, digest), nil
	case CipherSLHDSA192s:
		expected := signer.SeedSize(pqcrypto.AlgSLHDSA192s)
		if len(seed) != expected {
			return nil, nil, fmt.Errorf("%s seed must be %d bytes, got %d", CipherSLHDSA192s, expected, len(seed))
		}
		k, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, seed)
		if err != nil {
			return nil, nil, fmt.Errorf("load %s key: %w", CipherSLHDSA192s, err)
		}
		s, err := k.SignDeterministic(nil, digest[:])
		if err != nil {
			return nil, nil, fmt.Errorf("sign with %s: %w", CipherSLHDSA192s, err)
		}
		return k.PublicKey().Bytes(), s, nil
	case CipherXMSS10192:
		return nil, nil, fmt.Errorf("xmss_10_192 is a stateful hash-based signature scheme that requires persistent leaf-index tracking; use an external stateful XMSS signer with `ioctl bunkernet account digest` and `--sig`")
	case CipherLamportOTS256:
		desc, err := arsenal.GetCipher(arsenal.CipherLamportOTS256)
		if err != nil {
			return nil, nil, err
		}
		pk, err := desc.PublicKey(seed)
		if err != nil {
			return nil, nil, err
		}
		if err := reserveOTSUse(otsStateDir, CipherLamportOTS256, pk, digest); err != nil {
			return nil, nil, err
		}
		return desc.Sign(seed, digest)
	case CipherMLDSA44:
		desc, err := arsenal.GetCipher(arsenal.CipherMLDSA44)
		if err != nil {
			return nil, nil, err
		}
		return desc.Sign(seed, digest)
	default:
		return nil, nil, fmt.Errorf("unsupported cipher %q", cipherName)
	}
}

// DeployFactoryResult summarizes deploying CipherAccountFactory.
type DeployFactoryResult struct {
	FactoryEVM        string        `json:"factoryEvm,omitempty"`
	FactoryIoTeX      string        `json:"factoryIotex,omitempty"`
	AccountImplEVM    string        `json:"accountImplementationEvm,omitempty"`
	ImplementationEVM string        `json:"implementationEvm,omitempty"`
	BytecodeBytes     int           `json:"bytecodeBytes"`
	TxHash            string        `json:"txHash,omitempty"`
	Action            ActionPayload `json:"action"`
}

// DeployAccountFactory deploys CipherAccountFactory bytecode or emits offline deployment calldata.
func DeployAccountFactory(offline bool, client Client) (*DeployFactoryResult, error) {
	res := &DeployFactoryResult{
		BytecodeBytes: len(account.FactoryBytecode),
		Action:        buildActionPayload(common.Address{}, "deploy(CipherAccountFactory)", big.NewInt(0), account.FactoryBytecode, offline),
	}
	if offline {
		return res, nil
	}
	if client == nil {
		return nil, fmt.Errorf("RPC client is required unless --offline is set")
	}
	txRes, err := client.SendExecution(common.Address{}, big.NewInt(0), account.FactoryBytecode)
	if err != nil {
		return nil, err
	}
	if txRes != nil {
		res.TxHash = txRes.TxHash
		if txRes.ContractAddress != "" {
			if addr, err := ParseCommonAddress(txRes.ContractAddress); err == nil {
				res.FactoryEVM = addr.Hex()
				res.FactoryIoTeX = IoAddress(addr)
				if acctImplCall, err := account.PackFactoryAccountImplementation(); err == nil {
					if raw, err := client.ReadContract(addr, acctImplCall); err == nil {
						if implAddr, err := account.UnpackFactoryAddress("accountImplementation", raw); err == nil {
							res.AccountImplEVM = implAddr.Hex()
						}
					}
				}
				if implCall, err := account.PackFactoryImplementation(); err == nil {
					if raw, err := client.ReadContract(addr, implCall); err == nil {
						if implAddr, err := account.UnpackFactoryAddress("implementation", raw); err == nil {
							res.ImplementationEVM = implAddr.Hex()
						}
					}
				}
			}
		}
	}
	return res, nil
}

// String renders DeployFactoryResult for terminal display.
func (r *DeployFactoryResult) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "BunkerNet CipherAccountFactory Deploy (%d bytes)\n", r.BytecodeBytes)
	if r.FactoryEVM != "" {
		fmt.Fprintf(&sb, "  Factory        : %s (%s)\n", r.FactoryEVM, r.FactoryIoTeX)
	}
	if r.AccountImplEVM != "" {
		fmt.Fprintf(&sb, "  EIP-1167 Impl  : %s\n", r.AccountImplEVM)
	}
	if r.ImplementationEVM != "" {
		fmt.Fprintf(&sb, "  EIP-7702 Impl  : %s\n", r.ImplementationEVM)
	}
	if r.TxHash != "" {
		fmt.Fprintf(&sb, "  TxHash         : %s\n", r.TxHash)
	}
	if r.Action.Offline {
		fmt.Fprintf(&sb, "  Bytecode       : %s", r.Action.CalldataHex)
	}
	return strings.TrimRight(sb.String(), "\n")
}

// ComputeAccountAddressParams configures counterfactual CREATE2 address calculation.
type ComputeAccountAddressParams struct {
	Factory            common.Address
	SchemeID           uint16
	PubKey             []byte
	RecoverySchemeID   uint16
	RecoveryPubKeyHash [32]byte
	Salt               [32]byte
	Offline            bool
}

// ComputeAccountAddressResult holds the deterministic CREATE2 account address.
type ComputeAccountAddressResult struct {
	FactoryEVM         string `json:"factoryEvm"`
	AccountEVM         string `json:"accountEvm"`
	AccountIoTeX       string `json:"accountIotex"`
	SchemeID           uint16 `json:"schemeId"`
	RecoverySchemeID   uint16 `json:"recoverySchemeId,omitempty"`
	RecoveryPubKeyHash string `json:"recoveryPubKeyHash,omitempty"`
	Salt               string `json:"salt"`
	VerifiedOnChain    bool   `json:"verifiedOnChain"`
	Offline            bool   `json:"offline,omitempty"`
}

// ComputeAccountAddress calculates and, unless Offline is true, verifies on-chain the
// counterfactual CREATE2 address for a PluggableCipherAccount clone.
func ComputeAccountAddress(p ComputeAccountAddressParams, client Client) (*ComputeAccountAddressResult, error) {
	if p.Factory == (common.Address{}) {
		return nil, fmt.Errorf("factory address is required")
	}
	if p.SchemeID == 0 || len(p.PubKey) == 0 {
		return nil, fmt.Errorf("non-zero --scheme-id and --pubkey are required")
	}
	addr, err := account.ComputeCreate2Address(p.Factory, p.SchemeID, p.PubKey, p.RecoverySchemeID, p.RecoveryPubKeyHash, p.Salt)
	if err != nil {
		return nil, fmt.Errorf("compute CREATE2 address: %w", err)
	}
	verified := false
	if !p.Offline {
		if client == nil {
			return nil, fmt.Errorf("RPC client is required to verify factory on-chain (pass --offline for local prediction)")
		}
		code, err := client.ContractCode(p.Factory)
		if err != nil {
			return nil, fmt.Errorf("inspect factory bytecode at %s: %w", p.Factory.Hex(), err)
		}
		if len(code) == 0 {
			return nil, fmt.Errorf("factory %s has no deployed contract bytecode on chain", p.Factory.Hex())
		}
		if acctImplCall, err := account.PackFactoryAccountImplementation(); err == nil {
			rawImpl, err := client.ReadContract(p.Factory, acctImplCall)
			if err != nil {
				return nil, fmt.Errorf("factory.accountImplementation RPC: %w", err)
			}
			rpcImpl, err := account.UnpackFactoryAddress("accountImplementation", rawImpl)
			if err != nil {
				return nil, err
			}
			expectedImpl := crypto.CreateAddress(p.Factory, 1)
			if rpcImpl != expectedImpl {
				return nil, fmt.Errorf("factory accountImplementation mismatch: local %s != factory %s", expectedImpl.Hex(), rpcImpl.Hex())
			}
		}
		calldata, err := account.PackFactoryComputeAddress(p.SchemeID, p.PubKey, p.RecoverySchemeID, p.RecoveryPubKeyHash, p.Salt)
		if err != nil {
			return nil, err
		}
		raw, err := client.ReadContract(p.Factory, calldata)
		if err != nil {
			return nil, fmt.Errorf("factory.computeAddress RPC: %w", err)
		}
		rpcAddr, err := account.UnpackFactoryAddress("computeAddress", raw)
		if err != nil {
			return nil, err
		}
		if rpcAddr != addr {
			return nil, fmt.Errorf("CREATE2 mismatch: local %s != factory %s", addr.Hex(), rpcAddr.Hex())
		}
		verified = true
	}
	res := &ComputeAccountAddressResult{
		FactoryEVM:       p.Factory.Hex(),
		AccountEVM:       addr.Hex(),
		AccountIoTeX:     IoAddress(addr),
		SchemeID:         p.SchemeID,
		RecoverySchemeID: p.RecoverySchemeID,
		Salt:             EncodeHex(p.Salt[:]),
		VerifiedOnChain:  verified,
		Offline:          p.Offline,
	}
	if p.RecoveryPubKeyHash != ([32]byte{}) {
		res.RecoveryPubKeyHash = EncodeHex(p.RecoveryPubKeyHash[:])
	}
	return res, nil
}

// String renders ComputeAccountAddressResult for terminal display.
func (r *ComputeAccountAddressResult) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "BunkerNet PluggableCipherAccount Counterfactual Address\n")
	fmt.Fprintf(&sb, "  Factory  : %s\n", r.FactoryEVM)
	fmt.Fprintf(&sb, "  Account  : %s (%s)\n", r.AccountEVM, r.AccountIoTeX)
	fmt.Fprintf(&sb, "  SchemeID : %d (0x%04x)\n", r.SchemeID, r.SchemeID)
	if r.RecoveryPubKeyHash != "" {
		fmt.Fprintf(&sb, "  Recovery : scheme=%d keyHash=%s\n", r.RecoverySchemeID, r.RecoveryPubKeyHash)
	}
	fmt.Fprintf(&sb, "  Verified : %v (offline=%v)\n", r.VerifiedOnChain, r.Offline)
	fmt.Fprintf(&sb, "  Salt     : %s", r.Salt)
	return sb.String()
}

// CreateAccountParams configures deploying a PluggableCipherAccount via CipherAccountFactory.
type CreateAccountParams struct {
	Factory            common.Address
	SchemeID           uint16
	PubKey             []byte
	RecoverySchemeID   uint16
	RecoveryPubKeyHash [32]byte
	Salt               [32]byte
	AmountRau          *big.Int
	Offline            bool
}

// CreateAccountResult summarizes a CipherAccountFactory.createAccount call.
type CreateAccountResult struct {
	FactoryEVM   string        `json:"factoryEvm"`
	AccountEVM   string        `json:"accountEvm"`
	AccountIoTeX string        `json:"accountIotex"`
	SchemeID     uint16        `json:"schemeId"`
	TxHash       string        `json:"txHash,omitempty"`
	Action       ActionPayload `json:"action"`
}

// CreateAccount deploys and initializes a PluggableCipherAccount through CipherAccountFactory.
func CreateAccount(p CreateAccountParams, client Client) (*CreateAccountResult, error) {
	if p.Factory == (common.Address{}) {
		return nil, fmt.Errorf("factory address is required")
	}
	if p.SchemeID == 0 || len(p.PubKey) == 0 || len(p.PubKey) > 65535 {
		return nil, fmt.Errorf("non-zero --scheme-id and valid --pubkey (1..65535 bytes) are required")
	}
	if p.RecoveryPubKeyHash != ([32]byte{}) && p.RecoverySchemeID == 0 {
		return nil, fmt.Errorf("--recovery-scheme-id is required when recovery key hash is set")
	}
	predicted, err := account.ComputeCreate2Address(p.Factory, p.SchemeID, p.PubKey, p.RecoverySchemeID, p.RecoveryPubKeyHash, p.Salt)
	if err != nil {
		return nil, err
	}
	calldata, err := account.PackFactoryCreateAccount(p.SchemeID, p.PubKey, p.RecoverySchemeID, p.RecoveryPubKeyHash, p.Salt)
	if err != nil {
		return nil, fmt.Errorf("encode createAccount: %w", err)
	}
	amt := p.AmountRau
	if amt == nil {
		amt = big.NewInt(0)
	}
	res := &CreateAccountResult{
		FactoryEVM:   p.Factory.Hex(),
		AccountEVM:   predicted.Hex(),
		AccountIoTeX: IoAddress(predicted),
		SchemeID:     p.SchemeID,
		Action:       buildActionPayload(p.Factory, "createAccount", amt, calldata, p.Offline),
	}
	if p.Offline {
		return res, nil
	}
	if client == nil {
		return nil, fmt.Errorf("RPC client is required unless --offline is set")
	}
	txRes, err := client.SendExecution(p.Factory, amt, calldata)
	if err != nil {
		return nil, err
	}
	if txRes != nil {
		res.TxHash = txRes.TxHash
		if acct, ok := decodeCreatedAccountAddress(p.Factory, txRes); ok {
			res.AccountEVM = acct.Hex()
			res.AccountIoTeX = IoAddress(acct)
		}
	}
	return res, nil
}

func decodeAddressFromReturnOrLog(
	emitter common.Address,
	tx *TxResult,
	unpackFn func([]byte) (common.Address, error),
	eventSig string,
	topicIndex int,
) (common.Address, bool) {
	if tx == nil {
		return common.Address{}, false
	}
	if len(tx.ReturnData) > 0 && unpackFn != nil {
		if addr, err := unpackFn(tx.ReturnData); err == nil && addr != (common.Address{}) {
			return addr, true
		}
	}
	topic := crypto.Keccak256Hash([]byte(eventSig))
	for _, lg := range tx.Logs {
		if lg.Address == emitter && len(lg.Topics) > topicIndex && lg.Topics[0] == topic {
			if addr := common.BytesToAddress(lg.Topics[topicIndex][12:]); addr != (common.Address{}) {
				return addr, true
			}
		}
	}
	return common.Address{}, false
}

func decodeCreatedAccountAddress(factory common.Address, tx *TxResult) (common.Address, bool) {
	return decodeAddressFromReturnOrLog(
		factory,
		tx,
		func(raw []byte) (common.Address, error) {
			return account.UnpackFactoryAddress("createAccount", raw)
		},
		"AccountCreated(address,uint16,bytes32,uint16,bytes32,bytes32)",
		1,
	)
}

// String renders CreateAccountResult for terminal display.
func (r *CreateAccountResult) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "BunkerNet PluggableCipherAccount Create\n")
	fmt.Fprintf(&sb, "  Factory  : %s\n", r.FactoryEVM)
	fmt.Fprintf(&sb, "  Account  : %s (%s)\n", r.AccountEVM, r.AccountIoTeX)
	fmt.Fprintf(&sb, "  SchemeID : %d (0x%04x)\n", r.SchemeID, r.SchemeID)
	if r.TxHash != "" {
		fmt.Fprintf(&sb, "  TxHash   : %s\n", r.TxHash)
	}
	if r.Action.Offline {
		fmt.Fprintf(&sb, "  Calldata : %s", r.Action.CalldataHex)
	}
	return strings.TrimRight(sb.String(), "\n")
}

// AccountDigestParams configures computing domain-separated digests for PluggableCipherAccount.
type AccountDigestParams struct {
	Mode                  string
	Account               common.Address
	To                    common.Address
	ValueRau              *big.Int
	Data                  []byte
	Calls                 []account.Call
	InitCode              []byte
	Salt                  [32]byte
	UseCreate2            bool
	Nonce                 uint64
	HasNonce              bool
	Deadline              uint64
	NewSchemeID           uint16
	NewPubKey             []byte
	NewRecoverySchemeID   uint16
	NewRecoveryPubKeyHash [32]byte
	ERC1271Hash           [32]byte
	UserOpHash            [32]byte
	ChainID               uint64
}

// AccountDigestResult holds the domain-separated 32-byte digest for external cipher signing.
type AccountDigestResult struct {
	Mode       string `json:"mode"`
	ChainID    uint64 `json:"chainId"`
	AccountEVM string `json:"accountEvm"`
	Nonce      uint64 `json:"nonce,omitempty"`
	Deadline   uint64 `json:"deadline,omitempty"`
	Digest     string `json:"digest"`
}

// ComputeAccountDigest computes the exact 32-byte digest expected by PluggableCipherAccount.
func ComputeAccountDigest(p AccountDigestParams, client Client) (*AccountDigestResult, error) {
	if p.Account == (common.Address{}) {
		return nil, fmt.Errorf("account address is required")
	}
	mode := strings.ToLower(strings.TrimSpace(p.Mode))
	if mode == "" || mode == "exec" {
		mode = "intent"
	}
	needNonce := mode != "erc1271" && mode != "userop"
	chainID, nonce, err := resolveChainAndNonce(p.ChainID, p.Nonce, p.HasNonce, needNonce, p.Account, client)
	if err != nil {
		return nil, err
	}
	var dig [32]byte
	switch mode {
	case "intent":
		dig, err = account.IntentDigest(chainID, p.Account, p.To, p.ValueRau, p.Data, nonce, p.Deadline)
		if err != nil {
			return nil, err
		}
	case "batch":
		if len(p.Calls) == 0 {
			return nil, fmt.Errorf("at least one call is required for batch digest")
		}
		dig, err = account.BatchDigest(chainID, p.Account, p.Calls, nonce, p.Deadline)
		if err != nil {
			return nil, err
		}
	case "deploy":
		if len(p.InitCode) == 0 {
			return nil, fmt.Errorf("initCode is required for deploy digest")
		}
		dig, err = account.DeployDigest(chainID, p.Account, p.ValueRau, p.InitCode, p.Salt, p.UseCreate2, nonce, p.Deadline)
		if err != nil {
			return nil, err
		}
	case "rotate":
		if p.NewSchemeID == 0 || len(p.NewPubKey) == 0 {
			return nil, fmt.Errorf("--new-scheme-id and --new-pubkey are required for rotate digest")
		}
		dig = account.RotateDigest(chainID, p.Account, nonce, p.NewSchemeID, p.NewPubKey, p.Deadline)
	case "rotate-recovery":
		dig = account.RotateRecoveryDigest(chainID, p.Account, nonce, p.NewRecoverySchemeID, p.NewRecoveryPubKeyHash, p.Deadline)
	case "replace-recovery":
		dig = account.ReplaceRecoveryDigest(chainID, p.Account, nonce, p.NewRecoverySchemeID, p.NewRecoveryPubKeyHash, p.Deadline)
	case "erc1271":
		dig = account.ERC1271Digest(chainID, p.Account, p.ERC1271Hash)
	case "userop":
		dig = account.UserOpDigest(chainID, p.Account, p.UserOpHash)
	default:
		return nil, fmt.Errorf("unsupported digest mode %q (expected intent, batch, deploy, rotate, rotate-recovery, replace-recovery, erc1271, or userop)", p.Mode)
	}
	return &AccountDigestResult{
		Mode:       mode,
		ChainID:    chainID,
		AccountEVM: p.Account.Hex(),
		Nonce:      nonce,
		Deadline:   p.Deadline,
		Digest:     EncodeHex(dig[:]),
	}, nil
}

// String renders AccountDigestResult for terminal display.
func (r *AccountDigestResult) String() string {
	return fmt.Sprintf("BunkerNet Account Digest (%s)\n  ChainID  : %d\n  Account  : %s\n  Nonce    : %d\n  Deadline : %d\n  Digest   : %s",
		r.Mode, r.ChainID, r.AccountEVM, r.Nonce, r.Deadline, r.Digest)
}

func resolveActiveSig(
	acct common.Address,
	explicitSig []byte,
	cipher string,
	seed []byte,
	digest [32]byte,
	otsStateDir string,
	client Client,
) ([]byte, string, error) {
	if len(explicitSig) > 0 {
		return explicitSig, cipher, nil
	}
	if len(seed) == 0 {
		return nil, "", fmt.Errorf("signature required (pass --sig 0x... over digest %s, or --seed-file)", EncodeHex(digest[:]))
	}
	resolved := cipher
	if strings.TrimSpace(resolved) == "" {
		if client == nil {
			return nil, "", fmt.Errorf("--cipher is required with --seed-file when --offline")
		}
		sid, err := readAccountSchemeID(acct, "activeSchemeId", client)
		if err != nil {
			return nil, "", err
		}
		resolved, err = ResolveCipherForScheme("", sid, client)
		if err != nil {
			return nil, "", err
		}
	} else {
		var err error
		resolved, err = NormalizeCipherName(resolved)
		if err != nil {
			return nil, "", err
		}
	}
	_, sig, err := CipherSignWithStateDir(resolved, seed, digest, otsStateDir)
	if err != nil {
		return nil, "", err
	}
	return sig, resolved, nil
}

// ExecAccountParams configures PluggableCipherAccount.executeWithCipher.
type ExecAccountParams struct {
	Account     common.Address
	To          common.Address
	ValueRau    *big.Int
	Data        []byte
	Nonce       uint64
	HasNonce    bool
	Deadline    uint64
	Sig         []byte
	Cipher      string
	Seed        []byte
	OTSStateDir string
	ChainID     uint64
	Offline     bool
}

// ExecAccountResult summarizes an executeWithCipher invocation.
type ExecAccountResult struct {
	ChainID    uint64        `json:"chainId"`
	AccountEVM string        `json:"accountEvm"`
	ToEVM      string        `json:"toEvm"`
	ValueRau   string        `json:"valueRau"`
	ValueIOTX  string        `json:"valueIotx"`
	Nonce      uint64        `json:"nonce"`
	Deadline   uint64        `json:"deadline"`
	Cipher     string        `json:"cipher,omitempty"`
	Digest     string        `json:"digest"`
	SigHex     string        `json:"signature"`
	TxHash     string        `json:"txHash,omitempty"`
	Action     ActionPayload `json:"action"`
}

// ExecAccount submits or encodes executeWithCipher on a PluggableCipherAccount.
func ExecAccount(p ExecAccountParams, client Client) (*ExecAccountResult, error) {
	if p.Account == (common.Address{}) {
		return nil, fmt.Errorf("account address is required")
	}
	val := p.ValueRau
	if val == nil {
		val = big.NewInt(0)
	}
	chainID, nonce, err := resolveChainAndNonce(p.ChainID, p.Nonce, p.HasNonce, true, p.Account, client)
	if err != nil {
		return nil, err
	}
	dig, err := account.IntentDigest(chainID, p.Account, p.To, val, p.Data, nonce, p.Deadline)
	if err != nil {
		return nil, err
	}
	sig, usedCipher, err := resolveActiveSig(p.Account, p.Sig, p.Cipher, p.Seed, dig, p.OTSStateDir, client)
	if err != nil {
		return nil, err
	}
	calldata, err := account.PackExecuteWithCipher(p.To, val, p.Data, p.Deadline, sig)
	if err != nil {
		return nil, fmt.Errorf("encode executeWithCipher: %w", err)
	}
	res := &ExecAccountResult{
		ChainID:    chainID,
		AccountEVM: p.Account.Hex(),
		ToEVM:      p.To.Hex(),
		ValueRau:   val.String(),
		ValueIOTX:  FormatRauToIOTX(val),
		Nonce:      nonce,
		Deadline:   p.Deadline,
		Cipher:     usedCipher,
		Digest:     EncodeHex(dig[:]),
		SigHex:     EncodeHex(sig),
		Action:     buildActionPayload(p.Account, "executeWithCipher", big.NewInt(0), calldata, p.Offline),
	}
	if p.Offline {
		return res, nil
	}
	if client == nil {
		return nil, fmt.Errorf("RPC client is required unless --offline is set")
	}
	txRes, err := client.SendExecution(p.Account, big.NewInt(0), calldata)
	if err != nil {
		return nil, err
	}
	if txRes != nil {
		res.TxHash = txRes.TxHash
	}
	return res, nil
}

// String renders ExecAccountResult for terminal display.
func (r *ExecAccountResult) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "BunkerNet PluggableCipherAccount Execute\n")
	fmt.Fprintf(&sb, "  Account  : %s\n", r.AccountEVM)
	fmt.Fprintf(&sb, "  Target   : %s\n", r.ToEVM)
	fmt.Fprintf(&sb, "  Value    : %s IOTX (%s Rau)\n", r.ValueIOTX, r.ValueRau)
	fmt.Fprintf(&sb, "  Nonce    : %d (chainId=%d deadline=%d)\n", r.Nonce, r.ChainID, r.Deadline)
	if r.Cipher != "" {
		fmt.Fprintf(&sb, "  Cipher   : %s\n", r.Cipher)
	}
	fmt.Fprintf(&sb, "  Digest   : %s\n", r.Digest)
	if r.TxHash != "" {
		fmt.Fprintf(&sb, "  TxHash   : %s\n", r.TxHash)
	}
	if r.Action.Offline {
		fmt.Fprintf(&sb, "  Calldata : %s", r.Action.CalldataHex)
	}
	return strings.TrimRight(sb.String(), "\n")
}

// ExecBatchAccountParams configures PluggableCipherAccount.executeBatchWithCipher.
type ExecBatchAccountParams struct {
	Account     common.Address
	Calls       []account.Call
	Nonce       uint64
	HasNonce    bool
	Deadline    uint64
	Sig         []byte
	Cipher      string
	Seed        []byte
	OTSStateDir string
	ChainID     uint64
	Offline     bool
}

// ExecBatchAccountResult summarizes an executeBatchWithCipher invocation.
type ExecBatchAccountResult struct {
	ChainID    uint64        `json:"chainId"`
	AccountEVM string        `json:"accountEvm"`
	CallCount  int           `json:"callCount"`
	Nonce      uint64        `json:"nonce"`
	Deadline   uint64        `json:"deadline"`
	Cipher     string        `json:"cipher,omitempty"`
	Digest     string        `json:"digest"`
	TxHash     string        `json:"txHash,omitempty"`
	Action     ActionPayload `json:"action"`
}

// ExecBatchAccount submits or encodes executeBatchWithCipher on a PluggableCipherAccount.
func ExecBatchAccount(p ExecBatchAccountParams, client Client) (*ExecBatchAccountResult, error) {
	if p.Account == (common.Address{}) {
		return nil, fmt.Errorf("account address is required")
	}
	if len(p.Calls) == 0 {
		return nil, fmt.Errorf("at least one batch call is required")
	}
	chainID, nonce, err := resolveChainAndNonce(p.ChainID, p.Nonce, p.HasNonce, true, p.Account, client)
	if err != nil {
		return nil, err
	}
	dig, err := account.BatchDigest(chainID, p.Account, p.Calls, nonce, p.Deadline)
	if err != nil {
		return nil, err
	}
	sig, usedCipher, err := resolveActiveSig(p.Account, p.Sig, p.Cipher, p.Seed, dig, p.OTSStateDir, client)
	if err != nil {
		return nil, err
	}
	calldata, err := account.PackExecuteBatchWithCipher(p.Calls, p.Deadline, sig)
	if err != nil {
		return nil, fmt.Errorf("encode executeBatchWithCipher: %w", err)
	}
	res := &ExecBatchAccountResult{
		ChainID:    chainID,
		AccountEVM: p.Account.Hex(),
		CallCount:  len(p.Calls),
		Nonce:      nonce,
		Deadline:   p.Deadline,
		Cipher:     usedCipher,
		Digest:     EncodeHex(dig[:]),
		Action:     buildActionPayload(p.Account, "executeBatchWithCipher", big.NewInt(0), calldata, p.Offline),
	}
	if p.Offline {
		return res, nil
	}
	if client == nil {
		return nil, fmt.Errorf("RPC client is required unless --offline is set")
	}
	txRes, err := client.SendExecution(p.Account, big.NewInt(0), calldata)
	if err != nil {
		return nil, err
	}
	if txRes != nil {
		res.TxHash = txRes.TxHash
	}
	return res, nil
}

// String renders ExecBatchAccountResult for terminal display.
func (r *ExecBatchAccountResult) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "BunkerNet PluggableCipherAccount Batch Execute (%d calls)\n", r.CallCount)
	fmt.Fprintf(&sb, "  Account  : %s\n", r.AccountEVM)
	fmt.Fprintf(&sb, "  Nonce    : %d (chainId=%d deadline=%d)\n", r.Nonce, r.ChainID, r.Deadline)
	if r.Cipher != "" {
		fmt.Fprintf(&sb, "  Cipher   : %s\n", r.Cipher)
	}
	fmt.Fprintf(&sb, "  Digest   : %s\n", r.Digest)
	if r.TxHash != "" {
		fmt.Fprintf(&sb, "  TxHash   : %s\n", r.TxHash)
	}
	if r.Action.Offline {
		fmt.Fprintf(&sb, "  Calldata : %s", r.Action.CalldataHex)
	}
	return strings.TrimRight(sb.String(), "\n")
}

// DeployContractAccountParams configures PluggableCipherAccount.deployContractWithCipher / deployCreate2WithCipher.
type DeployContractAccountParams struct {
	Account     common.Address
	ValueRau    *big.Int
	InitCode    []byte
	Salt        [32]byte
	UseCreate2  bool
	Nonce       uint64
	HasNonce    bool
	Deadline    uint64
	Sig         []byte
	Cipher      string
	Seed        []byte
	OTSStateDir string
	ChainID     uint64
	Offline     bool
}

// DeployContractAccountResult summarizes deploying a contract directly from a PluggableCipherAccount.
type DeployContractAccountResult struct {
	ChainID     uint64        `json:"chainId"`
	AccountEVM  string        `json:"accountEvm"`
	DeployedEVM string        `json:"deployedEvm,omitempty"`
	UseCreate2  bool          `json:"useCreate2"`
	Salt        string        `json:"salt"`
	Nonce       uint64        `json:"nonce"`
	Deadline    uint64        `json:"deadline"`
	Cipher      string        `json:"cipher,omitempty"`
	Digest      string        `json:"digest"`
	TxHash      string        `json:"txHash,omitempty"`
	Action      ActionPayload `json:"action"`
}

// DeployContractAccount submits or encodes deployCreate2WithCipher / deployContractWithCipher.
func DeployContractAccount(p DeployContractAccountParams, client Client) (*DeployContractAccountResult, error) {
	if p.Account == (common.Address{}) {
		return nil, fmt.Errorf("account address is required")
	}
	if len(p.InitCode) == 0 {
		return nil, fmt.Errorf("initCode is required")
	}
	val := p.ValueRau
	if val == nil {
		val = big.NewInt(0)
	}
	chainID, nonce, err := resolveChainAndNonce(p.ChainID, p.Nonce, p.HasNonce, true, p.Account, client)
	if err != nil {
		return nil, err
	}
	dig, err := account.DeployDigest(chainID, p.Account, val, p.InitCode, p.Salt, p.UseCreate2, nonce, p.Deadline)
	if err != nil {
		return nil, err
	}
	sig, usedCipher, err := resolveActiveSig(p.Account, p.Sig, p.Cipher, p.Seed, dig, p.OTSStateDir, client)
	if err != nil {
		return nil, err
	}
	var (
		method   string
		calldata []byte
	)
	if p.UseCreate2 {
		method = "deployCreate2WithCipher"
		calldata, err = account.PackDeployCreate2WithCipher(val, p.InitCode, p.Salt, p.Deadline, sig)
	} else {
		method = "deployContractWithCipher"
		calldata, err = account.PackDeployContractWithCipher(val, p.InitCode, p.Salt, false, p.Deadline, sig)
	}
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", method, err)
	}
	var predicted string
	if p.UseCreate2 {
		predicted = crypto.CreateAddress2(p.Account, p.Salt, crypto.Keccak256(p.InitCode)).Hex()
	}
	res := &DeployContractAccountResult{
		ChainID:     chainID,
		AccountEVM:  p.Account.Hex(),
		DeployedEVM: predicted,
		UseCreate2:  p.UseCreate2,
		Salt:        EncodeHex(p.Salt[:]),
		Nonce:       nonce,
		Deadline:    p.Deadline,
		Cipher:      usedCipher,
		Digest:      EncodeHex(dig[:]),
		Action:      buildActionPayload(p.Account, method, big.NewInt(0), calldata, p.Offline),
	}
	if p.Offline {
		return res, nil
	}
	if client == nil {
		return nil, fmt.Errorf("RPC client is required unless --offline is set")
	}
	txRes, err := client.SendExecution(p.Account, big.NewInt(0), calldata)
	if err != nil {
		return nil, err
	}
	if txRes != nil {
		res.TxHash = txRes.TxHash
		if deployed, ok := decodeAddressFromReturnOrLog(
			p.Account,
			txRes,
			func(raw []byte) (common.Address, error) {
				return account.UnpackAddressOutput(method, raw)
			},
			"ContractDeployed(uint64,address,uint256,bytes32,bytes32,bool)",
			2,
		); ok {
			res.DeployedEVM = deployed.Hex()
		}
	}
	return res, nil
}

// String renders DeployContractAccountResult for terminal display.
func (r *DeployContractAccountResult) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "BunkerNet PluggableCipherAccount Deploy Contract\n")
	fmt.Fprintf(&sb, "  Account   : %s\n", r.AccountEVM)
	if r.DeployedEVM != "" {
		fmt.Fprintf(&sb, "  Deployed  : %s\n", r.DeployedEVM)
	}
	fmt.Fprintf(&sb, "  Create2   : %v (salt=%s)\n", r.UseCreate2, r.Salt)
	fmt.Fprintf(&sb, "  Nonce     : %d (chainId=%d deadline=%d)\n", r.Nonce, r.ChainID, r.Deadline)
	fmt.Fprintf(&sb, "  Digest    : %s\n", r.Digest)
	if r.TxHash != "" {
		fmt.Fprintf(&sb, "  TxHash    : %s\n", r.TxHash)
	}
	if r.Action.Offline {
		fmt.Fprintf(&sb, "  Calldata  : %s", r.Action.CalldataHex)
	}
	return strings.TrimRight(sb.String(), "\n")
}

// RotateAccountParams configures PluggableCipherAccount.rotateCipher.
type RotateAccountParams struct {
	Account        common.Address
	NewSchemeID    uint16
	NewPubKey      []byte
	Nonce          uint64
	HasNonce       bool
	Deadline       uint64
	RecoveryPubKey []byte
	RecoverySig    []byte
	RecoveryCipher string
	RecoverySeed   []byte
	OTSStateDir    string
	ChainID        uint64
	Offline        bool
}

// RotateAccountResult summarizes a rotateCipher invocation.
type RotateAccountResult struct {
	ChainID     uint64        `json:"chainId"`
	AccountEVM  string        `json:"accountEvm"`
	NewSchemeID uint16        `json:"newSchemeId"`
	Nonce       uint64        `json:"nonce"`
	Deadline    uint64        `json:"deadline"`
	Digest      string        `json:"digest"`
	TxHash      string        `json:"txHash,omitempty"`
	Action      ActionPayload `json:"action"`
}

func resolveRecoverySig(
	acct common.Address,
	explicitPK []byte,
	explicitSig []byte,
	cipher string,
	seed []byte,
	digest [32]byte,
	otsStateDir string,
	client Client,
) ([]byte, []byte, error) {
	if len(explicitPK) > 0 && len(explicitSig) > 0 {
		return explicitPK, explicitSig, nil
	}
	if len(seed) == 0 {
		return nil, nil, fmt.Errorf("recovery pubkey and signature required (pass --recovery-pubkey + --sig over digest %s, or --recovery-seed-file)", EncodeHex(digest[:]))
	}
	resolved := cipher
	if strings.TrimSpace(resolved) == "" {
		if client != nil {
			sid, err := readAccountSchemeID(acct, "recoverySchemeId", client)
			if err == nil && sid != 0 {
				resolved, err = ResolveCipherForScheme("", sid, client)
				if err != nil {
					return nil, nil, err
				}
			}
		}
		if resolved == "" {
			resolved = CipherSLHDSA192s
		}
	} else {
		var err error
		resolved, err = NormalizeCipherName(resolved)
		if err != nil {
			return nil, nil, err
		}
	}
	return CipherSignWithStateDir(resolved, seed, digest, otsStateDir)
}

// RotateAccount submits or encodes rotateCipher on a PluggableCipherAccount.
func RotateAccount(p RotateAccountParams, client Client) (*RotateAccountResult, error) {
	if p.Account == (common.Address{}) {
		return nil, fmt.Errorf("account address is required")
	}
	if p.NewSchemeID == 0 || len(p.NewPubKey) == 0 || len(p.NewPubKey) > 65535 {
		return nil, fmt.Errorf("non-zero --new-scheme-id and valid --new-pubkey (1..65535 bytes) are required")
	}
	chainID, nonce, err := resolveChainAndNonce(p.ChainID, p.Nonce, p.HasNonce, true, p.Account, client)
	if err != nil {
		return nil, err
	}
	dig := account.RotateDigest(chainID, p.Account, nonce, p.NewSchemeID, p.NewPubKey, p.Deadline)

	recPK, recSig, err := resolveRecoverySig(p.Account, p.RecoveryPubKey, p.RecoverySig, p.RecoveryCipher, p.RecoverySeed, dig, p.OTSStateDir, client)
	if err != nil {
		return nil, err
	}
	calldata, err := account.PackRotateCipher(p.NewSchemeID, p.NewPubKey, p.Deadline, recPK, recSig)
	if err != nil {
		return nil, fmt.Errorf("encode rotateCipher: %w", err)
	}
	res := &RotateAccountResult{
		ChainID:     chainID,
		AccountEVM:  p.Account.Hex(),
		NewSchemeID: p.NewSchemeID,
		Nonce:       nonce,
		Deadline:    p.Deadline,
		Digest:      EncodeHex(dig[:]),
		Action:      buildActionPayload(p.Account, "rotateCipher", big.NewInt(0), calldata, p.Offline),
	}
	if p.Offline {
		return res, nil
	}
	if client == nil {
		return nil, fmt.Errorf("RPC client is required unless --offline is set")
	}
	txRes, err := client.SendExecution(p.Account, big.NewInt(0), calldata)
	if err != nil {
		return nil, err
	}
	if txRes != nil {
		res.TxHash = txRes.TxHash
	}
	return res, nil
}

// String renders RotateAccountResult for terminal display.
func (r *RotateAccountResult) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "BunkerNet PluggableCipherAccount Rotate Cipher\n")
	fmt.Fprintf(&sb, "  Account     : %s\n", r.AccountEVM)
	fmt.Fprintf(&sb, "  NewSchemeID : %d (0x%04x)\n", r.NewSchemeID, r.NewSchemeID)
	fmt.Fprintf(&sb, "  Nonce       : %d (chainId=%d deadline=%d)\n", r.Nonce, r.ChainID, r.Deadline)
	fmt.Fprintf(&sb, "  Digest      : %s\n", r.Digest)
	if r.TxHash != "" {
		fmt.Fprintf(&sb, "  TxHash      : %s\n", r.TxHash)
	}
	if r.Action.Offline {
		fmt.Fprintf(&sb, "  Calldata    : %s", r.Action.CalldataHex)
	}
	return strings.TrimRight(sb.String(), "\n")
}

// RotateRecoveryParams configures rotateRecovery or replaceQuarantinedRecoveryWithActive.
type RotateRecoveryParams struct {
	Account               common.Address
	NewRecoverySchemeID   uint16
	NewRecoveryPubKeyHash [32]byte
	ReplaceWithActive     bool
	Nonce                 uint64
	HasNonce              bool
	Deadline              uint64
	CurrentRecoveryPubKey []byte
	Sig                   []byte
	Cipher                string
	Seed                  []byte
	OTSStateDir           string
	ChainID               uint64
	Offline               bool
}

// RotateRecoveryResult summarizes a recovery rotation or replacement transaction.
type RotateRecoveryResult struct {
	ChainID             uint64        `json:"chainId"`
	AccountEVM          string        `json:"accountEvm"`
	NewRecoverySchemeID uint16        `json:"newRecoverySchemeId"`
	NewRecoveryKeyHash  string        `json:"newRecoveryPubKeyHash"`
	Method              string        `json:"method"`
	Nonce               uint64        `json:"nonce"`
	Deadline            uint64        `json:"deadline"`
	Digest              string        `json:"digest"`
	TxHash              string        `json:"txHash,omitempty"`
	Action              ActionPayload `json:"action"`
}

// RotateRecoveryAccount submits or encodes rotateRecovery or replaceQuarantinedRecoveryWithActive.
func RotateRecoveryAccount(p RotateRecoveryParams, client Client) (*RotateRecoveryResult, error) {
	if p.Account == (common.Address{}) {
		return nil, fmt.Errorf("account address is required")
	}
	if p.NewRecoveryPubKeyHash != ([32]byte{}) && p.NewRecoverySchemeID == 0 {
		return nil, fmt.Errorf("--new-recovery-scheme-id is required when recovery key hash is set")
	}
	if p.NewRecoveryPubKeyHash == ([32]byte{}) && p.NewRecoverySchemeID != 0 {
		return nil, fmt.Errorf("--new-recovery-scheme-id must be 0 when revoking recovery")
	}
	chainID, nonce, err := resolveChainAndNonce(p.ChainID, p.Nonce, p.HasNonce, true, p.Account, client)
	if err != nil {
		return nil, err
	}

	var (
		method   string
		dig      [32]byte
		calldata []byte
	)
	if p.ReplaceWithActive {
		method = "replaceQuarantinedRecoveryWithActive"
		dig = account.ReplaceRecoveryDigest(chainID, p.Account, nonce, p.NewRecoverySchemeID, p.NewRecoveryPubKeyHash, p.Deadline)
		sig, _, err := resolveActiveSig(p.Account, p.Sig, p.Cipher, p.Seed, dig, p.OTSStateDir, client)
		if err != nil {
			return nil, err
		}
		calldata, err = account.PackReplaceQuarantinedRecoveryWithActive(p.NewRecoverySchemeID, p.NewRecoveryPubKeyHash, p.Deadline, sig)
		if err != nil {
			return nil, err
		}
	} else {
		method = "rotateRecovery"
		dig = account.RotateRecoveryDigest(chainID, p.Account, nonce, p.NewRecoverySchemeID, p.NewRecoveryPubKeyHash, p.Deadline)
		recPK, recSig, err := resolveRecoverySig(p.Account, p.CurrentRecoveryPubKey, p.Sig, p.Cipher, p.Seed, dig, p.OTSStateDir, client)
		if err != nil {
			return nil, err
		}
		calldata, err = account.PackRotateRecovery(p.NewRecoverySchemeID, p.NewRecoveryPubKeyHash, p.Deadline, recPK, recSig)
		if err != nil {
			return nil, err
		}
	}

	res := &RotateRecoveryResult{
		ChainID:             chainID,
		AccountEVM:          p.Account.Hex(),
		NewRecoverySchemeID: p.NewRecoverySchemeID,
		NewRecoveryKeyHash:  EncodeHex(p.NewRecoveryPubKeyHash[:]),
		Method:              method,
		Nonce:               nonce,
		Deadline:            p.Deadline,
		Digest:              EncodeHex(dig[:]),
		Action:              buildActionPayload(p.Account, method, big.NewInt(0), calldata, p.Offline),
	}
	if p.Offline {
		return res, nil
	}
	if client == nil {
		return nil, fmt.Errorf("RPC client is required unless --offline is set")
	}
	txRes, err := client.SendExecution(p.Account, big.NewInt(0), calldata)
	if err != nil {
		return nil, err
	}
	if txRes != nil {
		res.TxHash = txRes.TxHash
	}
	return res, nil
}

// String renders RotateRecoveryResult for terminal display.
func (r *RotateRecoveryResult) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "BunkerNet PluggableCipherAccount %s\n", r.Method)
	fmt.Fprintf(&sb, "  Account             : %s\n", r.AccountEVM)
	fmt.Fprintf(&sb, "  NewRecoverySchemeID : %d (0x%04x)\n", r.NewRecoverySchemeID, r.NewRecoverySchemeID)
	fmt.Fprintf(&sb, "  NewRecoveryKeyHash  : %s\n", r.NewRecoveryKeyHash)
	fmt.Fprintf(&sb, "  Nonce               : %d (chainId=%d deadline=%d)\n", r.Nonce, r.ChainID, r.Deadline)
	fmt.Fprintf(&sb, "  Digest              : %s\n", r.Digest)
	if r.TxHash != "" {
		fmt.Fprintf(&sb, "  TxHash              : %s\n", r.TxHash)
	}
	if r.Action.Offline {
		fmt.Fprintf(&sb, "  Calldata            : %s", r.Action.CalldataHex)
	}
	return strings.TrimRight(sb.String(), "\n")
}

func resolveChainAndNonce(
	explicitChain uint64,
	explicitNonce uint64,
	hasNonce bool,
	needNonce bool,
	acct common.Address,
	client Client,
) (uint64, uint64, error) {
	chainID := explicitChain
	if chainID == 0 {
		if client != nil {
			info, err := client.ChainInfo()
			if err != nil {
				return 0, 0, fmt.Errorf("query chain info: %w", err)
			}
			chainID = info.EVMChainID
		} else {
			chainID = bn.BunkerNetEVMChainID
		}
	}
	if !needNonce || hasNonce {
		return chainID, explicitNonce, nil
	}
	if client == nil {
		return chainID, 0, nil
	}
	nonceCall, err := account.PackAccountView("nonce")
	if err != nil {
		return 0, 0, err
	}
	raw, err := client.ReadContract(acct, nonceCall)
	if err != nil {
		return 0, 0, fmt.Errorf("read account nonce: %w", err)
	}
	n, err := account.UnpackUint64Output("nonce", raw)
	if err != nil {
		return 0, 0, fmt.Errorf("decode account nonce: %w", err)
	}
	return chainID, n, nil
}

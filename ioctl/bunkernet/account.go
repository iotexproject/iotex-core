// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"crypto/sha256"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	bn "github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet/account"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
)

// ABCPublicKey derives the 32-byte public key for the educational ABC supplier template cipher.
func ABCPublicKey(secret []byte) []byte {
	h := sha256.New()
	h.Write([]byte("ABC-PK-v1"))
	h.Write(secret)
	return h.Sum(nil)
}

// ABCSign signs a 32-byte digest with the educational ABC supplier template cipher.
func ABCSign(secret, pubKey, digest []byte) []byte {
	rh := sha256.New()
	rh.Write([]byte("ABC-NONCE-v1"))
	rh.Write(secret)
	rh.Write(digest)
	rBytes := rh.Sum(nil)

	th := sha256.New()
	th.Write([]byte("ABC-SIG-v1"))
	th.Write(pubKey)
	th.Write(digest)
	th.Write(rBytes)
	tag := th.Sum(nil)

	sig := make([]byte, 64)
	copy(sig[:32], rBytes)
	copy(sig[32:], tag)
	return sig
}

// DeployFactoryResult summarizes deploying CipherAccountFactory.
type DeployFactoryResult struct {
	FactoryEVM        string        `json:"factoryEvm,omitempty"`
	FactoryIoTeX      string        `json:"factoryIotex,omitempty"`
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
	UseRPC             bool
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
}

// ComputeAccountAddress calculates the counterfactual CREATE2 address for a PluggableCipherAccount.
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
	if p.UseRPC && client != nil {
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
	}
	res := &ComputeAccountAddressResult{
		FactoryEVM:       p.Factory.Hex(),
		AccountEVM:       addr.Hex(),
		AccountIoTeX:     IoAddress(addr),
		SchemeID:         p.SchemeID,
		RecoverySchemeID: p.RecoverySchemeID,
		Salt:             EncodeHex(p.Salt[:]),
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

func decodeCreatedAccountAddress(factory common.Address, tx *TxResult) (common.Address, bool) {
	if tx == nil {
		return common.Address{}, false
	}
	if len(tx.ReturnData) > 0 {
		if addr, err := account.UnpackFactoryAddress("createAccount", tx.ReturnData); err == nil && addr != (common.Address{}) {
			return addr, true
		}
	}
	createdTopic := crypto.Keccak256Hash([]byte("AccountCreated(address,uint16,bytes32,uint16,bytes32,bytes32)"))
	for _, lg := range tx.Logs {
		if lg.Address == factory && len(lg.Topics) >= 2 && lg.Topics[0] == createdTopic {
			return common.BytesToAddress(lg.Topics[1][12:]), true
		}
	}
	return common.Address{}, false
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

// AccountDigestParams configures computing an intent, rotation, or ERC-1271 digest for signing.
type AccountDigestParams struct {
	Mode        string
	Account     common.Address
	To          common.Address
	ValueRau    *big.Int
	Data        []byte
	Nonce       uint64
	HasNonce    bool
	Deadline    uint64
	NewSchemeID uint16
	NewPubKey   []byte
	ERC1271Hash [32]byte
	ChainID     uint64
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
	chainID, nonce, err := resolveChainAndNonce(p.ChainID, p.Nonce, p.HasNonce, p.Mode != "erc1271", p.Account, client)
	if err != nil {
		return nil, err
	}
	var dig [32]byte
	switch strings.ToLower(strings.TrimSpace(p.Mode)) {
	case "", "intent", "exec":
		dig, err = account.IntentDigest(chainID, p.Account, p.To, p.ValueRau, p.Data, nonce, p.Deadline)
		if err != nil {
			return nil, err
		}
		p.Mode = "intent"
	case "rotate":
		if p.NewSchemeID == 0 || len(p.NewPubKey) == 0 {
			return nil, fmt.Errorf("--new-scheme-id and --new-pubkey are required for rotate digest")
		}
		dig = account.RotateDigest(chainID, p.Account, nonce, p.NewSchemeID, p.NewPubKey, p.Deadline)
		p.Mode = "rotate"
	case "erc1271":
		dig = account.ERC1271Digest(chainID, p.Account, p.ERC1271Hash)
		p.Mode = "erc1271"
	default:
		return nil, fmt.Errorf("unsupported digest mode %q (expected intent, rotate, or erc1271)", p.Mode)
	}
	return &AccountDigestResult{
		Mode:       p.Mode,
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

// ExecAccountParams configures PluggableCipherAccount.executeWithCipher.
type ExecAccountParams struct {
	Account   common.Address
	To        common.Address
	ValueRau  *big.Int
	Data      []byte
	Nonce     uint64
	HasNonce  bool
	Deadline  uint64
	Sig       []byte
	ABCSecret []byte
	ChainID   uint64
	Offline   bool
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
	sig := p.Sig
	if len(sig) == 0 && len(p.ABCSecret) > 0 {
		pk := ABCPublicKey(p.ABCSecret)
		sig = ABCSign(p.ABCSecret, pk, dig[:])
	}
	if len(sig) == 0 {
		return nil, fmt.Errorf("signature required (pass --sig 0x... over digest %s, or --abc-secret)", EncodeHex(dig[:]))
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
	fmt.Fprintf(&sb, "  Digest   : %s\n", r.Digest)
	if r.TxHash != "" {
		fmt.Fprintf(&sb, "  TxHash   : %s\n", r.TxHash)
	}
	if r.Action.Offline {
		fmt.Fprintf(&sb, "  Calldata : %s", r.Action.CalldataHex)
	}
	return strings.TrimRight(sb.String(), "\n")
}

// RotateAccountParams configures PluggableCipherAccount.rotateCipher.
type RotateAccountParams struct {
	Account         common.Address
	NewSchemeID     uint16
	NewPubKey       []byte
	Nonce           uint64
	HasNonce        bool
	Deadline        uint64
	RecoveryPubKey  []byte
	RecoverySig     []byte
	RecoverySLHSeed []byte
	ChainID         uint64
	Offline         bool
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

	recPK := p.RecoveryPubKey
	recSig := p.RecoverySig
	if len(recSig) == 0 && len(p.RecoverySLHSeed) > 0 {
		expectedSeed := signer.SeedSize(pqcrypto.AlgSLHDSA192s)
		if len(p.RecoverySLHSeed) != expectedSeed {
			return nil, fmt.Errorf("--recovery-slh-seed must be %d bytes, got %d", expectedSeed, len(p.RecoverySLHSeed))
		}
		k, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, p.RecoverySLHSeed)
		if err != nil {
			return nil, fmt.Errorf("load SLH-DSA recovery key: %w", err)
		}
		recPK = k.PublicKey().Bytes()
		recSig, err = k.SignDeterministic(nil, dig[:])
		if err != nil {
			return nil, fmt.Errorf("sign rotation digest: %w", err)
		}
	}
	if len(recPK) == 0 || len(recSig) == 0 {
		return nil, fmt.Errorf("recovery pubkey and signature required (pass --recovery-pubkey + --sig over digest %s, or --recovery-slh-seed)", EncodeHex(dig[:]))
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

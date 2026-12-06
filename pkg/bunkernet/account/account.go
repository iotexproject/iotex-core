// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// Package account provides the canonical Ethereum-compatible PluggableCipherAccount
// and CipherAccountFactory Solidity artifacts, ABI packers, and deterministic
// digest/CREATE2 helpers for BunkerNet post-quantum & custom RV64IM smart accounts.
package account

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

var (
	//go:embed artifacts/PluggableCipherAccount.abi
	accountABIJSON string
	//go:embed artifacts/PluggableCipherAccount.bin
	accountBinHex string
	//go:embed artifacts/PluggableCipherAccount.bin-runtime
	accountRuntimeBinHex string
	//go:embed artifacts/CipherAccountFactory.abi
	factoryABIJSON string
	//go:embed artifacts/CipherAccountFactory.bin
	factoryBinHex string

	// AccountABI is the parsed ABI for PluggableCipherAccount.
	AccountABI abi.ABI
	// FactoryABI is the parsed ABI for CipherAccountFactory.
	FactoryABI abi.ABI

	// AccountBytecode is the compiled creation bytecode (without constructor arg) for PluggableCipherAccount.
	AccountBytecode []byte
	// AccountRuntimeBytecode is the compiled runtime bytecode for PluggableCipherAccount.
	AccountRuntimeBytecode []byte
	// FactoryBytecode is the compiled creation bytecode for CipherAccountFactory.
	FactoryBytecode []byte

	// ERC1271MagicValue is the standard ERC-1271 valid-signature return magic bytes4.
	ERC1271MagicValue = [4]byte{0x16, 0x26, 0xba, 0x7e}
	// ERC1271InvalidValue is the ERC-1271 invalid-signature return sentinel.
	ERC1271InvalidValue = [4]byte{0xff, 0xff, 0xff, 0xff}

	ErrInvalidValue = errors.New("account: invalid uint256 value")

	create2SaltArgs abi.Arguments
	factoryArgType  abi.Arguments
)

func init() {
	var err error
	AccountABI, err = abi.JSON(strings.NewReader(accountABIJSON))
	if err != nil {
		panic(fmt.Errorf("parse PluggableCipherAccount ABI: %w", err))
	}
	FactoryABI, err = abi.JSON(strings.NewReader(factoryABIJSON))
	if err != nil {
		panic(fmt.Errorf("parse CipherAccountFactory ABI: %w", err))
	}
	AccountBytecode = mustDecodeHex(accountBinHex)
	AccountRuntimeBytecode = mustDecodeHex(accountRuntimeBinHex)
	FactoryBytecode = mustDecodeHex(factoryBinHex)

	u16Ty, err := abi.NewType("uint16", "", nil)
	if err != nil {
		panic(err)
	}
	b32Ty, err := abi.NewType("bytes32", "", nil)
	if err != nil {
		panic(err)
	}
	addrTy, err := abi.NewType("address", "", nil)
	if err != nil {
		panic(err)
	}
	create2SaltArgs = abi.Arguments{
		{Type: u16Ty},
		{Type: b32Ty},
		{Type: u16Ty},
		{Type: b32Ty},
		{Type: b32Ty},
	}
	factoryArgType = abi.Arguments{{Type: addrTy}}
}

func mustDecodeHex(s string) []byte {
	b, err := hex.DecodeString(strings.TrimSpace(s))
	if err != nil {
		panic(fmt.Errorf("decode embedded bytecode hex: %w", err))
	}
	return b
}

func u64BE(v uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	return b[:]
}

func u16BE(v uint16) []byte {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], v)
	return b[:]
}

// AccountDeployBytecode returns the PluggableCipherAccount creation bytecode
// with the constructor argument `_factory` ABI-encoded and appended.
func AccountDeployBytecode(factory common.Address) ([]byte, error) {
	arg, err := factoryArgType.Pack(factory)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(AccountBytecode)+len(arg))
	copy(out, AccountBytecode)
	copy(out[len(AccountBytecode):], arg)
	return out, nil
}

// ComputeCreate2Address computes the deterministic CREATE2 address produced by
// CipherAccountFactory.computeAddress / createAccount.
func ComputeCreate2Address(
	factory common.Address,
	schemeID uint16,
	pubKey []byte,
	recoverySchemeID uint16,
	recoveryPubKeyHash [32]byte,
	userSalt [32]byte,
) (common.Address, error) {
	packedSalt, err := create2SaltArgs.Pack(
		schemeID,
		crypto.Keccak256Hash(pubKey),
		recoverySchemeID,
		recoveryPubKeyHash,
		userSalt,
	)
	if err != nil {
		return common.Address{}, err
	}
	salt := crypto.Keccak256Hash(packedSalt)
	initCode, err := AccountDeployBytecode(factory)
	if err != nil {
		return common.Address{}, err
	}
	initCodeHash := crypto.Keccak256Hash(initCode)
	return crypto.CreateAddress2(factory, salt, initCodeHash[:]), nil
}

// IntentDigest computes the exact 32-byte SHA-256 digest verified by
// PluggableCipherAccount.executeWithCipher via IIP-64 PQVerifier (0x64000B).
func IntentDigest(
	chainID uint64,
	account common.Address,
	to common.Address,
	value *big.Int,
	data []byte,
	nonce uint64,
	deadline uint64,
) ([32]byte, error) {
	if value == nil {
		value = big.NewInt(0)
	}
	if value.Sign() < 0 || value.BitLen() > 256 {
		return [32]byte{}, ErrInvalidValue
	}
	var valBuf [32]byte
	value.FillBytes(valBuf[:])
	dataHash := crypto.Keccak256Hash(data)

	h := sha256.New()
	h.Write([]byte("IOTEX_BUNKERNET_ACCOUNT_V1"))
	h.Write(u64BE(chainID))
	h.Write(account[:])
	h.Write(u64BE(nonce))
	h.Write(to[:])
	h.Write(valBuf[:])
	h.Write(dataHash[:])
	h.Write(u64BE(deadline))

	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out, nil
}

// RotateDigest computes the exact 32-byte SHA-256 digest verified by
// PluggableCipherAccount.rotateCipher via IIP-64 PQVerifier (0x64000B).
func RotateDigest(
	chainID uint64,
	account common.Address,
	nonce uint64,
	newSchemeID uint16,
	newPubKey []byte,
	deadline uint64,
) [32]byte {
	pkHash := crypto.Keccak256Hash(newPubKey)
	h := sha256.New()
	h.Write([]byte("IOTEX_BUNKERNET_ROTATE_V1"))
	h.Write(u64BE(chainID))
	h.Write(account[:])
	h.Write(u64BE(nonce))
	h.Write(u16BE(newSchemeID))
	h.Write(pkHash[:])
	h.Write(u64BE(deadline))

	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// ERC1271Digest computes the exact 32-byte SHA-256 digest verified by
// PluggableCipherAccount.isValidSignature via IIP-64 PQVerifier (0x64000B).
func ERC1271Digest(chainID uint64, account common.Address, hash [32]byte) [32]byte {
	h := sha256.New()
	h.Write([]byte("IOTEX_BUNKERNET_ERC1271_V1"))
	h.Write(u64BE(chainID))
	h.Write(account[:])
	h.Write(hash[:])

	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// PackFactoryCreateAccount encodes CipherAccountFactory.createAccount.
func PackFactoryCreateAccount(
	schemeID uint16,
	pubKey []byte,
	recoverySchemeID uint16,
	recoveryPubKeyHash [32]byte,
	userSalt [32]byte,
) ([]byte, error) {
	return FactoryABI.Pack("createAccount", schemeID, pubKey, recoverySchemeID, recoveryPubKeyHash, userSalt)
}

// PackFactoryComputeAddress encodes CipherAccountFactory.computeAddress.
func PackFactoryComputeAddress(
	schemeID uint16,
	pubKey []byte,
	recoverySchemeID uint16,
	recoveryPubKeyHash [32]byte,
	userSalt [32]byte,
) ([]byte, error) {
	return FactoryABI.Pack("computeAddress", schemeID, pubKey, recoverySchemeID, recoveryPubKeyHash, userSalt)
}

// PackFactoryImplementation encodes CipherAccountFactory.implementation().
func PackFactoryImplementation() ([]byte, error) {
	return FactoryABI.Pack("implementation")
}

// UnpackFactoryAddress decodes a single address output from a CipherAccountFactory call.
func UnpackFactoryAddress(method string, raw []byte) (common.Address, error) {
	m, ok := FactoryABI.Methods[method]
	if !ok {
		return common.Address{}, fmt.Errorf("unknown factory method %q", method)
	}
	vals, err := m.Outputs.Unpack(raw)
	if err != nil || len(vals) != 1 {
		return common.Address{}, fmt.Errorf("unpack %s output: %w", method, err)
	}
	addr, ok := vals[0].(common.Address)
	if !ok {
		return common.Address{}, fmt.Errorf("unexpected %s output type %T", method, vals[0])
	}
	return addr, nil
}

// PackAccountInitialize encodes PluggableCipherAccount.initialize.
func PackAccountInitialize(
	schemeID uint16,
	pubKey []byte,
	recoverySchemeID uint16,
	recoveryPubKeyHash [32]byte,
) ([]byte, error) {
	return AccountABI.Pack("initialize", schemeID, pubKey, recoverySchemeID, recoveryPubKeyHash)
}

// PackExecuteWithCipher encodes PluggableCipherAccount.executeWithCipher.
func PackExecuteWithCipher(
	to common.Address,
	value *big.Int,
	data []byte,
	deadline uint64,
	sig []byte,
) ([]byte, error) {
	if value == nil {
		value = big.NewInt(0)
	}
	if value.Sign() < 0 || value.BitLen() > 256 {
		return nil, ErrInvalidValue
	}
	return AccountABI.Pack("executeWithCipher", to, value, data, deadline, sig)
}

// PackRotateCipher encodes PluggableCipherAccount.rotateCipher.
func PackRotateCipher(
	newSchemeID uint16,
	newPubKey []byte,
	deadline uint64,
	recoveryPubKey []byte,
	recoverySig []byte,
) ([]byte, error) {
	return AccountABI.Pack("rotateCipher", newSchemeID, newPubKey, deadline, recoveryPubKey, recoverySig)
}

// PackGetIntentDigest encodes PluggableCipherAccount.getIntentDigest.
func PackGetIntentDigest(
	to common.Address,
	value *big.Int,
	data []byte,
	nonce uint64,
	deadline uint64,
) ([]byte, error) {
	if value == nil {
		value = big.NewInt(0)
	}
	if value.Sign() < 0 || value.BitLen() > 256 {
		return nil, ErrInvalidValue
	}
	return AccountABI.Pack("getIntentDigest", to, value, data, nonce, deadline)
}

// PackGetRotateDigest encodes PluggableCipherAccount.getRotateDigest.
func PackGetRotateDigest(
	newSchemeID uint16,
	newPubKey []byte,
	nonce uint64,
	deadline uint64,
) ([]byte, error) {
	return AccountABI.Pack("getRotateDigest", newSchemeID, newPubKey, nonce, deadline)
}

// PackGetERC1271Digest encodes PluggableCipherAccount.getERC1271Digest.
func PackGetERC1271Digest(hash [32]byte) ([]byte, error) {
	return AccountABI.Pack("getERC1271Digest", hash)
}

// PackIsValidSignature encodes PluggableCipherAccount.isValidSignature.
func PackIsValidSignature(hash [32]byte, sig []byte) ([]byte, error) {
	return AccountABI.Pack("isValidSignature", hash, sig)
}

// PackAccountView encodes zero-argument view getters on PluggableCipherAccount.
func PackAccountView(method string) ([]byte, error) {
	return AccountABI.Pack(method)
}

// UnpackBytes32Output decodes a single bytes32 return value from an AccountABI method.
func UnpackBytes32Output(method string, raw []byte) ([32]byte, error) {
	var out [32]byte
	m, ok := AccountABI.Methods[method]
	if !ok {
		return out, fmt.Errorf("unknown account method %q", method)
	}
	vals, err := m.Outputs.Unpack(raw)
	if err != nil || len(vals) != 1 {
		return out, fmt.Errorf("unpack %s: %w", method, err)
	}
	b32, ok := vals[0].([32]byte)
	if !ok {
		return out, fmt.Errorf("unexpected %s output type %T", method, vals[0])
	}
	return b32, nil
}

// UnpackBytes4Output decodes a single bytes4 return value from an AccountABI method.
func UnpackBytes4Output(method string, raw []byte) ([4]byte, error) {
	var out [4]byte
	m, ok := AccountABI.Methods[method]
	if !ok {
		return out, fmt.Errorf("unknown account method %q", method)
	}
	vals, err := m.Outputs.Unpack(raw)
	if err != nil || len(vals) != 1 {
		return out, fmt.Errorf("unpack %s: %w", method, err)
	}
	b4, ok := vals[0].([4]byte)
	if !ok {
		return out, fmt.Errorf("unexpected %s output type %T", method, vals[0])
	}
	return b4, nil
}

// UnpackUint16Output decodes a single uint16 return value from an AccountABI method.
func UnpackUint16Output(method string, raw []byte) (uint16, error) {
	m, ok := AccountABI.Methods[method]
	if !ok {
		return 0, fmt.Errorf("unknown account method %q", method)
	}
	vals, err := m.Outputs.Unpack(raw)
	if err != nil || len(vals) != 1 {
		return 0, fmt.Errorf("unpack %s: %w", method, err)
	}
	v, ok := vals[0].(uint16)
	if !ok {
		return 0, fmt.Errorf("unexpected %s output type %T", method, vals[0])
	}
	return v, nil
}

// UnpackUint64Output decodes a single uint64 return value from an AccountABI method.
func UnpackUint64Output(method string, raw []byte) (uint64, error) {
	m, ok := AccountABI.Methods[method]
	if !ok {
		return 0, fmt.Errorf("unknown account method %q", method)
	}
	vals, err := m.Outputs.Unpack(raw)
	if err != nil || len(vals) != 1 {
		return 0, fmt.Errorf("unpack %s: %w", method, err)
	}
	v, ok := vals[0].(uint64)
	if !ok {
		return 0, fmt.Errorf("unexpected %s output type %T", method, vals[0])
	}
	return v, nil
}

// UnpackBoolOutput decodes a single bool return value from an AccountABI method.
func UnpackBoolOutput(method string, raw []byte) (bool, error) {
	m, ok := AccountABI.Methods[method]
	if !ok {
		return false, fmt.Errorf("unknown account method %q", method)
	}
	vals, err := m.Outputs.Unpack(raw)
	if err != nil || len(vals) != 1 {
		return false, fmt.Errorf("unpack %s: %w", method, err)
	}
	v, ok := vals[0].(bool)
	if !ok {
		return false, fmt.Errorf("unexpected %s output type %T", method, vals[0])
	}
	return v, nil
}

// UnpackBytesOutput decodes a single bytes return value from an AccountABI method.
func UnpackBytesOutput(method string, raw []byte) ([]byte, error) {
	m, ok := AccountABI.Methods[method]
	if !ok {
		return nil, fmt.Errorf("unknown account method %q", method)
	}
	vals, err := m.Outputs.Unpack(raw)
	if err != nil || len(vals) != 1 {
		return nil, fmt.Errorf("unpack %s: %w", method, err)
	}
	v, ok := vals[0].([]byte)
	if !ok {
		return nil, fmt.Errorf("unexpected %s output type %T", method, vals[0])
	}
	return bytes.Clone(v), nil
}

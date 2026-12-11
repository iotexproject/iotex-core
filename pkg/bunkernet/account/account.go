// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// Package account provides the canonical Ethereum-compatible PluggableCipherAccount
// and CipherAccountFactory Solidity artifacts, ABI packers, WOTS-w16 reference signer,
// and deterministic digest/CREATE2 helpers for BunkerNet smart accounts.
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

// Call represents a single call inside PluggableCipherAccount.executeBatchWithCipher / executeBatch.
type Call struct {
	To    common.Address `abi:"to"`
	Value *big.Int       `abi:"value"`
	Data  []byte         `abi:"data"`
}

// PackedUserOperation represents the ERC-4337 v0.7 PackedUserOperation tuple accepted by validateUserOp.
type PackedUserOperation struct {
	Sender             common.Address `abi:"sender"`
	Nonce              *big.Int       `abi:"nonce"`
	InitCode           []byte         `abi:"initCode"`
	CallData           []byte         `abi:"callData"`
	AccountGasLimits   [32]byte       `abi:"accountGasLimits"`
	PreVerificationGas *big.Int       `abi:"preVerificationGas"`
	GasFees            [32]byte       `abi:"gasFees"`
	PaymasterAndData   []byte         `abi:"paymasterAndData"`
	Signature          []byte         `abi:"signature"`
}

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

	// AccountBytecode is the compiled creation bytecode (without constructor args) for PluggableCipherAccount.
	AccountBytecode []byte
	// AccountRuntimeBytecode is the compiled runtime bytecode for PluggableCipherAccount.
	AccountRuntimeBytecode []byte
	// FactoryBytecode is the compiled creation bytecode for CipherAccountFactory.
	FactoryBytecode []byte

	// CanonicalEntryPointV07 is the canonical ERC-4337 v0.7 EntryPoint address.
	CanonicalEntryPointV07 = common.HexToAddress("0x0000000071727De22E5E9d8BAf0edAc6f37da032")

	// ERC165InterfaceID is the standard ERC-165 interface ID.
	ERC165InterfaceID = [4]byte{0x01, 0xff, 0xc9, 0xa7}
	// ERC1271MagicValue is the standard ERC-1271 valid-signature return magic bytes4.
	ERC1271MagicValue = [4]byte{0x16, 0x26, 0xba, 0x7e}
	// ERC1271InvalidValue is the ERC-1271 invalid-signature return sentinel.
	ERC1271InvalidValue = [4]byte{0xff, 0xff, 0xff, 0xff}
	// ERC721ReceiverMagic is the standard ERC-721 safe transfer callback selector.
	ERC721ReceiverMagic = [4]byte{0x15, 0x0b, 0x7a, 0x02}
	// ERC1155SingleMagic is the standard ERC-1155 single safe transfer callback selector.
	ERC1155SingleMagic = [4]byte{0xf2, 0x3a, 0x6e, 0x61}
	// ERC1155BatchMagic is the standard ERC-1155 batch safe transfer callback selector.
	ERC1155BatchMagic = [4]byte{0xbc, 0x19, 0x7c, 0x81}
	// ERC1155ReceiverInterfaceID is the standard ERC-1155 receiver interface ID.
	ERC1155ReceiverInterfaceID = [4]byte{0x4e, 0x23, 0x12, 0xe0}

	ErrInvalidValue = errors.New("account: invalid uint256 value")

	create2SaltArgs     abi.Arguments
	keyIDSaltArgs       abi.Arguments
	accountCtorArgTypes abi.Arguments
	eip7702InitArgs     abi.Arguments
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
	u64Ty, err := abi.NewType("uint64", "", nil)
	if err != nil {
		panic(err)
	}
	u256Ty, err := abi.NewType("uint256", "", nil)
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
	strTy, err := abi.NewType("string", "", nil)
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
	accountCtorArgTypes = abi.Arguments{{Type: addrTy}, {Type: addrTy}}
	keyIDSaltArgs = abi.Arguments{
		{Type: b32Ty},
		{Type: b32Ty},
		{Type: u16Ty},
		{Type: b32Ty},
		{Type: b32Ty},
	}
	eip7702InitArgs = abi.Arguments{
		{Type: strTy},
		{Type: u256Ty},
		{Type: addrTy},
		{Type: u16Ty},
		{Type: b32Ty},
		{Type: u16Ty},
		{Type: b32Ty},
		{Type: u64Ty},
	}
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

func u32BE(v uint32) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return b[:]
}

func u16BE(v uint16) []byte {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], v)
	return b[:]
}

func encodeUint256BE(v *big.Int) ([32]byte, error) {
	var buf [32]byte
	if v == nil {
		return buf, nil
	}
	if v.Sign() < 0 || v.BitLen() > 256 {
		return buf, ErrInvalidValue
	}
	v.FillBytes(buf[:])
	return buf, nil
}

// AccountDeployBytecode returns the PluggableCipherAccount creation bytecode
// with constructor arguments (_factory, _entryPoint) ABI-encoded and appended.
func AccountDeployBytecode(factory, entryPoint common.Address) ([]byte, error) {
	arg, err := accountCtorArgTypes.Pack(factory, entryPoint)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(AccountBytecode)+len(arg))
	copy(out, AccountBytecode)
	copy(out[len(AccountBytecode):], arg)
	return out, nil
}

// EIP1167InitCode returns the canonical 55-byte EIP-1167 creation bytecode delegating to impl.
func EIP1167InitCode(impl common.Address) []byte {
	out := make([]byte, 55)
	copy(out[:20], []byte{
		0x3d, 0x60, 0x2d, 0x80, 0x60, 0x0a, 0x3d, 0x39, 0x81, 0xf3,
		0x36, 0x3d, 0x3d, 0x37, 0x3d, 0x3d, 0x3d, 0x36, 0x3d, 0x73,
	})
	copy(out[20:40], impl[:])
	copy(out[40:55], []byte{
		0x5a, 0xf4, 0x3d, 0x82, 0x80, 0x3e, 0x90, 0x3d, 0x91, 0x60,
		0x2b, 0x57, 0xfd, 0x5b, 0xf3,
	})
	return out
}

// ComputeCreate2AddressWithImpl computes the deterministic CREATE2 address for an EIP-1167
// proxy clone deployed by factory targeting accountImpl.
func ComputeCreate2AddressWithImpl(
	factory common.Address,
	accountImpl common.Address,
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
	initCodeHash := crypto.Keccak256Hash(EIP1167InitCode(accountImpl))
	return crypto.CreateAddress2(factory, salt, initCodeHash[:]), nil
}

// ComputeCreate2Address computes the deterministic CREATE2 address produced by
// CipherAccountFactory.computeAddress / createAccount (whose accountImplementation
// is deployed at factory nonce 1 during CipherAccountFactory's constructor).
func ComputeCreate2Address(
	factory common.Address,
	schemeID uint16,
	pubKey []byte,
	recoverySchemeID uint16,
	recoveryPubKeyHash [32]byte,
	userSalt [32]byte,
) (common.Address, error) {
	accountImpl := crypto.CreateAddress(factory, 1)
	return ComputeCreate2AddressWithImpl(factory, accountImpl, schemeID, pubKey, recoverySchemeID, recoveryPubKeyHash, userSalt)
}

// KeyIDAccountSaltTag domain-separates keyId-mode CREATE2 salts from inline-key salts.
var KeyIDAccountSaltTag = crypto.Keccak256Hash([]byte("IOTEX_BUNKERNET_KEYID_ACCOUNT_V1"))

// ComputeCreate2AddressWithKeyID computes the deterministic CREATE2 address produced by
// CipherAccountFactory.computeAddressWithKeyId / createAccountWithKeyId (IIP-67 §3.5).
func ComputeCreate2AddressWithKeyID(
	factory common.Address,
	keyID [32]byte,
	recoverySchemeID uint16,
	recoveryPubKeyHash [32]byte,
	userSalt [32]byte,
) (common.Address, error) {
	packedSalt, err := keyIDSaltArgs.Pack(KeyIDAccountSaltTag, keyID, recoverySchemeID, recoveryPubKeyHash, userSalt)
	if err != nil {
		return common.Address{}, err
	}
	salt := crypto.Keccak256Hash(packedSalt)
	initCodeHash := crypto.Keccak256Hash(EIP1167InitCode(crypto.CreateAddress(factory, 1)))
	return crypto.CreateAddress2(factory, salt, initCodeHash[:]), nil
}

// EIP7702InitDigest computes the exact keccak256 digest signed by an EIP-7702 EOA
// for PluggableCipherAccount.initializeWithEOASig.
func EIP7702InitDigest(
	chainID uint64,
	account common.Address,
	schemeID uint16,
	pubKey []byte,
	recoverySchemeID uint16,
	recoveryPubKeyHash [32]byte,
	deadline uint64,
) ([32]byte, error) {
	packed, err := eip7702InitArgs.Pack(
		"IOTEX_BUNKERNET_EIP7702_INIT_V1",
		new(big.Int).SetUint64(chainID),
		account,
		schemeID,
		crypto.Keccak256Hash(pubKey),
		recoverySchemeID,
		recoveryPubKeyHash,
		deadline,
	)
	if err != nil {
		return [32]byte{}, err
	}
	return crypto.Keccak256Hash(packed), nil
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
	valBuf, err := encodeUint256BE(value)
	if err != nil {
		return [32]byte{}, err
	}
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

// BatchDigest computes the exact 32-byte SHA-256 digest verified by
// PluggableCipherAccount.executeBatchWithCipher via IIP-64 PQVerifier (0x64000B).
func BatchDigest(
	chainID uint64,
	account common.Address,
	calls []Call,
	nonce uint64,
	deadline uint64,
) ([32]byte, error) {
	if len(calls) > int(^uint32(0)) {
		return [32]byte{}, ErrInvalidValue
	}
	packed := make([]byte, 0, len(calls)*32)
	for _, c := range calls {
		valBuf, err := encodeUint256BE(c.Value)
		if err != nil {
			return [32]byte{}, err
		}
		dataHash := crypto.Keccak256Hash(c.Data)
		itemHash := crypto.Keccak256(c.To[:], valBuf[:], dataHash[:])
		packed = append(packed, itemHash...)
	}
	callsHash := crypto.Keccak256Hash(packed)

	h := sha256.New()
	h.Write([]byte("IOTEX_BUNKERNET_BATCH_V1"))
	h.Write(u64BE(chainID))
	h.Write(account[:])
	h.Write(u64BE(nonce))
	h.Write(u32BE(uint32(len(calls))))
	h.Write(callsHash[:])
	h.Write(u64BE(deadline))

	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out, nil
}

// DeployDigest computes the exact 32-byte SHA-256 digest verified by
// PluggableCipherAccount.deployCreate2WithCipher / deployContractWithCipher.
func DeployDigest(
	chainID uint64,
	account common.Address,
	value *big.Int,
	initCode []byte,
	salt [32]byte,
	useCreate2 bool,
	nonce uint64,
	deadline uint64,
) ([32]byte, error) {
	valBuf, err := encodeUint256BE(value)
	if err != nil {
		return [32]byte{}, err
	}
	codeHash := crypto.Keccak256Hash(initCode)
	var useCreate2Byte [1]byte
	if useCreate2 {
		useCreate2Byte[0] = 1
	}

	h := sha256.New()
	h.Write([]byte("IOTEX_BUNKERNET_DEPLOY_V1"))
	h.Write(u64BE(chainID))
	h.Write(account[:])
	h.Write(u64BE(nonce))
	h.Write(valBuf[:])
	h.Write(codeHash[:])
	h.Write(salt[:])
	h.Write(useCreate2Byte[:])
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

// RotateKeyIDDigest computes the exact 32-byte SHA-256 digest verified by
// PluggableCipherAccount.rotateCipherToKeyId (IIP-67 §3.5).
func RotateKeyIDDigest(
	chainID uint64,
	account common.Address,
	nonce uint64,
	newKeyID [32]byte,
	deadline uint64,
) [32]byte {
	h := sha256.New()
	h.Write([]byte("IOTEX_BUNKERNET_ROTATE_KEYID_V1"))
	h.Write(u64BE(chainID))
	h.Write(account[:])
	h.Write(u64BE(nonce))
	h.Write(newKeyID[:])
	h.Write(u64BE(deadline))

	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func recoveryUpdateDigest(
	domain string,
	chainID uint64,
	account common.Address,
	nonce uint64,
	newRecoverySchemeID uint16,
	newRecoveryPubKeyHash [32]byte,
	deadline uint64,
) [32]byte {
	h := sha256.New()
	h.Write([]byte(domain))
	h.Write(u64BE(chainID))
	h.Write(account[:])
	h.Write(u64BE(nonce))
	h.Write(u16BE(newRecoverySchemeID))
	h.Write(newRecoveryPubKeyHash[:])
	h.Write(u64BE(deadline))

	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// RotateRecoveryDigest computes the exact 32-byte SHA-256 digest verified by
// PluggableCipherAccount.rotateRecovery via IIP-64 PQVerifier (0x64000B).
func RotateRecoveryDigest(
	chainID uint64,
	account common.Address,
	nonce uint64,
	newRecoverySchemeID uint16,
	newRecoveryPubKeyHash [32]byte,
	deadline uint64,
) [32]byte {
	return recoveryUpdateDigest(
		"IOTEX_BUNKERNET_ROTATE_RECOVERY_V1",
		chainID,
		account,
		nonce,
		newRecoverySchemeID,
		newRecoveryPubKeyHash,
		deadline,
	)
}

// ReplaceRecoveryDigest computes the exact 32-byte SHA-256 digest verified by
// PluggableCipherAccount.replaceQuarantinedRecoveryWithActive via IIP-64 PQVerifier (0x64000B).
func ReplaceRecoveryDigest(
	chainID uint64,
	account common.Address,
	nonce uint64,
	newRecoverySchemeID uint16,
	newRecoveryPubKeyHash [32]byte,
	deadline uint64,
) [32]byte {
	return recoveryUpdateDigest(
		"IOTEX_BUNKERNET_REPLACE_RECOVERY_V1",
		chainID,
		account,
		nonce,
		newRecoverySchemeID,
		newRecoveryPubKeyHash,
		deadline,
	)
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

// UserOpDigest computes the exact 32-byte SHA-256 digest verified by
// PluggableCipherAccount.validateUserOp via IIP-64 PQVerifier (0x64000B).
func UserOpDigest(chainID uint64, account common.Address, userOpHash [32]byte) [32]byte {
	h := sha256.New()
	h.Write([]byte("IOTEX_BUNKERNET_USEROP_V1"))
	h.Write(u64BE(chainID))
	h.Write(account[:])
	h.Write(userOpHash[:])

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

// PackFactoryCreateAccountWithKeyID encodes CipherAccountFactory.createAccountWithKeyId.
func PackFactoryCreateAccountWithKeyID(
	keyID [32]byte,
	recoverySchemeID uint16,
	recoveryPubKeyHash [32]byte,
	userSalt [32]byte,
) ([]byte, error) {
	return FactoryABI.Pack("createAccountWithKeyId", keyID, recoverySchemeID, recoveryPubKeyHash, userSalt)
}

// PackFactoryComputeAddressWithKeyID encodes CipherAccountFactory.computeAddressWithKeyId.
func PackFactoryComputeAddressWithKeyID(
	keyID [32]byte,
	recoverySchemeID uint16,
	recoveryPubKeyHash [32]byte,
	userSalt [32]byte,
) ([]byte, error) {
	return FactoryABI.Pack("computeAddressWithKeyId", keyID, recoverySchemeID, recoveryPubKeyHash, userSalt)
}

// PackFactoryAccountImplementation encodes CipherAccountFactory.accountImplementation().
func PackFactoryAccountImplementation() ([]byte, error) {
	return FactoryABI.Pack("accountImplementation")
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

// PackAccountInitializeWithKeyID encodes PluggableCipherAccount.initializeWithKeyId.
func PackAccountInitializeWithKeyID(
	keyID [32]byte,
	recoverySchemeID uint16,
	recoveryPubKeyHash [32]byte,
) ([]byte, error) {
	return AccountABI.Pack("initializeWithKeyId", keyID, recoverySchemeID, recoveryPubKeyHash)
}

// PackRotateCipherToKeyID encodes PluggableCipherAccount.rotateCipherToKeyId.
func PackRotateCipherToKeyID(
	newKeyID [32]byte,
	deadline uint64,
	recoveryPubKey []byte,
	recoverySig []byte,
) ([]byte, error) {
	return AccountABI.Pack("rotateCipherToKeyId", newKeyID, deadline, recoveryPubKey, recoverySig)
}

// PackGetRotateKeyIDDigest encodes PluggableCipherAccount.getRotateKeyIdDigest.
func PackGetRotateKeyIDDigest(newKeyID [32]byte, nonce, deadline uint64) ([]byte, error) {
	return AccountABI.Pack("getRotateKeyIdDigest", newKeyID, nonce, deadline)
}

// PackAccountInitializeWithEOASig encodes PluggableCipherAccount.initializeWithEOASig.
func PackAccountInitializeWithEOASig(
	schemeID uint16,
	pubKey []byte,
	recoverySchemeID uint16,
	recoveryPubKeyHash [32]byte,
	deadline uint64,
	eoaSig []byte,
) ([]byte, error) {
	return AccountABI.Pack("initializeWithEOASig", schemeID, pubKey, recoverySchemeID, recoveryPubKeyHash, deadline, eoaSig)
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

func normalizeCalls(calls []Call) ([]Call, error) {
	norm := make([]Call, len(calls))
	for i, c := range calls {
		v := c.Value
		if v == nil {
			v = big.NewInt(0)
		}
		if v.Sign() < 0 || v.BitLen() > 256 {
			return nil, ErrInvalidValue
		}
		norm[i] = Call{To: c.To, Value: v, Data: c.Data}
	}
	return norm, nil
}

// PackExecuteBatchWithCipher encodes PluggableCipherAccount.executeBatchWithCipher.
func PackExecuteBatchWithCipher(calls []Call, deadline uint64, sig []byte) ([]byte, error) {
	norm, err := normalizeCalls(calls)
	if err != nil {
		return nil, err
	}
	return AccountABI.Pack("executeBatchWithCipher", norm, deadline, sig)
}

// PackDeployCreate2WithCipher encodes PluggableCipherAccount.deployCreate2WithCipher.
func PackDeployCreate2WithCipher(
	value *big.Int,
	initCode []byte,
	salt [32]byte,
	deadline uint64,
	sig []byte,
) ([]byte, error) {
	if value == nil {
		value = big.NewInt(0)
	}
	if value.Sign() < 0 || value.BitLen() > 256 {
		return nil, ErrInvalidValue
	}
	return AccountABI.Pack("deployCreate2WithCipher", value, initCode, salt, deadline, sig)
}

// PackDeployContractWithCipher encodes PluggableCipherAccount.deployContractWithCipher.
func PackDeployContractWithCipher(
	value *big.Int,
	initCode []byte,
	salt [32]byte,
	useCreate2 bool,
	deadline uint64,
	sig []byte,
) ([]byte, error) {
	if value == nil {
		value = big.NewInt(0)
	}
	if value.Sign() < 0 || value.BitLen() > 256 {
		return nil, ErrInvalidValue
	}
	return AccountABI.Pack("deployContractWithCipher", value, initCode, salt, useCreate2, deadline, sig)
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

// PackRotateRecovery encodes PluggableCipherAccount.rotateRecovery.
func PackRotateRecovery(
	newRecoverySchemeID uint16,
	newRecoveryPubKeyHash [32]byte,
	deadline uint64,
	currentRecoveryPubKey []byte,
	currentRecoverySig []byte,
) ([]byte, error) {
	return AccountABI.Pack("rotateRecovery", newRecoverySchemeID, newRecoveryPubKeyHash, deadline, currentRecoveryPubKey, currentRecoverySig)
}

// PackReplaceQuarantinedRecoveryWithActive encodes PluggableCipherAccount.replaceQuarantinedRecoveryWithActive.
func PackReplaceQuarantinedRecoveryWithActive(
	newRecoverySchemeID uint16,
	newRecoveryPubKeyHash [32]byte,
	deadline uint64,
	activeSig []byte,
) ([]byte, error) {
	return AccountABI.Pack("replaceQuarantinedRecoveryWithActive", newRecoverySchemeID, newRecoveryPubKeyHash, deadline, activeSig)
}

// PackValidateUserOp encodes PluggableCipherAccount.validateUserOp.
func PackValidateUserOp(op PackedUserOperation, userOpHash [32]byte, missingAccountFunds *big.Int) ([]byte, error) {
	if op.Nonce == nil {
		op.Nonce = big.NewInt(0)
	}
	if op.PreVerificationGas == nil {
		op.PreVerificationGas = big.NewInt(0)
	}
	if missingAccountFunds == nil {
		missingAccountFunds = big.NewInt(0)
	}
	return AccountABI.Pack("validateUserOp", op, userOpHash, missingAccountFunds)
}

// PackExecute encodes PluggableCipherAccount.execute.
func PackExecute(to common.Address, value *big.Int, data []byte) ([]byte, error) {
	if value == nil {
		value = big.NewInt(0)
	}
	if value.Sign() < 0 || value.BitLen() > 256 {
		return nil, ErrInvalidValue
	}
	return AccountABI.Pack("execute", to, value, data)
}

// PackExecuteBatch encodes PluggableCipherAccount.executeBatch.
func PackExecuteBatch(calls []Call) ([]byte, error) {
	norm, err := normalizeCalls(calls)
	if err != nil {
		return nil, err
	}
	return AccountABI.Pack("executeBatch", norm)
}

// PackSupportsInterface encodes PluggableCipherAccount.supportsInterface.
func PackSupportsInterface(interfaceID [4]byte) ([]byte, error) {
	return AccountABI.Pack("supportsInterface", interfaceID)
}

// PackGetEIP7702InitDigest encodes PluggableCipherAccount.getEIP7702InitDigest.
func PackGetEIP7702InitDigest(
	schemeID uint16,
	pubKey []byte,
	recoverySchemeID uint16,
	recoveryPubKeyHash [32]byte,
	deadline uint64,
) ([]byte, error) {
	return AccountABI.Pack("getEIP7702InitDigest", schemeID, pubKey, recoverySchemeID, recoveryPubKeyHash, deadline)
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

// PackGetBatchDigest encodes PluggableCipherAccount.getBatchDigest.
func PackGetBatchDigest(calls []Call, nonce, deadline uint64) ([]byte, error) {
	norm, err := normalizeCalls(calls)
	if err != nil {
		return nil, err
	}
	return AccountABI.Pack("getBatchDigest", norm, nonce, deadline)
}

// PackGetDeployDigest encodes PluggableCipherAccount.getDeployDigest.
func PackGetDeployDigest(
	value *big.Int,
	initCode []byte,
	salt [32]byte,
	useCreate2 bool,
	nonce, deadline uint64,
) ([]byte, error) {
	if value == nil {
		value = big.NewInt(0)
	}
	if value.Sign() < 0 || value.BitLen() > 256 {
		return nil, ErrInvalidValue
	}
	return AccountABI.Pack("getDeployDigest", value, initCode, salt, useCreate2, nonce, deadline)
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

// PackGetRotateRecoveryDigest encodes PluggableCipherAccount.getRotateRecoveryDigest.
func PackGetRotateRecoveryDigest(
	newRecoverySchemeID uint16,
	newRecoveryPubKeyHash [32]byte,
	nonce uint64,
	deadline uint64,
) ([]byte, error) {
	return AccountABI.Pack("getRotateRecoveryDigest", newRecoverySchemeID, newRecoveryPubKeyHash, nonce, deadline)
}

// PackGetReplaceRecoveryDigest encodes PluggableCipherAccount.getReplaceRecoveryDigest.
func PackGetReplaceRecoveryDigest(
	newRecoverySchemeID uint16,
	newRecoveryPubKeyHash [32]byte,
	nonce uint64,
	deadline uint64,
) ([]byte, error) {
	return AccountABI.Pack("getReplaceRecoveryDigest", newRecoverySchemeID, newRecoveryPubKeyHash, nonce, deadline)
}

// PackGetERC1271Digest encodes PluggableCipherAccount.getERC1271Digest.
func PackGetERC1271Digest(hash [32]byte) ([]byte, error) {
	return AccountABI.Pack("getERC1271Digest", hash)
}

// PackGetUserOpDigest encodes PluggableCipherAccount.getUserOpDigest.
func PackGetUserOpDigest(userOpHash [32]byte) ([]byte, error) {
	return AccountABI.Pack("getUserOpDigest", userOpHash)
}

// PackIsValidSignature encodes PluggableCipherAccount.isValidSignature.
func PackIsValidSignature(hash [32]byte, sig []byte) ([]byte, error) {
	return AccountABI.Pack("isValidSignature", hash, sig)
}

// PackAccountView encodes zero-argument view getters on PluggableCipherAccount.
func PackAccountView(method string) ([]byte, error) {
	return AccountABI.Pack(method)
}

func unpackSingleAccountOutput[T any](method string, raw []byte) (T, error) {
	var zero T
	m, ok := AccountABI.Methods[method]
	if !ok {
		return zero, fmt.Errorf("unknown account method %q", method)
	}
	vals, err := m.Outputs.Unpack(raw)
	if err != nil || len(vals) != 1 {
		return zero, fmt.Errorf("unpack %s: %w", method, err)
	}
	v, ok := vals[0].(T)
	if !ok {
		return zero, fmt.Errorf("unexpected %s output type %T", method, vals[0])
	}
	return v, nil
}

// UnpackBytes32Output decodes a single bytes32 return value from an AccountABI method.
func UnpackBytes32Output(method string, raw []byte) ([32]byte, error) {
	return unpackSingleAccountOutput[[32]byte](method, raw)
}

// UnpackBytes4Output decodes a single bytes4 return value from an AccountABI method.
func UnpackBytes4Output(method string, raw []byte) ([4]byte, error) {
	return unpackSingleAccountOutput[[4]byte](method, raw)
}

// UnpackAddressOutput decodes a single address return value from an AccountABI method.
func UnpackAddressOutput(method string, raw []byte) (common.Address, error) {
	return unpackSingleAccountOutput[common.Address](method, raw)
}

// UnpackUint16Output decodes a single uint16 return value from an AccountABI method.
func UnpackUint16Output(method string, raw []byte) (uint16, error) {
	return unpackSingleAccountOutput[uint16](method, raw)
}

// UnpackUint64Output decodes a single uint64 return value from an AccountABI method.
func UnpackUint64Output(method string, raw []byte) (uint64, error) {
	return unpackSingleAccountOutput[uint64](method, raw)
}

// UnpackUint256Output decodes a single uint256 return value from an AccountABI method.
func UnpackUint256Output(method string, raw []byte) (*big.Int, error) {
	v, err := unpackSingleAccountOutput[*big.Int](method, raw)
	if err != nil {
		return nil, err
	}
	return new(big.Int).Set(v), nil
}

// UnpackBoolOutput decodes a single bool return value from an AccountABI method.
func UnpackBoolOutput(method string, raw []byte) (bool, error) {
	return unpackSingleAccountOutput[bool](method, raw)
}

// UnpackBytesOutput decodes a single bytes return value from an AccountABI method.
func UnpackBytesOutput(method string, raw []byte) ([]byte, error) {
	v, err := unpackSingleAccountOutput[[]byte](method, raw)
	if err != nil {
		return nil, err
	}
	return bytes.Clone(v), nil
}

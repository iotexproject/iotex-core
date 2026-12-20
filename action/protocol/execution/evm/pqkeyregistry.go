// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"encoding/binary"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"
)

// IIP-64 §4: PQKeyRegistry singleton system contract address and Go-side
// direct storage-slot reader.
//
// The slot layout below is derived from systemcontracts/PQKeyRegistry.sol and
// must travel together with systemcontracts.PQKeyRegistryRuntimeCode:
//
//   slot 0: mapping(address => AccountMeta) _meta
//     packed into a single 32-byte word (right-aligned, Solidity ABI/storage order):
//       bytes [30:32]  schemeId          (uint16, offset 0)
//       bytes [28:30]  secondarySchemeId (uint16, offset 2)
//       bytes [20:28]  registeredBlock   (uint64, offset 4)
//       bytes [12:20]  registrationNonce (uint64, offset 12)
//       byte  [11]     active            (bool,   offset 20)
//       byte  [10]     pqOnly            (bool,   offset 21)
//       byte  [9]      isNativePQ        (bool,   offset 22)
//       byte  [8]      isHybridRequired  (bool,   offset 23)
//   slot 1: mapping(address => bytes) _primaryPubKey
//   slot 2: mapping(address => bytes) _secondaryPubKey
//   slot 3: mapping(bytes32 => address) activeKeyOwner
//   slot 4: mapping(bytes32 => address) everBoundOwner

// PQKeyRegistryAddr is the address of the IIP-64 §4.3 PQKeyRegistry system contract (0x640001).
var PQKeyRegistryAddr = common.HexToAddress("0x0000000000000000000000000000000000640001")

// PQKeyRegistryIoAddr is the IoTeX bech32 address of PQKeyRegistryAddr.
var PQKeyRegistryIoAddr = mustIoAddr(PQKeyRegistryAddr)

// PQAccountMode represents the four IIP-64 §4.1 account authentication modes.
type PQAccountMode uint8

const (
	PQAccountModeUnregistered       PQAccountMode = 0
	PQAccountModeTransitionalHybrid PQAccountMode = 1
	PQAccountModePQOnly             PQAccountMode = 2
	PQAccountModeNativePQ           PQAccountMode = 3
)

// Domain-separation tags for IIP-64 §4.4–4.5 transcripts.
const (
	PQDomainRegister = "IoTeX-PQ-Register-v1"
	PQDomainRotate   = "IoTeX-PQ-Rotate-v1"
	PQDomainActivate = "IoTeX-PQ-Activate-v1"
	PQDomainAddr     = "IoTeX-PQ-Addr-v1"
)

// Storage slot indices of PQKeyRegistry.sol.
const (
	pqRegSlotMeta            uint64 = 0
	pqRegSlotPrimaryPubKey   uint64 = 1
	pqRegSlotSecondaryPubKey uint64 = 2
	pqRegSlotActiveKeyOwner  uint64 = 3
	pqRegSlotEverBoundOwner  uint64 = 4
)

// Event topic0 hashes emitted by PQKeyRegistry.sol.
var (
	pqEventKeyRegistered = hash.Hash256(crypto.Keccak256Hash([]byte(
		"KeyRegistered(address,uint16,uint16,bytes32,bool,bool,uint64)",
	)))
	pqEventPQOnlyActivated = hash.Hash256(crypto.Keccak256Hash([]byte(
		"PQOnlyActivated(address,uint64,bool)",
	)))
)

// ErrPQNativeAddrNonZeroNonce is returned if a NATIVE_PQ registration targets
// an address whose EVM nonce is already non-zero (IIP-64 §4.4).
var ErrPQNativeAddrNonZeroNonce = errors.New("pqkeyregistry: native PQ address has non-zero nonce")

// PQAccountMeta holds the single-slot packed metadata for an account in PQKeyRegistry.
type PQAccountMeta struct {
	SchemeID          uint16
	SecondarySchemeID uint16
	RegisteredBlock   uint64
	RegistrationNonce uint64
	Active            bool
	PQOnly            bool
	IsNativePQ        bool
	IsHybridRequired  bool
}

// Mode returns the IIP-64 §4.1 account authentication mode.
func (m PQAccountMeta) Mode() PQAccountMode {
	if !m.Active {
		return PQAccountModeUnregistered
	}
	if m.IsNativePQ {
		return PQAccountModeNativePQ
	}
	if m.PQOnly {
		return PQAccountModePQOnly
	}
	return PQAccountModeTransitionalHybrid
}

// PQAccountState holds the complete PQKeyRegistry record for an account.
type PQAccountState struct {
	PQAccountMeta
	PublicKey          []byte
	SecondaryPublicKey []byte
}

type pqStateReader interface {
	GetState(common.Address, common.Hash) common.Hash
}

// ReadPQAccountMeta reads the packed AccountMeta for addr from PQKeyRegistry
// slot 0 in a single SLOAD.
func ReadPQAccountMeta(sdb pqStateReader, addr common.Address) PQAccountMeta {
	word := sdb.GetState(PQKeyRegistryAddr, mappingAddrSlot(addr, pqRegSlotMeta))
	if word == (common.Hash{}) {
		return PQAccountMeta{}
	}
	b := word.Bytes()
	return PQAccountMeta{
		SchemeID:          binary.BigEndian.Uint16(b[30:32]),
		SecondarySchemeID: binary.BigEndian.Uint16(b[28:30]),
		RegisteredBlock:   binary.BigEndian.Uint64(b[20:28]),
		RegistrationNonce: binary.BigEndian.Uint64(b[12:20]),
		Active:            b[11] != 0,
		PQOnly:            b[10] != 0,
		IsNativePQ:        b[9] != 0,
		IsHybridRequired:  b[8] != 0,
	}
}

// IsPQAccountActive reports whether addr has an active PQKeyRegistry binding
// (TRANSITIONAL_HYBRID, PQ_ONLY, or NATIVE_PQ).
func IsPQAccountActive(sdb pqStateReader, addr common.Address) bool {
	return ReadPQAccountMeta(sdb, addr).Active
}

// IsPQOnlyAccount reports whether addr is in PQ_ONLY or NATIVE_PQ mode.
func IsPQOnlyAccount(sdb pqStateReader, addr common.Address) bool {
	return ReadPQAccountMeta(sdb, addr).PQOnly
}

// ReadPQAccountState reads both metadata and raw primary/secondary public keys
// for addr from PQKeyRegistry storage.
func ReadPQAccountState(sdb pqStateReader, addr common.Address) PQAccountState {
	meta := ReadPQAccountMeta(sdb, addr)
	if !meta.Active {
		return PQAccountState{PQAccountMeta: meta}
	}
	st := PQAccountState{
		PQAccountMeta: meta,
		PublicKey:     readSolidityBytes(sdb, PQKeyRegistryAddr, mappingAddrSlot(addr, pqRegSlotPrimaryPubKey)),
	}
	if meta.SecondarySchemeID != 0 {
		st.SecondaryPublicKey = readSolidityBytes(sdb, PQKeyRegistryAddr, mappingAddrSlot(addr, pqRegSlotSecondaryPubKey))
	}
	return st
}

// ReadPQActiveKeyOwner returns the current active owner of keyOrBundleHash
// from PQKeyRegistry slot 3.
func ReadPQActiveKeyOwner(sdb pqStateReader, keyOrBundleHash common.Hash) common.Address {
	word := sdb.GetState(PQKeyRegistryAddr, mappingBytes32Slot(keyOrBundleHash, pqRegSlotActiveKeyOwner))
	return common.BytesToAddress(word.Bytes())
}

// ReadPQEverBoundOwner returns the permanent historical owner of
// keyOrBundleHash from PQKeyRegistry slot 4 (everBoundOwner), which persists
// across key rotations.
func ReadPQEverBoundOwner(sdb pqStateReader, keyOrBundleHash common.Hash) common.Address {
	word := sdb.GetState(PQKeyRegistryAddr, mappingBytes32Slot(keyOrBundleHash, pqRegSlotEverBoundOwner))
	return common.BytesToAddress(word.Bytes())
}

// PQKeyHash computes IIP-64 §4.4 keyHash(id, pk) = Keccak256(uint16_be(id) || keccak256(pk)).
func PQKeyHash(algID uint16, pk []byte) common.Hash {
	var buf [2 + 32]byte
	binary.BigEndian.PutUint16(buf[0:2], algID)
	pkHash := crypto.Keccak256(pk)
	copy(buf[2:], pkHash)
	return crypto.Keccak256Hash(buf[:])
}

// PQBundleHash computes IIP-64 §4.4 bundleHash(id1, pk1, id2, pk2).
// For single-scheme keys, pass id2 = 0 and pk2 = nil.
func PQBundleHash(id1 uint16, pk1 []byte, id2 uint16, pk2 []byte) common.Hash {
	var buf [2 + 32 + 2 + 32]byte
	binary.BigEndian.PutUint16(buf[0:2], id1)
	copy(buf[2:34], crypto.Keccak256(pk1))
	binary.BigEndian.PutUint16(buf[34:36], id2)
	copy(buf[36:68], crypto.Keccak256(pk2))
	return crypto.Keccak256Hash(buf[:])
}

// DeriveNativePQAddress computes IIP-64 §4.4 native_addr from chainID and bundleHash.
func DeriveNativePQAddress(evmChainID uint64, bundleHash common.Hash) common.Address {
	buf := make([]byte, 0, len(PQDomainAddr)+8+32)
	buf = append(buf, PQDomainAddr...)
	buf = binary.BigEndian.AppendUint64(buf, evmChainID)
	buf = append(buf, bundleHash.Bytes()...)
	return common.BytesToAddress(crypto.Keccak256(buf)[12:32])
}

// PQRegisterDigest computes the IIP-64 §4.5 32-byte enrollment signing digest.
func PQRegisterDigest(
	evmChainID uint64,
	registryAddr common.Address,
	addr common.Address,
	bundleHash common.Hash,
	lockHybridPolicy bool,
	enablePQOnly bool,
	registrationNonce uint64,
	deadlineBlock uint64,
) common.Hash {
	buf := make([]byte, 0, len(PQDomainRegister)+8+20+20+32+1+1+8+8)
	buf = append(buf, PQDomainRegister...)
	buf = binary.BigEndian.AppendUint64(buf, evmChainID)
	buf = append(buf, registryAddr.Bytes()...)
	buf = append(buf, addr.Bytes()...)
	buf = append(buf, bundleHash.Bytes()...)
	buf = append(buf, boolByte(lockHybridPolicy), boolByte(enablePQOnly))
	buf = binary.BigEndian.AppendUint64(buf, registrationNonce)
	buf = binary.BigEndian.AppendUint64(buf, deadlineBlock)
	return crypto.Keccak256Hash(buf)
}

// PQRotateDigest computes the IIP-64 §4.5 32-byte key rotation / hybrid upgrade digest.
func PQRotateDigest(
	evmChainID uint64,
	registryAddr common.Address,
	addr common.Address,
	curBundleHash common.Hash,
	newBundleHash common.Hash,
	lockHybridPolicy bool,
	registrationNonce uint64,
	deadlineBlock uint64,
) common.Hash {
	buf := make([]byte, 0, len(PQDomainRotate)+8+20+20+32+32+1+8+8)
	buf = append(buf, PQDomainRotate...)
	buf = binary.BigEndian.AppendUint64(buf, evmChainID)
	buf = append(buf, registryAddr.Bytes()...)
	buf = append(buf, addr.Bytes()...)
	buf = append(buf, curBundleHash.Bytes()...)
	buf = append(buf, newBundleHash.Bytes()...)
	buf = append(buf, boolByte(lockHybridPolicy))
	buf = binary.BigEndian.AppendUint64(buf, registrationNonce)
	buf = binary.BigEndian.AppendUint64(buf, deadlineBlock)
	return crypto.Keccak256Hash(buf)
}

// PQActivateDigest computes the IIP-64 §4.5 32-byte sponsored PQ-only activation digest.
func PQActivateDigest(
	evmChainID uint64,
	registryAddr common.Address,
	addr common.Address,
	curBundleHash common.Hash,
	registrationNonce uint64,
	deadlineBlock uint64,
) common.Hash {
	buf := make([]byte, 0, len(PQDomainActivate)+8+20+20+32+8+8)
	buf = append(buf, PQDomainActivate...)
	buf = binary.BigEndian.AppendUint64(buf, evmChainID)
	buf = append(buf, registryAddr.Bytes()...)
	buf = append(buf, addr.Bytes()...)
	buf = append(buf, curBundleHash.Bytes()...)
	buf = binary.BigEndian.AppendUint64(buf, registrationNonce)
	buf = binary.BigEndian.AppendUint64(buf, deadlineBlock)
	return crypto.Keccak256Hash(buf)
}

// applyPQKeyRegistryPostEffects enforces the two protocol-level state
// invariants that Solidity cannot execute directly after a successful call
// touching PQKeyRegistry (0x640001):
//  1. IIP-64 §5.3: atomically clear any 23-byte EIP-7702 delegation designator
//     (0xef0100 || target) on accounts that emitted PQOnlyActivated.
//  2. IIP-64 §4.4: verify every newly registered NATIVE_PQ address has
//     nonce == 0; otherwise return an error so the caller reverts the tx.
func applyPQKeyRegistryPostEffects(sdb stateDB) error {
	for _, lg := range sdb.Logs() {
		if lg.Address != PQKeyRegistryIoAddr || len(lg.Topics) < 2 {
			continue
		}
		target := common.BytesToAddress(lg.Topics[1][:])
		switch lg.Topics[0] {
		case pqEventPQOnlyActivated:
			code := sdb.GetCode(target)
			if err := sdb.Error(); err != nil {
				return err
			}
			if _, ok := types.ParseDelegation(code); ok {
				sdb.SetCode(target, nil)
			}
		case pqEventKeyRegistered:
			meta := ReadPQAccountMeta(sdb, target)
			if err := sdb.Error(); err != nil {
				return err
			}
			if meta.IsNativePQ && sdb.GetNonce(target) != 0 {
				return ErrPQNativeAddrNonZeroNonce
			}
		}
	}
	return sdb.Error()
}

func mappingAddrSlot(addr common.Address, slot uint64) common.Hash {
	var key [64]byte
	copy(key[12:32], addr.Bytes())
	binary.BigEndian.PutUint64(key[56:64], slot)
	return crypto.Keccak256Hash(key[:])
}

func mappingBytes32Slot(k common.Hash, slot uint64) common.Hash {
	var key [64]byte
	copy(key[0:32], k.Bytes())
	binary.BigEndian.PutUint64(key[56:64], slot)
	return crypto.Keccak256Hash(key[:])
}

// readSolidityBytes decodes a Solidity dynamic `bytes` value stored at baseSlot.
// Per the Solidity storage specification:
//   - If LSB bit 0 is 0: short byte array (len <= 31); length = (lastByte >> 1),
//     data is in bytes [0:len] of baseSlot.
//   - If LSB bit 0 is 1: long byte array (len >= 32); length = (uint256(word) - 1) / 2,
//     data is stored contiguously starting at slot keccak256(baseSlot).
func readSolidityBytes(sdb pqStateReader, contract common.Address, baseSlot common.Hash) []byte {
	head := sdb.GetState(contract, baseSlot)
	if head == (common.Hash{}) {
		return nil
	}
	lastByte := head[31]
	if lastByte&1 == 0 {
		length := int(lastByte >> 1)
		if length == 0 || length > 31 {
			return nil
		}
		out := make([]byte, length)
		copy(out, head[:length])
		return out
	}
	// Long bytes: length = (word - 1) / 2
	lengthBig := new(big.Int).SetBytes(head[:])
	lengthBig.Sub(lengthBig, big.NewInt(1))
	lengthBig.Rsh(lengthBig, 1)
	if !lengthBig.IsInt64() {
		return nil
	}
	length := int(lengthBig.Int64())
	if length <= 0 || length > PQVerifierMaxMsgBytes {
		return nil
	}
	dataSlot := new(big.Int).SetBytes(crypto.Keccak256(baseSlot.Bytes()))
	out := make([]byte, length)
	numWords := (length + 31) / 32
	for i := 0; i < numWords; i++ {
		slotHash := common.BigToHash(dataSlot)
		word := sdb.GetState(contract, slotHash)
		offset := i * 32
		remaining := length - offset
		if remaining >= 32 {
			copy(out[offset:offset+32], word[:])
		} else {
			copy(out[offset:], word[:remaining])
		}
		dataSlot.Add(dataSlot, big.NewInt(1))
	}
	return out
}

func boolByte(b bool) byte {
	if b {
		return 1
	}
	return 0
}

func mustIoAddr(addr common.Address) string {
	ioAddr, err := address.FromBytes(addr.Bytes())
	if err != nil {
		panic("invalid PQKeyRegistry address: " + err.Error())
	}
	return ioAddr.String()
}

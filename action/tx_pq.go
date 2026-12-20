// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package action

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/binary"
	"math/big"

	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
	"github.com/cloudflare/circl/sign/slhdsa"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/pkg/errors"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
)

// IIP-64 §5: Type 0x05 Post-Quantum Authenticated Transaction constants.
const (
	// PQDomainTx is the FIPS 204/205 context and Keccak-256 domain separator
	// for Type 0x05 transaction signing transcripts (IIP-64 §4.5, §5.1).
	PQDomainTx = "IoTeX-PQ-Tx-v1"

	// PQTxMaxEnvelopeBytes is the maximum encoded byte length of a Type 0x05
	// EIP-2718 envelope (64 KiB, IIP-64 §5.2 #7).
	PQTxMaxEnvelopeBytes = 65536

	// PQTxMaxDataBytes is the maximum inner execution-data length of a
	// Type 0x05 transaction (48 KiB, IIP-64 §5.2 #7).
	PQTxMaxDataBytes = 49152
)

var (
	// ErrInvalidPQTx is returned for malformed or disallowed Type 0x05 envelopes.
	ErrInvalidPQTx = errors.New("invalid Type 0x05 PQ transaction")
	// ErrInvalidPQSignature is returned when primary or secondary PQ verification fails.
	ErrInvalidPQSignature = errors.New("invalid post-quantum signature")
	// ErrPQTxDisabled is returned when a Type 0x05 tx is submitted before PQAccountHeight.
	ErrPQTxDisabled = errors.New("Type 0x05 PQ transaction is not enabled at this height")
	// ErrPQOnlyLegacyRejected is returned when a PQ_ONLY or NATIVE_PQ account submits a legacy ECDSA tx.
	ErrPQOnlyLegacyRejected = errors.New("legacy ECDSA transaction rejected for PQ-only account")

	secp256k1HalfN = new(big.Int).Rsh(ethcrypto.S256().Params().N, 1)
)

// PQTx represents a canonical IIP-64 §5.1 Type 0x05 EIP-2718 transaction.
type PQTx struct {
	ChainID            uint64
	Nonce              uint64
	GasTipCap          *big.Int
	GasFeeCap          *big.Int
	GasLimit           uint64
	To                 *common.Address
	Value              *big.Int
	Data               []byte
	AccessList         types.AccessList
	PQAlgorithmID      uint16
	PQPublicKey        []byte
	SecondarySchemeID  uint16
	SecondaryPublicKey []byte
	PQSignature        []byte
	SecondarySignature []byte
	LegacyV            *big.Int
	LegacyR            *big.Int
	LegacyS            *big.Int
}

// pqTxUnsignedRLP encodes indices 0..12 per IIP-64 §5.1.
// Fixed-width fields (chain_id = 8B, pq_algorithm_id = 2B, secondary_scheme_id = 2B)
// are encoded as fixed-size RLP byte strings.
type pqTxUnsignedRLP struct {
	ChainID            [8]byte
	Nonce              uint64
	GasTipCap          *big.Int
	GasFeeCap          *big.Int
	GasLimit           uint64
	To                 []byte
	Value              *big.Int
	Data               []byte
	AccessList         types.AccessList
	PQAlgorithmID      [2]byte
	PQPublicKey        []byte
	SecondarySchemeID  [2]byte
	SecondaryPublicKey []byte
}

// pqTxFullRLP encodes all 18 canonical fields (indices 0..17) per IIP-64 §5.1.
type pqTxFullRLP struct {
	ChainID            [8]byte
	Nonce              uint64
	GasTipCap          *big.Int
	GasFeeCap          *big.Int
	GasLimit           uint64
	To                 []byte
	Value              *big.Int
	Data               []byte
	AccessList         types.AccessList
	PQAlgorithmID      [2]byte
	PQPublicKey        []byte
	SecondarySchemeID  [2]byte
	SecondaryPublicKey []byte
	PQSignature        []byte
	SecondarySignature []byte
	LegacyV            []byte
	LegacyR            []byte
	LegacyS            []byte
}

func (tx *PQTx) unsignedRLP() (*pqTxUnsignedRLP, error) {
	if tx == nil {
		return nil, errors.Wrap(ErrInvalidPQTx, "nil tx")
	}
	if len(tx.Data) > PQTxMaxDataBytes {
		return nil, errors.Wrapf(ErrInvalidPQTx, "data length %d exceeds cap %d", len(tx.Data), PQTxMaxDataBytes)
	}
	tipCap := bigIntOrZero(tx.GasTipCap)
	feeCap := bigIntOrZero(tx.GasFeeCap)
	value := bigIntOrZero(tx.Value)
	if tipCap.Sign() < 0 || feeCap.Sign() < 0 || value.Sign() < 0 {
		return nil, errors.Wrap(ErrInvalidPQTx, "negative fee or value")
	}
	if feeCap.Cmp(tipCap) < 0 {
		return nil, errors.Wrap(ErrInvalidPQTx, "max_fee_per_gas < max_priority_fee_per_gas")
	}
	var chainIDBytes [8]byte
	binary.BigEndian.PutUint64(chainIDBytes[:], tx.ChainID)
	var algBytes [2]byte
	binary.BigEndian.PutUint16(algBytes[:], tx.PQAlgorithmID)
	var secAlgBytes [2]byte
	binary.BigEndian.PutUint16(secAlgBytes[:], tx.SecondarySchemeID)
	var toBytes []byte
	if tx.To != nil {
		toBytes = tx.To.Bytes()
	}
	al := tx.AccessList
	if al == nil {
		al = types.AccessList{}
	}
	return &pqTxUnsignedRLP{
		ChainID:            chainIDBytes,
		Nonce:              tx.Nonce,
		GasTipCap:          tipCap,
		GasFeeCap:          feeCap,
		GasLimit:           tx.GasLimit,
		To:                 toBytes,
		Value:              value,
		Data:               tx.Data,
		AccessList:         al,
		PQAlgorithmID:      algBytes,
		PQPublicKey:        tx.PQPublicKey,
		SecondarySchemeID:  secAlgBytes,
		SecondaryPublicKey: tx.SecondaryPublicKey,
	}, nil
}

// Encode serializes tx into its canonical EIP-2718 envelope: 0x05 || rlp([...18 fields...]).
func (tx *PQTx) Encode() ([]byte, error) {
	u, err := tx.unsignedRLP()
	if err != nil {
		return nil, err
	}
	if tx.HasLegacySignature() {
		if tx.LegacyV == nil || tx.LegacyR == nil || tx.LegacyS == nil {
			return nil, errors.Wrap(ErrInvalidPQTx, "partial legacy signature fields")
		}
		if tx.LegacyV.Sign() < 0 || tx.LegacyR.Sign() <= 0 || tx.LegacyS.Sign() <= 0 {
			return nil, errors.Wrap(ErrInvalidPQTx, "invalid legacy signature integer")
		}
	}
	full := pqTxFullRLP{
		ChainID:            u.ChainID,
		Nonce:              u.Nonce,
		GasTipCap:          u.GasTipCap,
		GasFeeCap:          u.GasFeeCap,
		GasLimit:           u.GasLimit,
		To:                 u.To,
		Value:              u.Value,
		Data:               u.Data,
		AccessList:         u.AccessList,
		PQAlgorithmID:      u.PQAlgorithmID,
		PQPublicKey:        u.PQPublicKey,
		SecondarySchemeID:  u.SecondarySchemeID,
		SecondaryPublicKey: u.SecondaryPublicKey,
		PQSignature:        tx.PQSignature,
		SecondarySignature: tx.SecondarySignature,
		LegacyV:            canonicalBigIntBytes(tx.LegacyV),
		LegacyR:            canonicalBigIntBytes(tx.LegacyR),
		LegacyS:            canonicalBigIntBytes(tx.LegacyS),
	}
	payload, err := rlp.EncodeToBytes(&full)
	if err != nil {
		return nil, errors.Wrap(ErrInvalidPQTx, err.Error())
	}
	out := make([]byte, 1+len(payload))
	out[0] = PQTxType
	copy(out[1:], payload)
	if len(out) > PQTxMaxEnvelopeBytes {
		return nil, errors.Wrapf(ErrInvalidPQTx, "encoded envelope %d bytes exceeds cap %d", len(out), PQTxMaxEnvelopeBytes)
	}
	return out, nil
}

// DecodePQTx strictly decodes a canonical IIP-64 §5.1 Type 0x05 EIP-2718 envelope.
func DecodePQTx(raw []byte) (*PQTx, error) {
	if len(raw) < 2 || raw[0] != PQTxType {
		return nil, errors.Wrap(ErrInvalidPQTx, "missing 0x05 type prefix")
	}
	if len(raw) > PQTxMaxEnvelopeBytes {
		return nil, errors.Wrapf(ErrInvalidPQTx, "envelope %d bytes exceeds cap %d", len(raw), PQTxMaxEnvelopeBytes)
	}
	var full pqTxFullRLP
	if err := rlp.DecodeBytes(raw[1:], &full); err != nil {
		return nil, errors.Wrapf(ErrInvalidPQTx, "rlp decode: %v", err)
	}
	if len(full.To) != 0 && len(full.To) != common.AddressLength {
		return nil, errors.Wrapf(ErrInvalidPQTx, "invalid to length %d", len(full.To))
	}
	if len(full.Data) > PQTxMaxDataBytes {
		return nil, errors.Wrapf(ErrInvalidPQTx, "data length %d exceeds cap %d", len(full.Data), PQTxMaxDataBytes)
	}
	if full.GasFeeCap.Cmp(full.GasTipCap) < 0 {
		return nil, errors.Wrap(ErrInvalidPQTx, "max_fee_per_gas < max_priority_fee_per_gas")
	}
	lr, err := parseCanonicalOptionalBigInt(full.LegacyR)
	if err != nil {
		return nil, errors.Wrapf(ErrInvalidPQTx, "legacy_r: %v", err)
	}
	ls, err := parseCanonicalOptionalBigInt(full.LegacyS)
	if err != nil {
		return nil, errors.Wrapf(ErrInvalidPQTx, "legacy_s: %v", err)
	}
	var lv *big.Int
	if lr == nil && ls == nil {
		if len(full.LegacyV) != 0 {
			return nil, errors.Wrap(ErrInvalidPQTx, "partial legacy signature fields")
		}
	} else {
		if lr == nil || ls == nil {
			return nil, errors.Wrap(ErrInvalidPQTx, "partial legacy signature fields")
		}
		if len(full.LegacyV) == 0 {
			// Canonical RLP encoding of integer 0 (y-parity 0) is 0x80 (empty byte string).
			lv = big.NewInt(0)
		} else {
			lv, err = parseCanonicalOptionalBigInt(full.LegacyV)
			if err != nil {
				return nil, errors.Wrapf(ErrInvalidPQTx, "legacy_v: %v", err)
			}
		}
	}

	var toPtr *common.Address
	if len(full.To) == common.AddressLength {
		addr := common.BytesToAddress(full.To)
		toPtr = &addr
	}
	tx := &PQTx{
		ChainID:            binary.BigEndian.Uint64(full.ChainID[:]),
		Nonce:              full.Nonce,
		GasTipCap:          full.GasTipCap,
		GasFeeCap:          full.GasFeeCap,
		GasLimit:           full.GasLimit,
		To:                 toPtr,
		Value:              full.Value,
		Data:               full.Data,
		AccessList:         full.AccessList,
		PQAlgorithmID:      binary.BigEndian.Uint16(full.PQAlgorithmID[:]),
		PQPublicKey:        full.PQPublicKey,
		SecondarySchemeID:  binary.BigEndian.Uint16(full.SecondarySchemeID[:]),
		SecondaryPublicKey: full.SecondaryPublicKey,
		PQSignature:        full.PQSignature,
		SecondarySignature: full.SecondarySignature,
		LegacyV:            lv,
		LegacyR:            lr,
		LegacyS:            ls,
	}
	// Reject non-canonical RLP encodings by asserting exact re-encode round-trip.
	reencoded, err := tx.Encode()
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(reencoded, raw) {
		return nil, errors.Wrap(ErrInvalidPQTx, "non-canonical RLP encoding")
	}
	return tx, nil
}

// SigningHash computes IIP-64 §5.1 pq_signing_hash:
//
//	Keccak256(bytes("IoTeX-PQ-Tx-v1") || rlp(unsigned_0_to_12))
func (tx *PQTx) SigningHash() (common.Hash, error) {
	u, err := tx.unsignedRLP()
	if err != nil {
		return common.Hash{}, err
	}
	unsignedBytes, err := rlp.EncodeToBytes(u)
	if err != nil {
		return common.Hash{}, errors.Wrap(ErrInvalidPQTx, err.Error())
	}
	buf := make([]byte, 0, len(PQDomainTx)+len(unsignedBytes))
	buf = append(buf, PQDomainTx...)
	buf = append(buf, unsignedBytes...)
	return ethcrypto.Keccak256Hash(buf), nil
}

// Hash computes the EIP-2718 transaction hash Keccak256(0x05 || rlp(all_18_fields)).
func (tx *PQTx) Hash() (hash.Hash256, error) {
	raw, err := tx.Encode()
	if err != nil {
		return hash.ZeroHash256, err
	}
	return hash.BytesToHash256(ethcrypto.Keccak256(raw)), nil
}

// BundleHash computes IIP-64 §4.4 bundleHash(id1, pk1, id2, pk2) matching PQKeyRegistry.
func (tx *PQTx) BundleHash() common.Hash {
	var buf [2 + 32 + 2 + 32]byte
	binary.BigEndian.PutUint16(buf[0:2], tx.PQAlgorithmID)
	copy(buf[2:34], ethcrypto.Keccak256(tx.PQPublicKey))
	binary.BigEndian.PutUint16(buf[34:36], tx.SecondarySchemeID)
	copy(buf[36:68], ethcrypto.Keccak256(tx.SecondaryPublicKey))
	return ethcrypto.Keccak256Hash(buf[:])
}

// HasLegacySignature reports whether any legacy ECDSA signature field is present.
func (tx *PQTx) HasLegacySignature() bool {
	return tx.LegacyV != nil || tx.LegacyR != nil || tx.LegacyS != nil
}

// SignPQ signs tx's SigningHash with primaryPriv (and secondaryPriv if SecondarySchemeID != 0)
// using FIPS 204/205 pure-mode context "IoTeX-PQ-Tx-v1".
func (tx *PQTx) SignPQ(primaryPriv, secondaryPriv []byte) error {
	digest, err := tx.SigningHash()
	if err != nil {
		return err
	}
	sig, err := pqcrypto.Sign(tx.PQAlgorithmID, primaryPriv, digest.Bytes(), []byte(PQDomainTx))
	if err != nil {
		return errors.Wrap(err, "failed to sign primary PQ signature")
	}
	tx.PQSignature = sig
	if tx.SecondarySchemeID != 0 {
		secSig, err := pqcrypto.Sign(tx.SecondarySchemeID, secondaryPriv, digest.Bytes(), []byte(PQDomainTx))
		if err != nil {
			return errors.Wrap(err, "failed to sign secondary PQ signature")
		}
		tx.SecondarySignature = secSig
	} else {
		tx.SecondaryPublicKey = nil
		tx.SecondarySignature = nil
	}
	return nil
}

// SignLegacyECDSA attaches a canonical low-S secp256k1 ECDSA signature over
// SigningHash (required in TRANSITIONAL_HYBRID mode).
func (tx *PQTx) SignLegacyECDSA(key *ecdsa.PrivateKey) error {
	digest, err := tx.SigningHash()
	if err != nil {
		return err
	}
	sig, err := ethcrypto.Sign(digest.Bytes(), key)
	if err != nil {
		return err
	}
	tx.LegacyR = new(big.Int).SetBytes(sig[0:32])
	tx.LegacyS = new(big.Int).SetBytes(sig[32:64])
	tx.LegacyV = big.NewInt(int64(sig[64]) + 27)
	return nil
}

// RecoverLegacyECDSASender recovers the secp256k1 signer of (LegacyV, LegacyR, LegacyS)
// over SigningHash, enforcing strict low-S non-malleability.
func (tx *PQTx) RecoverLegacyECDSASender() (common.Address, error) {
	if !tx.HasLegacySignature() || tx.LegacyV == nil || tx.LegacyR == nil || tx.LegacyS == nil {
		return common.Address{}, errors.Wrap(ErrInvalidPQTx, "missing legacy ECDSA signature")
	}
	if !tx.LegacyV.IsUint64() {
		return common.Address{}, errors.Wrap(ErrInvalidPQTx, "invalid legacy_v")
	}
	v := tx.LegacyV.Uint64()
	var recID byte
	switch v {
	case 0, 1:
		recID = byte(v)
	case 27, 28:
		recID = byte(v - 27)
	default:
		return common.Address{}, errors.Wrapf(ErrInvalidPQTx, "invalid legacy_v %d", v)
	}
	if tx.LegacyR.Sign() <= 0 || tx.LegacyS.Sign() <= 0 || tx.LegacyS.Cmp(secp256k1HalfN) > 0 {
		return common.Address{}, errors.Wrap(ErrInvalidPQTx, "non-canonical legacy ECDSA (r, s)")
	}
	if tx.LegacyR.BitLen() > 256 || tx.LegacyS.BitLen() > 256 {
		return common.Address{}, errors.Wrap(ErrInvalidPQTx, "oversized legacy ECDSA (r, s)")
	}
	digest, err := tx.SigningHash()
	if err != nil {
		return common.Address{}, err
	}
	var sig [65]byte
	tx.LegacyR.FillBytes(sig[0:32])
	tx.LegacyS.FillBytes(sig[32:64])
	sig[64] = recID
	pub, err := ethcrypto.SigToPub(digest.Bytes(), sig[:])
	if err != nil {
		return common.Address{}, errors.Wrap(ErrInvalidPQTx, err.Error())
	}
	return ethcrypto.PubkeyToAddress(*pub), nil
}

// VerifyStateless validates chainID, structural invariants, and cryptographic
// PQ signature(s) over SigningHash without requiring chain state (IIP-64 §5.2 #1, #4).
func (tx *PQTx) VerifyStateless(expectedEvmChainID uint64) error {
	if tx == nil {
		return errors.Wrap(ErrInvalidPQTx, "nil tx")
	}
	if tx.ChainID != expectedEvmChainID {
		return errors.Wrapf(ErrInvalidPQTx, "chain_id %d != expected %d", tx.ChainID, expectedEvmChainID)
	}
	if len(tx.Data) > PQTxMaxDataBytes {
		return errors.Wrapf(ErrInvalidPQTx, "data length %d exceeds cap %d", len(tx.Data), PQTxMaxDataBytes)
	}
	if tx.SecondarySchemeID == 0 {
		if len(tx.SecondaryPublicKey) != 0 || len(tx.SecondarySignature) != 0 {
			return errors.Wrap(ErrInvalidPQTx, "single-key tx must have empty secondary key and signature")
		}
	} else {
		if tx.SecondarySchemeID == tx.PQAlgorithmID {
			return errors.Wrap(ErrInvalidPQTx, "primary and secondary scheme IDs must differ")
		}
	}
	digest, err := tx.SigningHash()
	if err != nil {
		return err
	}
	ok, err := verifyActivePQScheme(tx.PQAlgorithmID, tx.PQPublicKey, digest.Bytes(), tx.PQSignature, []byte(PQDomainTx))
	if err != nil {
		return errors.Wrap(ErrInvalidPQTx, err.Error())
	}
	if !ok {
		return errors.Wrap(ErrInvalidPQSignature, "primary PQ signature verification failed")
	}
	if tx.SecondarySchemeID != 0 {
		ok, err := verifyActivePQScheme(tx.SecondarySchemeID, tx.SecondaryPublicKey, digest.Bytes(), tx.SecondarySignature, []byte(PQDomainTx))
		if err != nil {
			return errors.Wrap(ErrInvalidPQTx, err.Error())
		}
		if !ok {
			return errors.Wrap(ErrInvalidPQSignature, "secondary PQ signature verification failed")
		}
	}
	return nil
}

// verifyActivePQScheme verifies a FIPS 204/205 pure-mode signature for any of
// the 9 active IIP-64 §2.2 Mainnet account schemes.
func verifyActivePQScheme(algID uint16, pk, msg, sig, ctx []byte) (bool, error) {
	switch algID {
	case pqcrypto.AlgMLDSA65, pqcrypto.AlgSLHDSASHA2192s:
		err := pqcrypto.Verify(algID, pk, msg, ctx, sig)
		if err == nil {
			return true, nil
		}
		if errors.Is(err, pqcrypto.ErrVerifyFailed) {
			return false, nil
		}
		return false, err
	case 0x0001: // ML-DSA-44
		if len(pk) != mldsa44.PublicKeySize || len(sig) != mldsa44.SignatureSize {
			return false, errors.Errorf("invalid ML-DSA-44 pk/sig length")
		}
		var pub mldsa44.PublicKey
		if err := pub.UnmarshalBinary(pk); err != nil {
			return false, err
		}
		return mldsa44.Verify(&pub, msg, ctx, sig), nil
	case 0x0003: // ML-DSA-87
		if len(pk) != mldsa87.PublicKeySize || len(sig) != mldsa87.SignatureSize {
			return false, errors.Errorf("invalid ML-DSA-87 pk/sig length")
		}
		var pub mldsa87.PublicKey
		if err := pub.UnmarshalBinary(pk); err != nil {
			return false, err
		}
		return mldsa87.Verify(&pub, msg, ctx, sig), nil
	case 0x0010:
		return verifySLHDSA(slhdsa.SHA2_128s, 32, 7856, pk, msg, sig, ctx)
	case 0x0011:
		return verifySLHDSA(slhdsa.SHA2_128f, 32, 17088, pk, msg, sig, ctx)
	case 0x0013:
		return verifySLHDSA(slhdsa.SHA2_192f, 48, 35664, pk, msg, sig, ctx)
	case 0x0014:
		return verifySLHDSA(slhdsa.SHA2_256s, 64, 29792, pk, msg, sig, ctx)
	case 0x0015:
		return verifySLHDSA(slhdsa.SHA2_256f, 64, 49856, pk, msg, sig, ctx)
	default:
		return false, errors.Errorf("disallowed or unknown PQ algorithm 0x%04x", algID)
	}
}

func verifySLHDSA(id slhdsa.ID, pkSize, sigSize int, pk, msg, sig, ctx []byte) (bool, error) {
	if len(pk) != pkSize || len(sig) != sigSize {
		return false, errors.Errorf("invalid SLH-DSA pk/sig length")
	}
	pub := slhdsa.PublicKey{ID: id}
	if err := pub.UnmarshalBinary(pk); err != nil {
		return false, err
	}
	return slhdsa.Verify(&pub, slhdsa.NewMessage(msg), sig, ctx), nil
}

func bigIntOrZero(v *big.Int) *big.Int {
	if v == nil {
		return big.NewInt(0)
	}
	return v
}

func cloneBigInt(v *big.Int) *big.Int {
	if v == nil {
		return nil
	}
	return new(big.Int).Set(v)
}

func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

func cloneAccessList(al types.AccessList) types.AccessList {
	if al == nil {
		return nil
	}
	out := make(types.AccessList, len(al))
	for i, tuple := range al {
		keys := make([]common.Hash, len(tuple.StorageKeys))
		copy(keys, tuple.StorageKeys)
		out[i] = types.AccessTuple{
			Address:     tuple.Address,
			StorageKeys: keys,
		}
	}
	return out
}

func (tx *PQTx) clone() *PQTx {
	if tx == nil {
		return nil
	}
	var toCopy *common.Address
	if tx.To != nil {
		addr := *tx.To
		toCopy = &addr
	}
	return &PQTx{
		ChainID:            tx.ChainID,
		Nonce:              tx.Nonce,
		GasTipCap:          cloneBigInt(tx.GasTipCap),
		GasFeeCap:          cloneBigInt(tx.GasFeeCap),
		GasLimit:           tx.GasLimit,
		To:                 toCopy,
		Value:              cloneBigInt(tx.Value),
		Data:               cloneBytes(tx.Data),
		AccessList:         cloneAccessList(tx.AccessList),
		PQAlgorithmID:      tx.PQAlgorithmID,
		PQPublicKey:        cloneBytes(tx.PQPublicKey),
		SecondarySchemeID:  tx.SecondarySchemeID,
		SecondaryPublicKey: cloneBytes(tx.SecondaryPublicKey),
		PQSignature:        cloneBytes(tx.PQSignature),
		SecondarySignature: cloneBytes(tx.SecondarySignature),
		LegacyV:            cloneBigInt(tx.LegacyV),
		LegacyR:            cloneBigInt(tx.LegacyR),
		LegacyS:            cloneBigInt(tx.LegacyS),
	}
}

func canonicalBigIntBytes(v *big.Int) []byte {
	if v == nil {
		return nil
	}
	if v.Sign() == 0 {
		// In RLP, integer 0 is encoded as empty byte string 0x80; for legacy_v
		// we distinguish 0 (only valid when r,s are non-zero) from absent via
		// the caller's presence check.
		return []byte{}
	}
	return v.Bytes()
}

func parseCanonicalOptionalBigInt(b []byte) (*big.Int, error) {
	if len(b) == 0 {
		return nil, nil
	}
	if b[0] == 0 {
		return nil, errors.New("non-canonical leading zero")
	}
	return new(big.Int).SetBytes(b), nil
}

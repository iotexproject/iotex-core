// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bountybridge

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"golang.org/x/crypto/ripemd160" //nolint:staticcheck // Zcash HASH160 = RIPEMD160(SHA256(script))
)

// ZcashNetwork selects Mainnet ("t3..." P2SH, "u1..." Unified) vs Testnet ("t2..." P2SH 0x1CBA, "utest1..." Unified).
type ZcashNetwork uint8

const (
	ZcashMainnet ZcashNetwork = iota + 1
	ZcashTestnet
)

var (
	zcashMainnetP2SHPrefix = [2]byte{0x1C, 0xBD} // "t3..." (Zcash Mainnet P2SH)
	zcashTestnetP2SHPrefix = [2]byte{0x1C, 0xBA} // "t2..." (Zcash Testnet P2SH per Zcash Protocol Spec §5.6.1.1)
)

const (
	op0                   byte = 0x00
	op1                   byte = 0x51
	opIf                  byte = 0x63
	opElse                byte = 0x67
	opEndIf               byte = 0x68
	opReturn              byte = 0x6a
	opDrop                byte = 0x75
	opEqual               byte = 0x87
	opHash160             byte = 0xa9
	opCheckSig            byte = 0xac
	opCheckLockTimeVerify byte = 0xb1

	zcashSigHashAll byte = 0x01
)

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

// ZcashCLTVVault describes a Zcash P2SH vault governed by a 2-branch redeemScript:
//   - Active Bounty Payout Branch (OP_IF): 2-of-3 FROST committee group public key
//   - Sponsor Expiry Refund Branch (OP_ELSE): OP_CHECKLOCKTIMEVERIFY >= ExpiryHeight + sponsor pubkey
type ZcashCLTVVault struct {
	Network             ZcashNetwork
	FROSTGroupPubKey    [33]byte
	SponsorRefundPubKey [33]byte
	ExpiryHeight        uint32
	RedeemScript        []byte
	ScriptHash20        [20]byte
	ScriptPubKey        []byte // 23 bytes: a9 14 <20B> 87
	P2SHAddress         string // "t3..." (Mainnet) or "tm..." (Testnet)
}

// Hash160 computes Zcash/Bitcoin HASH160 = RIPEMD160(SHA256(data)).
func Hash160(data []byte) [20]byte {
	s := sha256.Sum256(data)
	r := ripemd160.New()
	_, _ = r.Write(s[:])
	var out [20]byte
	copy(out[:], r.Sum(nil))
	return out
}

// EncodeMinimalScriptNum encodes a non-negative integer in Bitcoin/Zcash minimal CScriptNum push format.
func EncodeMinimalScriptNum(n uint32) []byte {
	if n == 0 {
		return []byte{op0}
	}
	if n >= 1 && n <= 16 {
		return []byte{op1 + byte(n-1)}
	}
	var raw [5]byte
	length := 0
	v := n
	for v > 0 {
		raw[length] = byte(v & 0xff)
		length++
		v >>= 8
	}
	if raw[length-1]&0x80 != 0 {
		raw[length] = 0x00
		length++
	}
	out := make([]byte, 1+length)
	out[0] = byte(length)
	copy(out[1:], raw[:length])
	return out
}

// NewZcashCLTVVault builds the canonical Zcash CLTV P2SH bounty vault redeemScript,
// scriptPubKey, and 2-byte-prefix Base58Check address ("t3..." or "tm...").
func NewZcashCLTVVault(
	net ZcashNetwork,
	frostGroupPubKey []byte,
	sponsorRefundPubKey []byte,
	expiryHeight uint32,
) (*ZcashCLTVVault, error) {
	if net != ZcashMainnet && net != ZcashTestnet {
		return nil, errors.New("zcash_vault: unsupported network")
	}
	if !isValidCompressedSecpPubKey(frostGroupPubKey) {
		return nil, errors.New("zcash_vault: invalid 33-byte FROST group public key")
	}
	if !isValidCompressedSecpPubKey(sponsorRefundPubKey) {
		return nil, errors.New("zcash_vault: invalid 33-byte sponsor refund public key")
	}
	if expiryHeight == 0 || expiryHeight >= 500_000_000 {
		// BIP-65: heights < 500,000,000 are block heights (not Unix timestamps).
		return nil, errors.New("zcash_vault: expiryHeight must be a valid block height in (0, 500000000)")
	}

	heightPush := EncodeMinimalScriptNum(expiryHeight)
	// OP_IF <33B FROST_PK> OP_CHECKSIG OP_ELSE <expiryHeight> OP_CLTV OP_DROP <33B Sponsor_PK> OP_CHECKSIG OP_ENDIF
	redeem := make([]byte, 0, 76+len(heightPush))
	redeem = append(redeem, opIf, 0x21)
	redeem = append(redeem, frostGroupPubKey...)
	redeem = append(redeem, opCheckSig, opElse)
	redeem = append(redeem, heightPush...)
	redeem = append(redeem, opCheckLockTimeVerify, opDrop, 0x21)
	redeem = append(redeem, sponsorRefundPubKey...)
	redeem = append(redeem, opCheckSig, opEndIf)

	h160 := Hash160(redeem)
	spk := make([]byte, 23)
	spk[0] = opHash160
	spk[1] = 0x14
	copy(spk[2:22], h160[:])
	spk[22] = opEqual

	addr, err := EncodeZcashP2SHAddress(net, h160)
	if err != nil {
		return nil, err
	}

	v := &ZcashCLTVVault{
		Network:      net,
		ExpiryHeight: expiryHeight,
		RedeemScript: redeem,
		ScriptHash20: h160,
		ScriptPubKey: spk,
		P2SHAddress:  addr,
	}
	copy(v.FROSTGroupPubKey[:], frostGroupPubKey)
	copy(v.SponsorRefundPubKey[:], sponsorRefundPubKey)
	return v, nil
}

func isValidCompressedSecpPubKey(pk []byte) bool {
	if len(pk) != 33 || (pk[0] != 0x02 && pk[0] != 0x03) {
		return false
	}
	pub, err := crypto.DecompressPubkey(pk)
	return err == nil && pub != nil && pub.X != nil && pub.Y != nil
}

// EncodeZcashP2SHAddress encodes a 20-byte script hash with Zcash's 2-byte P2SH prefix
// (0x1CBD -> "t3..." on Mainnet, 0x1CBA -> "tm..." on Testnet) using Base58Check.
func EncodeZcashP2SHAddress(net ZcashNetwork, scriptHash [20]byte) (string, error) {
	var prefix [2]byte
	switch net {
	case ZcashMainnet:
		prefix = zcashMainnetP2SHPrefix
	case ZcashTestnet:
		prefix = zcashTestnetP2SHPrefix
	default:
		return "", errors.New("zcash_vault: unknown network")
	}
	var payload [26]byte
	copy(payload[0:2], prefix[:])
	copy(payload[2:22], scriptHash[:])
	chk := sha256d(payload[0:22])
	copy(payload[22:26], chk[0:4])
	return base58Encode(payload[:]), nil
}

// DecodeZcashP2SHAddress decodes and checksum-verifies a Zcash "t3..." or "tm..." P2SH address.
func DecodeZcashP2SHAddress(addr string) (ZcashNetwork, [20]byte, error) {
	var h160 [20]byte
	raw, err := base58Decode(addr)
	if err != nil || len(raw) != 26 {
		return 0, h160, fmt.Errorf("invalid zcash P2SH address length: %s", addr)
	}
	chk := sha256d(raw[0:22])
	if !bytes.Equal(chk[0:4], raw[22:26]) {
		return 0, h160, errors.New("invalid zcash P2SH Base58Check checksum")
	}
	var pfx [2]byte
	copy(pfx[:], raw[0:2])
	copy(h160[:], raw[2:22])
	switch pfx {
	case zcashMainnetP2SHPrefix:
		return ZcashMainnet, h160, nil
	case zcashTestnetP2SHPrefix:
		return ZcashTestnet, h160, nil
	default:
		return 0, h160, fmt.Errorf("unexpected zcash P2SH prefix 0x%x", pfx)
	}
}

func base58Encode(input []byte) string {
	zeros := 0
	for zeros < len(input) && input[zeros] == 0 {
		zeros++
	}
	n := new(big.Int).SetBytes(input)
	radix := big.NewInt(58)
	mod := new(big.Int)
	var chars []byte
	for n.Sign() > 0 {
		n.DivMod(n, radix, mod)
		chars = append(chars, base58Alphabet[mod.Int64()])
	}
	for i := 0; i < zeros; i++ {
		chars = append(chars, '1')
	}
	for i, j := 0, len(chars)-1; i < j; i, j = i+1, j-1 {
		chars[i], chars[j] = chars[j], chars[i]
	}
	return string(chars)
}

func base58Decode(s string) ([]byte, error) {
	if len(s) == 0 {
		return nil, errors.New("empty base58 string")
	}
	zeros := 0
	for zeros < len(s) && s[zeros] == '1' {
		zeros++
	}
	n := new(big.Int)
	radix := big.NewInt(58)
	for i := 0; i < len(s); i++ {
		idx := bytes.IndexByte([]byte(base58Alphabet), s[i])
		if idx < 0 {
			return nil, fmt.Errorf("invalid base58 char %q", s[i])
		}
		n.Mul(n, radix)
		n.Add(n, big.NewInt(int64(idx)))
	}
	b := n.Bytes()
	out := make([]byte, zeros+len(b))
	copy(out[zeros:], b)
	return out, nil
}

// BuildBountyTagPayload builds the canonical 53-byte BunkerNet Zcash bounty tag:
// "BNKZEC01" (8B) || uint64_be(bunkerChainId) || uint8(targetKind) || uint32_be(targetId) || bytes32(pinnedVerifierCodeHash)
func BuildBountyTagPayload(
	bunkerChainID uint64,
	targetKind uint8,
	targetID uint32,
	pinnedVerifierCodeHash common.Hash,
) [53]byte {
	var tag [53]byte
	copy(tag[0:8], BountyTagMagic)
	binary.BigEndian.PutUint64(tag[8:16], bunkerChainID)
	tag[16] = targetKind
	binary.BigEndian.PutUint32(tag[17:21], targetID)
	copy(tag[21:53], pinnedVerifierCodeHash[:])
	return tag
}

// BuildBountyTagOpReturnScript wraps the 53-byte tag in OP_RETURN PUSH53 (55 bytes total).
func BuildBountyTagOpReturnScript(
	bunkerChainID uint64,
	targetKind uint8,
	targetID uint32,
	pinnedVerifierCodeHash common.Hash,
) []byte {
	tag := BuildBountyTagPayload(bunkerChainID, targetKind, targetID, pinnedVerifierCodeHash)
	script := make([]byte, 55)
	script[0] = opReturn
	script[1] = 0x35 // PUSH 53 bytes
	copy(script[2:55], tag[:])
	return script
}

func appendScriptPush(dst, data []byte) []byte {
	l := len(data)
	switch {
	case l == 0:
		return append(dst, op0)
	case l <= 75:
		dst = append(dst, byte(l))
		return append(dst, data...)
	case l <= 0xff:
		dst = append(dst, 0x4c, byte(l)) // OP_PUSHDATA1
		return append(dst, data...)
	default:
		var b [3]byte
		b[0] = 0x4d // OP_PUSHDATA2
		binary.LittleEndian.PutUint16(b[1:], uint16(l))
		dst = append(dst, b[:]...)
		return append(dst, data...)
	}
}

func encodeLowSDERSig(r, s *big.Int) []byte {
	curveOrder := crypto.S256().Params().N
	halfOrder := new(big.Int).Rsh(curveOrder, 1)
	sNorm := new(big.Int).Set(s)
	if sNorm.Cmp(halfOrder) > 0 {
		sNorm.Sub(curveOrder, sNorm)
	}
	encInt := func(x *big.Int) []byte {
		b := x.Bytes()
		if len(b) == 0 {
			return []byte{0x00}
		}
		if b[0]&0x80 != 0 {
			return append([]byte{0x00}, b...)
		}
		return b
	}
	rb := encInt(r)
	sb := encInt(sNorm)
	bodyLen := 2 + len(rb) + 2 + len(sb)
	out := make([]byte, 0, 2+bodyLen)
	out = append(out, 0x30, byte(bodyLen), 0x02, byte(len(rb)))
	out = append(out, rb...)
	out = append(out, 0x02, byte(len(sb)))
	out = append(out, sb...)
	return out
}

// ComputeZIP243TransparentSigHash computes the Zcash v4 Sapling ZIP-243 SIGHASH_ALL
// digest for spending a transparent input (e.g. CLTV vault expiry refund).
func ComputeZIP243TransparentSigHash(
	consensusBranchID uint32,
	prevTxid [32]byte,
	prevVout uint32,
	prevZatoshis uint64,
	redeemScript []byte,
	nSequence uint32,
	vouts []ZcashTxOut,
	lockTime uint32,
	expiryHeight uint32,
) [32]byte {
	var outpoint [36]byte
	copy(outpoint[0:32], prevTxid[:])
	binary.LittleEndian.PutUint32(outpoint[32:36], prevVout)
	hashPrevouts := Blake2b256Personalized([]byte("ZcashPrevoutHash"), outpoint[:])

	var seq [4]byte
	binary.LittleEndian.PutUint32(seq[:], nSequence)
	hashSequence := Blake2b256Personalized([]byte("ZcashSequencHash"), seq[:])

	rawVouts := serializeZcashTxOuts(vouts)
	hashOutputs := Blake2b256Personalized([]byte("ZcashOutputsHash"), rawVouts)

	var zero32 [32]byte
	var pre []byte
	var b4 [4]byte
	var b8 [8]byte

	binary.LittleEndian.PutUint32(b4[:], 0x80000004)
	pre = append(pre, b4[:]...)
	binary.LittleEndian.PutUint32(b4[:], ZcashSaplingVersionGroupID)
	pre = append(pre, b4[:]...)
	pre = append(pre, hashPrevouts[:]...)
	pre = append(pre, hashSequence[:]...)
	pre = append(pre, hashOutputs[:]...)
	pre = append(pre, zero32[:]...) // hashJoinSplits
	pre = append(pre, zero32[:]...) // hashShieldedSpends
	pre = append(pre, zero32[:]...) // hashShieldedOutputs
	binary.LittleEndian.PutUint32(b4[:], lockTime)
	pre = append(pre, b4[:]...)
	binary.LittleEndian.PutUint32(b4[:], expiryHeight)
	pre = append(pre, b4[:]...)
	pre = append(pre, make([]byte, 8)...) // valueBalance = 0
	binary.LittleEndian.PutUint32(b4[:], uint32(zcashSigHashAll))
	pre = append(pre, b4[:]...)

	// Transparent input being signed
	pre = append(pre, outpoint[:]...)
	pre = AppendCompactSize(pre, uint64(len(redeemScript)))
	pre = append(pre, redeemScript...)
	binary.LittleEndian.PutUint64(b8[:], prevZatoshis)
	pre = append(pre, b8[:]...)
	binary.LittleEndian.PutUint32(b4[:], nSequence)
	pre = append(pre, b4[:]...)

	var pers [16]byte
	copy(pers[0:12], "ZcashSigHash")
	binary.LittleEndian.PutUint32(pers[12:16], consensusBranchID)
	return Blake2b256Personalized(pers[:], pre)
}

// BuildSponsorCLTVRefundTx constructs and signs a Zcash v4 Sapling transaction spending
// the CLTV P2SH vault via the OP_ELSE expiry branch (nLockTime = vault.ExpiryHeight,
// nSequence = 0xfffffffe) back to refundDestScriptPubKey.
func BuildSponsorCLTVRefundTx(
	vault *ZcashCLTVVault,
	utxoTxid [32]byte,
	utxoVout uint32,
	utxoZatoshis uint64,
	feeZatoshis uint64,
	refundDestScriptPubKey []byte,
	sponsorPrivKey *ecdsa.PrivateKey,
) (rawTx []byte, txid [32]byte, sigHash [32]byte, derSigWithHashType []byte, err error) {
	if vault == nil {
		return nil, [32]byte{}, [32]byte{}, nil, errors.New("zcash_vault: nil vault")
	}
	if utxoZatoshis <= feeZatoshis {
		return nil, [32]byte{}, [32]byte{}, nil, errors.New("zcash_vault: utxo value <= fee")
	}
	compPK := crypto.CompressPubkey(&sponsorPrivKey.PublicKey)
	if !bytes.Equal(compPK, vault.SponsorRefundPubKey[:]) {
		return nil, [32]byte{}, [32]byte{}, nil, errors.New("zcash_vault: sponsor key mismatch with vault")
	}

	const nSequence = uint32(0xfffffffe) // < 0xffffffff required by BIP-65 OP_CHECKLOCKTIMEVERIFY
	vouts := []ZcashTxOut{{
		Zatoshis:     utxoZatoshis - feeZatoshis,
		ScriptPubKey: refundDestScriptPubKey,
	}}
	sigHash = ComputeZIP243TransparentSigHash(
		ZcashNU5ConsensusBranchID,
		utxoTxid,
		utxoVout,
		utxoZatoshis,
		vault.RedeemScript,
		nSequence,
		vouts,
		vault.ExpiryHeight,
		0,
	)

	rawSig, err := crypto.Sign(sigHash[:], sponsorPrivKey)
	if err != nil {
		return nil, [32]byte{}, [32]byte{}, nil, err
	}
	r := new(big.Int).SetBytes(rawSig[0:32])
	s := new(big.Int).SetBytes(rawSig[32:64])
	derSigWithHashType = append(encodeLowSDERSig(r, s), zcashSigHashAll)

	// scriptSig for OP_ELSE branch: <sig||SIGHASH_ALL> OP_0 <redeemScript>
	var scriptSig []byte
	scriptSig = appendScriptPush(scriptSig, derSigWithHashType)
	scriptSig = append(scriptSig, op0)
	scriptSig = appendScriptPush(scriptSig, vault.RedeemScript)

	// Serialize full v4 tx with nSequence = 0xfffffffe and nLockTime = vault.ExpiryHeight.
	var buf []byte
	var u32b [4]byte
	binary.LittleEndian.PutUint32(u32b[:], 0x80000004)
	buf = append(buf, u32b[:]...)
	binary.LittleEndian.PutUint32(u32b[:], ZcashSaplingVersionGroupID)
	buf = append(buf, u32b[:]...)

	buf = AppendCompactSize(buf, 1)
	buf = append(buf, utxoTxid[:]...)
	binary.LittleEndian.PutUint32(u32b[:], utxoVout)
	buf = append(buf, u32b[:]...)
	buf = AppendCompactSize(buf, uint64(len(scriptSig)))
	buf = append(buf, scriptSig...)
	binary.LittleEndian.PutUint32(u32b[:], nSequence)
	buf = append(buf, u32b[:]...)

	buf = AppendCompactSize(buf, uint64(len(vouts)))
	buf = append(buf, serializeZcashTxOuts(vouts)...)

	binary.LittleEndian.PutUint32(u32b[:], vault.ExpiryHeight)
	buf = append(buf, u32b[:]...)
	binary.LittleEndian.PutUint32(u32b[:], 0) // nExpiryHeight = 0 (no expiry)
	buf = append(buf, u32b[:]...)
	buf = append(buf, make([]byte, 8)...) // valueBalance = 0
	buf = append(buf, 0x00, 0x00, 0x00)

	return buf, sha256d(buf), sigHash, derSigWithHashType, nil
}

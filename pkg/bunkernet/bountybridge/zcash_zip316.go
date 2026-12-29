// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bountybridge

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strings"
)

const (
	ReceiverTypeP2PKH   uint64 = 0x00 // 20-byte transparent P2PKH hash
	ReceiverTypeP2SH    uint64 = 0x01 // 20-byte transparent P2SH hash
	ReceiverTypeSapling uint64 = 0x02 // 43-byte raw Sapling shielded payment address
	ReceiverTypeOrchard uint64 = 0x03 // 43-byte raw Orchard shielded payment address

	bech32mConst   uint32 = 0x2bc830a3
	bech32Charset         = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"
	zip316PadBytes        = 16
	f4JumbleMinLen        = 38
	f4JumbleMaxLen        = 4194368
	uaRevision0Min        = 48
)

var (
	ErrInvalidF4JumbleLength         = errors.New("zip316: F4Jumble message length out of [38, 4194368]")
	ErrInvalidBech32m                = errors.New("zip316: invalid Bech32m encoding or checksum")
	ErrUnsupportedUnifiedHRP         = errors.New("zip316: unsupported Unified Address HRP (expected 'u' or 'utest')")
	ErrInvalidHRPPadding             = errors.New("zip316: invalid 16-byte HRP padding after F4JumbleInv")
	ErrNonCanonicalTypecodeOrder     = errors.New("zip316: receiver typecodes must be strictly ascending without duplicates")
	ErrConflictingTransparentItems   = errors.New("zip316: Unified Address cannot contain both P2PKH and P2SH receivers")
	ErrInvalidReceiverLength         = errors.New("zip316: invalid byte length for receiver typecode")
	ErrTransparentOnlyUnifiedAddress = errors.New("zip316: transparent-only Unified Address rejected; Orchard or Sapling shielded receiver required")
)

// UAReceiver represents one typed receiver item inside a ZIP-316 Unified Address.
type UAReceiver struct {
	Typecode uint64
	Data     []byte
}

// ParsedUnifiedAddress holds a decoded and validated ZIP-316 Unified Address.
type ParsedUnifiedAddress struct {
	Network   ZcashNetwork
	HRP       string
	Receivers []UAReceiver
}

// HasOrchard reports whether the Unified Address includes a 43-byte Typecode 0x03 Orchard receiver.
func (p *ParsedUnifiedAddress) HasOrchard() bool {
	_, ok := p.OrchardReceiver()
	return ok
}

// HasSapling reports whether the Unified Address includes a 43-byte Typecode 0x02 Sapling receiver.
func (p *ParsedUnifiedAddress) HasSapling() bool {
	_, ok := p.SaplingReceiver()
	return ok
}

// OrchardReceiver extracts the 43-byte raw Orchard shielded receiver (Typecode 0x03).
func (p *ParsedUnifiedAddress) OrchardReceiver() ([43]byte, bool) {
	var out [43]byte
	if p == nil {
		return out, false
	}
	for _, r := range p.Receivers {
		if r.Typecode == ReceiverTypeOrchard && len(r.Data) == 43 {
			copy(out[:], r.Data)
			return out, true
		}
	}
	return out, false
}

// SaplingReceiver extracts the 43-byte raw Sapling shielded receiver (Typecode 0x02).
func (p *ParsedUnifiedAddress) SaplingReceiver() ([43]byte, bool) {
	var out [43]byte
	if p == nil {
		return out, false
	}
	for _, r := range p.Receivers {
		if r.Typecode == ReceiverTypeSapling && len(r.Data) == 43 {
			copy(out[:], r.Data)
			return out, true
		}
	}
	return out, false
}

// UnifiedHRPForNetwork returns "u" for Zcash Mainnet and "utest" for Zcash Testnet.
func UnifiedHRPForNetwork(net ZcashNetwork) (string, error) {
	switch net {
	case ZcashMainnet:
		return "u", nil
	case ZcashTestnet:
		return "utest", nil
	default:
		return "", ErrUnsupportedUnifiedHRP
	}
}

func networkForUnifiedHRP(hrp string) (ZcashNetwork, error) {
	switch hrp {
	case "u":
		return ZcashMainnet, nil
	case "utest":
		return ZcashTestnet, nil
	default:
		return 0, ErrUnsupportedUnifiedHRP
	}
}

func f4HRound(left, right []byte, round uint8) error {
	var pers [16]byte
	copy(pers[0:13], "UA_F4Jumble_H")
	pers[13] = round
	pers[14] = 0
	pers[15] = 0
	digest, err := Blake2bPersonalized(len(left), pers[:], right)
	if err != nil {
		return err
	}
	for i := range left {
		left[i] ^= digest[i]
	}
	return nil
}

func f4GRound(left, right []byte, round uint8) error {
	blocks := (len(right) + 63) / 64
	var pers [16]byte
	copy(pers[0:13], "UA_F4Jumble_G")
	pers[13] = round
	for j := 0; j < blocks; j++ {
		pers[14] = byte(j & 0xff)
		pers[15] = byte((j >> 8) & 0xff)
		digest, err := Blake2bPersonalized(64, pers[:], left)
		if err != nil {
			return err
		}
		off := j * 64
		take := min(64, len(right)-off)
		for k := 0; k < take; k++ {
			right[off+k] ^= digest[k]
		}
	}
	return nil
}

// F4Jumble applies the 4-round unkeyed Feistel permutation specified in ZIP-316.
func F4Jumble(message []byte) ([]byte, error) {
	if len(message) < f4JumbleMinLen || len(message) > f4JumbleMaxLen {
		return nil, ErrInvalidF4JumbleLength
	}
	buf := bytes.Clone(message)
	leftLen := min(64, len(buf)/2)
	left := buf[:leftLen]
	right := buf[leftLen:]

	if err := f4GRound(left, right, 0); err != nil {
		return nil, err
	}
	if err := f4HRound(left, right, 0); err != nil {
		return nil, err
	}
	if err := f4GRound(left, right, 1); err != nil {
		return nil, err
	}
	if err := f4HRound(left, right, 1); err != nil {
		return nil, err
	}
	return buf, nil
}

// F4JumbleInv applies the inverse 4-round Feistel permutation F4Jumble^-1 specified in ZIP-316.
func F4JumbleInv(jumbled []byte) ([]byte, error) {
	if len(jumbled) < f4JumbleMinLen || len(jumbled) > f4JumbleMaxLen {
		return nil, ErrInvalidF4JumbleLength
	}
	buf := bytes.Clone(jumbled)
	leftLen := min(64, len(buf)/2)
	left := buf[:leftLen]
	right := buf[leftLen:]

	if err := f4HRound(left, right, 1); err != nil {
		return nil, err
	}
	if err := f4GRound(left, right, 1); err != nil {
		return nil, err
	}
	if err := f4HRound(left, right, 0); err != nil {
		return nil, err
	}
	if err := f4GRound(left, right, 0); err != nil {
		return nil, err
	}
	return buf, nil
}

func validateReceivers(receivers []UAReceiver) error {
	if len(receivers) == 0 {
		return ErrTransparentOnlyUnifiedAddress
	}
	hasP2PKH := false
	hasP2SH := false
	hasShielded := false
	for i, r := range receivers {
		if i > 0 && r.Typecode <= receivers[i-1].Typecode {
			return ErrNonCanonicalTypecodeOrder
		}
		switch r.Typecode {
		case ReceiverTypeP2PKH:
			if len(r.Data) != 20 {
				return ErrInvalidReceiverLength
			}
			hasP2PKH = true
		case ReceiverTypeP2SH:
			if len(r.Data) != 20 {
				return ErrInvalidReceiverLength
			}
			hasP2SH = true
		case ReceiverTypeSapling:
			if len(r.Data) != 43 {
				return ErrInvalidReceiverLength
			}
			hasShielded = true
		case ReceiverTypeOrchard:
			if len(r.Data) != 43 {
				return ErrInvalidReceiverLength
			}
			hasShielded = true
		default:
			if len(r.Data) == 0 {
				return ErrInvalidReceiverLength
			}
		}
	}
	if hasP2PKH && hasP2SH {
		return ErrConflictingTransparentItems
	}
	if !hasShielded {
		return ErrTransparentOnlyUnifiedAddress
	}
	return nil
}

// EncodeUnifiedAddress encodes a set of receivers (must include Orchard 0x03 and/or
// Sapling 0x02) into a canonical ZIP-316 Unified Address ("u1..." or "utest1...").
func EncodeUnifiedAddress(net ZcashNetwork, receivers []UAReceiver) (string, error) {
	hrp, err := UnifiedHRPForNetwork(net)
	if err != nil {
		return "", err
	}
	sorted := make([]UAReceiver, len(receivers))
	for i, r := range receivers {
		sorted[i] = UAReceiver{Typecode: r.Typecode, Data: bytes.Clone(r.Data)}
	}
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Typecode < sorted[j].Typecode
	})
	if err := validateReceivers(sorted); err != nil {
		return "", err
	}

	var raw []byte
	for _, r := range sorted {
		raw = AppendCompactSize(raw, r.Typecode)
		raw = AppendCompactSize(raw, uint64(len(r.Data)))
		raw = append(raw, r.Data...)
	}
	var pad [zip316PadBytes]byte
	copy(pad[:], hrp)
	raw = append(raw, pad[:]...)

	jumbled, err := F4Jumble(raw)
	if err != nil {
		return "", err
	}
	return bech32mEncode(hrp, jumbled)
}

// NewOrchardUnifiedAddress builds a single-receiver Orchard shielded Unified Address
// ("u1..." or "utest1...") from a 43-byte raw Orchard payment address.
func NewOrchardUnifiedAddress(net ZcashNetwork, orchardRaw [43]byte) (string, error) {
	return EncodeUnifiedAddress(net, []UAReceiver{{
		Typecode: ReceiverTypeOrchard,
		Data:     orchardRaw[:],
	}})
}

// DecodeUnifiedAddress decodes a ZIP-316 Unified Address ("u1..." or "utest1..."),
// verifies Bech32m checksum, applies F4JumbleInv, verifies 16-byte HRP padding,
// validates canonical CompactSize TLV receivers, and rejects transparent-only UAs.
func DecodeUnifiedAddress(ua string) (*ParsedUnifiedAddress, error) {
	hrp, jumbled, err := bech32mDecode(ua)
	if err != nil {
		return nil, err
	}
	net, err := networkForUnifiedHRP(hrp)
	if err != nil {
		return nil, err
	}
	if len(jumbled) < uaRevision0Min {
		return nil, ErrInvalidF4JumbleLength
	}
	raw, err := F4JumbleInv(jumbled)
	if err != nil {
		return nil, err
	}

	var wantPad [zip316PadBytes]byte
	copy(wantPad[:], hrp)
	if !bytes.Equal(raw[len(raw)-zip316PadBytes:], wantPad[:]) {
		return nil, ErrInvalidHRPPadding
	}

	tlv := raw[:len(raw)-zip316PadBytes]
	var receivers []UAReceiver
	pos := 0
	for pos < len(tlv) {
		tc, nextPos, err := ReadCompactSize(tlv, pos)
		if err != nil || tc > 0x02000000 {
			return nil, fmt.Errorf("zip316: invalid typecode: %w", err)
		}
		pos = nextPos
		dLen, nextPos, err := ReadCompactSize(tlv, pos)
		if err != nil || dLen > uint64(len(tlv)-nextPos) {
			return nil, errors.New("zip316: truncated receiver data")
		}
		pos = nextPos
		data := bytes.Clone(tlv[pos : pos+int(dLen)])
		pos += int(dLen)
		receivers = append(receivers, UAReceiver{Typecode: tc, Data: data})
	}

	if err := validateReceivers(receivers); err != nil {
		return nil, err
	}
	return &ParsedUnifiedAddress{
		Network:   net,
		HRP:       hrp,
		Receivers: receivers,
	}, nil
}

// DecodeShieldedUnifiedAddress decodes ua, enforces network match (if expectedNet != 0),
// and guarantees at least one Orchard (0x03) or Sapling (0x02) shielded receiver is present.
func DecodeShieldedUnifiedAddress(ua string, expectedNet ZcashNetwork) (*ParsedUnifiedAddress, error) {
	parsed, err := DecodeUnifiedAddress(ua)
	if err != nil {
		return nil, err
	}
	if expectedNet != 0 && parsed.Network != expectedNet {
		return nil, fmt.Errorf("zip316: network mismatch (got HRP %q)", parsed.HRP)
	}
	if !parsed.HasOrchard() && !parsed.HasSapling() {
		return nil, ErrTransparentOnlyUnifiedAddress
	}
	return parsed, nil
}

// ============================================================================
// RFC-compliant Bech32m (BIP-350, checksum constant 0x2bc830a3, arbitrary ZIP-316 length)
// ============================================================================

var bech32Gen = [5]uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}

func bech32Polymod(values []byte) uint32 {
	chk := uint32(1)
	for _, v := range values {
		top := chk >> 25
		chk = ((chk & 0x1ffffff) << 5) ^ uint32(v)
		for i := 0; i < 5; i++ {
			if ((top >> i) & 1) != 0 {
				chk ^= bech32Gen[i]
			}
		}
	}
	return chk
}

func bech32HRPExpand(hrp string) []byte {
	out := make([]byte, 0, len(hrp)*2+1)
	for i := 0; i < len(hrp); i++ {
		out = append(out, hrp[i]>>5)
	}
	out = append(out, 0)
	for i := 0; i < len(hrp); i++ {
		out = append(out, hrp[i]&31)
	}
	return out
}

func convertBits(data []byte, fromBits, toBits uint, pad bool) ([]byte, error) {
	var acc uint32
	var bits uint
	maxv := uint32((1 << toBits) - 1)
	var ret []byte
	for _, value := range data {
		if (uint32(value) >> fromBits) != 0 {
			return nil, ErrInvalidBech32m
		}
		acc = (acc << fromBits) | uint32(value)
		bits += fromBits
		for bits >= toBits {
			bits -= toBits
			ret = append(ret, byte((acc>>bits)&maxv))
		}
	}
	if pad {
		if bits > 0 {
			ret = append(ret, byte((acc<<(toBits-bits))&maxv))
		}
	} else if bits >= fromBits || ((acc<<(toBits-bits))&maxv) != 0 {
		return nil, ErrInvalidBech32m
	}
	return ret, nil
}

func bech32mEncode(hrp string, data8 []byte) (string, error) {
	data5, err := convertBits(data8, 8, 5, true)
	if err != nil {
		return "", err
	}
	values := append(bech32HRPExpand(hrp), data5...)
	values = append(values, 0, 0, 0, 0, 0, 0)
	mod := bech32Polymod(values) ^ bech32mConst
	var sb strings.Builder
	sb.Grow(len(hrp) + 1 + len(data5) + 6)
	sb.WriteString(hrp)
	sb.WriteByte('1')
	for _, d := range data5 {
		sb.WriteByte(bech32Charset[d])
	}
	for i := 0; i < 6; i++ {
		sb.WriteByte(bech32Charset[(mod>>(5*(5-i)))&31])
	}
	return sb.String(), nil
}

func bech32mDecode(s string) (string, []byte, error) {
	if len(s) < 8 {
		return "", nil, ErrInvalidBech32m
	}
	hasLower, hasUpper := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 33 || c > 126 {
			return "", nil, ErrInvalidBech32m
		}
		if c >= 'a' && c <= 'z' {
			hasLower = true
		} else if c >= 'A' && c <= 'Z' {
			hasUpper = true
		}
	}
	if hasLower && hasUpper {
		return "", nil, ErrInvalidBech32m
	}
	lower := strings.ToLower(s)
	sep := strings.LastIndexByte(lower, '1')
	if sep < 1 || sep+7 > len(lower) {
		return "", nil, ErrInvalidBech32m
	}
	hrp := lower[:sep]
	dataPart := lower[sep+1:]
	data5 := make([]byte, len(dataPart))
	for i := 0; i < len(dataPart); i++ {
		idx := strings.IndexByte(bech32Charset, dataPart[i])
		if idx < 0 {
			return "", nil, ErrInvalidBech32m
		}
		data5[i] = byte(idx)
	}
	if bech32Polymod(append(bech32HRPExpand(hrp), data5...)) != bech32mConst {
		return "", nil, ErrInvalidBech32m
	}
	data8, err := convertBits(data5[:len(data5)-6], 5, 8, false)
	if err != nil {
		return "", nil, err
	}
	return hrp, data8, nil
}

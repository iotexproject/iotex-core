// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bountybridge

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
)

// VerifyZcashSPVBin is the compiled no_std pure-RV64IM Zcash Equihash (200,9)/(48,5)
// SPV light client & transparent deposit verifier binary.
//
//go:embed testdata/verify_zcash_spv.bin
var VerifyZcashSPVBin []byte

const (
	SPVModeHeaderOnly uint8 = 0x01
	SPVModeDepositSPV uint8 = 0x02

	ZcashTxFormatSerializedV1V4 uint8 = 0x01
	ZcashTxFormatZIP244V5       uint8 = 0x02

	ZcashMainnetGenesisNBits uint32 = 0x1f07ffff
	ZcashRegtestNBits        uint32 = 0x207fffff
	ZcashRegtestEasyNBits    uint32 = 0x2100ffff

	ZcashSaplingVersionGroupID uint32 = 0x892F2085
	ZcashNU5VersionGroupID     uint32 = 0x26A7270A
	ZcashNU5ConsensusBranchID  uint32 = 0xC2D6D0B4

	BountyTagMagic = "BNKZEC01"
)

// ZcashMainnetGenesisBlock0SolutionHex is the official 1,344-byte Equihash (200, 9)
// solution of Zcash Mainnet Genesis Block #0 (from zcash/src/chainparams.cpp).
const ZcashMainnetGenesisBlock0SolutionHex = "" +
	"000a889f00854b8665cd555f4656f68179d31ccadc1b1f7fb0952726313b1694" +
	"1da348284d67add4686121d4e3d930160c1348d8191c25f12b267a6a9c131b50" +
	"31cbf8af1f79c9d513076a216ec87ed045fa966e01214ed83ca02dc1797270a4" +
	"54720d3206ac7d931a0a680c5c5e099057592570ca9bdf6058343958b31901fc" +
	"e1a15a4f38fd347750912e14004c73dfe588b903b6c03166582eeaf30529b140" +
	"72a7b3079e3a684601b9b3024054201f7440b0ee9eb1a7120ff43f713735494a" +
	"a27b1f8bab60d7f398bca14f6abb2adbf29b04099121438a7974b078a11635b5" +
	"94e9170f1086140b4173822dd697894483e1c6b4e8b8dcd5cb12ca4903bc61e1" +
	"08871d4d915a9093c18ac9b02b6716ce1013ca2c1174e319c1a570215bc9ab5f" +
	"7564765f7be20524dc3fdf8aa356fd94d445e05ab165ad8bb4a0db096c097618" +
	"c81098f91443c719416d39837af6de85015dca0de89462b1d8386758b2cf8a99" +
	"e00953b308032ae44c35e05eb71842922eb69797f68813b59caf266cb6c21356" +
	"9ae3280505421a7e3a0a37fdf8e2ea354fc5422816655394a9454bac542a9298" +
	"f176e211020d63dee6852c40de02267e2fc9d5e1ff2ad9309506f02a1a71a050" +
	"1b16d0d36f70cdfd8de78116c0c506ee0b8ddfdeb561acadf31746b5a9dd32c2" +
	"1930884397fb1682164cb565cc14e089d66635a32618f7eb05fe05082b8a3fae" +
	"620571660a6b89886eac53dec109d7cbb6930ca698a168f301a950be152da1be" +
	"2b9e07516995e20baceebecb5579d7cdbc16d09f3a50cb3c7dffe33f26686d4f" +
	"f3f8946ee6475e98cf7b3cf9062b6966e838f865ff3de5fb064a37a21da7bb8d" +
	"fd2501a29e184f207caaba364f36f2329a77515dcb710e29ffbf73e2bbd773fa" +
	"b1f9a6b005567affff605c132e4e4dd69f36bd201005458cfbd2c658701eb2a7" +
	"00251cefd886b1e674ae816d3f719bac64be649c172ba27a4fd55947d95d53ba" +
	"4cbc73de97b8af5ed4840b659370c556e7376457f51e5ebb66018849923db82c" +
	"1c9a819f173cccdb8f3324b239609a300018d0fb094adf5bd7cbb3834c69e6d0" +
	"b3798065c525b20f040e965e1a161af78ff7561cd874f5f1b75aa0bc77f72058" +
	"9e1b810f831eac5073e6dd46d00a2793f70f7427f0f798f2f53a67e615e65d35" +
	"6e66fe40609a958a05edb4c175bcc383ea0530e67ddbe479a898943c6e3074c6" +
	"fcc252d6014de3a3d292b03f0d88d312fe221be7be7e3c59d07fa0f2f4029e36" +
	"4f1f355c5d01fa53770d0cd76d82bf7e60f6903bc1beb772e6fde4a70be51d9c" +
	"7e03c8d6d8dfb361a234ba47c470fe630820bbd920715621b9fbedb49fcee165" +
	"ead0875e6c2b1af16f50b5d6140cc981122fcbcf7c5a4e3772b3661b628e0838" +
	"0abc545957e59f634705b1bbde2f0b4e055a5ec5676d859be77e20962b645e05" +
	"1a880fddb0180b4555789e1f9344a436a84dc5579e2553f1e5fb0a599c137be3" +
	"6cabbed0319831fea3fddf94ddc7971e4bcf02cdc93294a9aab3e3b13e3b0582" +
	"35b4f4ec06ba4ceaa49d675b4ba80716f3bc6976b1fbf9c8bf1f3e3a4dc1cd83" +
	"ef9cf816667fb94f1e923ff63fef072e6a19321e4812f96cb0ffa864da50ad74" +
	"deb76917a336f31dce03ed5f0303aad5e6a83634f9fcc371096f8288b8f02ddd" +
	"ed5ff1bb9d49331e4a84dbe1543164438fde9ad71dab024779dcdde0b6602b5a" +
	"e0a6265c14b94edd83b37403f4b78fcd2ed555b596402c28ee81d87a909c4e87" +
	"22b30c71ecdd861b05f61f8b1231795c76adba2fdefa451b283a5d527955b9f3" +
	"de1b9828e7b2e74123dd47062ddcc09b05e7fa13cb2212a6fdbc65d7e852cec4" +
	"63ec6fd929f5b8483cf3052113b13dac91b69f49d1b7d1aec01c4a68e41ce157"

const (
	ZcashMainnetGenesisBlock0HashDisplay   = "00040fe8ec8471911baa1db1266ea15dd06b4a8a5c453883c000b031973dce08"
	ZcashMainnetGenesisBlock0MerkleDisplay = "c4eaa58879081de3c24a7b117ed2b28300e7ec4c4c1dff1d3f1268b7857a4ddb"
)

// VerifyZcashSPVCodeHash returns keccak256(VerifyZcashSPVBin).
func VerifyZcashSPVCodeHash() common.Hash {
	return crypto.Keccak256Hash(VerifyZcashSPVBin)
}

func sha256d(data []byte) [32]byte {
	h1 := sha256.Sum256(data)
	return sha256.Sum256(h1[:])
}

func sha256dPair(a, b [32]byte) [32]byte {
	var buf [64]byte
	copy(buf[0:32], a[:])
	copy(buf[32:64], b[:])
	return sha256d(buf[:])
}

// ReverseBytes32 converts between Zcash wire little-endian uint256 and big-endian display hex.
func ReverseBytes32(in [32]byte) [32]byte {
	var out [32]byte
	for i := 0; i < 32; i++ {
		out[i] = in[31-i]
	}
	return out
}

// DecodeDisplayHashHex parses a 64-char Zcash display hex hash into wire little-endian [32]byte.
func DecodeDisplayHashHex(s string) ([32]byte, error) {
	var out [32]byte
	raw, err := hex.DecodeString(s)
	if err != nil || len(raw) != 32 {
		return out, fmt.Errorf("invalid 32-byte hex hash: %s", s)
	}
	var be [32]byte
	copy(be[:], raw)
	return ReverseBytes32(be), nil
}

// AppendCompactSize appends Bitcoin/Zcash CompactSize unsigned varint encoding.
func AppendCompactSize(dst []byte, n uint64) []byte {
	switch {
	case n < 0xfd:
		return append(dst, byte(n))
	case n <= 0xffff:
		var b [3]byte
		b[0] = 0xfd
		binary.LittleEndian.PutUint16(b[1:], uint16(n))
		return append(dst, b[:]...)
	case n <= 0xffffffff:
		var b [5]byte
		b[0] = 0xfe
		binary.LittleEndian.PutUint32(b[1:], uint32(n))
		return append(dst, b[:]...)
	default:
		var b [9]byte
		b[0] = 0xff
		binary.LittleEndian.PutUint64(b[1:], n)
		return append(dst, b[:]...)
	}
}

// ReadCompactSize parses a canonical minimal Bitcoin/Zcash CompactSize varint.
func ReadCompactSize(b []byte, pos int) (uint64, int, error) {
	if pos >= len(b) {
		return 0, pos, errors.New("compactsize: unexpected EOF")
	}
	tag := b[pos]
	pos++
	switch {
	case tag < 0xfd:
		return uint64(tag), pos, nil
	case tag == 0xfd:
		if pos+2 > len(b) {
			return 0, pos, errors.New("compactsize: truncated u16")
		}
		v := uint64(binary.LittleEndian.Uint16(b[pos : pos+2]))
		if v < 0xfd {
			return 0, pos, errors.New("compactsize: non-canonical u16")
		}
		return v, pos + 2, nil
	case tag == 0xfe:
		if pos+4 > len(b) {
			return 0, pos, errors.New("compactsize: truncated u32")
		}
		v := uint64(binary.LittleEndian.Uint32(b[pos : pos+4]))
		if v < 0x10000 {
			return 0, pos, errors.New("compactsize: non-canonical u32")
		}
		return v, pos + 4, nil
	default:
		if pos+8 > len(b) {
			return 0, pos, errors.New("compactsize: truncated u64")
		}
		v := binary.LittleEndian.Uint64(b[pos : pos+8])
		if v < 0x100000000 {
			return 0, pos, errors.New("compactsize: non-canonical u64")
		}
		return v, pos + 8, nil
	}
}

// ZcashMainnetGenesisBlock0RawHeader returns the exact 1,487-byte serialized block
// header of Zcash Mainnet Genesis Block #0 (140B base header + fd4005 + 1344B solution)
// along with its wire little-endian blockHash.
func ZcashMainnetGenesisBlock0RawHeader() ([]byte, [32]byte, error) {
	sol, err := hex.DecodeString(ZcashMainnetGenesisBlock0SolutionHex)
	if err != nil || len(sol) != 1344 {
		return nil, [32]byte{}, fmt.Errorf("invalid genesis solution: %w", err)
	}
	merkleLE, err := DecodeDisplayHashHex(ZcashMainnetGenesisBlock0MerkleDisplay)
	if err != nil {
		return nil, [32]byte{}, err
	}
	var hdr140 [140]byte
	binary.LittleEndian.PutUint32(hdr140[0:4], 4) // nVersion = 4
	// [4..36): hashPrevBlock = 0
	copy(hdr140[36:68], merkleLE[:])
	// [68..100): hashReserved = 0
	binary.LittleEndian.PutUint32(hdr140[100:104], 1477641360)               // nTime
	binary.LittleEndian.PutUint32(hdr140[104:108], ZcashMainnetGenesisNBits) // nBits = 0x1f07ffff
	binary.LittleEndian.PutUint16(hdr140[108:110], 0x1257)                   // nNonce = 0x1257 (LE 256-bit)

	raw := make([]byte, 0, 1487)
	raw = append(raw, hdr140[:]...)
	raw = AppendCompactSize(raw, uint64(len(sol)))
	raw = append(raw, sol...)
	blkHash := sha256d(raw)
	return raw, blkHash, nil
}

// ExpandCompactTargetLE expands a 32-bit Zcash nBits target into a 32-byte little-endian uint256.
func ExpandCompactTargetLE(nCompact uint32) ([32]byte, bool) {
	var target [32]byte
	nSize := int((nCompact >> 24) & 0xff)
	nWord := nCompact & 0x007fffff
	if nWord == 0 || (nCompact&0x00800000) != 0 {
		return target, false
	}
	b := [3]byte{byte(nWord), byte(nWord >> 8), byte(nWord >> 16)}
	for k := 0; k < 3; k++ {
		if nSize+k >= 3 {
			pos := nSize + k - 3
			if pos >= 32 {
				if b[k] != 0 {
					return [32]byte{}, false
				}
			} else {
				target[pos] = b[k]
			}
		}
	}
	if target == ([32]byte{}) {
		return target, false
	}
	return target, true
}

func u256LELessOrEqual(a, b [32]byte) bool {
	for i := 31; i >= 0; i-- {
		if a[i] < b[i] {
			return true
		}
		if a[i] > b[i] {
			return false
		}
	}
	return true
}

// PackEquihashIndices bit-packs 2^k indices of (cBitLen + 1) bits in big-endian bit order.
func PackEquihashIndices(indices []uint32, indexBits int) []byte {
	totalBits := len(indices) * indexBits
	out := make([]byte, totalBits/8)
	var accVal uint64
	accBits := 0
	outPos := 0
	mask := uint64((uint32(1) << indexBits) - 1)
	for _, idx := range indices {
		accVal = (accVal << indexBits) | (uint64(idx) & mask)
		accBits += indexBits
		for accBits >= 8 {
			accBits -= 8
			out[outPos] = byte((accVal >> accBits) & 0xff)
			outPos++
		}
	}
	return out
}

type wagnerNode struct {
	chunks  []uint32
	indices []uint32
}

func hasOverlap(a, b []uint32) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}

// SolveEquihash runs Wagner's Generalized Birthday solver for Equihash (n, k)
// (designed for ultra-fast < 2ms dynamic block mining with Zcash Regtest (48, 5))
// and returns all canonical Wagner-ordered minimal solution byte slices.
func SolveEquihash(n, k uint32, header140 []byte) ([][]byte, error) {
	if len(header140) != 140 {
		return nil, errors.New("equihash: header must be 140 bytes")
	}
	var cBits, perHash, leafBytes, hashOutLen int
	switch {
	case n == 48 && k == 5:
		cBits, perHash, leafBytes, hashOutLen = 8, 10, 6, 60
	case n == 200 && k == 9:
		cBits, perHash, leafBytes, hashOutLen = 20, 2, 25, 50
	default:
		return nil, fmt.Errorf("unsupported equihash (%d, %d)", n, k)
	}

	var pers [16]byte
	copy(pers[0:8], "ZcashPoW")
	binary.LittleEndian.PutUint32(pers[8:12], n)
	binary.LittleEndian.PutUint32(pers[12:16], k)
	base, err := NewPersonalizedBlake2b(hashOutLen, pers[:])
	if err != nil {
		return nil, err
	}
	base.Write(header140)

	numLeaves := 1 << (cBits + 1)
	numChunks := int(k) + 1
	mask := (uint32(1) << cBits) - 1

	rows := make([]wagnerNode, numLeaves)
	digestBuf := make([]byte, hashOutLen)
	var gBuf [4]byte
	for i := 0; i < numLeaves; i++ {
		if i%perHash == 0 {
			binary.LittleEndian.PutUint32(gBuf[:], uint32(i/perHash))
			st := base.Clone()
			st.Write(gBuf[:])
			st.FinalizeInto(digestBuf)
		}
		start := (i % perHash) * leafBytes
		rawLeaf := digestBuf[start : start+leafBytes]
		chunks := make([]uint32, numChunks)
		var acc uint64
		accBits := 0
		ci := 0
		for _, b := range rawLeaf {
			acc = (acc << 8) | uint64(b)
			accBits += 8
			for accBits >= cBits && ci < numChunks {
				accBits -= cBits
				chunks[ci] = uint32(acc>>accBits) & mask
				ci++
			}
		}
		rows[i] = wagnerNode{chunks: chunks, indices: []uint32{uint32(i)}}
	}

	for step := 0; step < int(k); step++ {
		sort.Slice(rows, func(i, j int) bool {
			return rows[i].chunks[0] < rows[j].chunks[0]
		})
		var next []wagnerNode
		for i := 0; i < len(rows); {
			j := i + 1
			for j < len(rows) && rows[j].chunks[0] == rows[i].chunks[0] {
				j++
			}
			for a := i; a < j-1; a++ {
				for b := a + 1; b < j; b++ {
					if hasOverlap(rows[a].indices, rows[b].indices) {
						continue
					}
					rem := len(rows[a].chunks) - 1
					mergedChunks := make([]uint32, rem)
					for c := 0; c < rem; c++ {
						mergedChunks[c] = rows[a].chunks[c+1] ^ rows[b].chunks[c+1]
					}
					if step == int(k)-1 && mergedChunks[0] != 0 {
						continue
					}
					var mergedIdx []uint32
					if rows[a].indices[0] < rows[b].indices[0] {
						mergedIdx = make([]uint32, 0, len(rows[a].indices)*2)
						mergedIdx = append(mergedIdx, rows[a].indices...)
						mergedIdx = append(mergedIdx, rows[b].indices...)
					} else {
						mergedIdx = make([]uint32, 0, len(rows[a].indices)*2)
						mergedIdx = append(mergedIdx, rows[b].indices...)
						mergedIdx = append(mergedIdx, rows[a].indices...)
					}
					next = append(next, wagnerNode{chunks: mergedChunks, indices: mergedIdx})
				}
			}
			i = j
		}
		rows = next
		if len(rows) == 0 {
			return nil, nil
		}
	}

	sols := make([][]byte, 0, len(rows))
	for _, r := range rows {
		if len(r.chunks) == 1 && r.chunks[0] == 0 {
			sols = append(sols, PackEquihashIndices(r.indices, cBits+1))
		}
	}
	return sols, nil
}

// ComputeZcashMerkleRootAndBranch computes the Bitcoin/Zcash SHA256d block Merkle
// root and returns the inclusion branch for targetIdx.
func ComputeZcashMerkleRootAndBranch(txids [][32]byte, targetIdx int) ([32]byte, [][32]byte, error) {
	if len(txids) == 0 || targetIdx < 0 || targetIdx >= len(txids) {
		return [32]byte{}, nil, errors.New("merkle: invalid txids or target index")
	}
	layer := make([][32]byte, len(txids))
	copy(layer, txids)
	var branch [][32]byte
	idx := targetIdx
	for len(layer) > 1 {
		if len(layer)%2 == 1 {
			layer = append(layer, layer[len(layer)-1])
		}
		sib := idx ^ 1
		branch = append(branch, layer[sib])
		next := make([][32]byte, len(layer)/2)
		for i := 0; i < len(layer); i += 2 {
			next[i/2] = sha256dPair(layer[i], layer[i+1])
		}
		layer = next
		idx >>= 1
	}
	return layer[0], branch, nil
}

// MinedZcashBlock holds a mined Zcash Equihash block ready for SPV proof extraction.
type MinedZcashBlock struct {
	EquihashN  uint32
	EquihashK  uint32
	NBits      uint32
	MerkleRoot [32]byte
	RawHeader  []byte
	BlockHash  [32]byte
	Txs        [][]byte
	TxIDs      [][32]byte
}

// MineZcashEquihashBlock mines a real Zcash Equihash (n, k) block satisfying nBits PoW.
func MineZcashEquihashBlock(
	n, k uint32,
	nBits uint32,
	prevHash [32]byte,
	nTime uint32,
	txs [][]byte,
	txids [][32]byte,
) (*MinedZcashBlock, error) {
	if len(txids) == 0 {
		if len(txs) == 0 {
			return nil, errors.New("mine: at least one tx required")
		}
		txids = make([][32]byte, len(txs))
		for i, raw := range txs {
			txids[i] = sha256d(raw)
		}
	}
	merkleRoot, _, err := ComputeZcashMerkleRootAndBranch(txids, 0)
	if err != nil {
		return nil, err
	}
	targetLE, ok := ExpandCompactTargetLE(nBits)
	if !ok {
		return nil, fmt.Errorf("mine: invalid compact target 0x%08x", nBits)
	}

	var hdr140 [140]byte
	binary.LittleEndian.PutUint32(hdr140[0:4], 4) // nVersion = 4
	copy(hdr140[4:36], prevHash[:])
	copy(hdr140[36:68], merkleRoot[:])
	binary.LittleEndian.PutUint32(hdr140[100:104], nTime)
	binary.LittleEndian.PutUint32(hdr140[104:108], nBits)

	for nonce := uint64(0); nonce < 100_000; nonce++ {
		binary.LittleEndian.PutUint64(hdr140[108:116], nonce)
		sols, err := SolveEquihash(n, k, hdr140[:])
		if err != nil {
			return nil, err
		}
		for _, sol := range sols {
			raw := make([]byte, 0, 140+3+len(sol))
			raw = append(raw, hdr140[:]...)
			raw = AppendCompactSize(raw, uint64(len(sol)))
			raw = append(raw, sol...)
			bh := sha256d(raw)
			if u256LELessOrEqual(bh, targetLE) {
				return &MinedZcashBlock{
					EquihashN:  n,
					EquihashK:  k,
					NBits:      nBits,
					MerkleRoot: merkleRoot,
					RawHeader:  raw,
					BlockHash:  bh,
					Txs:        txs,
					TxIDs:      txids,
				}, nil
			}
		}
	}
	return nil, errors.New("mine: failed to find Equihash PoW solution within 100k nonces")
}

// ZcashTxOut represents a Zcash transparent CTxOut (value in zatoshis + scriptPubKey).
type ZcashTxOut struct {
	Zatoshis     uint64
	ScriptPubKey []byte
}

func serializeZcashTxOuts(vouts []ZcashTxOut) []byte {
	var buf []byte
	for _, o := range vouts {
		var vb [8]byte
		binary.LittleEndian.PutUint64(vb[:], o.Zatoshis)
		buf = append(buf, vb[:]...)
		buf = AppendCompactSize(buf, uint64(len(o.ScriptPubKey)))
		buf = append(buf, o.ScriptPubKey...)
	}
	return buf
}

// BuildZcashV4DepositTx constructs a standard Zcash v4 Sapling transparent transaction
// (header = 0x80000004, versionGroupId = 0x892F2085) funding the CLTV vault + BNKZEC01 tag.
func BuildZcashV4DepositTx(
	prevTxid [32]byte,
	prevVout uint32,
	scriptSig []byte,
	vouts []ZcashTxOut,
	lockTime uint32,
	expiryHeight uint32,
) ([]byte, [32]byte) {
	var buf []byte
	var u32b [4]byte

	binary.LittleEndian.PutUint32(u32b[:], 0x80000004) // fOverwintered | v4
	buf = append(buf, u32b[:]...)
	binary.LittleEndian.PutUint32(u32b[:], ZcashSaplingVersionGroupID)
	buf = append(buf, u32b[:]...)

	// vin count = 1
	buf = AppendCompactSize(buf, 1)
	buf = append(buf, prevTxid[:]...)
	binary.LittleEndian.PutUint32(u32b[:], prevVout)
	buf = append(buf, u32b[:]...)
	buf = AppendCompactSize(buf, uint64(len(scriptSig)))
	buf = append(buf, scriptSig...)
	binary.LittleEndian.PutUint32(u32b[:], 0xffffffff) // nSequence
	buf = append(buf, u32b[:]...)

	// vout
	buf = AppendCompactSize(buf, uint64(len(vouts)))
	buf = append(buf, serializeZcashTxOuts(vouts)...)

	// nLockTime + nExpiryHeight
	binary.LittleEndian.PutUint32(u32b[:], lockTime)
	buf = append(buf, u32b[:]...)
	binary.LittleEndian.PutUint32(u32b[:], expiryHeight)
	buf = append(buf, u32b[:]...)

	// valueBalance (8B = 0) + nShieldedSpend (0) + nShieldedOutput (0) + nJoinSplit (0)
	buf = append(buf, make([]byte, 8)...)
	buf = append(buf, 0x00, 0x00, 0x00)

	return buf, sha256d(buf)
}

// ZIP244V5Witness holds the ZIP-244 v5 transaction digest tree components for RV64IM SPV.
type ZIP244V5Witness struct {
	Header20       [20]byte
	PrevoutsDigest [32]byte
	SequenceDigest [32]byte
	SaplingDigest  [32]byte
	OrchardDigest  [32]byte
	Vouts          []ZcashTxOut
	RawVouts       []byte
	TxID           [32]byte
}

// BuildZcashV5ZIP244Deposit constructs a Zcash NU5 v5 transaction commitment per ZIP-244.
func BuildZcashV5ZIP244Deposit(
	prevTxid [32]byte,
	prevVout uint32,
	vouts []ZcashTxOut,
	lockTime uint32,
	expiryHeight uint32,
) *ZIP244V5Witness {
	var hdr20 [20]byte
	binary.LittleEndian.PutUint32(hdr20[0:4], 0x80000005)
	binary.LittleEndian.PutUint32(hdr20[4:8], ZcashNU5VersionGroupID)
	binary.LittleEndian.PutUint32(hdr20[8:12], ZcashNU5ConsensusBranchID)
	binary.LittleEndian.PutUint32(hdr20[12:16], lockTime)
	binary.LittleEndian.PutUint32(hdr20[16:20], expiryHeight)

	var outpoint [36]byte
	copy(outpoint[0:32], prevTxid[:])
	binary.LittleEndian.PutUint32(outpoint[32:36], prevVout)
	prevoutsDigest := Blake2b256Personalized([]byte("ZTxIdPrevoutHash"), outpoint[:])

	var seq [4]byte
	binary.LittleEndian.PutUint32(seq[:], 0xffffffff)
	sequenceDigest := Blake2b256Personalized([]byte("ZTxIdSequencHash"), seq[:])

	rawVouts := serializeZcashTxOuts(vouts)
	outputsDigest := Blake2b256Personalized([]byte("ZTxIdOutputsHash"), rawVouts)

	transparentDigest := Blake2b256Personalized(
		[]byte("ZTxIdTranspaHash"),
		prevoutsDigest[:],
		sequenceDigest[:],
		outputsDigest[:],
	)
	saplingDigest := Blake2b256Personalized([]byte("ZTxIdSaplingHash"))
	orchardDigest := Blake2b256Personalized([]byte("ZTxIdOrchardHash"))
	headerDigest := Blake2b256Personalized([]byte("ZTxIdHeadersHash"), hdr20[:])

	var txidPers [16]byte
	copy(txidPers[0:12], "ZcashTxHash_")
	copy(txidPers[12:16], hdr20[8:12])
	txid := Blake2b256Personalized(
		txidPers[:],
		headerDigest[:],
		transparentDigest[:],
		saplingDigest[:],
		orchardDigest[:],
	)

	return &ZIP244V5Witness{
		Header20:       hdr20,
		PrevoutsDigest: prevoutsDigest,
		SequenceDigest: sequenceDigest,
		SaplingDigest:  saplingDigest,
		OrchardDigest:  orchardDigest,
		Vouts:          vouts,
		RawVouts:       rawVouts,
		TxID:           txid,
	}
}

// EncodeZcashHeaderOnlyFrame builds a mode=0x01 RV64IM input frame for verify_zcash_spv.bin.
func EncodeZcashHeaderOnlyFrame(n, k, maxTargetNBits uint32, rawHeader []byte) []byte {
	frame := make([]byte, 17+len(rawHeader))
	frame[0] = SPVModeHeaderOnly
	binary.BigEndian.PutUint32(frame[1:5], n)
	binary.BigEndian.PutUint32(frame[5:9], k)
	binary.BigEndian.PutUint32(frame[9:13], maxTargetNBits)
	binary.BigEndian.PutUint32(frame[13:17], uint32(len(rawHeader)))
	copy(frame[17:], rawHeader)
	return frame
}

// EncodeZcashV4SPVProof encodes the untrusted spvProof witness passed to
// ZcashBountyRegistry.registerZcashBountyDeposit for a serialized v1-v4 Zcash transaction.
func EncodeZcashV4SPVProof(
	rawHeader []byte,
	rawTx []byte,
	memoVoutIdx uint32,
	txIndex uint32,
	merkleBranch [][32]byte,
) []byte {
	out := make([]byte, 0, 4+len(rawHeader)+1+4+len(rawTx)+4+4+1+len(merkleBranch)*32)
	var b4 [4]byte
	binary.BigEndian.PutUint32(b4[:], uint32(len(rawHeader)))
	out = append(out, b4[:]...)
	out = append(out, rawHeader...)

	out = append(out, ZcashTxFormatSerializedV1V4)
	binary.BigEndian.PutUint32(b4[:], uint32(len(rawTx)))
	out = append(out, b4[:]...)
	out = append(out, rawTx...)

	binary.BigEndian.PutUint32(b4[:], memoVoutIdx)
	out = append(out, b4[:]...)
	binary.BigEndian.PutUint32(b4[:], txIndex)
	out = append(out, b4[:]...)
	out = append(out, byte(len(merkleBranch)))
	for _, sib := range merkleBranch {
		out = append(out, sib[:]...)
	}
	return out
}

// EncodeZcashV5ZIP244SPVProof encodes the untrusted spvProof witness for a ZIP-244 v5 transaction.
func EncodeZcashV5ZIP244SPVProof(
	rawHeader []byte,
	w *ZIP244V5Witness,
	memoVoutIdx uint32,
	txIndex uint32,
	merkleBranch [][32]byte,
) []byte {
	var b4 [4]byte
	var out []byte
	binary.BigEndian.PutUint32(b4[:], uint32(len(rawHeader)))
	out = append(out, b4[:]...)
	out = append(out, rawHeader...)

	out = append(out, ZcashTxFormatZIP244V5)
	out = append(out, w.Header20[:]...)
	out = append(out, w.PrevoutsDigest[:]...)
	out = append(out, w.SequenceDigest[:]...)
	out = append(out, w.SaplingDigest[:]...)
	out = append(out, w.OrchardDigest[:]...)
	binary.BigEndian.PutUint32(b4[:], uint32(len(w.Vouts)))
	out = append(out, b4[:]...)
	binary.BigEndian.PutUint32(b4[:], uint32(len(w.RawVouts)))
	out = append(out, b4[:]...)
	out = append(out, w.RawVouts...)

	binary.BigEndian.PutUint32(b4[:], memoVoutIdx)
	out = append(out, b4[:]...)
	binary.BigEndian.PutUint32(b4[:], txIndex)
	out = append(out, b4[:]...)
	out = append(out, byte(len(merkleBranch)))
	for _, sib := range merkleBranch {
		out = append(out, sib[:]...)
	}
	return out
}

// EncodeZcashDepositSPVFrame packs the exact 122-byte trusted public header + spvProof
// matching ZcashBountyRegistry.registerZcashBountyDeposit.
func EncodeZcashDepositSPVFrame(
	n, k, minDifficultyBits uint32,
	expectedTxid [32]byte,
	depositVoutIdx uint32,
	expectedZatoshis uint64,
	expectedVaultP2SH [20]byte,
	bunkerChainID uint64,
	targetKind uint8,
	targetID uint32,
	pinnedVerifierCodeHash common.Hash,
	spvProof []byte,
) []byte {
	frame := make([]byte, 122+len(spvProof))
	frame[0] = SPVModeDepositSPV
	binary.BigEndian.PutUint32(frame[1:5], n)
	binary.BigEndian.PutUint32(frame[5:9], k)
	binary.BigEndian.PutUint32(frame[9:13], minDifficultyBits)
	copy(frame[13:45], expectedTxid[:])
	binary.BigEndian.PutUint32(frame[45:49], depositVoutIdx)
	binary.BigEndian.PutUint64(frame[49:57], expectedZatoshis)
	copy(frame[57:77], expectedVaultP2SH[:])
	binary.BigEndian.PutUint64(frame[77:85], bunkerChainID)
	frame[85] = targetKind
	binary.BigEndian.PutUint32(frame[86:90], targetID)
	copy(frame[90:122], pinnedVerifierCodeHash[:])
	copy(frame[122:], spvProof)
	return frame
}

// ExecuteZcashSPVInRV64IM runs verify_zcash_spv.bin inside pkg/rv64im.Execute.
func ExecuteZcashSPVInRV64IM(frame []byte, gasLimit uint64) rv64im.Result {
	if gasLimit == 0 {
		gasLimit = rv64im.MaxVerifyGasBunkerNet
	}
	return rv64im.Execute(bytes.Clone(VerifyZcashSPVBin), frame, gasLimit)
}

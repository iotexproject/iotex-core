#!/usr/bin/env bash
# Reproducible build script for BunkerNet Hub & Subnet system contracts.
# Requires Foundry (forge with solc 0.8.28) and python3.
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
FORGE="${FORGE:-$(command -v forge || echo "$HOME/.foundry/bin/forge")}"

cd "$DIR"
"$FORGE" build --force

python3 - <<'PY'
import json
from pathlib import Path

contracts = [
    ("BunkerNetProofVerifierAdapter", "BunkerNetProofVerifierAdapter.sol"),
    ("BunkerNetPQAccount", "BunkerNetPQAccount.sol"),
    ("LightClientRegistry", "LightClientRegistry.sol"),
    ("SubnetEscrowRouter", "SubnetEscrowRouter.sol"),
    ("SubnetInboxOutbox", "SubnetInboxOutbox.sol"),
    ("BunkerBountyEscrow", "BunkerBountyEscrow.sol"),
    ("ZcashBountyRegistry", "ZcashBountyRegistry.sol"),
    ("TestERC20", "TestERC20.sol"),
]

parts = [
'''// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// Package bunkernet contains the compiled bytecode, ABI artifacts, and canonical
// encoding/Merkle helpers for IoTeX BunkerNet v2 Hub and Subnet contracts
// (BunkerNetProofVerifierAdapter, BunkerNetPQAccount, LightClientRegistry,
// SubnetEscrowRouter, and SubnetInboxOutbox).
//
// Regenerate with: ./build.sh
package bunkernet

import (
\t"crypto/sha256"
\t"encoding/binary"
\t"encoding/hex"
\t"math/big"
\t"strings"

\t"github.com/ethereum/go-ethereum/accounts/abi"
\t"github.com/ethereum/go-ethereum/common"
\t"github.com/ethereum/go-ethereum/crypto"
)
'''
]

for name, sol in contracts:
    art_path = Path("out") / sol / f"{name}.json"
    art = json.loads(art_path.read_text())
    creation = art["bytecode"]["object"].removeprefix("0x")
    runtime = art["deployedBytecode"]["object"].removeprefix("0x")
    abi_json = json.dumps(art["abi"], separators=(",", ":"))
    parts.append(f'''
// {name}Bin is the creation bytecode ({len(bytes.fromhex(creation))} B) of {sol}.
const {name}Bin = "{creation}"

// {name}RuntimeBin is the deployed runtime bytecode ({len(bytes.fromhex(runtime))} B) of {sol}.
const {name}RuntimeBin = "{runtime}"

// {name}ABIJSON is the JSON ABI of {sol}.
const {name}ABIJSON = `{abi_json}`

// {name}ABI parses and returns the Go ABI of {sol}.
func {name}ABI() abi.ABI {{
\tparsed, err := abi.JSON(strings.NewReader({name}ABIJSON))
\tif err != nil {{
\t\tpanic(err)
\t}}
\treturn parsed
}}
''')

parts.append('''
// MustDecodeHex decodes a hex bytecode string (with or without 0x prefix).
func MustDecodeHex(s string) []byte {
\ts = strings.TrimPrefix(s, "0x")
\tb, err := hex.DecodeString(s)
\tif err != nil {
\t\tpanic(err)
\t}
\treturn b
}

// ComputeKeyHash computes keccak256(uint16_be(algID) || keccak256(pubKey)),
// matching BunkerNetProofVerifierAdapter and BunkerNetPQAccount.
func ComputeKeyHash(algID uint16, pubKey []byte) common.Hash {
\tpkHash := crypto.Keccak256Hash(pubKey)
\tvar buf [34]byte
\tbinary.BigEndian.PutUint16(buf[0:2], algID)
\tcopy(buf[2:34], pkHash.Bytes())
\treturn crypto.Keccak256Hash(buf[:])
}

// EncodeProofClaim encodes the EIP-8141 PROOF frame calldata accepted by
// BunkerNetProofVerifierAdapter (identical wire layout to PQProofVerifierAdapter).
func EncodeProofClaim(algID uint16, msgHash common.Hash, pubKey, sig []byte) []byte {
\tkeyHash := ComputeKeyHash(algID, pubKey)
\tout := make([]byte, 0, 72+len(pubKey)+len(sig))
\tout = append(out, keyHash.Bytes()...)
\tout = append(out, msgHash.Bytes()...)
\tvar hdr [4]byte
\tbinary.BigEndian.PutUint16(hdr[0:2], algID)
\tbinary.BigEndian.PutUint16(hdr[2:4], uint16(len(pubKey)))
\tout = append(out, hdr[:]...)
\tout = append(out, pubKey...)
\tvar slen [4]byte
\tbinary.BigEndian.PutUint32(slen[:], uint32(len(sig)))
\tout = append(out, slen[:]...)
\tout = append(out, sig...)
\treturn out
}

// AccountInitDigest computes the PoP digest expected by BunkerNetPQAccount.initialize / initializeAndLock.
func AccountInitDigest(chainID *big.Int, account common.Address, algID uint16, pubKey []byte) [32]byte {
\treturn accountActionDigest("IoTeX-BunkerNet-Init-v2", chainID, account, algID, pubKey)
}

// AccountRotateDigest computes the PoP digest expected by BunkerNetPQAccount.rotateKey.
func AccountRotateDigest(chainID *big.Int, account common.Address, algID uint16, pubKey []byte) [32]byte {
\treturn accountActionDigest("IoTeX-BunkerNet-Rotate-v2", chainID, account, algID, pubKey)
}

func accountActionDigest(tag string, chainID *big.Int, account common.Address, algID uint16, pubKey []byte) [32]byte {
\tpkHash := crypto.Keccak256Hash(pubKey)
\tvar cid32 [32]byte
\tif chainID != nil {
\t\tchainID.FillBytes(cid32[:])
\t}
\tvar alg [2]byte
\tbinary.BigEndian.PutUint16(alg[:], algID)
\th := sha256.New()
\th.Write([]byte(tag))
\th.Write(cid32[:])
\th.Write(account.Bytes())
\th.Write(alg[:])
\th.Write(pkHash.Bytes())
\tvar out [32]byte
\tcopy(out[:], h.Sum(nil))
\treturn out
}

// HubCheckpointDigest computes the canonical digest signed by BunkerNet Hub's
// SLH-DSA anchor key and verified by SubnetInboxOutbox.updateHubCheckpoint.
func HubCheckpointDigest(hubHeight uint64, hubHeaderHash, hubPacketRoot common.Hash) [32]byte {
\tvar hbuf [8]byte
\tbinary.BigEndian.PutUint64(hbuf[:], hubHeight)
\th := sha256.New()
\th.Write([]byte("IoTeX-BunkerNet-HubCheckpoint-v1"))
\th.Write(hbuf[:])
\th.Write(hubHeaderHash.Bytes())
\th.Write(hubPacketRoot.Bytes())
\tvar out [32]byte
\tcopy(out[:], h.Sum(nil))
\treturn out
}

// PacketLeafHash computes keccak256(abi.encode(srcSubnetId, dstSubnetId, seq, sender, recipient, amount)),
// matching SubnetEscrowRouter.packetLeafHash and SubnetInboxOutbox.
func PacketLeafHash(srcSubnetID, dstSubnetID uint32, seq uint64, sender, recipient common.Address, amount *big.Int) common.Hash {
\tvar buf [192]byte
\tbinary.BigEndian.PutUint32(buf[28:32], srcSubnetID)
\tbinary.BigEndian.PutUint32(buf[60:64], dstSubnetID)
\tbinary.BigEndian.PutUint64(buf[88:96], seq)
\tcopy(buf[108:128], sender.Bytes())
\tcopy(buf[140:160], recipient.Bytes())
\tif amount != nil {
\t\tamount.FillBytes(buf[160:192])
\t}
\treturn crypto.Keccak256Hash(buf[:])
}

// MerkleDepth is the fixed depth of the O(log N) incremental binary Merkle trees
// used by SubnetEscrowRouter and SubnetInboxOutbox.
const MerkleDepth = 32

var zeroHashes = func() [MerkleDepth + 1]common.Hash {
\tvar zh [MerkleDepth + 1]common.Hash
\tfor i := 0; i < MerkleDepth; i++ {
\t\tzh[i+1] = crypto.Keccak256Hash(zh[i][:], zh[i][:])
\t}
\treturn zh
}()

// ComputeSortedMerkleRoot computes the depth-32 incremental binary Merkle root
// matching SubnetEscrowRouter and SubnetInboxOutbox.
func ComputeSortedMerkleRoot(leaves []common.Hash) common.Hash {
\tif len(leaves) == 0 {
\t\treturn zeroHashes[MerkleDepth]
\t}
\tvar filled [MerkleDepth]common.Hash
\tvar root common.Hash
\tfor index, leaf := range leaves {
\t\tcur := leaf
\t\tidx := uint64(index)
\t\tfor level := 0; level < MerkleDepth; level++ {
\t\t\tif (idx & 1) == 0 {
\t\t\t\tfilled[level] = cur
\t\t\t\tcur = crypto.Keccak256Hash(cur[:], zeroHashes[level][:])
\t\t\t} else {
\t\t\t\tcur = crypto.Keccak256Hash(filled[level][:], cur[:])
\t\t\t}
\t\t\tidx >>= 1
\t\t}
\t\troot = cur
\t}
\treturn root
}

// ComputeSortedMerkleProof returns the 32-sibling inclusion proof for leaf at
// index idx in the depth-32 incremental binary Merkle tree.
func ComputeSortedMerkleProof(leaves []common.Hash, idx int) []common.Hash {
\tif idx < 0 || idx >= len(leaves) {
\t\treturn nil
\t}
\tlayer := make(map[uint64]common.Hash, len(leaves))
\tfor i, l := range leaves {
\t\tlayer[uint64(i)] = l
\t}
\tproof := make([]common.Hash, MerkleDepth)
\tcurIdx := uint64(idx)
\tfor level := 0; level < MerkleDepth; level++ {
\t\tsibIdx := curIdx ^ 1
\t\tif sib, ok := layer[sibIdx]; ok {
\t\t\tproof[level] = sib
\t\t} else {
\t\t\tproof[level] = zeroHashes[level]
\t\t}
\t\tnextLayer := make(map[uint64]common.Hash, (len(layer)+1)/2)
\t\tseen := make(map[uint64]struct{}, (len(layer)+1)/2)
\t\tfor pos := range layer {
\t\t\tparent := pos >> 1
\t\t\tif _, ok := seen[parent]; ok {
\t\t\t\tcontinue
\t\t\t}
\t\t\tseen[parent] = struct{}{}
\t\t\tleft, okL := layer[parent*2]
\t\t\tif !okL {
\t\t\t\tleft = zeroHashes[level]
\t\t\t}
\t\t\tright, okR := layer[parent*2+1]
\t\t\tif !okR {
\t\t\t\tright = zeroHashes[level]
\t\t\t}
\t\t\tnextLayer[parent] = crypto.Keccak256Hash(left[:], right[:])
\t\t}
\t\tlayer = nextLayer
\t\tcurIdx >>= 1
\t}
\treturn proof
}
''')

Path("contracts.go").write_text("".join(parts))
print("Generated contracts.go successfully")
PY
gofmt -w contracts.go
rm -rf out cache

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"math/big"
	"sort"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// AccountERC1271Digest returns the domain-separated 32-byte digest verified by
// BunkerNetPQAccount.isValidSignature (isolated from EIP-8141 Type 0x06 sigHash).
func AccountERC1271Digest(chainID *big.Int, account common.Address, digest [32]byte) [32]byte {
	var cid [32]byte
	if chainID != nil {
		chainID.FillBytes(cid[:])
	}
	h := sha256.New()
	h.Write([]byte("IOTEX_BUNKERNET_ERC1271_V1"))
	h.Write(cid[:])
	h.Write(account.Bytes())
	h.Write(digest[:])
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// BountyRootDigest computes the domain-separated 32-byte SHA-256 attestation digest
// signed by BunkerNet Hub's SLH-DSA-SHA2-192s anchor key and verified by
// BunkerBountyEscrow.claimWithKillProof via native precompile 0x64000B.
func BountyRootDigest(
	originChainID uint64,
	escrowContract common.Address,
	bunkerChainID uint64,
	hubBlockNumber uint64,
	hubBlockHash common.Hash,
	killsMerkleRoot common.Hash,
) [32]byte {
	var ocid, bcid, hnum [8]byte
	binary.BigEndian.PutUint64(ocid[:], originChainID)
	binary.BigEndian.PutUint64(bcid[:], bunkerChainID)
	binary.BigEndian.PutUint64(hnum[:], hubBlockNumber)

	h := sha256.New()
	h.Write([]byte("IoTeX-BunkerBounty-Root-v1"))
	h.Write(ocid[:])
	h.Write(escrowContract.Bytes())
	h.Write(bcid[:])
	h.Write(hnum[:])
	h.Write(hubBlockHash.Bytes())
	h.Write(killsMerkleRoot.Bytes())
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

var (
	killLeafArgs = func() abi.Arguments {
		strTy, _ := abi.NewType("string", "", nil)
		u8Ty, _ := abi.NewType("uint8", "", nil)
		u32Ty, _ := abi.NewType("uint32", "", nil)
		b32Ty, _ := abi.NewType("bytes32", "", nil)
		addrTy, _ := abi.NewType("address", "", nil)
		u64Ty, _ := abi.NewType("uint64", "", nil)
		return abi.Arguments{
			{Type: strTy},
			{Type: u8Ty},
			{Type: u32Ty},
			{Type: b32Ty},
			{Type: addrTy},
			{Type: u64Ty},
		}
	}()

	redirectDigestArgs = func() abi.Arguments {
		strTy, _ := abi.NewType("string", "", nil)
		u64Ty, _ := abi.NewType("uint64", "", nil)
		addrTy, _ := abi.NewType("address", "", nil)
		u256Ty, _ := abi.NewType("uint256", "", nil)
		return abi.Arguments{
			{Type: strTy},
			{Type: u64Ty},
			{Type: addrTy},
			{Type: u256Ty},
			{Type: addrTy},
			{Type: addrTy},
		}
	}()
)

// KillLeafHash computes keccak256(abi.encode("BUNKER_KILL_LEAF_V1", targetKind, targetId, pinnedVerifierCodeHash, winnerOnBunker, brokenHubBlock)),
// matching BunkerBountyEscrow.computeKillLeaf.
func KillLeafHash(
	targetKind uint8,
	targetID uint32,
	pinnedVerifierCodeHash common.Hash,
	winnerOnBunker common.Address,
	brokenHubBlock uint64,
) common.Hash {
	packed, err := killLeafArgs.Pack(
		"BUNKER_KILL_LEAF_V1",
		targetKind,
		targetID,
		pinnedVerifierCodeHash,
		winnerOnBunker,
		brokenHubBlock,
	)
	if err != nil {
		panic(err)
	}
	return crypto.Keccak256Hash(packed)
}

// PayoutRedirectDigest computes keccak256(abi.encode("BUNKER_PAYOUT_REDIRECT_V1", originChainID, escrowContract, escrowID, winnerOnBunker, payoutRecipient)),
// matching BunkerBountyEscrow.computeRedirectDigest.
func PayoutRedirectDigest(
	originChainID uint64,
	escrowContract common.Address,
	escrowID *big.Int,
	winnerOnBunker common.Address,
	payoutRecipient common.Address,
) common.Hash {
	id := escrowID
	if id == nil {
		id = new(big.Int)
	}
	packed, err := redirectDigestArgs.Pack(
		"BUNKER_PAYOUT_REDIRECT_V1",
		originChainID,
		escrowContract,
		id,
		winnerOnBunker,
		payoutRecipient,
	)
	if err != nil {
		panic(err)
	}
	return crypto.Keccak256Hash(packed)
}

// PayoutRedirectPersonalSignHash wraps redirectDigest in EIP-191 "\x19Ethereum Signed Message:\n32".
func PayoutRedirectPersonalSignHash(redirectDigest common.Hash) common.Hash {
	return crypto.Keccak256Hash([]byte("\x19Ethereum Signed Message:\n32"), redirectDigest.Bytes())
}

func sortedPairHash(a, b common.Hash) common.Hash {
	if bytes.Compare(a[:], b[:]) <= 0 {
		return crypto.Keccak256Hash(a[:], b[:])
	}
	return crypto.Keccak256Hash(b[:], a[:])
}

func canonicalSortedUniqueLeaves(leaves []common.Hash) []common.Hash {
	if len(leaves) == 0 {
		return nil
	}
	cp := make([]common.Hash, len(leaves))
	copy(cp, leaves)
	sort.Slice(cp, func(i, j int) bool {
		return bytes.Compare(cp[i][:], cp[j][:]) < 0
	})
	out := cp[:0]
	for i, h := range cp {
		if i == 0 || h != cp[i-1] {
			out = append(out, h)
		}
	}
	return out
}

// ComputeSortedPairMerkleRoot builds a deterministic sorted-leaf, sorted-pair
// binary Merkle root compatible with BunkerBountyEscrow._verifySortedPairMerkleProof.
func ComputeSortedPairMerkleRoot(leaves []common.Hash) common.Hash {
	layer := canonicalSortedUniqueLeaves(leaves)
	if len(layer) == 0 {
		return common.Hash{}
	}
	for len(layer) > 1 {
		next := make([]common.Hash, 0, (len(layer)+1)/2)
		for i := 0; i < len(layer); i += 2 {
			if i+1 < len(layer) {
				next = append(next, sortedPairHash(layer[i], layer[i+1]))
			} else {
				next = append(next, layer[i])
			}
		}
		layer = next
	}
	return layer[0]
}

// ComputeSortedPairMerkleProof returns the sorted-pair Merkle proof for targetLeaf
// inside the canonical sorted-leaf tree built from leaves.
func ComputeSortedPairMerkleProof(leaves []common.Hash, targetLeaf common.Hash) ([]common.Hash, bool) {
	layer := canonicalSortedUniqueLeaves(leaves)
	idx := -1
	for i, h := range layer {
		if h == targetLeaf {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, false
	}
	var proof []common.Hash
	for len(layer) > 1 {
		if idx%2 == 0 {
			if idx+1 < len(layer) {
				proof = append(proof, layer[idx+1])
			}
		} else {
			proof = append(proof, layer[idx-1])
		}
		next := make([]common.Hash, 0, (len(layer)+1)/2)
		for i := 0; i < len(layer); i += 2 {
			if i+1 < len(layer) {
				next = append(next, sortedPairHash(layer[i], layer[i+1]))
			} else {
				next = append(next, layer[i])
			}
		}
		layer = next
		idx /= 2
	}
	return proof, true
}

// VerifySortedPairMerkleProof verifies a sorted-pair Merkle inclusion proof,
// matching BunkerBountyEscrow._verifySortedPairMerkleProof.
func VerifySortedPairMerkleProof(leaf common.Hash, proof []common.Hash, root common.Hash) bool {
	cur := leaf
	for _, sib := range proof {
		cur = sortedPairHash(cur, sib)
	}
	return cur == root
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package bunkernet

import (
	"crypto/sha256"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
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

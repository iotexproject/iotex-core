// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package pqkey

import (
	"encoding/binary"
	"encoding/hex"

	"github.com/ethereum/go-ethereum/crypto"
)

// iipsRefCommit is the iotexproject/iips commit against which the formulas
// below were checked.
const iipsRefCommit = "532d341"

// PubKeyKeccak returns keccak256(pk) as hex. This is the IIP-66 authKeyHash of
// a canonical public key and the "keccak256(pubkey)" of issue #5122.
func PubKeyKeccak(pk []byte) string {
	return hex.EncodeToString(crypto.Keccak256(pk))
}

// KeyHash returns the IIP-64 keyHash(id, pk) = keccak256(uint16_be(id) ||
// keccak256(pk)) as hex.
func KeyHash(algID uint16, pk []byte) string {
	buf := binary.BigEndian.AppendUint16(nil, algID)
	buf = append(buf, crypto.Keccak256(pk)...)
	return hex.EncodeToString(crypto.Keccak256(buf))
}

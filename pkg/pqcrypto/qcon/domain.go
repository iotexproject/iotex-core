// Copyright (c) 2026 IoTeX Foundation
// Licensed under the Apache License, Version 2.0.

// Package qcon implements the canonical IIP-66 consensus primitives.
package qcon

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
)

const (
	MainnetNativeChainID   uint32 = 1
	TestnetNativeChainID   uint32 = 2
	BunkerNetNativeChainID uint32 = 3
	ContextSubtreeCert            = "IoTeX-PQ-Subtree-Cert-v1"
	ContextEpochFinal             = "IoTeX-PQ-Epoch-Final-v1"
	ContextPeerCert               = "IoTeX-PQ-Peer-Cert-v1"
	MainnetGenesisHashHex         = "b337983730981c2d50f114eed5da9dd20b83c8c5e130beefdb3001dc858cfe8b"
	TestnetGenesisHashHex         = "5e31a9f95ca4de82bd6f5ed9b465c6474bba27f1c5d31747393a555ce1f41607"
)

var ErrInvalid = errors.New("qcon: invalid canonical input")

func MainnetGenesisHash() [32]byte  { return genesisHash(MainnetGenesisHashHex) }
func TestnetGenesisHash() [32]byte  { return genesisHash(TestnetGenesisHashHex) }
func genesisHash(s string) [32]byte { b, _ := hex.DecodeString(s); return [32]byte(b) }
func QConDomain(nativeChainID uint32, genesisHash [32]byte) [32]byte {
	b := binary.BigEndian.AppendUint32([]byte("IoTeX-PQ-Consensus-Domain-v1"), nativeChainID)
	return sha256.Sum256(append(b, genesisHash[:]...))
}
func blob(b, v []byte) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(len(v)))
	return append(b, v...)
}

// Copyright (c) 2026 IoTeX Foundation
// Licensed under the Apache License, Version 2.0.

package qcon

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/xmss"
)

const KeystoreVersion uint32 = 1

// Keystore is the on-disk JSON representation of a validator's IIP-66 consensus keys.
type Keystore struct {
	Version             uint32 `json:"version"`
	CandidateID         string `json:"candidateId"`
	SubtreeCert         string `json:"subtreeCert"`
	XMSSSeed            string `json:"xmssSeed"`
	ConsensusSubRootSK  string `json:"consensusSubRootSk,omitempty"`
	InitialResumeHeight uint64 `json:"initialResumeHeight,omitempty"`
}

// LoadedKeystore holds validated, ready-to-use IIP-66 validator consensus signers.
type LoadedKeystore struct {
	CandidateID         [20]byte
	Certificate         *SubtreeCert
	Signer              *xmss.RAMTreeSigner
	ConsensusSubRootKey *signer.PrivateKey
	InitialResumeHeight uint64
}

func decodeHex(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
	return hex.DecodeString(s)
}

// ParseKeystore decodes and validates a JSON Keystore, deriving the XMSS tree in RAM.
func ParseKeystore(data []byte) (*LoadedKeystore, error) {
	var ks Keystore
	if err := json.Unmarshal(data, &ks); err != nil {
		return nil, err
	}
	if ks.Version != KeystoreVersion {
		return nil, ErrInvalid
	}
	candBytes, err := decodeHex(ks.CandidateID)
	if err != nil || len(candBytes) != 20 {
		return nil, ErrInvalid
	}
	var candID [20]byte
	copy(candID[:], candBytes)

	certBytes, err := decodeHex(ks.SubtreeCert)
	if err != nil {
		return nil, ErrInvalid
	}
	cert, err := ParseSubtreeCert(certBytes)
	if err != nil {
		return nil, err
	}
	if cert.CandidateID != candID {
		return nil, ErrInvalid
	}

	seed, err := decodeHex(ks.XMSSSeed)
	if err != nil {
		return nil, ErrInvalid
	}
	defer clear(seed)
	if len(seed) != 3*xmss.N {
		return nil, ErrInvalid
	}
	xmssSigner, err := xmss.GenerateTreeParallel(seed[:xmss.N], seed[xmss.N:2*xmss.N], seed[2*xmss.N:], 16, 0)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(xmssSigner.PublicKeyBytes(), cert.XMSSPubKey[:]) {
		xmssSigner.Close()
		return nil, ErrInvalid
	}

	var subRootKey *signer.PrivateKey
	if strings.TrimSpace(ks.ConsensusSubRootSK) != "" {
		subSeed, err := decodeHex(ks.ConsensusSubRootSK)
		if err != nil {
			xmssSigner.Close()
			return nil, ErrInvalid
		}
		defer clear(subSeed)
		subRootKey, err = signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, subSeed)
		if err != nil {
			xmssSigner.Close()
			return nil, err
		}
	}

	return &LoadedKeystore{
		CandidateID:         candID,
		Certificate:         cert,
		Signer:              xmssSigner,
		ConsensusSubRootKey: subRootKey,
		InitialResumeHeight: ks.InitialResumeHeight,
	}, nil
}

// LoadKeystoreFile reads and parses a Keystore JSON file from disk.
func LoadKeystoreFile(path string) (*LoadedKeystore, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	defer clear(data)
	return ParseKeystore(data)
}

// SaveKeystoreFile writes a Keystore JSON file to disk with owner-only permissions.
func SaveKeystoreFile(path string, ks Keystore) error {
	if ks.Version == 0 {
		ks.Version = KeystoreVersion
	}
	data, err := json.MarshalIndent(ks, "", "  ")
	if err != nil {
		return err
	}
	defer clear(data)
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".qcon-keystore-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

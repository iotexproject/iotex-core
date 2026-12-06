// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

// Package candguard provides client-side key generation, XMSS subtree bundling,
// offline/online request preparation, and SLH-DSA signing for IIP-66 candidate
// guard operations.
package candguard

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/iotexproject/iotex-address/address"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
)

const (
	// KeyRoleRoot identifies a cold root SLH-DSA-SHA2-192s key.
	KeyRoleRoot = "root"
	// KeyRoleSubRoot identifies a cold consensus-subroot SLH-DSA-SHA2-192s key.
	KeyRoleSubRoot = "subroot"

	keyFileVersion = 1
)

// KeyFile is the JSON representation of a cold SLH-DSA-SHA2-192s secret key file.
type KeyFile struct {
	Version   int    `json:"version"`
	Role      string `json:"role"`
	AlgID     uint32 `json:"algID"`
	AlgName   string `json:"algName"`
	PublicKey string `json:"publicKey"`
	SeedHex   string `json:"seedHex"`
}

// KeygenMetadata summarizes the generated operator root + consensus-subroot keypairs.
type KeygenMetadata struct {
	Version          int    `json:"version"`
	AlgID            uint32 `json:"algID"`
	AlgName          string `json:"algName"`
	RootPublicKey    string `json:"rootPublicKey"`
	SubRootPublicKey string `json:"subRootPublicKey"`
	RootKeyFile      string `json:"rootKeyFile"`
	RootPubFile      string `json:"rootPubFile"`
	SubRootKeyFile   string `json:"subRootKeyFile"`
	SubRootPubFile   string `json:"subRootPubFile"`
}

// WriteFileAtomic writes data to path via a temp file in the same directory
// with explicit permissions so secret files are never exposed with default umask.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	clean := filepath.Clean(path)
	dir := filepath.Dir(clean)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-candguard-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, clean); err != nil {
		return err
	}
	if err := os.Chmod(clean, perm); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// GenerateKeypair creates a fresh random SLH-DSA-SHA2-192s keypair.
func GenerateKeypair(role string) (*signer.PrivateKey, *KeyFile, error) {
	if role != KeyRoleRoot && role != KeyRoleSubRoot {
		return nil, nil, fmt.Errorf("invalid key role %q", role)
	}
	seedSize := signer.SeedSize(pqcrypto.AlgSLHDSA192s)
	seeds := make([]byte, seedSize)
	defer clear(seeds)
	if _, err := io.ReadFull(rand.Reader, seeds); err != nil {
		return nil, nil, err
	}
	sk, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, seeds)
	if err != nil {
		return nil, nil, err
	}
	kf := &KeyFile{
		Version:   keyFileVersion,
		Role:      role,
		AlgID:     uint32(pqcrypto.AlgSLHDSA192s),
		AlgName:   pqcrypto.AlgSLHDSA192s.String(),
		PublicKey: hex.EncodeToString(sk.PublicKey().Bytes()),
		SeedHex:   hex.EncodeToString(seeds),
	}
	return sk, kf, nil
}

// GenerateOperatorKeys creates cold root and consensus-subroot SLH-DSA-SHA2-192s
// keypairs in outDir with 0600 file permissions.
func GenerateOperatorKeys(outDir string, force bool) (*KeygenMetadata, error) {
	if outDir == "" {
		return nil, errors.New("output directory is required")
	}
	cleanDir := filepath.Clean(outDir)
	if err := os.MkdirAll(cleanDir, 0o700); err != nil {
		return nil, err
	}
	rootSKPath := filepath.Join(cleanDir, "root.sk")
	rootPKPath := filepath.Join(cleanDir, "root.pk")
	subSKPath := filepath.Join(cleanDir, "subroot.sk")
	subPKPath := filepath.Join(cleanDir, "subroot.pk")
	metaPath := filepath.Join(cleanDir, "keygen-meta.json")

	if !force {
		for _, p := range []string{rootSKPath, rootPKPath, subSKPath, subPKPath} {
			if _, err := os.Stat(p); err == nil {
				return nil, fmt.Errorf("refusing to overwrite existing key file %s (pass --force to overwrite)", p)
			}
		}
	}

	rootSK, rootKF, err := GenerateKeypair(KeyRoleRoot)
	if err != nil {
		return nil, err
	}
	subSK, subKF, err := GenerateKeypair(KeyRoleSubRoot)
	if err != nil {
		return nil, err
	}
	if rootSK.PublicKey().Equal(subSK.PublicKey()) {
		return nil, errors.New("generated identical root and subroot keys")
	}

	rootJSON, err := json.MarshalIndent(rootKF, "", "  ")
	if err != nil {
		return nil, err
	}
	subJSON, err := json.MarshalIndent(subKF, "", "  ")
	if err != nil {
		return nil, err
	}

	if err := WriteFileAtomic(rootSKPath, append(rootJSON, '\n'), 0o600); err != nil {
		return nil, err
	}
	if err := WriteFileAtomic(rootPKPath, []byte(rootKF.PublicKey+"\n"), 0o600); err != nil {
		return nil, err
	}
	if err := WriteFileAtomic(subSKPath, append(subJSON, '\n'), 0o600); err != nil {
		return nil, err
	}
	if err := WriteFileAtomic(subPKPath, []byte(subKF.PublicKey+"\n"), 0o600); err != nil {
		return nil, err
	}

	meta := &KeygenMetadata{
		Version:          keyFileVersion,
		AlgID:            uint32(pqcrypto.AlgSLHDSA192s),
		AlgName:          pqcrypto.AlgSLHDSA192s.String(),
		RootPublicKey:    rootKF.PublicKey,
		SubRootPublicKey: subKF.PublicKey,
		RootKeyFile:      rootSKPath,
		RootPubFile:      rootPKPath,
		SubRootKeyFile:   subSKPath,
		SubRootPubFile:   subPKPath,
	}
	metaJSON, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := WriteFileAtomic(metaPath, append(metaJSON, '\n'), 0o600); err != nil {
		return nil, err
	}
	return meta, nil
}

// LoadPrivateKey loads a cold SLH-DSA-SHA2-192s secret key file.
func LoadPrivateKey(path string) (*signer.PrivateKey, *KeyFile, error) {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, nil, err
	}
	defer clear(raw)

	var kf KeyFile
	if err := json.Unmarshal(raw, &kf); err != nil {
		return nil, nil, fmt.Errorf("invalid key file %s: %w", path, err)
	}
	if kf.AlgID != uint32(pqcrypto.AlgSLHDSA192s) {
		return nil, nil, fmt.Errorf("unsupported algID %d in %s", kf.AlgID, path)
	}
	seedHex := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(kf.SeedHex), "0x"), "0X")
	seeds, err := hex.DecodeString(seedHex)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid seedHex in %s: %w", path, err)
	}
	defer clear(seeds)
	sk, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, seeds)
	if err != nil {
		return nil, nil, err
	}
	if kf.PublicKey != "" {
		wantPK, err := hex.DecodeString(strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(kf.PublicKey), "0x"), "0X"))
		if err != nil {
			return nil, nil, fmt.Errorf("invalid publicKey in %s: %w", path, err)
		}
		parsedWant, err := pqcrypto.ParsePublicKey(pqcrypto.AlgSLHDSA192s, wantPK)
		if err != nil || !sk.PublicKey().Equal(parsedWant) {
			return nil, nil, fmt.Errorf("public key mismatch in %s", path)
		}
	}
	return sk, &kf, nil
}

// LoadPublicKey parses a hex public key string or reads a .pk / .sk file.
func LoadPublicKey(hexOrPath string) (*pqcrypto.PublicKey, error) {
	trimmed := strings.TrimSpace(hexOrPath)
	if trimmed == "" {
		return nil, errors.New("public key is empty")
	}
	if data, err := os.ReadFile(filepath.Clean(trimmed)); err == nil {
		var kf KeyFile
		if json.Unmarshal(data, &kf) == nil && kf.PublicKey != "" {
			trimmed = strings.TrimSpace(kf.PublicKey)
		} else {
			trimmed = strings.TrimSpace(string(data))
		}
		clear(data)
	}
	trimmed = strings.TrimPrefix(strings.TrimPrefix(trimmed, "0x"), "0X")
	raw, err := hex.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid SLH-DSA public key hex: %w", err)
	}
	return pqcrypto.ParsePublicKey(pqcrypto.AlgSLHDSA192s, raw)
}

// ParseCandidateID parses an io1... Bech32 address or 0x.../hex 20-byte address.
func ParseCandidateID(s string) ([20]byte, address.Address, error) {
	var id [20]byte
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return id, nil, errors.New("candidate ID is empty")
	}
	if strings.HasPrefix(trimmed, "io1") {
		addr, err := address.FromString(trimmed)
		if err != nil {
			return id, nil, err
		}
		copy(id[:], addr.Bytes())
		return id, addr, nil
	}
	hexStr := strings.TrimPrefix(strings.TrimPrefix(trimmed, "0x"), "0X")
	raw, err := hex.DecodeString(hexStr)
	if err != nil || len(raw) != 20 {
		return id, nil, fmt.Errorf("invalid candidate ID %q: expected io1... or 20-byte hex", s)
	}
	addr, err := address.FromBytes(raw)
	if err != nil {
		return id, nil, err
	}
	copy(id[:], raw)
	return id, addr, nil
}

// ParseHash32 parses a 32-byte hex hash (with optional 0x prefix).
func ParseHash32(s string) ([32]byte, error) {
	var h [32]byte
	hexStr := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s), "0x"), "0X")
	raw, err := hex.DecodeString(hexStr)
	if err != nil || len(raw) != 32 {
		return h, fmt.Errorf("invalid 32-byte hash %q", s)
	}
	copy(h[:], raw)
	return h, nil
}

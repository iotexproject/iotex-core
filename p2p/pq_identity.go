// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/pkg/errors"

	"github.com/iotexproject/go-p2p"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
)

const (
	// PQExporterAuthContext is the domain-separation context used when signing
	// and verifying RFC 9266 TLS-Exporter channel bindings with SLH-DSA-SHA2-192s.
	PQExporterAuthContext = "IoTeX-P2P-Exporter-Auth-v1"

	pqExporterBindingLen   = 32
	pqAuthHandshakeTimeout = 15 * time.Second
)

func newPQPeerIdentityConfig(sk *signer.PrivateKey) (p2p.PQPeerIdentityConfig, error) {
	if sk == nil || sk.PublicKey() == nil {
		return p2p.PQPeerIdentityConfig{}, errors.New("pq-identity: private key must not be nil")
	}
	pub := sk.PublicKey()
	if pub.Alg() != pqcrypto.AlgSLHDSA192s {
		return p2p.PQPeerIdentityConfig{}, fmt.Errorf("pq-identity: unsupported algorithm %s", pub.Alg())
	}
	ctxBytes := []byte(PQExporterAuthContext)
	return p2p.PQPeerIdentityConfig{
		AlgID:  uint32(pqcrypto.AlgSLHDSA192s),
		PubKey: pub.Bytes(),
		Sign: func(msg []byte) ([]byte, error) {
			if len(msg) != pqExporterBindingLen {
				return nil, fmt.Errorf("pq-identity: unexpected channel binding length %d", len(msg))
			}
			sig, err := sk.Sign(ctxBytes, msg)
			if err != nil {
				return nil, err
			}
			if !pub.Verify(ctxBytes, msg, sig) {
				return nil, errors.New("pq-identity: self-verification of channel-binding signature failed")
			}
			return sig, nil
		},
		Verify:           verifyPQPeerExporterSig,
		HandshakeTimeout: pqAuthHandshakeTimeout,
	}, nil
}

func verifyPQPeerExporterSig(peerID peer.ID, algID uint32, pubKey, msg, sig []byte) error {
	if peerID == "" {
		return errors.New("pq-identity: empty peer ID")
	}
	if pqcrypto.AlgID(algID) != pqcrypto.AlgSLHDSA192s {
		return fmt.Errorf("pq-identity: unsupported peer algorithm %s", pqcrypto.AlgID(algID))
	}
	if len(msg) != pqExporterBindingLen {
		return fmt.Errorf("pq-identity: unexpected channel binding length %d", len(msg))
	}
	pk, err := pqcrypto.ParsePublicKey(pqcrypto.AlgSLHDSA192s, pubKey)
	if err != nil {
		return fmt.Errorf("pq-identity: invalid peer public key: %w", err)
	}
	if !pk.Verify([]byte(PQExporterAuthContext), msg, sig) {
		return errors.New("pq-identity: invalid SLH-DSA channel-binding signature")
	}
	return nil
}

// loadOrGeneratePQIdentityKey loads an SLH-DSA-SHA2-192s identity key from path
// (raw 72-byte seed or hex-encoded seed). If path does not exist, it generates
// fresh independent CSPRNG seeds (never derived from classical keys) and
// persists them to path with 0600 permissions.
func loadOrGeneratePQIdentityKey(path string) (*signer.PrivateKey, error) {
	if path == "" {
		return nil, errors.New("pq-identity: key file path must not be empty")
	}
	cleanPath := filepath.Clean(path)
	sk, err := readPQIdentityKeyFile(cleanPath)
	if err == nil {
		return sk, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	seeds, err := generatePQIdentitySeeds()
	if err != nil {
		return nil, err
	}
	defer clear(seeds)

	sk, err = signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, seeds)
	if err != nil {
		return nil, err
	}
	created, err := writePQIdentitySeedFile(cleanPath, seeds)
	if err != nil {
		return nil, err
	}
	if !created {
		return readPQIdentityKeyFile(cleanPath)
	}
	return sk, nil
}

func readPQIdentityKeyFile(cleanPath string) (*signer.PrivateKey, error) {
	data, err := os.ReadFile(cleanPath)
	if err != nil {
		return nil, err
	}
	defer clear(data)

	seeds, err := decodePQIdentitySeed(data)
	if err != nil {
		return nil, fmt.Errorf("pq-identity: invalid key file %q: %w", cleanPath, err)
	}
	defer clear(seeds)

	return signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, seeds)
}

func decodePQIdentitySeed(data []byte) ([]byte, error) {
	seedLen := signer.SeedSize(pqcrypto.AlgSLHDSA192s)
	if len(data) == seedLen {
		seeds := make([]byte, seedLen)
		copy(seeds, data)
		return seeds, nil
	}
	trimmed := strings.TrimSpace(string(data))
	trimmed = strings.TrimPrefix(trimmed, "0x")
	trimmed = strings.TrimPrefix(trimmed, "0X")
	if len(trimmed) != hex.EncodedLen(seedLen) {
		return nil, fmt.Errorf("expected %d raw bytes or %d hex chars, got %d bytes", seedLen, hex.EncodedLen(seedLen), len(data))
	}
	seeds, err := hex.DecodeString(trimmed)
	if err != nil {
		return nil, err
	}
	if len(seeds) != seedLen {
		clear(seeds)
		return nil, fmt.Errorf("decoded seed length %d != %d", len(seeds), seedLen)
	}
	return seeds, nil
}

func generatePQIdentitySeeds() ([]byte, error) {
	seeds := make([]byte, signer.SeedSize(pqcrypto.AlgSLHDSA192s))
	if _, err := rand.Read(seeds); err != nil {
		return nil, fmt.Errorf("pq-identity: failed to generate random seeds: %w", err)
	}
	return seeds, nil
}

func writePQIdentitySeedFile(cleanPath string, seeds []byte) (bool, error) {
	dir := filepath.Dir(cleanPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, fmt.Errorf("pq-identity: create key directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".pqkey-*.tmp")
	if err != nil {
		return false, fmt.Errorf("pq-identity: create temp key file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = os.Remove(tmpPath)
	}()

	encoded := make([]byte, hex.EncodedLen(len(seeds))+1)
	hex.Encode(encoded, seeds)
	encoded[len(encoded)-1] = '\n'
	defer clear(encoded)

	if err = writeAllBytes(tmp, encoded); err != nil {
		_ = tmp.Close()
		return false, fmt.Errorf("pq-identity: write temp key file: %w", err)
	}
	if err = tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return false, fmt.Errorf("pq-identity: chmod temp key file: %w", err)
	}
	if err = tmp.Sync(); err != nil {
		_ = tmp.Close()
		return false, fmt.Errorf("pq-identity: sync temp key file: %w", err)
	}
	if err = tmp.Close(); err != nil {
		return false, fmt.Errorf("pq-identity: close temp key file: %w", err)
	}

	if err = os.Link(tmpPath, cleanPath); err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return false, fmt.Errorf("pq-identity: publish key file: %w", err)
	}
	if err = syncDir(dir); err != nil {
		return false, fmt.Errorf("pq-identity: sync key directory: %w", err)
	}
	return true, nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func writeAllBytes(f *os.File, data []byte) error {
	for len(data) > 0 {
		n, err := f.Write(data)
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

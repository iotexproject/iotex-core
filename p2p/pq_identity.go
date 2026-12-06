// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package p2p

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	defaultMaxTOFUPeers    = 4096
)

func newPQPeerIdentityConfig(sk *signer.PrivateKey) (p2p.PQPeerIdentityConfig, error) {
	return newPQPeerIdentityConfigWithVerifier(sk, verifyPQPeerExporterSig)
}

func newPQPeerIdentityConfigWithVerifier(
	sk *signer.PrivateKey,
	verify func(peer.ID, uint32, []byte, []byte, []byte) error,
) (p2p.PQPeerIdentityConfig, error) {
	if sk == nil || sk.PublicKey() == nil {
		return p2p.PQPeerIdentityConfig{}, errors.New("pq-identity: private key must not be nil")
	}
	pub := sk.PublicKey()
	if pub.Alg() != pqcrypto.AlgSLHDSA192s {
		return p2p.PQPeerIdentityConfig{}, fmt.Errorf("pq-identity: unsupported algorithm %s", pub.Alg())
	}
	if verify == nil {
		verify = verifyPQPeerExporterSig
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
		Verify:           verify,
		HandshakeTimeout: pqAuthHandshakeTimeout,
	}, nil
}

type pqPeerVerifier struct {
	mu             sync.RWMutex
	persistMu      sync.Mutex
	staticPins     map[peer.ID][32]byte
	strictPins     bool
	knownPeersFile string
	knownPeers     map[peer.ID][32]byte
	maxTOFUPeers   int
}

func pqKeyFingerprint(algID uint32, pubKey []byte) [32]byte {
	h := sha256.New()
	var tag [4]byte
	binary.BigEndian.PutUint32(tag[:], algID)
	_, _ = h.Write(tag[:])
	_, _ = h.Write(pubKey)
	var fp [32]byte
	copy(fp[:], h.Sum(nil))
	return fp
}

func parsePinnedPQKey(raw string) ([32]byte, error) {
	var out [32]byte
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.TrimPrefix(trimmed, "0x")
	trimmed = strings.TrimPrefix(trimmed, "0X")
	decoded, err := hex.DecodeString(trimmed)
	if err != nil {
		return out, fmt.Errorf("invalid hex pin: %w", err)
	}
	switch len(decoded) {
	case 32:
		copy(out[:], decoded)
		return out, nil
	case pqcrypto.AlgSLHDSA192s.PublicKeySize():
		if _, err := pqcrypto.ParsePublicKey(pqcrypto.AlgSLHDSA192s, decoded); err != nil {
			return out, fmt.Errorf("invalid SLH-DSA public key pin: %w", err)
		}
		return pqKeyFingerprint(uint32(pqcrypto.AlgSLHDSA192s), decoded), nil
	default:
		return out, fmt.Errorf("expected 32-byte fingerprint or %d-byte public key, got %d bytes", pqcrypto.AlgSLHDSA192s.PublicKeySize(), len(decoded))
	}
}

func newPQPeerVerifier(staticPins map[string]string, strict bool, knownPeersFile string) (*pqPeerVerifier, error) {
	v := &pqPeerVerifier{
		staticPins:   make(map[peer.ID][32]byte, len(staticPins)),
		strictPins:   strict,
		knownPeers:   make(map[peer.ID][32]byte),
		maxTOFUPeers: defaultMaxTOFUPeers,
	}
	for k, val := range staticPins {
		pid, err := peer.Decode(strings.TrimSpace(k))
		if err != nil {
			return nil, fmt.Errorf("pq-identity: invalid peer ID %q in trustedPQPeers: %w", k, err)
		}
		fp, err := parsePinnedPQKey(val)
		if err != nil {
			return nil, fmt.Errorf("pq-identity: invalid pin for peer %s: %w", pid, err)
		}
		v.staticPins[pid] = fp
	}
	if knownPeersFile != "" {
		v.knownPeersFile = filepath.Clean(knownPeersFile)
		if err := v.loadKnownPeers(); err != nil {
			return nil, err
		}
	}
	return v, nil
}

func (v *pqPeerVerifier) loadKnownPeers() error {
	data, err := os.ReadFile(v.knownPeersFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("pq-identity: read known peers file %q: %w", v.knownPeersFile, err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil
	}
	rawMap := make(map[string]string)
	if err := json.Unmarshal(data, &rawMap); err != nil {
		return fmt.Errorf("pq-identity: parse known peers file %q: %w", v.knownPeersFile, err)
	}
	for pidStr, fpHex := range rawMap {
		pid, err := peer.Decode(strings.TrimSpace(pidStr))
		if err != nil {
			return fmt.Errorf("pq-identity: invalid peer ID %q in known peers file: %w", pidStr, err)
		}
		b, err := hex.DecodeString(strings.TrimSpace(fpHex))
		if err != nil || len(b) != 32 {
			return fmt.Errorf("pq-identity: invalid fingerprint for peer %s in known peers file", pid)
		}
		var fp [32]byte
		copy(fp[:], b)
		v.knownPeers[pid] = fp
	}
	return nil
}

func (v *pqPeerVerifier) persistKnownPeers() error {
	if v.knownPeersFile == "" {
		return nil
	}
	v.persistMu.Lock()
	defer v.persistMu.Unlock()

	v.mu.RLock()
	rawMap := make(map[string]string, len(v.knownPeers))
	for pid, fp := range v.knownPeers {
		rawMap[pid.String()] = hex.EncodeToString(fp[:])
	}
	v.mu.RUnlock()

	encoded, err := json.MarshalIndent(rawMap, "", "  ")
	if err != nil {
		return fmt.Errorf("pq-identity: encode known peers: %w", err)
	}
	encoded = append(encoded, '\n')

	dir := filepath.Dir(v.knownPeersFile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("pq-identity: create known peers directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".pqpeers-*.tmp")
	if err != nil {
		return fmt.Errorf("pq-identity: create temp known peers file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = os.Remove(tmpPath)
	}()

	if err = writeAllBytes(tmp, encoded); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("pq-identity: write temp known peers file: %w", err)
	}
	if err = tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("pq-identity: chmod temp known peers file: %w", err)
	}
	if err = tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("pq-identity: sync temp known peers file: %w", err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("pq-identity: close temp known peers file: %w", err)
	}
	if err = os.Rename(tmpPath, v.knownPeersFile); err != nil {
		return fmt.Errorf("pq-identity: replace known peers file: %w", err)
	}
	return syncDir(dir)
}

func (v *pqPeerVerifier) verify(peerID peer.ID, algID uint32, pubKey, msg, sig []byte) error {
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
	fp := pqKeyFingerprint(algID, pubKey)

	v.mu.RLock()
	staticPin, hasStatic := v.staticPins[peerID]
	tofuPin, hasTOFU := v.knownPeers[peerID]
	v.mu.RUnlock()

	if hasStatic && fp != staticPin {
		return fmt.Errorf("pq-identity: peer %s SLH-DSA key does not match configured pin", peerID)
	}
	if !hasStatic && v.strictPins {
		return fmt.Errorf("pq-identity: peer %s is not in trusted PQ peer allowlist", peerID)
	}
	if hasTOFU && fp != tofuPin {
		return fmt.Errorf("pq-identity: peer %s presented conflicting SLH-DSA key (pinned key mismatch)", peerID)
	}

	if !pk.Verify([]byte(PQExporterAuthContext), msg, sig) {
		return errors.New("pq-identity: invalid SLH-DSA channel-binding signature")
	}

	if !hasTOFU && !hasStatic {
		v.mu.Lock()
		if existing, exists := v.knownPeers[peerID]; exists {
			v.mu.Unlock()
			if existing != fp {
				return fmt.Errorf("pq-identity: peer %s presented conflicting SLH-DSA key", peerID)
			}
			return nil
		}
		if v.maxTOFUPeers <= 0 || len(v.knownPeers) >= v.maxTOFUPeers {
			// Bound TOFU disk/memory growth while preserving all previously pinned peers.
			v.mu.Unlock()
			return nil
		}
		v.knownPeers[peerID] = fp
		v.mu.Unlock()

		if err := v.persistKnownPeers(); err != nil {
			v.mu.Lock()
			if cur, ok := v.knownPeers[peerID]; ok && cur == fp {
				delete(v.knownPeers, peerID)
			}
			v.mu.Unlock()
			return err
		}
	}
	return nil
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

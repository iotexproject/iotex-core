// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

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

	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/xmss"
)

// ValidatorQConBundle is the self-contained validator consensus subtree bundle
// written with 0600 permissions for iotex-server and publish-cert.
type ValidatorQConBundle struct {
	CandidateID   string `json:"candidateId"`
	Generation    uint64 `json:"generation"`
	SubtreeSeq    uint64 `json:"subtreeSeq"`
	StartEpoch    uint64 `json:"startEpoch"`
	ExpiresEpoch  uint64 `json:"expiresEpoch"`
	ChainID       uint32 `json:"chainId"`
	GenesisHash   string `json:"genesisHash"`
	CertID        string `json:"certId"`
	CertHex       string `json:"certHex"`
	XMSSSeedHex   string `json:"xmssSeedHex"`
	XMSSPubKeyHex string `json:"xmssPubKeyHex"`
}

// SubtreeGenParams configures XMSS-SHA2_16_192 subtree generation and SubtreeCert signing.
type SubtreeGenParams struct {
	CandidateID  [20]byte
	SubRootKey   *signer.PrivateKey
	RootPubKey   []byte
	SignerRole   uint8 // defaults to qcon.SignerRoleSubroot (2)
	Generation   uint64
	Seq          uint64
	StartEpoch   uint64
	ExpiresEpoch uint64
	ChainID      uint32
	GenesisHash  [32]byte
	Workers      int
	TreeHeight   uint32 // defaults to 16 (XMSS-SHA2_16_192)
}

// GenerateSubtreeBundle builds an XMSS tree in parallel, signs a canonical
// SubtreeCert using SubRootKey, verifies it immediately, and returns both the
// ValidatorQConBundle and raw 16334-byte certificate bytes.
func GenerateSubtreeBundle(p SubtreeGenParams) (*ValidatorQConBundle, []byte, error) {
	if p.CandidateID == ([20]byte{}) {
		return nil, nil, errors.New("candidate ID must be non-zero")
	}
	if p.SubRootKey == nil {
		return nil, nil, errors.New("signing key is required")
	}
	if p.Generation == 0 || p.Seq == 0 {
		return nil, nil, errors.New("generation and subtree seq must be >= 1")
	}
	if p.StartEpoch > p.ExpiresEpoch || p.ExpiresEpoch-p.StartEpoch >= qcon.MaxSubtreeEpochs {
		return nil, nil, fmt.Errorf("epoch span %d..%d invalid (max %d epochs)", p.StartEpoch, p.ExpiresEpoch, qcon.MaxSubtreeEpochs)
	}
	role := p.SignerRole
	if role == 0 {
		role = qcon.SignerRoleSubroot
	}
	if role != qcon.SignerRoleRoot && role != qcon.SignerRoleSubroot {
		return nil, nil, fmt.Errorf("invalid signer role %d", role)
	}
	height := p.TreeHeight
	if height == 0 {
		height = 16
	}
	if height != 16 {
		return nil, nil, fmt.Errorf("unsupported XMSS tree height %d: IIP-66 requires 16 (XMSS-SHA2_16_192)", height)
	}

	var seeds [3 * xmss.N]byte
	defer clear(seeds[:])
	if _, err := io.ReadFull(rand.Reader, seeds[:]); err != nil {
		return nil, nil, err
	}
	tree, err := xmss.GenerateTreeParallel(seeds[:xmss.N], seeds[xmss.N:2*xmss.N], seeds[2*xmss.N:], height, p.Workers)
	if err != nil {
		return nil, nil, err
	}
	defer tree.Close()

	pkBytes := tree.PublicKeyBytes()
	if len(pkBytes) != 52 {
		return nil, nil, fmt.Errorf("unexpected XMSS public key length %d", len(pkBytes))
	}
	var cert qcon.SubtreeCert
	cert.Version = 1
	cert.SignerRole = role
	cert.SubtreeAlgID = uint32(pqcrypto.AlgXMSS16_192)
	cert.CandidateID = p.CandidateID
	cert.Generation = p.Generation
	cert.SubtreeSeq = p.Seq
	cert.StartEpoch = p.StartEpoch
	cert.EndEpoch = p.ExpiresEpoch
	copy(cert.XMSSPubKey[:], pkBytes)

	domain := candguard.QConDomain(p.ChainID, p.GenesisHash)
	issued, err := qcon.IssueSubtreeCert(domain, cert, p.SubRootKey)
	if err != nil {
		return nil, nil, err
	}
	certBytes, err := issued.MarshalBinary()
	if err != nil {
		return nil, nil, err
	}
	var rootPK, subPK []byte
	if role == qcon.SignerRoleRoot {
		rootPK = p.SubRootKey.PublicKey().Bytes()
	} else {
		rootPK = p.RootPubKey
		subPK = p.SubRootKey.PublicKey().Bytes()
	}
	if err := qcon.VerifySubtreeCert(domain, issued, rootPK, subPK, p.Generation, p.Seq, p.StartEpoch); err != nil {
		return nil, nil, fmt.Errorf("self-verification failed: %w", err)
	}
	if _, err := candguard.ParseCertificate(certBytes); err != nil {
		return nil, nil, fmt.Errorf("canonical certificate parse failed: %w", err)
	}

	candAddr, err := address.FromBytes(p.CandidateID[:])
	if err != nil {
		return nil, nil, err
	}
	certID := issued.CertID()
	bundle := &ValidatorQConBundle{
		CandidateID:   candAddr.String(),
		Generation:    p.Generation,
		SubtreeSeq:    p.Seq,
		StartEpoch:    p.StartEpoch,
		ExpiresEpoch:  p.ExpiresEpoch,
		ChainID:       p.ChainID,
		GenesisHash:   hex.EncodeToString(p.GenesisHash[:]),
		CertID:        hex.EncodeToString(certID[:]),
		CertHex:       hex.EncodeToString(certBytes),
		XMSSSeedHex:   hex.EncodeToString(seeds[:]),
		XMSSPubKeyHex: hex.EncodeToString(pkBytes),
	}
	return bundle, certBytes, nil
}

// WriteSubtreeOutputs writes the validator-qcon-bundle.json with 0600 permissions
// and the standalone subtree.cert file.
func WriteSubtreeOutputs(bundlePath, certPath string, bundle *ValidatorQConBundle, certBytes []byte) error {
	if bundle == nil || bundlePath == "" {
		return errors.New("bundle and output path are required")
	}
	rawJSON, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		return err
	}
	defer clear(rawJSON)
	if err := WriteFileAtomic(bundlePath, append(rawJSON, '\n'), 0o600); err != nil {
		return err
	}
	if certPath == "" {
		certPath = filepath.Join(filepath.Dir(filepath.Clean(bundlePath)), "subtree.cert")
	}
	return WriteFileAtomic(certPath, certBytes, 0o644)
}

// ReadValidatorBundle reads and validates a validator-qcon-bundle.json file.
func ReadValidatorBundle(path string) (*ValidatorQConBundle, error) {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	var b ValidatorQConBundle
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, err
	}
	if b.CertHex == "" {
		return nil, errors.New("bundle missing certHex")
	}
	return &b, nil
}

// LoadCertBytes loads a 16334-byte SubtreeCert from raw file, hex file, or hex string.
func LoadCertBytes(pathOrHex string) ([]byte, error) {
	trimmed := strings.TrimSpace(pathOrHex)
	if trimmed == "" {
		return nil, errors.New("certificate path or hex is empty")
	}
	if raw, err := os.ReadFile(filepath.Clean(trimmed)); err == nil {
		if len(raw) == candguard.SubtreeCertSize {
			if _, err := candguard.ParseCertificate(raw); err == nil {
				return raw, nil
			}
		}
		trimmed = strings.TrimSpace(string(raw))
	}
	trimmed = strings.TrimPrefix(strings.TrimPrefix(trimmed, "0x"), "0X")
	certBytes, err := hex.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid certificate hex: %w", err)
	}
	if _, err := candguard.ParseCertificate(certBytes); err != nil {
		return nil, err
	}
	return certBytes, nil
}

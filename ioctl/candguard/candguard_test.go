// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package candguard

import (
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/xmss"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestKeygenPermissionsAndReload(t *testing.T) {
	r := require.New(t)
	dir := filepath.Join(t.TempDir(), "keys")
	meta, err := GenerateOperatorKeys(dir, false)
	r.NoError(err)
	r.Equal(uint32(pqcrypto.AlgSLHDSA192s), meta.AlgID)
	r.NotEqual(meta.RootPublicKey, meta.SubRootPublicKey)

	for _, p := range []string{meta.RootKeyFile, meta.RootPubFile, meta.SubRootKeyFile, meta.SubRootPubFile} {
		info, err := os.Stat(p)
		r.NoError(err)
		r.Equal(os.FileMode(0o600), info.Mode().Perm(), p)
	}

	// Refuses to overwrite without force.
	_, err = GenerateOperatorKeys(dir, false)
	r.ErrorContains(err, "refusing to overwrite")

	rootSK, _, err := LoadPrivateKey(meta.RootKeyFile)
	r.NoError(err)
	rootPK, err := LoadPublicKey(meta.RootPubFile)
	r.NoError(err)
	r.True(rootSK.PublicKey().Equal(rootPK))

	subSK, _, err := LoadPrivateKey(meta.SubRootKeyFile)
	r.NoError(err)
	subPK, err := LoadPublicKey(meta.SubRootPublicKey)
	r.NoError(err)
	r.True(subSK.PublicKey().Equal(subPK))
}

func TestSubtreeBundleGenerationAndVerification(t *testing.T) {
	r := require.New(t)
	dir := filepath.Join(t.TempDir(), "keys")
	meta, err := GenerateOperatorKeys(dir, false)
	r.NoError(err)

	subSK, _, err := LoadPrivateKey(meta.SubRootKeyFile)
	r.NoError(err)
	rootPK, err := LoadPublicKey(meta.RootPubFile)
	r.NoError(err)

	owner := identityset.Address(1)
	var candID [20]byte
	copy(candID[:], owner.Bytes())
	genesisHash := [32]byte{0x42}

	bundle, certBytes, err := GenerateSubtreeBundle(SubtreeGenParams{
		CandidateID:  candID,
		SubRootKey:   subSK,
		RootPubKey:   rootPK.Bytes(),
		Generation:   1,
		Seq:          1,
		StartEpoch:   5,
		ExpiresEpoch: 8,
		ChainID:      1,
		GenesisHash:  genesisHash,
		TreeHeight:   16,
	})
	r.NoError(err)
	r.Equal(owner.String(), bundle.CandidateID)
	r.Equal(uint64(1), bundle.Generation)
	r.Equal(uint64(1), bundle.SubtreeSeq)
	r.Len(certBytes, candguard.SubtreeCertSize)
	r.Len(bundle.XMSSSeedHex, 3*xmss.N*2)
	r.Len(bundle.XMSSPubKeyHex, 52*2)

	bundlePath := filepath.Join(t.TempDir(), "validator-qcon-bundle.json")
	certPath := filepath.Join(filepath.Dir(bundlePath), "subtree.cert")
	r.NoError(WriteSubtreeOutputs(bundlePath, certPath, bundle, certBytes))

	info, err := os.Stat(bundlePath)
	r.NoError(err)
	r.Equal(os.FileMode(0o600), info.Mode().Perm())

	loadedBundle, err := ReadValidatorBundle(bundlePath)
	r.NoError(err)
	r.Equal(bundle.CertHex, loadedBundle.CertHex)
	r.Equal(bundle.XMSSSeedHex, loadedBundle.XMSSSeedHex)
	r.Equal(bundle.XMSSPubKeyHex, loadedBundle.XMSSPubKeyHex)

	loadedCert, err := LoadCertBytes(certPath)
	r.NoError(err)
	r.Equal(certBytes, loadedCert)

	parsedCert, err := qcon.ParseSubtreeCert(loadedCert)
	r.NoError(err)
	domain := candguard.QConDomain(1, genesisHash)
	r.NoError(qcon.VerifySubtreeCert(domain, parsedCert, rootPK.Bytes(), subSK.PublicKey().Bytes(), 1, 1, 5))

	// Invalid epoch span rejected before tree generation.
	_, _, err = GenerateSubtreeBundle(SubtreeGenParams{
		CandidateID:  candID,
		SubRootKey:   subSK,
		Generation:   1,
		Seq:          1,
		StartEpoch:   1,
		ExpiresEpoch: 9,
	})
	r.ErrorContains(err, "epoch span")
}

func TestRequestLifecycleAndOfflineRoundTrip(t *testing.T) {
	r := require.New(t)
	dir := filepath.Join(t.TempDir(), "keys")
	meta, err := GenerateOperatorKeys(dir, false)
	r.NoError(err)
	rootSK, _, err := LoadPrivateKey(meta.RootKeyFile)
	r.NoError(err)
	subSK, _, err := LoadPrivateKey(meta.SubRootKeyFile)
	r.NoError(err)

	dir2 := filepath.Join(t.TempDir(), "keys2")
	meta2, err := GenerateOperatorKeys(dir2, false)
	r.NoError(err)
	root2SK, _, err := LoadPrivateKey(meta2.RootKeyFile)
	r.NoError(err)

	owner := identityset.Address(1)
	var candID [20]byte
	copy(candID[:], owner.Bytes())
	genesisHash := [32]byte{0x11}
	anchorHash := [32]byte{0x22}

	state := &ChainState{
		ChainID:     1,
		GenesisHash: genesisHash,
		Height:      100,
		HeightHash:  anchorHash,
		CandidateID: candID,
		Owner:       owner,
		Name:        "cand1",
	}

	// 1. Bind request (unsigned -> sign -> write -> read -> verify -> build envelope).
	bindReq, err := NewBindRequest(state, rootSK.PublicKey(), subSK.PublicKey(), true)
	r.NoError(err)
	r.False(bindReq.Complete())
	r.NoError(SignRequest(bindReq, rootSK, nil, subSK))
	r.True(bindReq.Complete())

	reqPath := filepath.Join(t.TempDir(), "bind-req.json")
	r.NoError(WriteRequestFile(reqPath, bindReq))
	info, err := os.Stat(reqPath)
	r.NoError(err)
	r.Equal(os.FileMode(0o600), info.Mode().Perm())

	readBind, err := ReadRequestFile(reqPath)
	r.NoError(err)
	r.NoError(VerifyRequest(readBind))
	gas, err := readBind.BindAction().IntrinsicGas()
	r.NoError(err)
	elp, err := readBind.BuildEnvelope(1, gas, big.NewInt(1))
	r.NoError(err)
	r.IsType(&action.BindCandidateGuard{}, elp.Action())

	// 2. Now candidate is guarded; test publish-cert and rotate-root requests.
	state.Guard = &candguard.Guard{
		RootAlgID:          pqcrypto.AlgSLHDSA192s,
		RootPubKey:         rootSK.PublicKey().Bytes(),
		SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
		ConsensusSubRootPK: subSK.PublicKey().Bytes(),
		Generation:         1,
		Nonce:              0,
	}

	_, certBytes, err := GenerateSubtreeBundle(SubtreeGenParams{
		CandidateID:  candID,
		SubRootKey:   subSK,
		RootPubKey:   rootSK.PublicKey().Bytes(),
		Generation:   1,
		Seq:          1,
		StartEpoch:   1,
		ExpiresEpoch: 4,
		ChainID:      1,
		GenesisHash:  genesisHash,
		TreeHeight:   16,
	})
	r.NoError(err)

	pubReq, err := NewOpRequest(state, &candguard.GuardedCandidateOp{
		Deadline:    200,
		Op:          candguard.OpPublishSubtreeCert,
		SubtreeCert: certBytes,
	})
	r.NoError(err)
	r.NoError(SignRequest(pubReq, rootSK, nil, nil))
	r.NoError(VerifyRequest(pubReq))
	pubPath := filepath.Join(t.TempDir(), "pub-req.json")
	r.NoError(WriteRequestFile(pubPath, pubReq))
	readPub, err := ReadRequestFile(pubPath)
	r.NoError(err)
	r.NoError(VerifyRequest(readPub))
	r.Equal(hex.EncodeToString(certBytes), hex.EncodeToString(readPub.OpAction().Guard().SubtreeCert))

	// 3. RotateRoot offline workflow.
	rotReq, err := NewOpRequest(state, &candguard.GuardedCandidateOp{
		Deadline: 200,
		Op:       candguard.OpRotateRoot,
		NewRootGuard: &candguard.NewRootGuard{
			RootAlgID:  pqcrypto.AlgSLHDSA192s,
			RootPubKey: root2SK.PublicKey().Bytes(),
		},
	})
	r.NoError(err)
	r.NoError(SignRequest(rotReq, rootSK, root2SK, nil))
	r.NoError(VerifyRequest(rotReq))
	rotGas, err := rotReq.OpAction().IntrinsicGas()
	r.NoError(err)
	rotElp, err := rotReq.BuildEnvelope(2, rotGas, big.NewInt(1))
	r.NoError(err)
	r.IsType(&action.GuardedCandidateOp{}, rotElp.Action())

	// 4. Inspect summary exposes payload candidate ID and operation-specific parameters,
	// and ReadRequestFile rejects inconsistent duplicated candidateId metadata.
	rotSummary := rotReq.Summary()
	r.Contains(rotSummary, "OpRotateRoot")
	r.Contains(rotSummary, hex.EncodeToString(root2SK.PublicKey().Bytes()))

	pubSummary := readPub.Summary()
	r.Contains(pubSummary, "OpPublishSubtreeCert")
	r.Contains(pubSummary, "seq=1")
	r.Contains(pubSummary, "epochs=1..4")

	badReqPath := filepath.Join(t.TempDir(), "mismatch-req.json")
	r.NoError(WriteRequestFile(badReqPath, rotReq))
	rawJSON, err := os.ReadFile(badReqPath)
	r.NoError(err)
	var doc map[string]any
	r.NoError(json.Unmarshal(rawJSON, &doc))
	doc["candidateId"] = identityset.Address(9).String()
	tamperedJSON, err := json.MarshalIndent(doc, "", "  ")
	r.NoError(err)
	r.NoError(os.WriteFile(badReqPath, tamperedJSON, 0o600))
	_, err = ReadRequestFile(badReqPath)
	r.ErrorContains(err, "candidateId mismatch")
}

// Copyright (c) 2026 IoTeX Foundation
// Licensed under the Apache License, Version 2.0.

package qcon

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/xmss"
	"github.com/stretchr/testify/require"
)

func TestVerifyPrecommitQuorumsStageBAndC(t *testing.T) {
	f := newCommittee(t)
	doc := [32]byte{0x55}

	ens := make([]EndorsementV2, 17)
	cvs := make([]ClassicalVote, 17)
	for i := 0; i < 17; i++ {
		v := f.vote(t, i, 10, 1, MsgKindCommitVote, doc)
		ens[i] = v.Endorsement
		sig, err := f.classical[i].Sign(doc[:])
		require.NoError(t, err)
		cvs[i] = ClassicalVote{
			CandidateID:   f.c.Members[i].CandidateID,
			PubKey:        f.classical[i].PublicKey(),
			Digest:        doc[:],
			Signature:     sig,
			TimestampNano: v.Endorsement.TimestampNano,
		}
	}

	require.NoError(t, VerifyPrecommitQuorumStageC(f.domain, f.c, 10, doc, ens, 4))
	require.Error(t, VerifyPrecommitQuorumStageC(f.domain, f.c, 10, doc, ens[:16], 4))

	require.NoError(t, VerifyPrecommitQuorumStageB(f.domain, f.c, 10, doc, cvs, ens, 4))

	// State-backed committees lack ECDSAPubKey on-chain and verify via OperatorAddr binding.
	savedPub := f.c.Members[0].ECDSAPubKey
	f.c.Members[0].ECDSAPubKey = nil
	require.NoError(t, VerifyPrecommitQuorumStageB(f.domain, f.c, 10, doc, cvs, ens, 4))
	f.c.Members[0].ECDSAPubKey = savedPub

	// Mismatched timestamp between classical and PQ leg must fail Stage B.
	badCvs := append([]ClassicalVote(nil), cvs...)
	badCvs[0].TimestampNano++
	require.Error(t, VerifyPrecommitQuorumStageB(f.domain, f.c, 10, doc, badCvs, ens, 4))

	// Missing classical signature must fail Stage B.
	badCvs[0] = cvs[0]
	badCvs[0].Signature = make([]byte, 65)
	require.Error(t, VerifyPrecommitQuorumStageB(f.domain, f.c, 10, doc, badCvs, ens, 4))

	// MemberByOperator lookup.
	var op [20]byte
	copy(op[:], f.classical[3].PublicKey().Address().Bytes())
	m := f.c.MemberByOperator(op)
	require.NotNil(t, m)
	require.Equal(t, f.c.Members[3].CandidateID, m.CandidateID)
	require.Nil(t, f.c.MemberByOperator([20]byte{0xff}))
}

func TestKeystoreSaveAndLoad(t *testing.T) {
	domain := QConDomain(MainnetNativeChainID, MainnetGenesisHash())
	seed := bytes.Repeat([]byte{0x42}, 3*xmss.N)
	treeSigner, err := xmss.GenerateTreeParallel(seed[:xmss.N], seed[xmss.N:2*xmss.N], seed[2*xmss.N:], 16, 0)
	require.NoError(t, err)
	defer treeSigner.Close()

	subSeed := bytes.Repeat([]byte{0x19}, signer.SeedSize(pqcrypto.AlgSLHDSA192s))
	subKey, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, subSeed)
	require.NoError(t, err)

	candID := [20]byte{0x01, 0x02, 0x03}
	rawCert := SubtreeCert{
		Version:      1,
		SignerRole:   SignerRoleSubroot,
		SubtreeAlgID: uint32(pqcrypto.AlgXMSS16_192),
		CandidateID:  candID,
		Generation:   1,
		SubtreeSeq:   1,
		StartEpoch:   1,
		EndEpoch:     8,
	}
	copy(rawCert.XMSSPubKey[:], treeSigner.PublicKeyBytes())
	cert, err := IssueSubtreeCert(domain, rawCert, subKey)
	require.NoError(t, err)
	certBytes, err := cert.MarshalBinary()
	require.NoError(t, err)

	ksPath := filepath.Join(t.TempDir(), "qcon_validator.json")
	// Pre-create with overly permissive 0644 permissions to ensure SaveKeystoreFile narrows to 0600 on overwrite.
	require.NoError(t, os.WriteFile(ksPath, []byte("stale"), 0o644))
	require.NoError(t, os.Chmod(ksPath, 0o644))

	err = SaveKeystoreFile(ksPath, Keystore{
		CandidateID:         "0x" + hex.EncodeToString(candID[:]),
		SubtreeCert:         hex.EncodeToString(certBytes),
		XMSSSeed:            hex.EncodeToString(seed),
		ConsensusSubRootSK:  hex.EncodeToString(subSeed),
		InitialResumeHeight: 100,
	})
	require.NoError(t, err)

	info, err := os.Stat(ksPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	loaded, err := LoadKeystoreFile(ksPath)
	require.NoError(t, err)
	defer loaded.Signer.Close()
	require.Equal(t, candID, loaded.CandidateID)
	require.Equal(t, cert.CertID(), loaded.Certificate.CertID())
	require.Equal(t, uint64(100), loaded.InitialResumeHeight)
	require.NotNil(t, loaded.ConsensusSubRootKey)
	require.Equal(t, subKey.PublicKey().Bytes(), loaded.ConsensusSubRootKey.PublicKey().Bytes())

	// Wrong candidate ID fails validation.
	_, err = ParseKeystore([]byte(`{"version":1,"candidateId":"00","subtreeCert":"00","xmssSeed":"00"}`))
	require.Error(t, err)
}

func TestCommitteeSnapshotMarshalUnmarshalRoundtrip(t *testing.T) {
	f := newCommittee(t)
	for i := range f.c.Members {
		rk, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{byte(i + 0x81)}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
		require.NoError(t, err)
		g := *f.c.Members[i].Guard
		g.RootPubKey = rk.PublicKey().Bytes()
		f.c.Members[i].Guard = &g
	}
	raw, err := f.c.MarshalBinary()
	require.NoError(t, err)

	var decoded CommitteeSnapshot
	require.NoError(t, decoded.UnmarshalBinary(raw))
	require.Equal(t, f.c.Epoch, decoded.Epoch)
	require.Equal(t, f.c.StartHeight, decoded.StartHeight)
	require.Equal(t, f.c.EndHeight, decoded.EndHeight)
	require.Len(t, decoded.Members, 24)
	for i := 0; i < 24; i++ {
		require.Equal(t, f.c.Members[i].CandidateID, decoded.Members[i].CandidateID)
		require.Equal(t, f.c.Members[i].OperatorAddr, decoded.Members[i].OperatorAddr)
		require.Equal(t, f.c.Members[i].Guard.ConsensusSubRootPK, decoded.Members[i].Guard.ConsensusSubRootPK)
		require.Equal(t, len(f.c.Members[i].SubtreeCerts), len(decoded.Members[i].SubtreeCerts))
	}

	// Corrupted length fails cleanly.
	require.Error(t, decoded.UnmarshalBinary(raw[:len(raw)-1]))
}

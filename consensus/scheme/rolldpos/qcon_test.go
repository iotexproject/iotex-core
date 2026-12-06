// Copyright (c) 2026 IoTeX Foundation
// Licensed under the Apache License, Version 2.0.

package rolldpos

import (
	"bytes"
	"context"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/xmss"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/stretchr/testify/require"
)

func TestQConForkBoundaries(t *testing.T) {
	ctx := &rollDPoSCtx{}
	cfg := QConConfig{QConStageAHeight: 90, QConDualHeight: 100, QConPureHeight: 200, CommitteeProvider: func(uint64) (*qcon.CommitteeSnapshot, error) { return nil, qcon.ErrInvalid }}
	WithQConConfig(cfg)(ctx)
	require.NoError(t, ctx.qconConfig.validate())
	for _, v := range []struct {
		height       uint64
		active, pure bool
	}{{99, false, false}, {100, true, false}, {199, true, false}, {200, true, true}} {
		require.Equal(t, v.active, ctx.qconActive(v.height))
		require.Equal(t, v.pure, ctx.qconPure(v.height))
	}
	cfg.QConDualHeight = math.MaxUint64
	cfg.QConPureHeight = math.MaxUint64
	WithQConConfig(cfg)(ctx)
	require.False(t, ctx.qconActive(math.MaxUint64))
	cfg.QConStageAHeight = 101
	cfg.QConDualHeight = 100
	WithQConConfig(cfg)(ctx)
	require.Error(t, ctx.qconConfig.validate())
}
func TestQConAbstentionCannotBeWaived(t *testing.T) {
	delegates := make([]string, 24)
	for i := range delegates {
		delegates[i] = identityset.Address(i).String()
	}
	for _, n := range []int{1, 7, 8, 17, 24} {
		ctx := &rollDPoSCtx{startupAbstention: true, abstainHeight: 99, abstainRound: 2, encodedAddrs: delegates[:n], round: &roundCtx{height: 99, roundNum: 1, numOfDelegates: 24, delegates: delegates, eManager: &endorsementManager{}}}
		WithQConConfig(QConConfig{QConDualHeight: 100, QConPureHeight: 200})(ctx)
		require.Equal(t, 3*(24-n) > 48, ctx.abstaining())
		ctx.round.height = 100
		ctx.abstainHeight = 100
		require.True(t, ctx.abstaining())
		ctx.startupAbstention = false
		require.True(t, ctx.abstaining())
	}
}
func TestQConLegacyForkBoundary(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 1)
	n.setClock(time.Unix(rlRound0TS, 0))
	n.prepare(51, 0)
	WithQConConfig(QConConfig{QConStageAHeight: 1, QConDualHeight: 52, QConPureHeight: 53})(n.ctx)
	_, err := n.ctx.newEndorsement([]byte("block"), PROPOSAL, time.Unix(rlRound0TS, 0))
	require.NoError(t, err)
	// Pre-fork height 51 must reject any IIP-66 PQ metadata on votes and proposals.
	pqVote := NewEndorsedConsensusMessageWithQCon(51, 0, NewConsensusVote([]byte("block"), PROPOSAL), nil, &qcon.EndorsementV2{})
	require.Error(t, n.ctx.CheckVoteEndorserMsg(pqVote))
	pqProp := NewEndorsedConsensusMessageWithQCon(51, 0, newBlockProposal(&block.Block{}, nil), nil, &qcon.EndorsementV2{})
	require.Error(t, n.ctx.CheckBlockProposerMsg(pqProp))

	// At activation premint returns before accessing a chain or allocating a leaf.
	ctx := &rollDPoSCtx{}
	WithQConConfig(QConConfig{QConDualHeight: 100, QConPureHeight: 200})(ctx)
	require.NoError(t, ctx.prepareNextProposal(99, [32]byte{}))
	// Active height 100 without CommitteeProvider/PQ endorsement fails cleanly.
	require.Error(t, ctx.CheckBlockProposerMsg(NewEndorsedConsensusMessage(100, newBlockProposal(&block.Block{}, nil), nil)))
}

func TestQConBridgeSignAndVerify(t *testing.T) {
	xmssTree, err := xmss.GenerateRandomTreeParallel(16, 0)
	require.NoError(t, err)
	defer xmssTree.Close()

	domain := qcon.QConDomain(qcon.MainnetNativeChainID, qcon.MainnetGenesisHash())
	members := make([]qcon.CommitteeMember, 24)
	var localCert *qcon.SubtreeCert
	for i := 0; i < 24; i++ {
		slhKey, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{byte(i + 1)}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
		require.NoError(t, err)
		ec := identityset.PrivateKey(i)
		var candID [20]byte
		candID[19] = byte(i + 1)
		var opAddr [20]byte
		copy(opAddr[:], ec.PublicKey().Address().Bytes())
		guard := &candguard.Guard{
			Generation:         1,
			RootAlgID:          pqcrypto.AlgSLHDSA192s,
			RootPubKey:         slhKey.PublicKey().Bytes(),
			SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
			ConsensusSubRootPK: slhKey.PublicKey().Bytes(),
			MinSubtreeSeqFloor: 1,
		}
		var certs []*qcon.SubtreeCert
		if i == 0 {
			rawCert := qcon.SubtreeCert{
				Version:      1,
				SignerRole:   qcon.SignerRoleSubroot,
				SubtreeAlgID: uint32(pqcrypto.AlgXMSS16_192),
				CandidateID:  candID,
				Generation:   1,
				SubtreeSeq:   1,
				StartEpoch:   1,
				EndEpoch:     8,
			}
			copy(rawCert.XMSSPubKey[:], xmssTree.PublicKeyBytes())
			localCert, err = qcon.IssueSubtreeCert(domain, rawCert, slhKey)
			require.NoError(t, err)
			certs = []*qcon.SubtreeCert{localCert}
		}
		members[i] = qcon.CommitteeMember{
			CandidateID:  candID,
			OperatorAddr: opAddr,
			ECDSAPubKey:  ec.PublicKey(),
			Guard:        guard,
			SubtreeCerts: certs,
		}
	}
	snapshot := &qcon.CommitteeSnapshot{
		Epoch:       1,
		StartHeight: 100,
		EndHeight:   250,
		Members:     members,
		RoundInfo: func(height, ts uint64) (uint32, [20]byte, error) {
			return uint32(ts / 100), members[0].CandidateID, nil
		},
	}

	dbCfg := db.DefaultConfig
	dbCfg.DbPath = filepath.Join(t.TempDir(), "qcon_bridge.db")
	kv := db.NewBoltDB(dbCfg)
	require.NoError(t, kv.Start(context.Background()))
	defer kv.Stop(context.Background())

	ctx := &rollDPoSCtx{
		eManagerDB: kv,
	}
	WithQConConfig(QConConfig{
		QConStageAHeight: 50,
		QConDualHeight:   100,
		QConPureHeight:   200,
		QConDomain:       domain,
		CommitteeProvider: func(height uint64) (*qcon.CommitteeSnapshot, error) {
			return snapshot, nil
		},
		LocalSigners: []*QConLocalSigner{{
			CandidateID:  members[0].CandidateID,
			Certificate:  localCert,
			Signer:       xmssTree,
			ResumeHeight: 100,
		}},
	})(ctx)
	require.NoError(t, ctx.qconConfig.validate())
	for _, s := range ctx.qconConfig.LocalSigners {
		s.PreSignGuard = qcon.NewPreSignGuard(qcon.NewKVStorePreSignStore(ctx.eManagerDB, "qcon-presign-v1"), s.CandidateID)
		ok, err := s.PreSignGuard.IsSynchronized(s.CandidateID, 100)
		require.NoError(t, err)
		require.True(t, ok)
	}

	doc := [32]byte{0x42}
	ecKey := identityset.PrivateKey(0)
	ecSig, err := ecKey.Sign(doc[:])
	require.NoError(t, err)

	// Stage B (height 100): ECDSA AND XMSS required.
	enB, re, err := ctx.SignQCon(members[0].CandidateID, 100, 1, qcon.MsgKindCommitVote, 100, doc)
	require.NoError(t, err)
	require.False(t, re)
	voteB := qcon.Vote{Height: 100, Round: 1, Kind: qcon.MsgKindCommitVote, DocumentHash: doc, Endorsement: enB}
	require.NoError(t, ctx.VerifyQConVote(voteB, ecKey.PublicKey(), doc[:], ecSig))
	require.Error(t, ctx.VerifyQConVote(voteB, nil, nil, nil))
	require.Error(t, ctx.VerifyQConVote(voteB, ecKey.PublicKey(), doc[:], make([]byte, 65)))

	// Stage C (height 200): pure XMSS required; classical leg rejected.
	enC, re, err := ctx.SignQCon(members[0].CandidateID, 200, 1, qcon.MsgKindCommitVote, 100, doc)
	require.NoError(t, err)
	require.False(t, re)
	voteC := qcon.Vote{Height: 200, Round: 1, Kind: qcon.MsgKindCommitVote, DocumentHash: doc, Endorsement: enC}
	require.NoError(t, ctx.VerifyQConVote(voteC, nil, nil, nil))
	require.Error(t, ctx.VerifyQConVote(voteC, ecKey.PublicKey(), doc[:], ecSig))
}

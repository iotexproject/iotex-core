package qcon

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"sort"
	"sync"
	"testing"

	"github.com/iotexproject/go-pkgs/crypto"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/xmss"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/stretchr/testify/require"
)

var fixtureOnce sync.Once
var fixtureTree *xmss.RAMTreeSigner
var fixtureErr error

func tree(t *testing.T) *xmss.RAMTreeSigner {
	t.Helper()
	fixtureOnce.Do(func() { fixtureTree, fixtureErr = xmss.GenerateRandomTreeParallel(16, 0) })
	require.NoError(t, fixtureErr)
	return fixtureTree
}
func TestPreSignGuard(t *testing.T) {
	s := tree(t)
	domain := [32]byte{1}
	id := [20]byte{2}
	cert := [32]byte{3}
	doc := [32]byte{4}
	for _, kind := range []MsgKind{0, 1, 2, 0x10, 0x11} {
		store := NewMemPreSignStore()
		g := NewPreSignGuard(store, id)
		ok, e := g.IsSynchronized(id, 9)
		require.NoError(t, e)
		require.True(t, ok)
		first := s.LastSignedIndex()
		sig, idx, re, e := g.PreSignReserveAndSign(s, cert, 1, 1, 10, 0, kind, 1, doc, domain)
		require.NoError(t, e)
		require.False(t, re)
		require.Equal(t, uint32(first+1), idx)
		msg, e := VoteMsgTranscript(domain, cert, 10, 0, kind, 1, doc)
		require.NoError(t, e)
		require.True(t, xmss.Verify(s.PublicKey(), msg, sig))
		restarted := NewPreSignGuard(store, id)
		ok, e = restarted.IsSynchronized(id, 9)
		require.NoError(t, e)
		require.False(t, ok)
		_, _, _, e = restarted.PreSignReserveAndSign(s, cert, 1, 1, 10, 0, kind, 1, doc, domain)
		require.ErrorIs(t, e, ErrWatermark)
		ok, e = restarted.IsSynchronized(id, 10)
		require.NoError(t, e)
		require.True(t, ok)
		again, same, re, e := restarted.PreSignReserveAndSign(s, cert, 1, 1, 10, 0, kind, 1, doc, domain)
		require.NoError(t, e)
		require.True(t, re)
		require.Equal(t, idx, same)
		require.Equal(t, sig, again)
		require.Equal(t, int64(idx), s.LastSignedIndex())
		_, _, _, e = restarted.PreSignReserveAndSign(s, [32]byte{9}, 2, 2, 10, 0, kind, 1, [32]byte{5}, domain)
		require.ErrorIs(t, e, ErrReservation)
		require.ErrorIs(t, g.CheckWatermark(id, 9), ErrWatermark)
		height, seq, e := g.Watermark(id)
		require.NoError(t, e)
		require.Equal(t, uint64(10), height)
		require.Equal(t, uint64(1), seq)
		next, e := g.NextSafeSubtreeSeq(id, 2, 3, 10)
		require.NoError(t, e)
		require.Equal(t, uint64(10), next)
		_, e = g.NextSafeSubtreeSeq(id, ^uint64(0), 0, 0)
		require.Error(t, e)
		for _, failAt := range []int{1, 2} {
			st := NewMemPreSignStore()
			count := 0
			st.FailPut = func([]byte, []byte) error {
				count++
				if count == failAt {
					return errors.New("disk failure")
				}
				return nil
			}
			guard := NewPreSignGuard(st, id)
			_, e = guard.IsSynchronized(id, 10)
			require.NoError(t, e)
			before := s.LastSignedIndex()
			sig, _, _, e = guard.PreSignReserveAndSign(s, cert, 1, 1, 10, 0, kind, 1, doc, domain)
			require.Error(t, e)
			require.Nil(t, sig)
			require.Equal(t, before+int64(failAt-1), s.LastSignedIndex())
			st.FailPut = nil
			restart := NewPreSignGuard(st, id)
			_, e = restart.IsSynchronized(id, 10)
			require.NoError(t, e)
			if failAt == 2 {
				_, _, _, e = restart.PreSignReserveAndSign(s, cert, 1, 1, 10, 0, kind, 1, doc, domain)
				require.ErrorIs(t, e, ErrReservation)
				_, fresh, _, err := restart.PreSignReserveAndSign(s, cert, 1, 1, 10, 1, kind, 2, doc, domain)
				require.NoError(t, err)
				require.Greater(t, int64(fresh), before+1)
			}
		}
	}
}
func TestDurableBoltWatermark(t *testing.T) {
	cfg := db.DefaultConfig
	cfg.DbPath = filepath.Join(t.TempDir(), "signing.db")
	kv := db.NewBoltDB(cfg)
	require.NoError(t, kv.Start(context.Background()))
	id := [20]byte{1}
	g := NewPreSignGuard(NewKVStorePreSignStore(kv, "qcon"), id)
	_, e := g.IsSynchronized(id, 20)
	require.NoError(t, e)
	sig, idx, _, e := g.PreSignReserveAndSign(tree(t), [32]byte{1}, 1, 1, 20, 0, MsgKindCommitVote, 5, [32]byte{1}, [32]byte{2})
	require.NoError(t, e)
	require.NoError(t, kv.Stop(context.Background()))
	kv = db.NewBoltDB(cfg)
	require.NoError(t, kv.Start(context.Background()))
	defer kv.Stop(context.Background())
	g = NewPreSignGuard(NewKVStorePreSignStore(kv, "qcon"), id)
	_, e = g.IsSynchronized(id, 20)
	require.NoError(t, e)
	again, leaf, re, e := g.PreSignReserveAndSign(tree(t), [32]byte{1}, 1, 1, 20, 0, MsgKindCommitVote, 5, [32]byte{1}, [32]byte{2})
	require.NoError(t, e)
	require.True(t, re)
	require.Equal(t, idx, leaf)
	require.Equal(t, sig, again)
}

type committeeFixture struct {
	domain    [32]byte
	c         *CommitteeSnapshot
	keys      []*signer.PrivateKey
	classical []crypto.PrivateKey
	tree      *xmss.RAMTreeSigner
}

func newCommittee(t *testing.T) *committeeFixture {
	t.Helper()
	f := &committeeFixture{domain: [32]byte{7}, c: &CommitteeSnapshot{Epoch: 1, StartHeight: 1, EndHeight: 100}, tree: tree(t)}
	for i := 0; i < 24; i++ {
		k, e := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{byte(i + 1)}, 72))
		require.NoError(t, e)
		f.keys = append(f.keys, k)
		ec := identityset.PrivateKey(i)
		f.classical = append(f.classical, ec)
		m := CommitteeMember{CandidateID: [20]byte{byte(i + 1)}, ECDSAPubKey: ec.PublicKey(), Guard: &candguard.Guard{Generation: 1, RootAlgID: pqcrypto.AlgSLHDSA192s, RootPubKey: k.PublicKey().Bytes(), SubRootAlgID: pqcrypto.AlgSLHDSA192s, ConsensusSubRootPK: k.PublicKey().Bytes(), MinSubtreeSeqFloor: 1}}
		copy(m.OperatorAddr[:], ec.PublicKey().Address().Bytes())
		c := SubtreeCert{Version: 1, SignerRole: 2, SubtreeAlgID: 0x30, CandidateID: m.CandidateID, Generation: 1, SubtreeSeq: 1, StartEpoch: 1, EndEpoch: 8}
		copy(c.XMSSPubKey[:], f.tree.PublicKeyBytes())
		cert, e := IssueSubtreeCert(f.domain, c, k)
		require.NoError(t, e)
		m.SubtreeCerts = []*SubtreeCert{cert}
		f.c.Members = append(f.c.Members, m)
	}
	f.c.RoundInfo = func(height, ts uint64) (uint32, [20]byte, error) {
		return uint32(ts / 100), f.c.Members[0].CandidateID, nil
	}
	return f
}
func (f *committeeFixture) vote(t *testing.T, i int, height uint64, round uint32, kind MsgKind, doc [32]byte) Vote {
	t.Helper()
	m := f.c.Members[i]
	cert := m.SubtreeCerts[0]
	ts := uint64(round) * 100
	msg, e := VoteMsgTranscript(f.domain, cert.CertID(), height, round, kind, ts, doc)
	require.NoError(t, e)
	idx, sig, e := f.tree.SignNext(msg)
	require.NoError(t, e)
	en := EndorsementV2{CandidateID: m.CandidateID, HeaderSigV2: HeaderSigV2{CertID: cert.CertID(), SubtreeSeq: 1, LeafIndex: idx, TimestampNano: ts}}
	copy(en.XMSSSignature[:], sig)
	return Vote{height, round, kind, doc, en}
}
func TestConsensusCrypto(t *testing.T) {
	f := newCommittee(t)
	doc := [32]byte{4}
	t.Run("Subtree", func(t *testing.T) {
		c := f.c.Members[0].SubtreeCerts[0]
		raw, e := c.MarshalBinary()
		require.NoError(t, e)
		require.Len(t, raw, 16334)
		out, e := ParseSubtreeCert(raw)
		require.NoError(t, e)
		require.Equal(t, c, out)
		require.NoError(t, VerifySubtreeCert(f.domain, c, nil, f.keys[0].PublicKey().Bytes(), 1, 1, 8))
		for _, epoch := range []uint64{0, 9} {
			require.Error(t, VerifySubtreeCert(f.domain, c, nil, f.keys[0].PublicKey().Bytes(), 1, 1, epoch))
		}
		require.Error(t, VerifySubtreeCert([32]byte{}, c, nil, f.keys[0].PublicKey().Bytes(), 1, 1, 1))
		require.Error(t, VerifySubtreeCert(f.domain, c, nil, f.keys[0].PublicKey().Bytes(), 2, 1, 1))
		require.Error(t, VerifySubtreeCert(f.domain, c, nil, f.keys[0].PublicKey().Bytes(), 1, 2, 1))
		raw[16333] ^= 1
		out, e = ParseSubtreeCert(raw)
		require.NoError(t, e)
		require.Error(t, VerifySubtreeCert(f.domain, out, nil, f.keys[0].PublicKey().Bytes(), 1, 1, 1))
		require.Error(t, VerifyHeightWindow(0, 1, 100))
	})
	t.Run("StageBAnd", func(t *testing.T) {
		for _, kind := range []MsgKind{0, 1, 2, 0x10, 0x11} {
			v := f.vote(t, 0, 10, 1, kind, doc)
			sig, e := f.classical[0].Sign(doc[:])
			require.NoError(t, e)
			verify := func(en EndorsementV2, s []byte) error {
				return VerifyVoteStageB(f.domain, f.c, 10, 1, kind, 100, doc, f.classical[0].PublicKey(), doc[:], s, en)
			}
			require.NoError(t, verify(v.Endorsement, sig))
			require.Error(t, verify(v.Endorsement, nil))
			bad := v.Endorsement
			bad.XMSSSignature[100] ^= 1
			require.Error(t, verify(bad, sig))
			bad = v.Endorsement
			bad.CandidateID = f.c.Members[1].CandidateID
			require.Error(t, verify(bad, sig))
			sig[5] ^= 1
			require.Error(t, verify(v.Endorsement, sig))
		}
		v := f.vote(t, 0, 10, 1, MsgKindHeaderMint, doc)
		sig, e := f.classical[0].Sign(doc[:])
		require.NoError(t, e)
		require.NoError(t, VerifyHeaderMintStageB(f.domain, f.c, 10, 100, doc, sig, f.classical[0].PublicKey(), v.Endorsement))
		require.Error(t, VerifyHeaderMintStageB(f.domain, f.c, 10, 100, doc, nil, f.classical[0].PublicKey(), v.Endorsement))
	})
	t.Run("StageCQuorums", func(t *testing.T) {
		v := f.vote(t, 0, 10, 1, MsgKindHeaderMint, doc)
		require.NoError(t, VerifyHeaderSigV2StageC(f.domain, f.c, 10, 100, doc, v.Endorsement.CandidateID, v.Endorsement.HeaderSigV2))
		hash, e := RoundProposalDocHash(doc, 0, [32]byte{})
		require.NoError(t, e)
		v = f.vote(t, 0, 10, 1, MsgKindRoundProposal, hash)
		require.NoError(t, VerifyProposalStageC(f.domain, f.c, Proposal{Height: 10, Round: 1, BlockHash: doc, Endorsement: v.Endorsement}, 4))
		for _, kind := range []MsgKind{0, 1, 2} {
			votes := make([]Vote, 24)
			for i := range votes {
				votes[i] = f.vote(t, i, 10, 1, kind, doc)
			}
			require.NoError(t, VerifyQuorumStageC(f.domain, f.c, 10, 1, kind, doc, votes[:17], 4))
			require.Error(t, VerifyQuorumStageC(f.domain, f.c, 10, 1, kind, doc, votes[:16], 4))
			duplicate := append([]Vote(nil), votes[:17]...)
			duplicate[16] = duplicate[0]
			require.Error(t, VerifyQuorumStageC(f.domain, f.c, 10, 1, kind, doc, duplicate, 4))
			if kind == 2 {
				cursors := make(map[[20]byte]candguard.ConsensusCursor)
				require.NoError(t, AdvanceCursorsFromCommits(f.domain, f.c, 10, 1, doc, votes, cursors, 4))
				require.Len(t, cursors, 24)
				require.Error(t, AdvanceCursorsFromCommits(f.domain, f.c, 10, 1, doc, votes, cursors, 4))
			}
		}
	})
	t.Run("UnlockQuorum", func(t *testing.T) {
		proof := make([]Vote, 17)
		tuples := make([]PolTuple, 17)
		for i := range proof {
			proof[i] = f.vote(t, i, 10, 1, MsgKindProposalVote, [32]byte{})
			e := proof[i].Endorsement
			tuples[i] = PolTuple{e.CandidateID, e.CertID, e.LeafIndex}
		}
		digest, e := ComputePolDigest(PolModeUnlockQuorum, tuples)
		require.NoError(t, e)
		hash, e := RoundProposalDocHash(doc, PolModeUnlockQuorum, digest)
		require.NoError(t, e)
		v := f.vote(t, 0, 10, 2, MsgKindRoundProposal, hash)
		p := Proposal{Height: 10, Round: 2, BlockHash: doc, PolMode: PolModeUnlockQuorum, PolDigest: digest, ProofOfUnlock: proof, Endorsement: v.Endorsement}
		require.NoError(t, VerifyProposalStageC(f.domain, f.c, p, 4))
		p.ProofOfUnlock[0].Kind = MsgKindCommitVote
		require.Error(t, VerifyProposalStageC(f.domain, f.c, p, 4))
		p.ProofOfUnlock[0].Kind = MsgKindProposalVote
		p.Round = 1
		require.Error(t, VerifyProposalStageC(f.domain, f.c, p, 4))
	})

	t.Run("PureHashRoundEngine", func(t *testing.T) {
		engine, err := NewConsensusEngine(f.domain, f.c, 10, 4)
		require.NoError(t, err)
		hash, err := RoundProposalDocHash(doc, PolModeNone, [32]byte{})
		require.NoError(t, err)
		p := f.vote(t, 0, 10, 0, MsgKindRoundProposal, hash)
		require.NoError(t, engine.AcceptProposal(Proposal{Height: 10, BlockHash: doc, Endorsement: p.Endorsement}))
		for _, kind := range []MsgKind{MsgKindProposalVote, MsgKindLockVote, MsgKindCommitVote} {
			for i := 0; i < 17; i++ {
				decision, err := engine.AddVote(f.vote(t, i, 10, 0, kind, doc))
				require.NoError(t, err)
				require.Equal(t, i == 16, decision.Quorum)
				require.Equal(t, i == 16 && kind == MsgKindCommitVote, decision.Finalized)
			}
		}
		require.Error(t, engine.AdvanceRound(1))
	})
	t.Run("EpochFinal", func(t *testing.T) {
		root, e := NextEpochCommitteeRoot(f.c.Members)
		require.NoError(t, e)
		reversed := append([]CommitteeMember(nil), f.c.Members...)
		reversed[0], reversed[1] = reversed[1], reversed[0]
		r, e := NextEpochCommitteeRoot(reversed)
		require.NoError(t, e)
		require.NotEqual(t, root, r)
		c := &EpochFinalityCheckpoint{EpochNum: 1, TerminalHeight: 100, TerminalBlockHash: doc, EpochStateCommitment: [32]byte{8}, NextEpochCommitteeRoot: root}
		for i := 0; i < 17; i++ {
			s, e := SignEpochFinal(f.domain, c, f.c.Members[i].CandidateID, 1, f.keys[i])
			require.NoError(t, e)
			c.Signers = append(c.Signers, s)
		}
		sort.Slice(c.Signers, func(i, j int) bool {
			return bytes.Compare(c.Signers[i].CandidateID[:], c.Signers[j].CandidateID[:]) < 0
		})
		require.NoError(t, VerifyEpochFinalityCheckpoint(f.domain, f.c, c))
		raw, e := c.MarshalBinary()
		require.NoError(t, e)
		var out EpochFinalityCheckpoint
		require.NoError(t, out.UnmarshalBinary(raw))
		require.Equal(t, c, &out)
		require.Error(t, out.UnmarshalBinary(raw[:len(raw)-1]))
		c.Signers[0].Generation++
		require.Error(t, VerifyEpochFinalityCheckpoint(f.domain, f.c, c))
		c.Signers[0].Generation--
		c.Signers = c.Signers[:16]
		require.Error(t, VerifyEpochFinalityCheckpoint(f.domain, f.c, c))
	})
}

func TestConcurrentReservations(t *testing.T) {
	s := tree(t)
	id := [20]byte{1}
	g := NewPreSignGuard(NewMemPreSignStore(), id)
	_, err := g.IsSynchronized(id, 10)
	require.NoError(t, err)
	before := s.LastSignedIndex()
	var wg sync.WaitGroup
	var mu sync.Mutex
	fresh := 0
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, idx, re, err := g.PreSignReserveAndSign(s, [32]byte{2}, 1, 1, 10, 0, MsgKindCommitVote, 1, [32]byte{3}, [32]byte{4})
			if err != nil {
				t.Error(err)
				return
			}
			if idx != uint32(before+1) {
				t.Error("different leaf")
			}
			if !re {
				mu.Lock()
				fresh++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	require.Equal(t, 1, fresh)
	require.Equal(t, before+1, s.LastSignedIndex())
}

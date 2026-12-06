// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package block

import (
	"bytes"
	"context"
	"sort"
	"testing"
	"time"

	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/endorsement"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/xmss"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func testHeaderSigV2(t *testing.T, s *xmss.RAMTreeSigner, ts time.Time) qcon.HeaderSigV2 {
	t.Helper()
	msg := []byte("test-header-core-msg")
	idx, sig, err := s.SignNext(msg)
	require.NoError(t, err)
	out := qcon.HeaderSigV2{
		CertID:        [32]byte{0xaa},
		SubtreeSeq:    1,
		LeafIndex:     idx,
		TimestampNano: uint64(ts.UnixNano()),
	}
	copy(out.XMSSSignature[:], sig)
	return out
}

func TestQConHeaderAndFooterSerialization(t *testing.T) {
	xmssSigner, err := xmss.GenerateRandomTreeParallel(16, 0)
	require.NoError(t, err)
	defer xmssSigner.Close()

	ts := time.Unix(1700000000, 123456000).UTC()
	candID := [20]byte{0x11, 0x22, 0x33}
	opAddr := identityset.Address(0)
	ra := NewRunnableActionsBuilder().Build()

	t.Run("StageB header roundtrip", func(t *testing.T) {
		sigV2 := testHeaderSigV2(t, xmssSigner, ts)
		blk, err := NewBuilder(ra).
			SetHeight(100).
			SetTimestamp(ts).
			SetPrevBlockHash(hash.ZeroHash256).
			SetPQSignature(candID, sigV2).
			SignAndBuild(identityset.PrivateKey(0))
		require.NoError(t, err)

		pb := blk.Header.Proto()
		require.NotEmpty(t, pb.GetProducerPubkey())
		require.NotEmpty(t, pb.GetSignature())
		require.Equal(t, candID[:], pb.GetProducerCandidateID())
		require.Len(t, pb.GetPqSignature(), qcon.HeaderSigV2Size)

		raw, err := blk.Header.Serialize()
		require.NoError(t, err)
		var decoded Header
		require.NoError(t, decoded.Deserialize(raw))
		require.True(t, decoded.HasClassicalPubKey())
		require.True(t, decoded.HasClassicalSignature())
		require.True(t, decoded.HasPQSignature())
		require.True(t, decoded.VerifySignature())
		gotID, ok := decoded.ProducerCandidateID()
		require.True(t, ok)
		require.Equal(t, candID, gotID)
		require.Equal(t, sigV2, *decoded.PQSignature())
	})

	t.Run("StageC pure PQ header roundtrip and nil-safe accessors", func(t *testing.T) {
		sigV2 := testHeaderSigV2(t, xmssSigner, ts)
		blk := NewBuilder(ra).
			SetHeight(200).
			SetTimestamp(ts).
			SetPrevBlockHash(hash.ZeroHash256).
			BuildStageC(opAddr, candID, sigV2)

		pb := blk.Header.Proto()
		require.Empty(t, pb.GetProducerPubkey())
		require.Empty(t, pb.GetSignature())
		require.Equal(t, candID[:], pb.GetProducerCandidateID())
		require.Len(t, pb.GetPqSignature(), qcon.HeaderSigV2Size)

		raw, err := blk.Header.Serialize()
		require.NoError(t, err)
		var decoded Header
		require.NoError(t, decoded.Deserialize(raw))
		require.Nil(t, decoded.ClassicalPublicKey())
		require.False(t, decoded.HasClassicalPubKey())
		require.False(t, decoded.HasClassicalSignature())
		require.False(t, decoded.VerifySignature())
		require.True(t, decoded.HasPQSignature())
		// Without classical pubkey or resolved operator address, ProducerAddress must not
		// impersonate CandidateID across serialization boundaries.
		require.Nil(t, decoded.PublicKey())
		require.Empty(t, decoded.ProducerAddress())

		decoded.SetProducerAddress(opAddr)
		require.NotNil(t, decoded.PublicKey())
		require.NotNil(t, decoded.PublicKey().Address())
		require.Equal(t, opAddr.String(), decoded.ProducerAddress())
		require.Equal(t, opAddr.Bytes(), decoded.PublicKey().Address().Bytes())

		// Inconsistent candidate ID length or missing candidate ID must fail.
		badPb := decoded.Proto()
		badPb.ProducerCandidateID = []byte{1, 2}
		require.Error(t, new(Header).LoadFromBlockHeaderProto(badPb))
		badPb.ProducerCandidateID = nil
		require.Error(t, new(Header).LoadFromBlockHeaderProto(badPb))
	})

	t.Run("Footer PQ endorsements and EpochFinalityCheckpoint roundtrip", func(t *testing.T) {
		slhSeed := bytes.Repeat([]byte{0x07}, signer.SeedSize(pqcrypto.AlgSLHDSA192s))
		slhKey, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, slhSeed)
		require.NoError(t, err)

		cp := &qcon.EpochFinalityCheckpoint{
			EpochNum:               5,
			TerminalHeight:         200,
			TerminalBlockHash:      [32]byte{0x77},
			EpochStateCommitment:   [32]byte{0x88},
			NextEpochCommitteeRoot: [32]byte{0x99},
		}
		var id0 [20]byte
		id0[19] = 1
		baseSig, err := qcon.SignEpochFinal([32]byte{1}, cp, id0, 1, slhKey)
		require.NoError(t, err)
		for i := 0; i < 17; i++ {
			s := baseSig
			s.CandidateID = [20]byte{}
			s.CandidateID[19] = byte(i + 1)
			cp.Signers = append(cp.Signers, s)
		}
		sort.Slice(cp.Signers, func(i, j int) bool {
			return bytes.Compare(cp.Signers[i].CandidateID[:], cp.Signers[j].CandidateID[:]) < 0
		})

		pqEns := make([]qcon.EndorsementV2, 17)
		for i := range pqEns {
			var id [20]byte
			id[19] = byte(i + 1)
			pqEns[i] = qcon.EndorsementV2{
				CandidateID: id,
				HeaderSigV2: testHeaderSigV2(t, xmssSigner, ts),
			}
		}

		blk := NewBuilder(ra).
			SetHeight(200).
			SetTimestamp(ts).
			SetPrevBlockHash(hash.ZeroHash256).
			BuildStageC(opAddr, candID, testHeaderSigV2(t, xmssSigner, ts))
		require.NoError(t, blk.FinalizeQCon(nil, pqEns, cp, ts))
		require.Error(t, blk.FinalizeQCon(nil, pqEns, nil, ts))

		pbFooter := blk.Footer.Proto()
		require.Empty(t, pbFooter.GetEndorsements())
		require.Len(t, pbFooter.GetPqEndorsements(), 17)
		require.NotEmpty(t, pbFooter.GetEpochCheckpoint())

		rawFooter, err := blk.Footer.Serialize()
		require.NoError(t, err)
		var decoded Footer
		require.NoError(t, decoded.Deserialize(rawFooter))
		require.Empty(t, decoded.Endorsements())
		require.Len(t, decoded.PQEndorsements(), 17)
		require.Equal(t, cp, decoded.EpochCheckpoint())

		// Reject malformed PQ endorsement in footer.
		badFooterPb := &iotextypes.BlockFooter{
			PqEndorsements: [][]byte{{1, 2, 3}},
		}
		require.Error(t, new(Footer).ConvertFromBlockFooterPb(badFooterPb))
	})

	t.Run("Validator QCon hardfork gates", func(t *testing.T) {
		g := genesis.TestDefault()
		g.QConStageABlockHeight = 10
		g.QConDualBlockHeight = 20
		g.QConPureBlockHeight = 30

		v := NewValidator(nil)

		ctxAt := func(h uint64) context.Context {
			ctx := genesis.WithGenesisContext(context.Background(), g)
			ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: h, BlockTimeStamp: ts})
			ctx = protocol.WithFeatureWithHeightCtx(ctx)
			return protocol.WithFeatureCtx(ctx)
		}

		// Pre-QConDual (height 15): rejects PQ fields.
		blkPre, err := NewBuilder(ra).SetHeight(15).SetTimestamp(ts).SetPQSignature(candID, testHeaderSigV2(t, xmssSigner, ts)).SignAndBuild(identityset.PrivateKey(0))
		require.NoError(t, err)
		require.Error(t, v.Validate(ctxAt(15), &blkPre))

		blkClassical, err := NewBuilder(ra).SetHeight(15).SetTimestamp(ts).SignAndBuild(identityset.PrivateKey(0))
		require.NoError(t, err)
		require.NoError(t, v.Validate(ctxAt(15), &blkClassical))

		// Stage B (height 20): requires both classical and PQ.
		blkNoPQ, err := NewBuilder(ra).SetHeight(20).SetTimestamp(ts).SignAndBuild(identityset.PrivateKey(0))
		require.NoError(t, err)
		require.Error(t, v.Validate(ctxAt(20), &blkNoPQ))

		blkStageB, err := NewBuilder(ra).SetHeight(20).SetTimestamp(ts).SetPQSignature(candID, testHeaderSigV2(t, xmssSigner, ts)).SignAndBuild(identityset.PrivateKey(0))
		require.NoError(t, err)
		require.NoError(t, v.Validate(ctxAt(20), &blkStageB))

		// Stage C (height 30): rejects classical pubkey/sig/endorsements, requires PQ.
		blkStageBAtC, err := NewBuilder(ra).SetHeight(30).SetTimestamp(ts).SetPQSignature(candID, testHeaderSigV2(t, xmssSigner, ts)).SignAndBuild(identityset.PrivateKey(0))
		require.NoError(t, err)
		require.Error(t, v.Validate(ctxAt(30), &blkStageBAtC))

		blkStageC := NewBuilder(ra).SetHeight(30).SetTimestamp(ts).BuildStageC(opAddr, candID, testHeaderSigV2(t, xmssSigner, ts))
		require.NoError(t, v.Validate(ctxAt(30), &blkStageC))

		// Stage C with classical footer endorsements must be rejected.
		require.NoError(t, blkStageC.FinalizeQCon([]*endorsement.Endorsement{endorsement.NewEndorsement(ts, identityset.PrivateKey(0).PublicKey(), make([]byte, 65))}, nil, nil, ts))
		require.Error(t, v.Validate(ctxAt(30), &blkStageC))
	})
}

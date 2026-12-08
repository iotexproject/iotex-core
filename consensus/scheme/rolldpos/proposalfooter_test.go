// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package rolldpos

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/facebookgo/clock"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/consensus/consensusfsm"
	"github.com/iotexproject/iotex-core/v2/consensus/scheme"
	"github.com/iotexproject/iotex-core/v2/endorsement"
	"github.com/iotexproject/iotex-core/v2/state/factory"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func TestProposalRejectsPopulatedFooter(t *testing.T) {
	for _, tc := range []struct {
		name         string
		endorsements bool
		commitTime   bool
	}{
		{name: "endorsements", endorsements: true},
		{name: "commit time", commitTime: true},
		{name: "endorsements and commit time", endorsements: true, commitTime: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			keys, delegates := roundLockKeys()
			n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 1)
			ts := time.Unix(rlRound0TS, 0)
			n.setClock(ts)
			n.prepare(51, 0)
			blk, err := n.cm.MintNewBlock(ts, keys[3], n.chain.TipHash())
			require.NoError(err)
			blkHash := blk.HashBlock()
			var ens []*endorsement.Endorsement
			if tc.endorsements {
				ens = []*endorsement.Endorsement{rlEndorse(t, keys, 0, blkHash[:], COMMIT, ts).Endorsement()}
			}
			var commitTime time.Time
			if tc.commitTime {
				commitTime = ts
			}
			require.NoError(blk.Finalize(ens, commitTime))
			bp := newBlockProposal(blk, nil)
			proposalEns, err := endorsement.Endorse(bp, ts, keys[3])
			require.NoError(err)
			wire, err := NewEndorsedConsensusMessage(51, bp, proposalEns[0]).Proto()
			require.NoError(err)
			ecm := &EndorsedConsensusMessage{}
			require.NoError(ecm.LoadProto(wire, n.deser))
			require.True(endorsement.VerifyEndorsedDocument(ecm))
			received := ecm.Document().(*blockProposal)
			require.Equal(blkHash, received.block.HashBlock())

			require.EqualError(n.ctx.CheckBlockProposer(51, received, ecm.Endorsement()), "block proposal must have an empty footer")
			res, err := n.ctx.NewProposalEndorsement(ecm)
			require.EqualError(err, "block proposal must have an empty footer")
			require.Nil(res)
			require.EqualError(n.ctx.round.AddBlock(received.block), "block proposal must have an empty footer")
			require.Nil(n.ctx.round.Block(blkHash[:]))
			require.False(n.ctx.round.IsLocked())
			require.Empty(n.ctx.round.ProofOfLock())
			require.Empty(n.ctx.round.eManager.signedVotes)
			require.False(n.ctx.round.refusedProposal)
			require.False(n.ctx.round.abstainedProposal)
		})
	}
}

func TestHandleConsensusMsgDuplicateProofOfLock(t *testing.T) {
	for _, topic := range []ConsensusVoteTopic{PROPOSAL, COMMIT} {
		t.Run(strconv.Itoa(int(topic)), func(t *testing.T) {
			require := require.New(t)
			keys, delegates := roundLockKeys()
			n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 1)
			round0, round1 := time.Unix(rlRound0TS, 0), time.Unix(rlRound1TS, 0)
			blkHash, wire := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], round0)
			n.setClock(round0)
			n.prepare(51, 0)
			ecm := n.deliverProposal(wire)
			blk := ecm.Document().(*blockProposal).block
			require.Empty(blk.Endorsements())
			require.True(blk.CommitTime().IsZero())
			require.NoError(n.ctx.round.AddBlock(blk))
			res, err := n.ctx.NewProposalEndorsement(ecm)
			require.NoError(err)
			require.Equal(blkHash[:], voteOf(t, res).BlockHash())

			pol := make([]*endorsement.Endorsement, 0, 3)
			for _, idx := range []int{0, 2, 3} {
				pol = append(pol, rlEndorse(t, keys, idx, blkHash[:], topic, round0).Endorsement())
			}
			// Repeated votes must remain acceptable beyond the former 256-entry cap.
			for len(pol) < 10002 {
				pol = append(pol, pol[0])
			}
			n.setClock(round1)
			n.prepare(51, 1)
			wire = reProposal(t, wire, keys[0], round1, pol)
			cfsm, err := consensusfsm.NewConsensusFSM(n.ctx, n.clk)
			require.NoError(err)
			defer func() { require.NoError(cfsm.Stop(context.Background())) }()
			ready := make(chan interface{})
			close(ready)
			r := &RollDPoS{ctx: n.ctx, cfsm: cfsm, ready: ready}
			require.NoError(r.HandleConsensusMsg(wire))
			require.Equal(1, cfsm.NumPendingEvents())
			ecm = n.deliverProposal(wire)
			bp := ecm.Document().(*blockProposal)
			require.Len(bp.proofOfLock, 3)
			require.Len(bp.wireProofOfLock, 10002)
			roundTrip, err := ecm.Proto()
			require.NoError(err)
			require.True(proto.Equal(wire, roundTrip))
			require.Empty(bp.block.Endorsements())
			require.True(bp.block.CommitTime().IsZero())
			require.NoError(n.ctx.round.AddBlock(bp.block))
			res, err = n.ctx.NewProposalEndorsement(ecm)
			require.NoError(err)
			require.Equal(blkHash[:], voteOf(t, res).BlockHash())
			// A repeated old vote after a newer vote must remain invalid.
			newer := rlEndorse(t, keys, 0, blkHash[:], topic, round0.Add(time.Millisecond)).Endorsement()
			expiredPOL := append(append([]*endorsement.Endorsement{}, pol[:3]...), newer, pol[0])
			expiredWire := reProposal(t, wire, keys[0], round1, expiredPOL)
			expired := &EndorsedConsensusMessage{}
			require.NoError(expired.LoadProto(expiredWire, n.deser))
			require.True(endorsement.VerifyEndorsedDocument(expired))
			decodedPOL := expired.Document().(*blockProposal).proofOfLock
			require.Len(decodedPOL, 5)
			_, _, originalErr := n.ctx.verifyProofOfLock(blk, expiredPOL)
			_, _, decodedErr := n.ctx.verifyProofOfLock(blk, decodedPOL)
			require.Error(originalErr)
			require.EqualError(decodedErr, originalErr.Error())
		})
	}
}

func TestProposalAuthenticatesBeforeBodyDecode(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 1)
	ts := time.Unix(rlRound0TS, 0)
	n.setClock(ts)
	n.prepare(51, 0)
	ready := make(chan interface{})
	close(ready)
	r := &RollDPoS{ctx: n.ctx, ready: ready}
	for _, tc := range []string{"bad signature", "ineligible signer", "bad header signature", "footer timestamp"} {
		t.Run(tc, func(t *testing.T) {
			_, wire := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts)
			proposal := wire.GetBlockProposal()
			// All body entries are malformed. Authentication must fail before any
			// action is decoded, even at the ingress action-count limit.
			proposal.Block.Body = &iotextypes.BlockBody{Actions: make([]*iotextypes.Action, 10000)}
			switch tc {
			case "bad signature":
				require.ErrorContains(t, r.HandleConsensusMsg(wire), "failed to verify signature")
			case "ineligible signer":
				ens, err := endorsement.Endorse(proposalWireDocument{proposal}, ts, identityset.PrivateKey(25))
				require.NoError(t, err)
				wire.Endorsement = ens[0].Proto()
				require.EqualError(t, r.HandleConsensusMsg(wire), "invalid block proposer")
			case "bad header signature":
				proposal.Block.Header.Signature = nil
				ens, err := endorsement.Endorse(proposalWireDocument{proposal}, ts, keys[3])
				require.NoError(t, err)
				wire.Endorsement = ens[0].Proto()
				require.EqualError(t, r.HandleConsensusMsg(wire), "invalid block signature")
			case "footer timestamp":
				proposal.Block.Footer.Timestamp = timestamppb.New(ts)
				require.EqualError(t, r.HandleConsensusMsg(wire), "block proposal must have an empty footer")
			}
		})
	}
}

func TestProposalCanonicalPreauthentication(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 1)
	ts := time.Unix(rlRound0TS, 0)
	n.setClock(ts)
	n.prepare(51, 0)
	_, base := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts)
	cfsm, err := consensusfsm.NewConsensusFSM(n.ctx, n.clk)
	require.NoError(t, err)
	defer func() { require.NoError(t, cfsm.Stop(context.Background())) }()
	ready := make(chan interface{})
	close(ready)
	r := &RollDPoS{ctx: n.ctx, cfsm: cfsm, ready: ready}
	for _, variant := range []string{"base", "omitted footer", "64 byte key", "unknown field", "unknown body field", "unknown action field"} {
		t.Run(variant, func(t *testing.T) {
			wire := proto.Clone(base).(*iotextypes.ConsensusMessage)
			proposal := wire.GetBlockProposal()
			switch variant {
			case "omitted footer":
				proposal.Block.Footer = nil
			case "64 byte key":
				require.Len(t, proposal.Block.Header.ProducerPubkey, 65)
				proposal.Block.Header.ProducerPubkey = proposal.Block.Header.ProducerPubkey[1:]
			case "unknown action field":
				require.NotEmpty(t, proposal.Block.Body.Actions)
				proposal.Block.Body.Actions[0].ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 0x01})
			case "unknown body field":
				proposal.Block.Body.ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 0x01})
			case "unknown field":
				wire.ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 0x01})
				proposal.Block.ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 0x01})
				proposal.Block.Footer.ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 0x01})
				proposal.ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 0x01})
				proposal.Block.Header.ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 0x01})
			}
			decoded := &EndorsedConsensusMessage{}
			require.NoError(t, decoded.LoadProto(wire, n.deser))
			require.True(t, endorsement.VerifyEndorsedDocument(decoded))
			before := proto.Clone(wire)
			require.NoError(t, r.authenticateConsensusMessage(wire))
			require.True(t, proto.Equal(before, wire), "authentication must not mutate the wire message")
			pending := cfsm.NumPendingEvents()
			require.NoError(t, r.HandleConsensusMsg(wire))
			require.Equal(t, pending+1, cfsm.NumPendingEvents())
		})
	}
}

func TestBlockHeaderProducerEligibility(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 1)
	ts := time.Unix(rlRound0TS, 0)
	n.setClock(ts)
	n.prepare(51, 0)
	r := &RollDPoS{ctx: n.ctx}
	for _, index := range []int{3, 2} {
		blk, err := block.NewBuilder(block.RunnableActions{}).SetHeight(51).SetPrevBlockHash(n.chain.TipHash()).SetTimestamp(ts).SignAndBuild(keys[index])
		require.NoError(t, err)
		require.True(t, blk.VerifySignature())
		err = r.ValidateBlockHeader(&blk.Header)
		if index == 3 {
			require.NoError(t, err)
		} else {
			require.EqualError(t, err, "invalid block proposer")
		}
	}
}

func TestReplayedProposalHeaderRejectsJunkBody(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 1)
	ts := time.Unix(rlRound0TS, 0)
	n.setClock(ts)
	n.prepare(51, 0)
	ready := make(chan interface{})
	close(ready)
	r := &RollDPoS{ctx: n.ctx, ready: ready}
	_, base := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts)
	for _, count := range []int{50000, maxLiveBlockActions} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			wire := proto.Clone(base).(*iotextypes.ConsensusMessage)
			actions := make([]*iotextypes.Action, count)
			require.NotEmpty(t, base.GetBlockProposal().Block.Body.Actions)
			for i := range actions {
				actions[i] = base.GetBlockProposal().Block.Body.Actions[0]
			}
			// A decoder reaching this action fails with a different error. The genuine
			// producer header and outer endorsement remain byte-for-byte unchanged.
			actions[count-1] = &iotextypes.Action{}
			wire.GetBlockProposal().Block.Body.Actions = actions
			want := "failed to verify signature in endorsement"
			if count > maxLiveBlockActions {
				want = "too many live block actions"
			}
			start := time.Now()
			for i := 0; i < 3; i++ {
				require.EqualError(t, r.HandleConsensusMsg(wire), want)
			}
			elapsed := time.Since(start)
			t.Logf("three replay attempts with %d actions rejected in %s", count, elapsed)
			// Leave headroom for instrumented builds and shared CI hosts.
			require.Less(t, elapsed, raceTimeScale*time.Second)
		})
	}
	base.Height = n.chain.TipHeight()
	// No FSM exists here: a committed message must be dropped before decoding
	// or emitting any event, using the normal stale-message return convention.
	require.NoError(t, r.HandleConsensusMsg(base))
}

func TestValidateProposalBroadcastRejectsReplayedHeaderBeforeQueue(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 1)
	ts := time.Unix(rlRound0TS, 0)
	n.setClock(ts)
	n.prepare(51, 0)
	ready := make(chan interface{})
	r := &RollDPoS{ctx: n.ctx, ready: ready}
	_, base := mintProposal(t, n.cm, n.chain.TipHash(), keys[3], ts)
	junk := proto.Clone(base).(*iotextypes.ConsensusMessage)
	actions := junk.GetBlockProposal().Block.Body.Actions
	junk.GetBlockProposal().Block.Body.Actions = append(actions, actions[0])
	// Before the consensus starts, the worker remains the only gate.
	require.NoError(t, r.ValidateProposalBroadcast(junk))
	close(ready)
	require.NoError(t, r.ValidateProposalBroadcast(base))
	for _, target := range []string{"message", "endorsement", "timestamp"} {
		bad := proto.Clone(base).(*iotextypes.ConsensusMessage)
		var pb proto.Message = bad
		switch target {
		case "endorsement":
			pb = bad.GetEndorsement()
		case "timestamp":
			pb = bad.GetEndorsement().GetTimestamp()
		}
		pb.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 100, protowire.BytesType), make([]byte, 64)))
		require.NoError(t, r.ValidateProposalBroadcast(bad), target)
		pb.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 100, protowire.BytesType), make([]byte, 513)))
		require.ErrorContains(t, r.ValidateProposalBroadcast(bad), "unknown protobuf fields", target)
	}
	require.EqualError(t, r.ValidateProposalBroadcast(junk), "failed to verify signature in endorsement")
	// Empty messages and unauthenticated future proposals cannot be relayed.
	require.Error(t, r.ValidateProposalBroadcast(&iotextypes.ConsensusMessage{Height: base.Height}))
	future := proto.Clone(junk).(*iotextypes.ConsensusMessage)
	future.Height++
	require.Error(t, r.ValidateProposalBroadcast(future))

	// The footer precheck runs before any footer endorsement is decoded.
	footer := proto.Clone(base).(*iotextypes.ConsensusMessage)
	footer.GetBlockProposal().Block.Footer = &iotextypes.BlockFooter{Endorsements: []*iotextypes.Endorsement{{}}}
	require.EqualError(t, r.ValidateProposalBroadcast(footer), "block proposal must have an empty footer")

	// Standby nodes relay gossip too, so they authenticate as well.
	n.ctx.active = false
	require.EqualError(t, r.ValidateProposalBroadcast(junk), "failed to verify signature in endorsement")
	n.ctx.active = true

	// A correctly signed proposal whose endorsement time precedes the round
	// schedule is a proposer mismatch, not unavailable parent state.
	blk, err := n.cm.MintNewBlock(ts, keys[3], n.chain.TipHash())
	require.NoError(t, err)
	bp := newBlockProposal(blk, nil)
	early, err := endorsement.Endorse(bp, time.Unix(rlGenesisTS-3600, 0), keys[3])
	require.NoError(t, err)
	stale, err := NewEndorsedConsensusMessage(blk.Height(), bp, early[0]).Proto()
	require.NoError(t, err)
	require.EqualError(t, r.ValidateProposalBroadcast(stale), "invalid block proposer")

	// The parent state of the tip may be mid-commit: leave such a proposal to
	// the worker once the outer endorsement verifies; drop an altered body or a
	// parent that is not the tip.
	n.ctx.chain = failingForkChain{n.cm, n.cm.TipHash()}
	require.NoError(t, r.ValidateProposalBroadcast(base))
	require.EqualError(t, r.ValidateProposalBroadcast(junk), "failed to verify signature in endorsement")
	n.ctx.chain = failingForkChain{n.cm, hash.Hash256b([]byte("another tip"))}
	require.ErrorIs(t, r.ValidateProposalBroadcast(base), errParentStateUnavailable)
	n.ctx.chain = n.cm

	// The same applies when the fork succeeds but the nested delegate lookup
	// fails, which Proposer reports as an empty address.
	failLookup := func(uint64, []byte) ([]string, error) { return nil, errors.New("failed to read delegates") }
	n.ctx.roundCalc.delegatesByEpochFunc = failLookup
	n.ctx.roundCalc.proposersByEpochFunc = failLookup
	require.NoError(t, r.ValidateProposalBroadcast(base))
	require.EqualError(t, r.ValidateProposalBroadcast(junk), "failed to verify signature in endorsement")
}

type failingForkChain struct {
	ChainManager
	tip hash.Hash256
}

func (c failingForkChain) TipHash() hash.Hash256 { return c.tip }

func (failingForkChain) Fork(hash.Hash256) (ForkChain, error) {
	return nil, errors.New("failed to get workingset")
}

func TestClassifyProposerErrorsPrefersInvalidTime(t *testing.T) {
	lookup := errors.New("failed to get workingset")
	invalidTime := errors.Wrap(errInvalidCurrentTime, "too early")
	require.NoError(t, classifyProposerErrors(nil, nil))
	for _, errs := range [][]error{{invalidTime, nil}, {nil, invalidTime}, {lookup, invalidTime}, {invalidTime, lookup}} {
		require.EqualError(t, classifyProposerErrors(errs...), "invalid block proposer")
	}
	for _, errs := range [][]error{{lookup, nil}, {nil, lookup}, {lookup, lookup}} {
		require.ErrorIs(t, classifyProposerErrors(errs...), errParentStateUnavailable)
	}
}

func TestConsensusBroadcastVoteAuthentication(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 1)
	ts := time.Unix(rlRound0TS, 0)
	n.setClock(ts)
	n.prepare(51, 0)
	ready := make(chan interface{})
	close(ready)
	r := &RollDPoS{ctx: n.ctx, ready: ready}
	require.Error(t, r.ValidateProposalBroadcast(nil))
	require.Error(t, r.ValidateProposalBroadcast(&iotextypes.ConsensusMessage{}))
	for _, height := range []uint64{51, 52} {
		for _, size := range []int{0, 32} {
			vote := NewConsensusVote(make([]byte, size), PROPOSAL)
			en, err := endorsement.Endorse(vote, ts, keys[0])
			require.NoError(t, err)
			msg, err := NewEndorsedConsensusMessage(height, vote, en[0]).Proto()
			require.NoError(t, err)
			require.NoError(t, r.ValidateProposalBroadcast(msg))
			require.EqualError(t, r.ValidateProposalBroadcast(proto.Clone(msg).(*iotextypes.ConsensusMessage)), "duplicate consensus vote broadcast")
			for _, target := range []string{"message", "vote", "endorsement", "timestamp"} {
				bad := proto.Clone(msg).(*iotextypes.ConsensusMessage)
				var pb proto.Message = bad
				switch target {
				case "vote":
					pb = bad.GetVote()
				case "endorsement":
					pb = bad.GetEndorsement()
				case "timestamp":
					pb = bad.GetEndorsement().GetTimestamp()
				}
				pb.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 100, protowire.BytesType), make([]byte, 64)))
				fresh := &RollDPoS{ctx: n.ctx, ready: ready}
				require.NoError(t, fresh.ValidateProposalBroadcast(bad), target)
				pb.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 100, protowire.BytesType), make([]byte, 513)))
				require.ErrorContains(t, r.ValidateProposalBroadcast(bad), "unknown protobuf fields", target)
			}

			aggregate := proto.Clone(msg).(*iotextypes.ConsensusMessage)
			for _, pb := range []proto.Message{aggregate, aggregate.GetVote(), aggregate.GetEndorsement(), aggregate.GetEndorsement().GetTimestamp()} {
				pb.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 100, protowire.BytesType), make([]byte, 125)))
			}
			fresh := &RollDPoS{ctx: n.ctx, ready: ready}
			require.NoError(t, fresh.ValidateProposalBroadcast(aggregate))
			aggregate.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 100, protowire.BytesType), make([]byte, 126)))
			require.ErrorContains(t, fresh.ValidateProposalBroadcast(aggregate), "unknown protobuf fields")
			// Exercise the wire-size boundary with known fields before authentication.
			for _, wireSize := range []int{4096, 4097} {
				padded := proto.Clone(msg).(*iotextypes.ConsensusMessage)
				padded.Endorsement.Signature = make([]byte, wireSize)
				padded.Endorsement.Signature = padded.Endorsement.Signature[:wireSize-(proto.Size(padded)-wireSize)]
				require.Equal(t, wireSize, proto.Size(padded))
				unready := &RollDPoS{ctx: n.ctx}
				if wireSize == 4096 {
					require.NoError(t, unready.ValidateProposalBroadcast(padded))
				} else {
					require.ErrorContains(t, unready.ValidateProposalBroadcast(padded), "too large")
				}
			}
			bad := proto.Clone(msg).(*iotextypes.ConsensusMessage)
			bad.Endorsement.Signature[0] ^= 1
			require.Error(t, r.ValidateProposalBroadcast(bad))
			bad = proto.Clone(msg).(*iotextypes.ConsensusMessage)
			bad.Endorsement.Signature = make([]byte, 4096)
			require.ErrorContains(t, r.ValidateProposalBroadcast(bad), "too large")
			for _, length := range []int{1, 31, 33} {
				bad = proto.Clone(msg).(*iotextypes.ConsensusMessage)
				bad.GetVote().BlockHash = make([]byte, length)
				require.ErrorContains(t, r.ValidateProposalBroadcast(bad), "hash length")
			}
			unknown, err := endorsement.Endorse(vote, ts, identityset.PrivateKey(25))
			require.NoError(t, err)
			bad.Endorsement = unknown[0].Proto()
			bad.Msg = msg.Msg
			require.Error(t, r.ValidateProposalBroadcast(bad))
			// Parent-state failures must still authenticate the signature and membership.
			original := n.ctx.chain
			for _, lookupErr := range []error{errParentStateUnavailable, factory.ErrNotSupported} {
				n.ctx.chain = voteBroadcastFailingChain{ChainManager: n.cm, err: lookupErr}
				fallback := &RollDPoS{ctx: n.ctx, ready: ready}
				require.NoError(t, fallback.ValidateProposalBroadcast(msg))
				require.EqualError(t, fallback.ValidateProposalBroadcast(msg), "duplicate consensus vote broadcast")
				require.Error(t, r.ValidateProposalBroadcast(bad))
				forged := proto.Clone(msg).(*iotextypes.ConsensusMessage)
				forged.Endorsement.Signature[0] ^= 1
				require.Error(t, r.ValidateProposalBroadcast(forged))
			}
			n.ctx.chain = original
		}
	}

	// Replayed historical COMMIT endorsements wrapped at tip+1/tip+2 must be rejected.
	tipTime, err := n.ctx.Chain().BlockProposeTime(n.ctx.Chain().TipHeight())
	require.NoError(t, err)
	commitVote := NewConsensusVote(make([]byte, 32), COMMIT)
	for _, replayTS := range []time.Time{tipTime, tipTime.Add(-time.Hour), tipTime.Add(-365 * 24 * time.Hour)} {
		en, err := endorsement.Endorse(commitVote, replayTS, keys[1])
		require.NoError(t, err)
		for _, height := range []uint64{51, 52} {
			replayMsg, err := NewEndorsedConsensusMessage(height, commitVote, en[0]).Proto()
			require.NoError(t, err)
			require.ErrorContains(t, r.ValidateProposalBroadcast(replayMsg), "predates the tip block")
		}
	}
}

func TestConsensusBroadcastFutureProposals(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 1)
	ts := time.Unix(rlRound0TS, 0)
	n.setClock(ts)
	n.prepare(51, 0)
	ready := make(chan interface{})
	close(ready)
	r := &RollDPoS{ctx: n.ctx, ready: ready}
	for i := 0; i < 3; i++ {
		blk, err := block.NewBuilder(block.RunnableActions{}).SetHeight(52).SetPrevBlockHash(n.chain.TipHash()).SetTimestamp(ts.Add(time.Duration(i) * time.Millisecond)).SignAndBuild(keys[3])
		require.NoError(t, err)
		bp := newBlockProposal(&blk, nil)
		en, err := endorsement.Endorse(bp, ts, keys[3])
		require.NoError(t, err)
		msg, err := NewEndorsedConsensusMessage(52, bp, en[0]).Proto()
		require.NoError(t, err)
		bad := proto.Clone(msg).(*iotextypes.ConsensusMessage)
		bad.Height = 53
		require.ErrorContains(t, r.ValidateProposalBroadcast(bad), "too far ahead")
		bad = proto.Clone(msg).(*iotextypes.ConsensusMessage)
		bad.Endorsement.Signature[0] ^= 1
		require.Error(t, r.ValidateProposalBroadcast(bad))
		bad = proto.Clone(msg).(*iotextypes.ConsensusMessage)
		bad.GetBlockProposal().Block.Footer = &iotextypes.BlockFooter{Endorsements: []*iotextypes.Endorsement{{}}}
		require.ErrorContains(t, r.ValidateProposalBroadcast(bad), "empty footer")
		unknown, err := endorsement.Endorse(bp, ts, identityset.PrivateKey(25))
		require.NoError(t, err)
		bad = proto.Clone(msg).(*iotextypes.ConsensusMessage)
		bad.Endorsement = unknown[0].Proto()
		require.ErrorContains(t, r.ValidateProposalBroadcast(bad), "unknown consensus delegate")
		if i < 2 {
			require.NoError(t, r.ValidateProposalBroadcast(msg))
		} else {
			require.ErrorContains(t, r.ValidateProposalBroadcast(msg), "too many distinct proposals")
		}
	}
}

type voteBroadcastFailingChain struct {
	ChainManager
	err error
}

func (c voteBroadcastFailingChain) Fork(hash.Hash256) (ForkChain, error) {
	return nil, c.err
}

func TestConsensusBroadcastVoteRoundsAndBounds(t *testing.T) {
	keys, delegates := roundLockKeys()
	n := newRLNode(t, identityset.PrivateKey(25), delegates, keys, 1)
	ts := time.Unix(rlRound0TS, 0)
	n.setClock(ts)
	n.prepare(51, 0)
	ready := make(chan interface{})
	close(ready)
	r := &RollDPoS{ctx: n.ctx, ready: ready}
	for _, height := range []uint64{51, 52} {
		for _, topic := range []ConsensusVoteTopic{PROPOSAL, LOCK, COMMIT} {
			for round := 0; round <= maxVotesPerDelegateTopic; round++ {
				stamp := ts.Add(time.Duration(round) * time.Second)
				n.setClock(stamp)
				vote := NewConsensusVote(make([]byte, 32), topic)
				en, err := endorsement.Endorse(vote, stamp, keys[0])
				require.NoError(t, err)
				msg, err := NewEndorsedConsensusMessage(height, vote, en[0]).Proto()
				require.NoError(t, err)
				if round < maxVotesPerDelegateTopic {
					require.NoError(t, r.ValidateProposalBroadcast(msg))
					require.EqualError(t, r.ValidateProposalBroadcast(proto.Clone(msg).(*iotextypes.ConsensusMessage)), "duplicate consensus vote broadcast")
				} else {
					require.ErrorIs(t, r.ValidateProposalBroadcast(msg), scheme.ErrDuplicateConsensusBroadcast)
					n.setClock(ts.Add(voteBroadcastWindow))
					require.NoError(t, r.ValidateProposalBroadcast(msg))
					next, err := endorsement.Endorse(vote, ts.Add(voteBroadcastWindow), keys[0])
					require.NoError(t, err)
					nextMsg, err := NewEndorsedConsensusMessage(height, vote, next[0]).Proto()
					require.NoError(t, err)
					require.ErrorIs(t, r.ValidateProposalBroadcast(nextMsg), scheme.ErrDuplicateConsensusBroadcast)
					n.setClock(ts.Add(voteBroadcastWindow + time.Second))
					require.NoError(t, r.ValidateProposalBroadcast(nextMsg))

				}
			}
		}
	}
}

func TestConsensusBroadcastVoteCacheEviction(t *testing.T) {
	clk := clock.NewMock()
	r := &RollDPoS{ctx: &rollDPoSCtx{clock: clk}}
	vote := NewConsensusVote(nil, PROPOSAL)
	ens, err := endorsement.Endorse(vote, time.Unix(rlRound0TS, 0), identityset.PrivateKey(0))
	require.NoError(t, err)
	msg, err := NewEndorsedConsensusMessage(1, vote, ens[0]).Proto()
	require.NoError(t, err)
	for height := uint64(1); height <= maxVoteBroadcasts; height++ {
		msg.Height = height
		require.NoError(t, r.limitVoteBroadcast(msg, ens[0]))
	}
	require.Equal(t, maxVoteBroadcasts, r.voteBroadcasts.Len())
	require.Len(t, r.voteBroadcastCounts, maxVoteBroadcasts)
	msg.Height = 1
	require.ErrorIs(t, r.limitVoteBroadcast(msg, ens[0]), scheme.ErrDuplicateConsensusBroadcast)
	msg.Height = maxVoteBroadcasts + 1
	require.NoError(t, r.limitVoteBroadcast(msg, ens[0]))
	msg.Height = 1
	require.NoError(t, r.limitVoteBroadcast(msg, ens[0]))
	require.EqualError(t, r.limitVoteBroadcast(msg, ens[0]), "duplicate consensus vote broadcast")
	require.Equal(t, maxVoteBroadcasts, r.voteBroadcasts.Len())
	require.Len(t, r.voteBroadcastCounts, maxVoteBroadcasts)
}

func TestConsensusBroadcastVoteConcurrentAdmission(t *testing.T) {
	clk := clock.NewMock()
	r := &RollDPoS{ctx: &rollDPoSCtx{clock: clk}}
	vote := NewConsensusVote(nil, COMMIT)
	ens, err := endorsement.Endorse(vote, time.Unix(rlRound0TS, 0), identityset.PrivateKey(0))
	require.NoError(t, err)
	msg, err := NewEndorsedConsensusMessage(51, vote, ens[0]).Proto()
	require.NoError(t, err)
	results := make(chan error, 32)
	for i := 0; i < cap(results); i++ {
		go func() { results <- r.limitVoteBroadcast(msg, ens[0]) }()
	}
	accepted := 0
	for i := 0; i < cap(results); i++ {
		if err := <-results; err == nil {
			accepted++
		} else {
			require.ErrorIs(t, err, scheme.ErrDuplicateConsensusBroadcast)
		}
	}
	require.Equal(t, 1, accepted)
}

func TestConsensusBroadcastVoteDuplicateExpiry(t *testing.T) {
	clk := clock.NewMock()
	r := &RollDPoS{ctx: &rollDPoSCtx{clock: clk}}
	vote := NewConsensusVote(nil, COMMIT)
	ens, err := endorsement.Endorse(vote, clk.Now(), identityset.PrivateKey(0))
	require.NoError(t, err)
	msg, err := NewEndorsedConsensusMessage(51, vote, ens[0]).Proto()
	require.NoError(t, err)
	require.NoError(t, r.limitVoteBroadcast(msg, ens[0]))
	clk.Add(voteDuplicateTTL - time.Nanosecond)
	require.ErrorIs(t, r.limitVoteBroadcast(msg, ens[0]), scheme.ErrDuplicateConsensusBroadcast)
	clk.Add(time.Nanosecond)
	require.NoError(t, r.limitVoteBroadcast(msg, ens[0]))
	require.Equal(t, 2, r.voteBroadcastCounts[voteBroadcastBucket{51, ens[0].Endorser().HexString(), iotextypes.ConsensusVote_COMMIT}])
	clk.Add(voteBroadcastWindow)
	msg.Height++
	require.NoError(t, r.limitVoteBroadcast(msg, ens[0]))
	require.Equal(t, 1, r.voteBroadcasts.Len())
	require.Len(t, r.voteBroadcastTimes, 1)
	require.Len(t, r.voteBroadcastCounts, 1)
}

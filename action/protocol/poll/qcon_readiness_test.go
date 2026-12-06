// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package poll

import (
	"bytes"
	"context"
	"encoding/hex"
	"math/big"
	"testing"

	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/action/protocol/vote"
	"github.com/iotexproject/iotex-core/v2/action/protocol/vote/candidatesutil"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

type guardMapReader struct {
	emptyStateManager
	guards map[[20]byte]*staking.CandidateGuardRecord
	height uint64
	kv     map[string][]byte
}

func (g *guardMapReader) Height() (uint64, error) {
	return g.height, nil
}

func stateMapKey(ns string, key []byte) string {
	return ns + ":" + hex.EncodeToString(key)
}

func (g *guardMapReader) State(s interface{}, opts ...protocol.StateOption) (uint64, error) {
	cfg, err := protocol.CreateStateConfig(opts...)
	if err != nil {
		return 0, err
	}
	if cfg.Namespace == state.StakingNamespace && len(cfg.Key) == 21 && cfg.Key[0] == 14 {
		var cid [20]byte
		copy(cid[:], cfg.Key[1:])
		if rec, ok := g.guards[cid]; ok {
			raw, err := rec.Serialize()
			if err != nil {
				return 0, err
			}
			return g.height, state.Deserialize(s, raw)
		}
	}
	if g.kv != nil {
		if raw, ok := g.kv[stateMapKey(cfg.Namespace, cfg.Key)]; ok {
			return g.height, state.Deserialize(s, raw)
		}
	}
	return 0, errors.Wrapf(state.ErrStateNotExist, "not found")
}

func (g *guardMapReader) PutState(s interface{}, opts ...protocol.StateOption) (uint64, error) {
	cfg, err := protocol.CreateStateConfig(opts...)
	if err != nil {
		return 0, err
	}
	raw, err := state.Serialize(s)
	if err != nil {
		return 0, err
	}
	if g.kv == nil {
		g.kv = make(map[string][]byte)
	}
	g.kv[stateMapKey(cfg.Namespace, cfg.Key)] = raw
	return g.height, nil
}

func (g *guardMapReader) DelState(opts ...protocol.StateOption) (uint64, error) {
	cfg, err := protocol.CreateStateConfig(opts...)
	if err != nil {
		return 0, err
	}
	if g.kv != nil {
		delete(g.kv, stateMapKey(cfg.Namespace, cfg.Key))
	}
	return g.height, nil
}

func testSubRootKey(t *testing.T, fill byte) *signer.PrivateKey {
	k, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, bytes.Repeat([]byte{fill}, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
	require.NoError(t, err)
	return k
}

func TestFilterQConReadyCandidates(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	g.NumDelegates = 4
	g.QConStageABlockHeight = 10
	g.QConDualBlockHeight = 30

	reg := protocol.NewRegistry()
	rp := rolldpos.NewProtocol(4, 4, 2) // epoch size 8 -> epoch 3 is [17..24], epoch 4 is [25..32]
	r.NoError(rp.Register(reg))

	guards := make(map[[20]byte]*staking.CandidateGuardRecord)
	sr := &guardMapReader{guards: guards}

	var all state.CandidateList
	for i := 0; i < 6; i++ {
		addr := identityset.Address(i)
		all = append(all, &state.Candidate{
			Address:  addr.String(),
			Identity: addr.String(),
			Votes:    big.NewInt(int64(1000 - i)),
		})
		// Candidates 1, 2, 3, 5 have complete QCon Stage A guards + SLH-DSA consensus subroot.
		if i == 1 || i == 2 || i == 3 || i == 5 {
			var cid [20]byte
			copy(cid[:], addr.Bytes())
			sub := testSubRootKey(t, byte(10+i))
			guards[cid] = &staking.CandidateGuardRecord{
				Guard: candguard.Guard{
					RootAlgID:          pqcrypto.AlgSLHDSA192s,
					RootPubKey:         bytes.Repeat([]byte{byte(i)}, pqcrypto.AlgSLHDSA192s.PublicKeySize()),
					SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
					ConsensusSubRootPK: sub.PublicKey().Bytes(),
					Generation:         1,
				},
			}
		} else if i == 0 {
			// Candidate 0 has a guard but missing ConsensusSubRootPK -> treated as unready.
			var cid [20]byte
			copy(cid[:], addr.Bytes())
			guards[cid] = &staking.CandidateGuardRecord{
				Guard: candguard.Guard{
					RootAlgID:  pqcrypto.AlgSLHDSA192s,
					RootPubKey: bytes.Repeat([]byte{1}, pqcrypto.AlgSLHDSA192s.PublicKeySize()),
					Generation: 1,
				},
			}
		}
	}

	makeCtx := func(h uint64) context.Context {
		ctx := genesis.WithGenesisContext(context.Background(), g)
		ctx = protocol.WithRegistry(ctx, reg)
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: h})
		return protocol.WithFeatureCtx(ctx)
	}

	// Pre-Stage-A (height 8): returns original sorted list untouched.
	out, err := filterQConReadyCandidates(makeCtx(8), sr, all, 8, 4)
	r.NoError(err)
	r.Equal(all, out)

	// Stage A active but next epoch ends at 24 < QConDualBlockHeight (30): returns original list untouched.
	out, err = filterQConReadyCandidates(makeCtx(16), sr, all, 16, 4)
	r.NoError(err)
	r.Equal(all, out)

	// Height 24 computes epoch 4 (end 32 >= QConDualBlockHeight 30): prioritizes all QCon-ready candidates (1,2,3,5)
	// at the front without truncating the backup pool (0,4).
	out, err = filterQConReadyCandidates(makeCtx(24), sr, all, 24, 4)
	r.NoError(err)
	r.Len(out, 6)
	for idx, wantSeat := range []int{1, 2, 3, 5, 0, 4} {
		r.Equal(identityset.Address(wantSeat).String(), out[idx].Identity)
	}

	// Hard probation on ready seat 1 keeps full 4-seat committee via non-probated backups without collapsing size!
	probation := &vote.ProbationList{
		IntensityRate: 100,
		ProbationInfo: map[string]uint32{
			identityset.Address(1).String(): 1,
		},
	}
	postProbation, err := filterCandidates(out, probation, 25, false, true)
	r.NoError(err)
	prioritized, err := prioritizeQConReadyCandidates(makeCtx(24), sr, postProbation, 32)
	r.NoError(err)
	sh := &Slasher{numCandidateDelegates: 4, numDelegates: 4}
	bps, err := sh.calculateBlockProducer(prioritized)
	r.NoError(err)
	r.Len(bps, 4)
	for idx, wantSeat := range []int{2, 3, 5, 0} {
		r.Equal(identityset.Address(wantSeat).String(), bps[idx].Identity)
	}
	abps, err := sh.calculateActiveBlockProducer(makeCtx(24), bps, 25)
	r.NoError(err)
	r.Len(abps, 4)

	shPool := &Slasher{numCandidateDelegates: 6, numDelegates: 4}
	poolBPs, err := shPool.calculateBlockProducer(prioritized)
	r.NoError(err)
	r.Len(poolBPs, 5)
	abpsPool, err := shPool.calculateActiveBlockProducer(makeCtx(24), poolBPs, 25)
	r.NoError(err)
	r.Len(abpsPool, 4)

	// When fewer than numDelegates (here 3 < 4) are ready, ready candidates stay at front
	// while retaining all remaining candidates so committee size and backups remain intact.
	var addr5 [20]byte
	a5, _ := address.FromString(identityset.Address(5).String())
	copy(addr5[:], a5.Bytes())
	delete(guards, addr5)
	out, err = filterQConReadyCandidates(makeCtx(24), sr, all, 24, 4)
	r.NoError(err)
	r.Len(out, 6)
	for idx, wantSeat := range []int{1, 2, 3, 0, 4, 5} {
		r.Equal(identityset.Address(wantSeat).String(), out[idx].Identity)
	}
}

func testGuardRecord(t *testing.T, fill byte, hasSubRoot bool) *staking.CandidateGuardRecord {
	rec := &staking.CandidateGuardRecord{
		Guard: candguard.Guard{
			RootAlgID:  pqcrypto.AlgSLHDSA192s,
			RootPubKey: bytes.Repeat([]byte{fill}, pqcrypto.AlgSLHDSA192s.PublicKeySize()),
			Generation: 1,
		},
	}
	if hasSubRoot {
		sub := testSubRootKey(t, fill)
		rec.SubRootAlgID = pqcrypto.AlgSLHDSA192s
		rec.ConsensusSubRootPK = sub.PublicKey().Bytes()
	}
	return rec
}

func setTestGuard(guards map[[20]byte]*staking.CandidateGuardRecord, addr address.Address, rec *staking.CandidateGuardRecord) {
	var cid [20]byte
	copy(cid[:], addr.Bytes())
	if rec == nil {
		delete(guards, cid)
		return
	}
	guards[cid] = rec
}

func TestQConReadinessFeatureWithHeightCtxOnlyConsensusLookup(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	g.NumDelegates = 4
	g.EasterBlockHeight = 1
	g.QConStageABlockHeight = 2
	g.QConDualBlockHeight = 9

	reg := protocol.NewRegistry()
	rp := rolldpos.NewProtocol(4, 4, 2) // epoch 1 [1..8], epoch 2 [9..16]
	r.NoError(rp.Register(reg))

	guards := make(map[[20]byte]*staking.CandidateGuardRecord)
	sm := &guardMapReader{guards: guards, height: 8}

	var cands state.CandidateList
	for i := 0; i < 6; i++ {
		addr := identityset.Address(i)
		cands = append(cands, &state.Candidate{
			Address:  addr.String(),
			Identity: addr.String(),
			Votes:    big.NewInt(int64(1000 - i)),
		})
		if i == 1 || i == 2 || i == 3 || i == 5 {
			setTestGuard(guards, addr, testGuardRecord(t, byte(20+i), true))
		}
	}

	nxtKey := candidatesutil.ConstructKey(candidatesutil.NxtCandidateKey)
	_, err := sm.PutState(&cands, protocol.KeyOption(nxtKey[:]), protocol.NamespaceOption(protocol.SystemNamespace))
	r.NoError(err)
	nxtProbKey := candidatesutil.ConstructKey(candidatesutil.NxtProbationKey)
	_, err = sm.PutState(vote.NewProbationList(50), protocol.KeyOption(nxtProbKey[:]), protocol.NamespaceOption(protocol.SystemNamespace))
	r.NoError(err)

	sh, err := NewSlasher(
		nil,
		candidatesutil.CandidatesFromDB,
		candidatesutil.ProbationListFromDB,
		candidatesutil.UnproductiveDelegateFromDB,
		nil,
		6, 4, 50, 1, 1, 50,
	)
	r.NoError(err)

	// Consensus/StateCommittee lookup contexts attach FeatureWithHeightCtx ONLY (no FeatureCtx).
	fwOnlyCtx := protocol.WithFeatureWithHeightCtx(
		genesis.WithGenesisContext(
			protocol.WithRegistry(context.Background(), reg),
			g,
		),
	)

	bpsNext, _, err := sh.GetBlockProducers(fwOnlyCtx, sm, true)
	r.NoError(err)
	r.Len(bpsNext, 6)
	for idx, wantSeat := range []int{1, 2, 3, 5, 0, 4} {
		r.Equal(identityset.Address(wantSeat).String(), bpsNext[idx].Identity)
	}

	// Even when numCandidateDelegates (6) > numDelegates (4), crypto.SortCandidates must
	// select all 4 active block producers exclusively from the QCon-ready tier {1,2,3,5}.
	abpsNext, _, err := sh.GetActiveBlockProducers(fwOnlyCtx, sm, true)
	r.NoError(err)
	r.Len(abpsNext, 4)
	abpIDs := make(map[string]bool, 4)
	for _, c := range abpsNext {
		abpIDs[c.Identity] = true
	}
	for _, wantSeat := range []int{1, 2, 3, 5} {
		r.True(abpIDs[identityset.Address(wantSeat).String()])
	}
}

func TestQConReadinessFrozenMatchesIndexerAcrossEpochsAndMidEpochDual(t *testing.T) {
	r := require.New(t)
	g := genesis.TestDefault()
	g.NumDelegates = 4
	g.NumCandidateDelegates = 6
	g.EasterBlockHeight = 1
	g.HawaiiBlockHeight = 1000 // keeps CurrentEpochProductivity off so stub productivity works directly
	g.QConStageABlockHeight = 2
	g.QConDualBlockHeight = 24 // mid-epoch 3 [17..24] at epochLastHeight, then epoch 4 [25..32]

	reg := protocol.NewRegistry()
	rp := rolldpos.NewProtocol(4, 4, 2) // epoch size 8: E1=[1..8], E2=[9..16], E3=[17..24], E4=[25..32]
	r.NoError(rp.Register(reg))

	indexer, err := NewCandidateIndexer(db.NewMemKVStore())
	r.NoError(err)
	r.NoError(indexer.Start(context.Background()))

	guards := make(map[[20]byte]*staking.CandidateGuardRecord)
	sm := &guardMapReader{guards: guards, height: 17}

	var rawCands state.CandidateList
	for i := 0; i < 6; i++ {
		addr := identityset.Address(i)
		rawCands = append(rawCands, &state.Candidate{
			Address:  addr.String(),
			Identity: addr.String(),
			Votes:    big.NewInt(int64(1000 - i)),
		})
	}
	// Candidate 3 is ready before block 24 (transition height); 0,1,2,4,5 initially unready.
	setTestGuard(guards, identityset.Address(3), testGuardRecord(t, 33, true))

	curKey := candidatesutil.ConstructKey(candidatesutil.CurCandidateKey)
	curProbKey := candidatesutil.ConstructKey(candidatesutil.CurProbationKey)
	_, err = sm.PutState(&rawCands, protocol.KeyOption(curKey[:]), protocol.NamespaceOption(protocol.SystemNamespace))
	r.NoError(err)
	_, err = sm.PutState(vote.NewProbationList(50), protocol.KeyOption(curProbKey[:]), protocol.NamespaceOption(protocol.SystemNamespace))
	r.NoError(err)
	r.NoError(indexer.PutCandidateList(17, &rawCands))
	r.NoError(indexer.PutProbationList(17, vote.NewProbationList(50)))

	sh, err := NewSlasher(
		func(start, end uint64) (map[string]uint64, error) {
			prod := make(map[string]uint64)
			for h := start; h <= end; h++ {
				prod[identityset.Address(int(h%4)).String()]++
			}
			return prod, nil
		},
		candidatesutil.CandidatesFromDB,
		candidatesutil.ProbationListFromDB,
		candidatesutil.UnproductiveDelegateFromDB,
		indexer,
		6, 4, 50, 1, 1, 50,
	)
	r.NoError(err)

	makeExecCtx := func(h uint64, tip uint64) context.Context {
		ctx := genesis.WithGenesisContext(context.Background(), g)
		ctx = protocol.WithRegistry(ctx, reg)
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{
			BlockHeight: h,
			Producer:    identityset.Address(0),
		})
		ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{
			Tip: protocol.TipInfo{Height: tip},
		})
		ctx = protocol.WithFeatureWithHeightCtx(ctx)
		return protocol.WithFeatureCtx(ctx)
	}
	fwOnlyCtx := protocol.WithFeatureWithHeightCtx(
		genesis.WithGenesisContext(
			protocol.WithRegistry(context.Background(), reg),
			g,
		),
	)

	// Blocks 17..22 are pre-Dual Stage A: even if candidate 5 enrolls at height 18,
	// GetCandidates(..., false) must not shift epoch 3 mid-epoch before QConDualBlockHeight - 1 (23).
	setTestGuard(guards, identityset.Address(5), testGuardRecord(t, 55, true))
	sm.height = 18
	preBoundaryCands, _, err := sh.GetCandidates(fwOnlyCtx, sm, false)
	r.NoError(err)
	for idx, wantSeat := range []int{0, 1, 2, 3, 4, 5} {
		r.Equal(identityset.Address(wantSeat).String(), preBoundaryCands[idx].Identity)
	}
	preBoundaryABPs, _, err := sh.GetActiveBlockProducers(fwOnlyCtx, sm, false)
	r.NoError(err)
	idxE3Before, err := sh.GetABPFromIndexer(fwOnlyCtx, 17)
	r.NoError(err)
	r.Equal(preBoundaryABPs, idxE3Before)

	// At boundaryHeight = 23 (QConDualBlockHeight - 1), candidate 5 IS guarded -> consensus & committee see {3, 5} prioritized first.
	sm.height = 23
	boundaryCands, _, err := sh.GetCandidates(fwOnlyCtx, sm, false)
	r.NoError(err)
	for idx, wantSeat := range []int{3, 5, 0, 1, 2, 4} {
		r.Equal(identityset.Address(wantSeat).String(), boundaryCands[idx].Identity)
	}
	boundaryABPs, _, err := sh.GetActiveBlockProducers(fwOnlyCtx, sm, false)
	r.NoError(err)
	r.Len(boundaryABPs, 4)
	boundarySet := make(map[string]bool, 4)
	for _, c := range boundaryABPs {
		boundarySet[c.Identity] = true
	}
	r.True(boundarySet[identityset.Address(3).String()])
	r.True(boundarySet[identityset.Address(5).String()])

	// Block 24 CreatePreStates (both epochLastHeight probation write AND atMidEpochDual freeze)
	// must NOT return early on probation write: it freezes QConReady.17 from block 23's guards!
	sm.height = 24
	r.NoError(sh.CreatePreStates(makeExecCtx(24, 23), sm, indexer))

	// Simulate mid-block/late-epoch 24 guard mutations: candidate 2 becomes ready while candidate 5 drops!
	setTestGuard(guards, identityset.Address(2), testGuardRecord(t, 22, true))
	setTestGuard(guards, identityset.Address(5), nil)

	// Frozen epoch 3 reads MUST stay equal to boundaryABPs, matching GetABPFromIndexer(17)!
	abpsAfterMidMutation, _, err := sh.GetActiveBlockProducers(fwOnlyCtx, sm, false)
	r.NoError(err)
	idxE3Frozen, err := sh.GetABPFromIndexer(fwOnlyCtx, 17)
	r.NoError(err)
	r.Equal(boundaryABPs, abpsAfterMidMutation)
	r.Equal(boundaryABPs, idxE3Frozen)

	// Prepare epoch 4 (25..32) PutPollResult during block 24 post-state (ready now: {2, 3})
	// and check readFromNext=true at boundary 24 prioritizes {2, 3} first.
	nxtKey := candidatesutil.ConstructKey(candidatesutil.NxtCandidateKey)
	_, err = sm.PutState(&rawCands, protocol.KeyOption(nxtKey[:]), protocol.NamespaceOption(protocol.SystemNamespace))
	r.NoError(err)
	r.NoError(indexer.PutCandidateList(25, &rawCands))

	expectedE4Cands, _, err := sh.GetCandidates(fwOnlyCtx, sm, true)
	r.NoError(err)
	for idx, wantSeat := range []int{2, 3, 0, 1, 4, 5} {
		r.Equal(identityset.Address(wantSeat).String(), expectedE4Cands[idx].Identity)
	}
	expectedE4, _, err := sh.GetActiveBlockProducers(fwOnlyCtx, sm, true)
	r.NoError(err)
	r.Len(expectedE4, 4)
	e4Set := make(map[string]bool, 4)
	for _, c := range expectedE4 {
		e4Set[c.Identity] = true
	}
	r.True(e4Set[identityset.Address(2).String()])
	r.True(e4Set[identityset.Address(3).String()])

	// Block 25 CreatePreStates freezes QConReady.25 at epoch start from height 24's guards.
	sm.height = 25
	r.NoError(sh.CreatePreStates(makeExecCtx(25, 24), sm, indexer))

	// Mid-epoch 4 mutations at height 27: candidate 4 becomes ready while candidate 2 rotates/clears!
	setTestGuard(guards, identityset.Address(4), testGuardRecord(t, 44, true))
	setTestGuard(guards, identityset.Address(2), nil)
	sm.height = 27

	// Live epoch 4 GetActiveBlockProducers AND GetABPFromIndexer(25) must BOTH remain frozen at expectedE4!
	abpsE4Live, _, err := sh.GetActiveBlockProducers(fwOnlyCtx, sm, false)
	r.NoError(err)
	abpsE4Indexer, err := sh.GetABPFromIndexer(fwOnlyCtx, 25)
	r.NoError(err)
	r.Equal(expectedE4, abpsE4Live)
	r.Equal(expectedE4, abpsE4Indexer)
}

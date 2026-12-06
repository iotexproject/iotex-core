// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/qcon"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/state"
)

type genAtHeight struct {
	blkHeight uint64
	gen       uint64
}

type candState struct {
	mu           sync.Mutex
	idx          int
	wallet       *Wallet
	candID       [20]byte
	name         string
	rootKey      *signer.PrivateKey
	subRootKey   *signer.PrivateKey
	generation   uint64
	nonce        uint64
	subtreeSeq   uint64
	opCounter    uint64
	isDelegate   bool
	canRotate    bool
	readOnly     bool
	minHeight    uint64
	subRootByGen map[uint64]*signer.PrivateKey
	genHistory   []genAtHeight
}

// RunCandGuardWorkload executes IIP-66 Candidate Guard stress, epoch checkpoint submission,
// and concurrent adversarial fuzzing.
func RunCandGuardWorkload(
	ctx context.Context,
	pool *EndpointPool,
	wallets []*Wallet,
	stats *WorkloadStats,
	cfg Config,
	xmssPK [52]byte,
	xmssAltPK [52]byte,
) error {
	domain := candguard.QConDomain(pool.ChainID, pool.GenesisHash)
	numCands := len(wallets)
	if numCands > 26 {
		numCands = 26
	}
	if numCands < 2 {
		return fmt.Errorf("candguard workload requires at least 2 funded wallets, got %d", len(wallets))
	}

	cands := make([]*candState, numCands)
	regAmount := unit.ConvertIotxToRau(1_200_000).String()

	// Parallel candidate registration + BindCandidateGuard setup.
	var setupWG sync.WaitGroup
	setupErrs := make([]error, numCands)
	for i := 0; i < numCands; i++ {
		setupWG.Add(1)
		go func(i int) {
			defer setupWG.Done()
			w := wallets[i]
			var cid [20]byte
			copy(cid[:], w.Addr.Bytes())
			name := fmt.Sprintf("pqdel%02d", i)

			// Ensure candidate exists first so we have its stable CandidateID before deriving keys.
			candResp := &iotextypes.CandidateV2{}
			_, rerr := pool.ReadStakingState(ctx, iotexapi.ReadStakingDataMethod_CANDIDATE_BY_ADDRESS, &iotexapi.ReadStakingDataRequest{
				Request: &iotexapi.ReadStakingDataRequest_CandidateByAddress_{
					CandidateByAddress: &iotexapi.ReadStakingDataRequest_CandidateByAddress{OwnerAddr: w.AddrStr},
				},
			}, candResp)
			if rerr == nil && candResp.GetOwnerAddress() != "" {
				if idAddr, perr := address.FromString(candResp.GetId()); perr == nil && len(idAddr.Bytes()) == 20 {
					copy(cid[:], idAddr.Bytes())
				}
				if candResp.GetName() != "" {
					name = candResp.GetName()
				}
			} else {
				regAct, err := action.NewCandidateRegister(name, w.AddrStr, w.AddrStr, w.AddrStr, regAmount, 1, true, nil)
				if err != nil {
					setupErrs[i] = err
					return
				}
				stats.TxCreated.Add(1)
				_, rcpt, lat, err := SignAndSend(ctx, pool, w, regAct, 2_000_000, cfg.GasPrice, true)
				if err != nil {
					setupErrs[i] = fmt.Errorf("register cand %d: %w", i, err)
					return
				}
				stats.TxAccepted.Add(1)
				if rcpt.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
					setupErrs[i] = fmt.Errorf("register cand %d failed status %d: %s", i, rcpt.GetStatus(), rcpt.GetExecutionRevertMsg())
					return
				}
				stats.TxConfirmed.Add(1)
				stats.TotalGasConsumed.Add(rcpt.GetGasConsumed())
				stats.RecordLatency(lat)
			}

			ownerSecret := w.PriKey.Bytes()
			rootKey, err := deriveCandRootKey(domain, ownerSecret, cid, 1)
			if err != nil {
				setupErrs[i] = err
				return
			}
			subKey, err := deriveCandSubRootKey(domain, ownerSecret, cid, 1)
			if err != nil {
				setupErrs[i] = err
				return
			}

			cs := &candState{
				idx:          i,
				wallet:       w,
				candID:       cid,
				name:         name,
				rootKey:      rootKey,
				subRootKey:   subKey,
				generation:   1,
				nonce:        0,
				subtreeSeq:   1,
				isDelegate:   i < 24,
				canRotate:    i >= 20 || (numCands <= 20 && i == numCands-1), // exercise rotation even in smaller setups while keeping checkpoint delegates stable
				subRootByGen: map[uint64]*signer.PrivateKey{1: subKey},
				genHistory:   []genAtHeight{{blkHeight: 0, gen: 1}},
			}

			// Check if CandidateGuard is already bound and recover deterministic keys across rotations.
			rawGuard, readH, gerr := pool.ReadStakingRaw(ctx, staking.ReadMethodCandidateGuard, cid[:])
			if gerr == nil && len(rawGuard) > 0 {
				var rec staking.CandidateGuardRecord
				if derr := rec.Deserialize(rawGuard); derr == nil && rec.IsGuarded() {
					cs.generation = rec.Generation
					cs.nonce = rec.Nonce
					cs.minHeight = readH
					cs.subtreeSeq = nextCandSubtreeSeq(ctx, pool, cid, rec.MinSubtreeSeqFloor, readH)
					recovRoot, recovSub := resolveExistingCandKeys(domain, ownerSecret, cid, rec.Generation, rec.RootPubKey, rec.ConsensusSubRootPK)
					if recovRoot == nil {
						// Externally rotated to an unknown key; exclude from write/checkpoint scheduling.
						cs.readOnly = true
						cands[i] = cs
						return
					}
					cs.rootKey = recovRoot
					cs.subRootKey = recovSub
					cs.subRootByGen = map[uint64]*signer.PrivateKey{}
					if recovSub != nil {
						cs.subRootByGen[rec.Generation] = recovSub
					}
					cs.genHistory = []genAtHeight{{blkHeight: 0, gen: rec.Generation}}
					cands[i] = cs
					return
				}
			}

			bind := &candguard.BindCandidateGuard{
				CandidateID:        cid,
				RootAlgID:          pqcrypto.AlgSLHDSA192s,
				RootPubKey:         rootKey.PublicKey().Bytes(),
				SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
				ConsensusSubRootPK: subKey.PublicKey().Bytes(),
			}
			var owner [20]byte
			copy(owner[:], w.Addr.Bytes())
			bind.AcceptSig, err = rootKey.Sign([]byte(candguard.AcceptContext), candguard.EncodeAccept(domain, cid, 1, owner, bind.RootAlgID, bind.RootPubKey, [64]byte{}))
			if err != nil {
				setupErrs[i] = err
				return
			}
			bind.SubRootAcceptSig, err = subKey.Sign([]byte(candguard.SubRootAcceptContext), candguard.EncodeSubRootAccept(domain, cid, 1, bind.SubRootAlgID, bind.ConsensusSubRootPK, [64]byte{}))
			if err != nil {
				setupErrs[i] = err
				return
			}
			bindAct := action.NewBindCandidateGuard(bind)
			gas, err := bindAct.IntrinsicGas()
			if err != nil {
				setupErrs[i] = err
				return
			}
			stats.TxCreated.Add(1)
			_, rcpt, lat, err := SignAndSend(ctx, pool, w, bindAct, gas+20_000, cfg.GasPrice, true)
			if err != nil {
				setupErrs[i] = fmt.Errorf("bind cand %d: %w", i, err)
				return
			}
			stats.TxAccepted.Add(1)
			if rcpt.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
				setupErrs[i] = fmt.Errorf("bind cand %d status %d: %s", i, rcpt.GetStatus(), rcpt.GetExecutionRevertMsg())
				return
			}
			stats.TxConfirmed.Add(1)
			stats.TotalGasConsumed.Add(rcpt.GetGasConsumed())
			stats.RecordLatency(lat)
			cs.minHeight = rcpt.GetBlkHeight()
			cands[i] = cs
		}(i)
	}
	setupWG.Wait()
	for i, serr := range setupErrs {
		if serr != nil {
			return fmt.Errorf("candguard setup[%d]: %w", i, serr)
		}
	}

	sponsor := wallets[numCands-1]
	if len(wallets) > numCands {
		sponsor = wallets[numCands]
	}

	signOp := func(cs *candState, op *candguard.GuardedCandidateOp, anchorH uint64, anchorHash [32]byte, sponsorAddr []byte) (*action.GuardedCandidateOp, error) {
		op.CandidateID = cs.candID
		op.Generation = cs.generation
		op.Nonce = cs.nonce
		op.AnchorHeight = anchorH
		op.AnchorHash = anchorHash
		op.Deadline = anchorH + 1000
		op.Sponsor = sponsorAddr
		msg, err := candguard.EncodeCall(domain, cs.candID, op)
		if err != nil {
			return nil, err
		}
		if op.Sig, err = cs.rootKey.Sign([]byte(candguard.CallContext), msg); err != nil {
			return nil, err
		}
		return action.NewGuardedCandidateOp(op), nil
	}

	buildSubtreeCert := func(cs *candState, seq, epoch uint64, pk [52]byte) ([]byte, error) {
		sc := qcon.SubtreeCert{
			Version:      1,
			SignerRole:   qcon.SignerRoleRoot,
			SubtreeAlgID: 0x30,
			CandidateID:  cs.candID,
			Generation:   cs.generation,
			SubtreeSeq:   seq,
			StartEpoch:   epoch,
			EndEpoch:     epoch,
			XMSSPubKey:   pk,
		}
		signed, err := qcon.IssueSubtreeCert(domain, sc, cs.rootKey)
		if err != nil {
			return nil, err
		}
		return signed.MarshalBinary()
	}

	settleDur := AdvSettleDuration(cfg.BlockInterval)

	// Filter out read-only candidates whose keys were rotated in a previous run.
	writable := make([]*candState, 0, len(cands))
	for _, cs := range cands {
		if !cs.readOnly {
			writable = append(writable, cs)
		}
	}
	if len(writable) == 0 {
		return fmt.Errorf("candguard: all %d candidates have unknown rotated root keys", len(cands))
	}

	// Build address -> candState index for dynamic committee lookup on any cluster size (4..24+ delegates).
	candByAddr := make(map[string]*candState, len(writable))
	for _, cs := range writable {
		candByAddr[cs.wallet.AddrStr] = cs
	}

	// Background epoch checkpoint submitter (runs until ctx.Done()).
	// Tracks epoch transitions & live active block producers without archive historical-state queries.
	startCheckpointEpoch := uint64(2)
	if m0, merr := pool.GetChainMeta(ctx); merr == nil && m0.GetEpoch() != nil && m0.GetEpoch().GetNum() >= 2 {
		// Wait for an epoch that begins strictly after setupWG bound all candidate guards.
		startCheckpointEpoch = m0.GetEpoch().GetNum() + 1
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		submitted := map[uint64]bool{}
		epStart := map[uint64]uint64{}
		epProducers := map[uint64][]string{}
		nextEpoch := startCheckpointEpoch
		diagLogged := map[string]bool{}
		logOnce := func(k string, msg string) {
			if !diagLogged[k] {
				diagLogged[k] = true
				stats.RecordError(fmt.Errorf("checkpoint[%d]: %s", nextEpoch, msg))
			}
		}
		pollInterval := cfg.BlockInterval / 2
		if pollInterval < 150*time.Millisecond {
			pollInterval = 150 * time.Millisecond
		}
		ticker := time.NewTicker(pollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				meta, err := pool.GetChainMeta(ctx)
				if err != nil || meta.GetEpoch() == nil {
					continue
				}
				curEp := meta.GetEpoch().GetNum()
				curStart := meta.GetEpoch().GetHeight()
				if curEp == 0 || curStart == 0 {
					continue
				}
				epStart[curEp] = curStart
				if _, ok := epProducers[curEp]; !ok {
					if resp, rerr := pool.Next().ReadState(ctx, &iotexapi.ReadStateRequest{
						ProtocolID: []byte("poll"),
						MethodName: []byte("ActiveBlockProducersByEpoch"),
						Arguments:  [][]byte{[]byte(strconv.FormatUint(curEp, 10))},
					}); rerr == nil && len(resp.GetData()) > 0 {
						var cl state.CandidateList
						if derr := cl.Deserialize(resp.GetData()); derr == nil && len(cl) > 0 {
							addrs := make([]string, 0, len(cl))
							for _, c := range cl {
								addrs = append(addrs, c.Address)
							}
							epProducers[curEp] = addrs
						}
					}
				}
				if curEp <= nextEpoch {
					continue
				}
				if submitted[nextEpoch] {
					nextEpoch++
					continue
				}
				nextStart, okStart := epStart[nextEpoch+1]
				if !okStart || nextStart <= 1 {
					// If an epoch boundary jumped, try computing from current epoch start.
					if curEp == nextEpoch+1 && curStart > 1 {
						nextStart = curStart
					} else {
						nextEpoch++
						continue
					}
				}
				endH := nextStart - 1
				if meta.GetHeight() <= endH+1 {
					continue
				}
				termHash, err := pool.GetBlockHash(ctx, endH)
				if err != nil {
					logOnce("term_hash", fmt.Sprintf("GetBlockHash(%d) failed: %v", endH, err))
					continue
				}
				bpAddrs := epProducers[nextEpoch]
				if len(bpAddrs) == 0 {
					// Fallback: read ActiveBlockProducersByEpoch at tip.
					if resp, rerr := pool.Next().ReadState(ctx, &iotexapi.ReadStateRequest{
						ProtocolID: []byte("poll"),
						MethodName: []byte("ActiveBlockProducersByEpoch"),
						Arguments:  [][]byte{[]byte(strconv.FormatUint(nextEpoch, 10))},
					}); rerr == nil && len(resp.GetData()) > 0 {
						var cl state.CandidateList
						if derr := cl.Deserialize(resp.GetData()); derr == nil {
							for _, c := range cl {
								bpAddrs = append(bpAddrs, c.Address)
							}
						}
					}
				}
				epochStartH := epStart[nextEpoch]
				type commSigner struct {
					cs  *candState
					gen uint64
					sk  *signer.PrivateKey
				}
				var stableSigners, rotatingSigners []commSigner
				for _, addrStr := range bpAddrs {
					cs, ok := candByAddr[addrStr]
					if !ok {
						continue
					}
					cs.mu.Lock()
					gen := cs.generation
					if epochStartH > 0 && len(cs.genHistory) > 0 {
						gen = cs.genHistory[0].gen
						for _, gh := range cs.genHistory {
							if gh.blkHeight < epochStartH {
								gen = gh.gen
							}
						}
					}
					sk := cs.subRootByGen[gen]
					canRot := cs.canRotate
					cs.mu.Unlock()
					if sk == nil {
						continue
					}
					item := commSigner{cs: cs, gen: gen, sk: sk}
					if canRot {
						rotatingSigners = append(rotatingSigners, item)
					} else {
						stableSigners = append(stableSigners, item)
					}
				}
				commSigners := append(stableSigners, rotatingSigners...)
				quorum := (len(bpAddrs)*2)/3 + 1
				if quorum < 17 {
					quorum = 17
				}
				if len(bpAddrs) < 17 || len(commSigners) < quorum {
					logOnce("quorum", fmt.Sprintf("matched %d/%d bpInfos (need >=%d for EpochFinalityCheckpoint)", len(commSigners), len(bpAddrs), quorum))
					nextEpoch++
					continue
				}
				commSigners = commSigners[:quorum]
				cp := &qcon.EpochFinalityCheckpoint{
					EpochNum:               nextEpoch,
					TerminalHeight:         endH,
					TerminalBlockHash:      termHash,
					EpochStateCommitment:   sha256.Sum256(binary.BigEndian.AppendUint64([]byte("epoch-state-"), nextEpoch)),
					NextEpochCommitteeRoot: sha256.Sum256(binary.BigEndian.AppendUint64([]byte("next-comm-"), nextEpoch)),
				}
				signers := make([]qcon.EpochFinalSigner, len(commSigners))
				var swg sync.WaitGroup
				signErrs := make([]error, len(commSigners))
				for i, entry := range commSigners {
					swg.Add(1)
					go func(i int, e commSigner) {
						defer swg.Done()
						signers[i], signErrs[i] = qcon.SignEpochFinal(domain, cp, e.cs.candID, e.gen, e.sk)
					}(i, entry)
				}
				swg.Wait()
				signOK := true
				for _, se := range signErrs {
					if se != nil {
						signOK = false
						stats.RecordError(se)
						break
					}
				}
				if !signOK {
					nextEpoch++
					continue
				}
				// Sort signers by CandidateID ascending as required by qcon.VerifyEpochFinalityCheckpoint.
				for a := 0; a < len(signers); a++ {
					for b := a + 1; b < len(signers); b++ {
						if bytes.Compare(signers[a].CandidateID[:], signers[b].CandidateID[:]) > 0 {
							signers[a], signers[b] = signers[b], signers[a]
						}
					}
				}
				cp.Signers = signers
				cpAct := action.NewSubmitEpochCheckpoint(cp)
				cpGas, err := cpAct.IntrinsicGas()
				if err != nil {
					stats.RecordError(err)
					nextEpoch++
					continue
				}
				rcpt, err := SubmitValid(ctx, pool, sponsor, cpAct, cpGas+20_000, cfg.GasPrice, settleDur, stats, fmt.Sprintf("epoch %d checkpoint", nextEpoch))
				if err == nil && rcpt != nil && rcpt.GetStatus() == uint64(iotextypes.ReceiptStatus_Success) {
					stats.CheckpointsSubmitted.Add(1)
					submitted[nextEpoch] = true
				}
				nextEpoch++
			}
		}
	}()

	// Run valid + adversarial workers over writable candidates.
	workers := cfg.Workers
	if workers > len(writable) {
		workers = len(writable)
	}
	if workers < 2 && len(writable) >= 2 {
		workers = 2
	}
	if workers < 1 {
		workers = 1
	}
	var seqCounter atomic.Uint64
	seqCounter.Store(100)

	for wID := 0; wID < workers; wID++ {
		wg.Add(1)
		var shard []*candState
		for j := wID; j < len(writable); j += workers {
			shard = append(shard, writable[j])
		}
		go func(wID int, wShard []*candState) {
			defer wg.Done()
			step := 0
			for {
				select {
				case <-ctx.Done():
					return
				default:
				}
				cs := wShard[step%len(wShard)]
				meta, err := pool.GetChainMeta(ctx)
				if err != nil || meta.GetHeight() < 2 {
					time.Sleep(100 * time.Millisecond)
					continue
				}
				anchorH := meta.GetHeight() - 1
				anchorHash, err := pool.GetBlockHash(ctx, anchorH)
				if err != nil {
					time.Sleep(100 * time.Millisecond)
					continue
				}
				curEpoch := uint64(1)
				if meta.GetEpoch() != nil && meta.GetEpoch().GetNum() > 0 {
					curEpoch = meta.GetEpoch().GetNum()
				}
				// VerifyCertificate accepts StartEpoch == epoch or epoch+1, so targeting
				// curEpoch+1 stays valid across both the current and next epoch.
				certEpoch := curEpoch + 1

				// Trigger adversarial suite at period 7 (coprime to 5 ops and shard sizes <= 6).
				if step%7 == 6 {
					runCandGuardAdversarial(ctx, pool, cs, wallets, anchorH, anchorHash, certEpoch, domain, xmssPK, xmssAltPK, cfg, stats, &seqCounter)
					step++
					continue
				}

				cs.mu.Lock()
				opKind := int(cs.opCounter % 5)
				cs.opCounter++
				var act *action.GuardedCandidateOp
				var newRoot *signer.PrivateKey
				var newSub *signer.PrivateKey
				var expectedSeq uint64

				switch opKind {
				case 0: // OpPublishSubtreeCert
					expectedSeq = cs.subtreeSeq
					certBytes, cerr := buildSubtreeCert(cs, expectedSeq, certEpoch, xmssPK)
					if cerr == nil {
						act, err = signOp(cs, &candguard.GuardedCandidateOp{
							Op:          candguard.OpPublishSubtreeCert,
							SubtreeCert: certBytes,
						}, anchorH, anchorHash, nil)
					} else {
						err = cerr
					}
				case 1: // OpUpdateProfile
					newName := fmt.Sprintf("pqd%02d%x", cs.idx, seqCounter.Add(1)&0xffff)
					act, err = signOp(cs, &candguard.GuardedCandidateOp{
						Op:   candguard.OpUpdateProfile,
						Name: newName,
					}, anchorH, anchorHash, nil)
				case 2: // OpSetRewardRouting
					act, err = signOp(cs, &candguard.GuardedCandidateOp{
						Op: candguard.OpSetRewardRouting,
						RewardRouting: &candguard.RewardRouting{
							RewardAddress:      cs.candID[:],
							BlockCommissionBps: 1500,
							EpochCommissionBps: 2000,
						},
					}, anchorH, anchorHash, nil)
				case 3: // OpSetConsensusSubRoot (only on rotatable candidates so epoch checkpoints stay consistent)
					if !cs.canRotate {
						expectedSeq = cs.subtreeSeq
						certBytes, cerr := buildSubtreeCert(cs, expectedSeq, certEpoch, xmssPK)
						if cerr == nil {
							act, err = signOp(cs, &candguard.GuardedCandidateOp{
								Op:          candguard.OpPublishSubtreeCert,
								SubtreeCert: certBytes,
							}, anchorH, anchorHash, nil)
						} else {
							err = cerr
						}
						opKind = 0
					} else {
						newSub, err = deriveCandSubRootKey(domain, cs.wallet.PriKey.Bytes(), cs.candID, cs.generation+1)
						if err == nil {
							op := &candguard.GuardedCandidateOp{
								CandidateID:        cs.candID,
								Generation:         cs.generation,
								Nonce:              cs.nonce,
								AnchorHeight:       anchorH,
								AnchorHash:         anchorHash,
								Deadline:           anchorH + 1000,
								Op:                 candguard.OpSetConsensusSubRoot,
								SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
								ConsensusSubRootPK: newSub.PublicKey().Bytes(),
								MinSubtreeSeqFloor: cs.subtreeSeq,
							}
							var call []byte
							call, err = candguard.EncodeCall(domain, cs.candID, op)
							if err == nil {
								op.Sig, err = cs.rootKey.Sign([]byte(candguard.CallContext), call)
							}
							if err == nil {
								op.SubRootAcceptSig, err = newSub.Sign([]byte(candguard.SubRootAcceptContext),
									candguard.EncodeSubRootAccept(domain, cs.candID, cs.generation+1, pqcrypto.AlgSLHDSA192s, op.ConsensusSubRootPK, sha512.Sum512(call)))
							}
							if err == nil {
								act = action.NewGuardedCandidateOp(op)
							}
						}
					}
				case 4: // OpRotateRoot (only on rotatable candidates)
					if !cs.canRotate {
						newName := fmt.Sprintf("pqd%02d%x", cs.idx, seqCounter.Add(1)&0xffff)
						act, err = signOp(cs, &candguard.GuardedCandidateOp{
							Op:   candguard.OpUpdateProfile,
							Name: newName,
						}, anchorH, anchorHash, nil)
						opKind = 1
					} else {
						newRoot, err = deriveCandRootKey(domain, cs.wallet.PriKey.Bytes(), cs.candID, cs.generation+1)
						if err == nil {
							op := &candguard.GuardedCandidateOp{
								CandidateID:  cs.candID,
								Generation:   cs.generation,
								Nonce:        cs.nonce,
								AnchorHeight: anchorH,
								AnchorHash:   anchorHash,
								Deadline:     anchorH + 1000,
								Op:           candguard.OpRotateRoot,
								NewRootGuard: &candguard.NewRootGuard{
									RootAlgID:  pqcrypto.AlgSLHDSA192s,
									RootPubKey: newRoot.PublicKey().Bytes(),
								},
							}
							var call []byte
							call, err = candguard.EncodeCall(domain, cs.candID, op)
							if err == nil {
								op.Sig, err = cs.rootKey.Sign([]byte(candguard.CallContext), call)
							}
							if err == nil {
								var owner [20]byte
								copy(owner[:], cs.wallet.Addr.Bytes())
								op.NewRootGuard.AcceptSig, err = newRoot.Sign([]byte(candguard.AcceptContext),
									candguard.EncodeAccept(domain, cs.candID, cs.generation+1, owner, pqcrypto.AlgSLHDSA192s, op.NewRootGuard.RootPubKey, sha512.Sum512(call)))
							}
							if err == nil {
								act = action.NewGuardedCandidateOp(op)
							}
						}
					}
				}

				if err != nil {
					cs.mu.Unlock()
					stats.RecordError(err)
					step++
					continue
				}

				gas, gerr := act.IntrinsicGas()
				if gerr != nil {
					cs.mu.Unlock()
					stats.RecordError(gerr)
					step++
					continue
				}
				rcpt, serr := SubmitValid(ctx, pool, cs.wallet, act, gas+30_000, cfg.GasPrice, settleDur, stats, fmt.Sprintf("cand %d op %d", cs.idx, opKind))
				if serr != nil {
					// Resync guard counters from chain if submission/receipt failed.
					resyncCandGuardState(ctx, pool, cs)
					cs.mu.Unlock()
					step++
					continue
				}
				if rcpt.GetBlkHeight() > cs.minHeight {
					cs.minHeight = rcpt.GetBlkHeight()
				}
				if rcpt.GetStatus() == uint64(iotextypes.ReceiptStatus_Success) {
					cs.nonce++
					switch opKind {
					case 0:
						cs.subtreeSeq = expectedSeq + 1
						stats.SubtreeCertsPublished.Add(1)
					case 3:
						cs.generation++
						cs.subRootKey = newSub
						cs.subRootByGen[cs.generation] = newSub
						cs.genHistory = append(cs.genHistory, genAtHeight{blkHeight: rcpt.GetBlkHeight(), gen: cs.generation})
					case 4:
						cs.generation++
						cs.rootKey = newRoot
						cs.subRootKey = nil
						cs.genHistory = append(cs.genHistory, genAtHeight{blkHeight: rcpt.GetBlkHeight(), gen: cs.generation})
					}
				} else {
					resyncCandGuardState(ctx, pool, cs)
				}
				cs.mu.Unlock()
				step++
			}
		}(wID, shard)
	}

	wg.Wait()
	return nil
}

func deriveCandRootKey(domain [32]byte, ownerSecret []byte, cid [20]byte, gen uint64) (*signer.PrivateKey, error) {
	secretTag := sha256.Sum256(ownerSecret)
	return NewDeterministicSLHDSAKey(fmt.Sprintf("pqai-cand-root-%x-%x-%x-gen-%d", domain[:8], secretTag[:16], cid, gen))
}

func deriveCandSubRootKey(domain [32]byte, ownerSecret []byte, cid [20]byte, gen uint64) (*signer.PrivateKey, error) {
	secretTag := sha256.Sum256(ownerSecret)
	return NewDeterministicSLHDSAKey(fmt.Sprintf("pqai-cand-sub-%x-%x-%x-gen-%d", domain[:8], secretTag[:16], cid, gen))
}

func resolveExistingCandKeys(domain [32]byte, ownerSecret []byte, cid [20]byte, gen uint64, rootPK, subPK []byte) (*signer.PrivateKey, *signer.PrivateKey) {
	var recovRoot, recovSub *signer.PrivateKey
	for g := gen; g >= 1; g-- {
		if recovRoot == nil {
			if k, err := deriveCandRootKey(domain, ownerSecret, cid, g); err == nil && bytes.Equal(k.PublicKey().Bytes(), rootPK) {
				recovRoot = k
			}
		}
		if recovSub == nil && len(subPK) > 0 {
			if k, err := deriveCandSubRootKey(domain, ownerSecret, cid, g); err == nil && bytes.Equal(k.PublicKey().Bytes(), subPK) {
				recovSub = k
			}
		}
		if recovRoot != nil && (len(subPK) == 0 || recovSub != nil) {
			break
		}
	}
	return recovRoot, recovSub
}

func nextCandSubtreeSeq(ctx context.Context, pool *EndpointPool, cid [20]byte, floor, minHeight uint64) uint64 {
	high := floor
	if rawCur, _, err := pool.ReadStakingRawAtHeight(ctx, staking.ReadMethodConsensusCursor, cid[:], minHeight); err == nil && len(rawCur) > 0 {
		var cur staking.ConsensusCursorRecord
		if derr := cur.Deserialize(rawCur); derr == nil && cur.HighestSubtreeSeq > high {
			high = cur.HighestSubtreeSeq
		}
	}
	if rawCerts, _, err := pool.ReadStakingRawAtHeight(ctx, staking.ReadMethodCandidateSubtreeCerts, cid[:], minHeight); err == nil && len(rawCerts) > 0 {
		if certs, derr := staking.DecodeSubtreeCertList(rawCerts); derr == nil {
			for _, stored := range certs {
				if parsed, perr := candguard.ParseCertificate(stored.Certificate); perr == nil && parsed.Sequence > high {
					high = parsed.Sequence
				}
			}
		}
	}
	return high + 1
}

func resyncCandGuardState(ctx context.Context, pool *EndpointPool, cs *candState) {
	raw, readH, err := pool.ReadStakingRawAtHeight(ctx, staking.ReadMethodCandidateGuard, cs.candID[:], cs.minHeight)
	if err != nil || len(raw) == 0 {
		return
	}
	var rec staking.CandidateGuardRecord
	if err := rec.Deserialize(raw); err == nil && rec.IsGuarded() {
		if rec.Generation < cs.generation || (rec.Generation == cs.generation && rec.Nonce < cs.nonce) {
			return
		}
		if readH > cs.minHeight {
			cs.minHeight = readH
		}
		cs.generation = rec.Generation
		cs.nonce = rec.Nonce
		nextSeq := nextCandSubtreeSeq(ctx, pool, cs.candID, rec.MinSubtreeSeqFloor, cs.minHeight)
		if nextSeq > cs.subtreeSeq {
			cs.subtreeSeq = nextSeq
		}
	}
}

func runCandGuardAdversarial(
	ctx context.Context,
	pool *EndpointPool,
	cs *candState,
	wallets []*Wallet,
	anchorH uint64,
	anchorHash [32]byte,
	curEpoch uint64,
	domain [32]byte,
	xmssPK [52]byte,
	xmssAltPK [52]byte,
	cfg Config,
	stats *WorkloadStats,
	seqCounter *atomic.Uint64,
) {
	settleDur := AdvSettleDuration(cfg.BlockInterval)
	submitAdv := func(w *Wallet, act ActionPayload, gas uint64, expectRejectOrFail bool) {
		if !expectRejectOrFail {
			if ctx.Err() != nil {
				return
			}
			stats.AdversarialSent.Add(1)
			rpcCtx, rpcCancel := context.WithTimeout(context.Background(), 5*time.Second)
			actHash, _, _, err := SignAndSend(rpcCtx, pool, w, act, gas, cfg.GasPrice, false)
			rpcCancel()
			if err != nil {
				if isTransportOrCancelErr(err) {
					stats.AdversarialUnresolved.Add(1)
					stats.InvariantFailures.Add(1)
					stats.RecordError(fmt.Errorf("ambiguous transport failure on cand %d: %v", cs.idx, err))
					return
				}
				stats.AdversarialRejected.Add(1)
				return
			}
			waitCtx, waitCancel := context.WithTimeout(context.Background(), settleDur)
			rcpt, _, rerr := pool.WaitReceipt(waitCtx, actHash, settleDur)
			waitCancel()
			if rerr != nil || rcpt == nil {
				stats.AdversarialUnresolved.Add(1)
				stats.InvariantFailures.Add(1)
				stats.RecordError(fmt.Errorf("unresolved adversarial tx %s on cand %d: %v", actHash, cs.idx, rerr))
				return
			}
			if rcpt.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
				stats.AdversarialFailedOnChain.Add(1)
			}
			return
		}
		SubmitAdversarial(ctx, pool, w, act, gas, cfg.GasPrice, settleDur, stats,
			fmt.Sprintf("ADVERSARIAL BUG: %T unexpectedly succeeded on guarded cand %d", act, cs.idx))
	}

	// 1. Classical CandidateUpdate & CandidateTransferOwnership on a guarded candidate (must fail!).
	if upd, err := action.NewCandidateUpdate("hackedname", "", ""); err == nil {
		submitAdv(cs.wallet, upd, 2_000_000, true)
	}
	if xfer, err := action.NewCandidateTransferOwnership(wallets[(cs.idx+1)%len(wallets)].AddrStr, nil); err == nil {
		submitAdv(cs.wallet, xfer, 2_000_000, true)
	}

	cs.mu.Lock()
	gen := cs.generation
	nonce := cs.nonce
	rootKey := cs.rootKey
	candID := cs.candID
	cs.mu.Unlock()

	buildSigned := func(op *candguard.GuardedCandidateOp) *action.GuardedCandidateOp {
		msg, err := candguard.EncodeCall(domain, candID, op)
		if err != nil {
			return nil
		}
		op.Sig, err = rootKey.Sign([]byte(candguard.CallContext), msg)
		if err != nil {
			return nil
		}
		return action.NewGuardedCandidateOp(op)
	}

	// 2. Wrong AnchorHash (1-bit flipped).
	badHash := anchorHash
	badHash[0] ^= 0x01
	if act := buildSigned(&candguard.GuardedCandidateOp{
		CandidateID: candID, Generation: gen, Nonce: nonce,
		AnchorHeight: anchorH, AnchorHash: badHash, Deadline: anchorH + 50,
		Op: candguard.OpUpdateProfile, Name: "badanchor",
	}); act != nil {
		g, _ := act.IntrinsicGas()
		submitAdv(cs.wallet, act, g+20_000, true)
	}

	// 3. Future AnchorHeight & expired Deadline.
	if act := buildSigned(&candguard.GuardedCandidateOp{
		CandidateID: candID, Generation: gen, Nonce: nonce,
		AnchorHeight: anchorH + 5000, AnchorHash: anchorHash, Deadline: anchorH + 5100,
		Op: candguard.OpUpdateProfile, Name: "futureanc",
	}); act != nil {
		g, _ := act.IntrinsicGas()
		submitAdv(cs.wallet, act, g+20_000, true)
	}
	if anchorH > 2 {
		if oldHash, herr := pool.GetBlockHash(ctx, 1); herr == nil {
			if act := buildSigned(&candguard.GuardedCandidateOp{
				CandidateID: candID, Generation: gen, Nonce: nonce,
				AnchorHeight: 1, AnchorHash: oldHash, Deadline: 2,
				Op: candguard.OpUpdateProfile, Name: "expiredop",
			}); act != nil {
				g, _ := act.IntrinsicGas()
				submitAdv(cs.wallet, act, g+20_000, true)
			}
		}
	}

	// 4. Tampered 1-bit SLH-DSA signature.
	if act := buildSigned(&candguard.GuardedCandidateOp{
		CandidateID: candID, Generation: gen, Nonce: nonce,
		AnchorHeight: anchorH, AnchorHash: anchorHash, Deadline: anchorH + 50,
		Op: candguard.OpUpdateProfile, Name: "tampersig",
	}); act != nil {
		gCopy := *act.Guard()
		gCopy.Sig = append([]byte(nil), gCopy.Sig...)
		gCopy.Sig[0] ^= 0x01
		badAct := action.NewGuardedCandidateOp(&gCopy)
		g, _ := badAct.IntrinsicGas()
		submitAdv(cs.wallet, badAct, g+20_000, true)
	}

	// 5. Oversized payload (> 36KB limit).
	bigName := strings.Repeat("a", 37000)
	if act := action.NewGuardedCandidateOp(&candguard.GuardedCandidateOp{
		CandidateID: candID, Generation: gen, Nonce: nonce,
		AnchorHeight: anchorH, AnchorHash: anchorHash, Deadline: anchorH + 50,
		Op: candguard.OpUpdateProfile, Name: bigName,
		Sig: make([]byte, 16224),
	}); act != nil {
		submitAdv(cs.wallet, act, 10_000_000, true)
	}

	// 6. Concurrent conflicting ops with identical (Generation, Nonce) racing across endpoints!
	cs.mu.Lock()
	raceGen := cs.generation
	raceNonce := cs.nonce
	raceSeq := cs.subtreeSeq
	sc1, err1 := qcon.IssueSubtreeCert(domain, qcon.SubtreeCert{
		Version: 1, SignerRole: qcon.SignerRoleRoot, SubtreeAlgID: 0x30,
		CandidateID: candID, Generation: raceGen, SubtreeSeq: raceSeq,
		StartEpoch: curEpoch, EndEpoch: curEpoch, XMSSPubKey: xmssPK,
	}, cs.rootKey)
	sc2, err2 := qcon.IssueSubtreeCert(domain, qcon.SubtreeCert{
		Version: 1, SignerRole: qcon.SignerRoleRoot, SubtreeAlgID: 0x30,
		CandidateID: candID, Generation: raceGen, SubtreeSeq: raceSeq,
		StartEpoch: curEpoch, EndEpoch: curEpoch, XMSSPubKey: xmssAltPK,
	}, cs.rootKey)
	if err1 == nil && err2 == nil {
		raw1, _ := sc1.MarshalBinary()
		raw2, _ := sc2.MarshalBinary()
		op1 := buildSigned(&candguard.GuardedCandidateOp{
			CandidateID: candID, Generation: raceGen, Nonce: raceNonce,
			AnchorHeight: anchorH, AnchorHash: anchorHash, Deadline: anchorH + 200,
			Op: candguard.OpPublishSubtreeCert, SubtreeCert: raw1,
		})
		op2 := buildSigned(&candguard.GuardedCandidateOp{
			CandidateID: candID, Generation: raceGen, Nonce: raceNonce,
			AnchorHeight: anchorH, AnchorHash: anchorHash, Deadline: anchorH + 200,
			Op: candguard.OpPublishSubtreeCert, SubtreeCert: raw2,
		})
		if op1 != nil && op2 != nil {
			g1, _ := op1.IntrinsicGas()
			g2, _ := op2.IntrinsicGas()
			sponsorA := wallets[(cs.idx+1)%len(wallets)]
			sponsorB := wallets[(cs.idx+2)%len(wallets)]

			var raceWG sync.WaitGroup
			var successes atomic.Int32
			var winnerIdx atomic.Int32
			var maxRaceH atomic.Uint64
			winnerIdx.Store(-1)
			for k, pair := range []struct {
				w   *Wallet
				act *action.GuardedCandidateOp
				gas uint64
				ep  int
			}{
				{sponsorA, op1, g1 + 30_000, 0},
				{sponsorB, op2, g2 + 30_000, len(pool.Clients) - 1},
			} {
				raceWG.Add(1)
				go func(idx int, w *Wallet, act *action.GuardedCandidateOp, gas uint64, ep int) {
					defer raceWG.Done()
					if ctx.Err() != nil {
						return
					}
					w.LockSend()
					if ctx.Err() != nil {
						w.UnlockSend()
						return
					}
					n := w.PopNonce()
					elp := (&action.EnvelopeBuilder{}).SetChainID(pool.ChainID).SetNonce(n).SetGasLimit(gas).SetGasPrice(cfg.GasPrice).SetAction(act).Build()
					selp, serr := action.Sign(elp, w.PriKey)
					if serr != nil {
						w.RollbackNonce(n)
						w.UnlockSend()
						return
					}
					stats.AdversarialSent.Add(1)
					rpcCtx, rpcCancel := context.WithTimeout(context.Background(), 5*time.Second)
					h, serr := pool.SendSealed(rpcCtx, pool.Clients[ep], selp)
					rpcCancel()
					if serr != nil {
						if isTransportOrCancelErr(serr) {
							stats.AdversarialUnresolved.Add(1)
							stats.InvariantFailures.Add(1)
							stats.RecordError(fmt.Errorf("ambiguous race transport failure on cand %d: %v", cs.idx, serr))
						} else {
							stats.AdversarialRejected.Add(1)
						}
						if strings.Contains(serr.Error(), "nonce") {
							syncCtx, syncCancel := context.WithTimeout(context.Background(), 3*time.Second)
							_ = w.Sync(syncCtx, pool)
							syncCancel()
						} else {
							w.RollbackNonce(n)
						}
						w.UnlockSend()
						return
					}
					w.UnlockSend()
					waitCtx, waitCancel := context.WithTimeout(context.Background(), settleDur)
					rcpt, _, rerr := pool.WaitReceipt(waitCtx, h, settleDur)
					waitCancel()
					if rerr != nil || rcpt == nil {
						stats.AdversarialUnresolved.Add(1)
						stats.InvariantFailures.Add(1)
						stats.RecordError(fmt.Errorf("unresolved race tx %s on cand %d: %v", h, cs.idx, rerr))
						return
					}
					for {
						curH := maxRaceH.Load()
						if rcpt.GetBlkHeight() <= curH || maxRaceH.CompareAndSwap(curH, rcpt.GetBlkHeight()) {
							break
						}
					}
					if rcpt.GetStatus() == uint64(iotextypes.ReceiptStatus_Success) {
						successes.Add(1)
						winnerIdx.CompareAndSwap(-1, int32(idx))
					} else {
						stats.AdversarialFailedOnChain.Add(1)
					}
				}(k, pair.w, pair.act, pair.gas, pair.ep)
			}
			raceWG.Wait()
			if h := maxRaceH.Load(); h > cs.minHeight {
				cs.minHeight = h
			}
			if successes.Load() > 1 {
				stats.AdversarialUnexpectedPass.Add(1)
				stats.RecordError(fmt.Errorf("RACE BUG: both conflicting ops at (gen=%d, nonce=%d) succeeded", raceGen, raceNonce))
			} else if successes.Load() == 1 {
				cs.nonce++
				cs.subtreeSeq = raceSeq + 1
				stats.SubtreeCertsPublished.Add(1)
				// 7. Duplicate SubtreeSeq with a DIFFERENT CertID at next nonce (must fail!).
				loserCert := sc2
				if winnerIdx.Load() == 1 {
					loserCert = sc1
				}
				if dupRaw, derr := loserCert.MarshalBinary(); derr == nil {
					if dupOp := buildSigned(&candguard.GuardedCandidateOp{
						CandidateID: candID, Generation: raceGen, Nonce: cs.nonce,
						AnchorHeight: anchorH, AnchorHash: anchorHash, Deadline: anchorH + 200,
						Op: candguard.OpPublishSubtreeCert, SubtreeCert: dupRaw,
					}); dupOp != nil {
						dg, _ := dupOp.IntrinsicGas()
						// Unlock while submitting dupOp so it doesn't hold cs.mu unnecessarily
						cs.mu.Unlock()
						submitAdv(cs.wallet, dupOp, dg+30_000, true)
						cs.mu.Lock()
					}
				}
			}
		}
	}
	resyncCandGuardState(ctx, pool, cs)
	cs.mu.Unlock()
	_ = seqCounter
}

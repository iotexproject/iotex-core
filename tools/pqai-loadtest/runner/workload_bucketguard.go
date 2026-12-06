// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package runner

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
)

type bucketState struct {
	mu           sync.Mutex
	idx          int
	bucketIndex  uint64
	owner        *Wallet
	guardKey     *signer.PrivateKey
	generation   uint64
	nonce        uint64
	candName     string
	candID       []byte
	duration     uint32
	autoStake    bool
	minHeight    uint64
	lastSignedOp *action.GuardedBucketOp
}

// RunBucketGuardWorkload executes IIP-65 Quantum-Safe Bucket stress and adversarial fuzzing.
func RunBucketGuardWorkload(
	ctx context.Context,
	pool *EndpointPool,
	wallets []*Wallet,
	stats *WorkloadStats,
	cfg Config,
) error {
	if len(wallets) < 3 {
		return fmt.Errorf("bucketguard workload requires at least 3 funded wallets, got %d", len(wallets))
	}
	domain := bucketguard.NewDomain(pool.ChainID, pool.GenesisHash)

	// Ensure at least 2 registered candidates exist so OpChangeCandidate can bounce between them.
	candNames := []string{"pqbktcand0", "pqbktcand1"}
	candOwners := make([]*Wallet, 2)
	candIDs := make([][]byte, 2)
	regAmt := unit.ConvertIotxToRau(1_200_000).String()
	for i := 0; i < 2; i++ {
		w := wallets[len(wallets)-1-i]
		// Check if wallet already owns a candidate.
		candResp := &iotextypes.CandidateV2{}
		_, err := pool.ReadStakingState(ctx, iotexapi.ReadStakingDataMethod_CANDIDATE_BY_ADDRESS, &iotexapi.ReadStakingDataRequest{
			Request: &iotexapi.ReadStakingDataRequest_CandidateByAddress_{
				CandidateByAddress: &iotexapi.ReadStakingDataRequest_CandidateByAddress{OwnerAddr: w.AddrStr},
			},
		}, candResp)
		if err != nil || candResp.GetName() == "" {
			// Also check by name.
			candByName := &iotextypes.CandidateV2{}
			_, nerr := pool.ReadStakingState(ctx, iotexapi.ReadStakingDataMethod_CANDIDATE_BY_NAME, &iotexapi.ReadStakingDataRequest{
				Request: &iotexapi.ReadStakingDataRequest_CandidateByName_{
					CandidateByName: &iotexapi.ReadStakingDataRequest_CandidateByName{CandName: candNames[i]},
				},
			}, candByName)
			if nerr == nil && candByName.GetName() != "" {
				candNames[i] = candByName.GetName()
				if idAddr, perr := address.FromString(candByName.GetId()); perr == nil {
					candIDs[i] = idAddr.Bytes()
				} else if oa, perr := address.FromString(candByName.GetOwnerAddress()); perr == nil {
					candIDs[i] = oa.Bytes()
				}
			} else {
				regAct, rerr := action.NewCandidateRegister(candNames[i], w.AddrStr, w.AddrStr, w.AddrStr, regAmt, 1, true, nil)
				if rerr != nil {
					return rerr
				}
				stats.TxCreated.Add(1)
				_, rcpt, lat, serr := SignAndSend(ctx, pool, w, regAct, 2_000_000, cfg.GasPrice, true)
				if serr != nil {
					return fmt.Errorf("bucketguard register candidate %d: %w", i, serr)
				}
				stats.TxAccepted.Add(1)
				if rcpt.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
					return fmt.Errorf("bucketguard register candidate %d status %d", i, rcpt.GetStatus())
				}
				stats.TxConfirmed.Add(1)
				stats.TotalGasConsumed.Add(rcpt.GetGasConsumed())
				stats.RecordLatency(lat)
				candIDs[i] = w.Addr.Bytes()
			}
		} else {
			candNames[i] = candResp.GetName()
			if idAddr, perr := address.FromString(candResp.GetId()); perr == nil {
				candIDs[i] = idAddr.Bytes()
			} else {
				candIDs[i] = w.Addr.Bytes()
			}
		}
		candOwners[i] = w
	}

	numBuckets := cfg.Workers
	if numBuckets < 4 {
		numBuckets = 4
	}
	if numBuckets > len(wallets) {
		numBuckets = len(wallets)
	}
	buckets := make([]*bucketState, numBuckets)
	stakeAmt := unit.ConvertIotxToRau(1_000).String()

	// Create 1 fresh native bucket per worker and bind a BucketGuard.
	var setupWG sync.WaitGroup
	setupErrs := make([]error, numBuckets)
	for i := 0; i < numBuckets; i++ {
		setupWG.Add(1)
		go func(i int) {
			defer setupWG.Done()
			w := wallets[i]
			cIdx := i % 2

			// Snapshot pre-existing buckets (such as self-stake or endorsed buckets)
			// and reuse any non-autostake, active bucket whose deterministic guard key we control.
			preExisting := make(map[uint64]bool)
			var reused *bucketState
			preVbl := &iotextypes.VoteBucketList{}
			if _, err := pool.ReadStakingState(ctx, iotexapi.ReadStakingDataMethod_BUCKETS_BY_VOTER, &iotexapi.ReadStakingDataRequest{
				Request: &iotexapi.ReadStakingDataRequest_BucketsByVoter{
					BucketsByVoter: &iotexapi.ReadStakingDataRequest_VoteBucketsByVoter{
						VoterAddress: w.AddrStr,
						Pagination:   &iotexapi.PaginationParam{Offset: 0, Limit: 200},
					},
				},
			}, preVbl); err == nil {
				for _, b := range preVbl.GetBuckets() {
					preExisting[b.GetIndex()] = true
					if reused != nil || b.GetAutoStake() {
						continue
					}
					if ut := b.GetUnstakeStartTime(); ut != nil && ut.AsTime().Unix() != 0 {
						continue
					}
					g := &iotextypes.BucketGuard{}
					readH, gerr := pool.ReadStakingState(ctx, iotexapi.ReadStakingDataMethod_BUCKET_GUARD, &iotexapi.ReadStakingDataRequest{
						Request: &iotexapi.ReadStakingDataRequest_BucketGuard_{
							BucketGuard: &iotexapi.ReadStakingDataRequest_BucketGuard{Index: b.GetIndex()},
						},
					}, g)
					if gerr != nil || g.GetGeneration() == 0 {
						continue
					}
					if k, kerr := deriveBucketGuardKey(domain, w.PriKey.Bytes(), b.GetIndex(), g.GetGeneration()); kerr == nil && bytes.Equal(k.PublicKey().Bytes(), g.GetPublicKey()) {
						cName := candNames[cIdx]
						cID := candIDs[cIdx]
						candByAddr := &iotextypes.CandidateV2{}
						if _, cerr := pool.ReadStakingState(ctx, iotexapi.ReadStakingDataMethod_CANDIDATE_BY_ADDRESS, &iotexapi.ReadStakingDataRequest{
							Request: &iotexapi.ReadStakingDataRequest_CandidateByAddress_{
								CandidateByAddress: &iotexapi.ReadStakingDataRequest_CandidateByAddress{OwnerAddr: b.GetCandidateAddress()},
							},
						}, candByAddr); cerr == nil && candByAddr.GetName() != "" {
							cName = candByAddr.GetName()
							if idAddr, perr := address.FromString(candByAddr.GetId()); perr == nil {
								cID = idAddr.Bytes()
							} else if oa, perr := address.FromString(candByAddr.GetOwnerAddress()); perr == nil {
								cID = oa.Bytes()
							}
						}
						dur := b.GetStakedDuration()
						if dur == 0 {
							dur = 7
						}
						reused = &bucketState{
							idx:         i,
							bucketIndex: b.GetIndex(),
							owner:       w,
							guardKey:    k,
							generation:  g.GetGeneration(),
							nonce:       g.GetNonce(),
							candName:    cName,
							candID:      cID,
							duration:    dur,
							autoStake:   false,
							minHeight:   readH,
						}
					}
				}
			}
			if reused != nil {
				buckets[i] = reused
				return
			}

			csAct, err := action.NewCreateStake(candNames[cIdx], stakeAmt, 7, false, nil)
			if err != nil {
				setupErrs[i] = err
				return
			}
			stats.TxCreated.Add(1)
			_, rcpt, lat, err := SignAndSend(ctx, pool, w, csAct, 1_500_000, cfg.GasPrice, true)
			if err != nil {
				setupErrs[i] = fmt.Errorf("create stake %d: %w", i, err)
				return
			}
			stats.TxAccepted.Add(1)
			if rcpt.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
				setupErrs[i] = fmt.Errorf("create stake %d status %d: %s", i, rcpt.GetStatus(), rcpt.GetExecutionRevertMsg())
				return
			}
			stats.TxConfirmed.Add(1)
			stats.TotalGasConsumed.Add(rcpt.GetGasConsumed())
			stats.RecordLatency(lat)

			// Find newly created unguarded bucket owned by w, waiting for multi-node state replication
			// up to the confirming receipt block height if needed.
			var targetIdx uint64
			found := false
			var readErr error
			waitDeadline := time.Now().Add(5 * time.Second)
			for !found {
				vbl := &iotextypes.VoteBucketList{}
				if _, err := pool.ReadStakingState(ctx, iotexapi.ReadStakingDataMethod_BUCKETS_BY_VOTER, &iotexapi.ReadStakingDataRequest{
					Request: &iotexapi.ReadStakingDataRequest_BucketsByVoter{
						BucketsByVoter: &iotexapi.ReadStakingDataRequest_VoteBucketsByVoter{
							VoterAddress: w.AddrStr,
							Pagination:   &iotexapi.PaginationParam{Offset: 0, Limit: 200},
						},
					},
				}, vbl); err != nil {
					readErr = err
				} else {
					readErr = nil
					for j := len(vbl.GetBuckets()) - 1; j >= 0; j-- {
						b := vbl.GetBuckets()[j]
						if preExisting[b.GetIndex()] || b.GetAutoStake() {
							continue
						}
						g := &iotextypes.BucketGuard{}
						_, gerr := pool.ReadStakingState(ctx, iotexapi.ReadStakingDataMethod_BUCKET_GUARD, &iotexapi.ReadStakingDataRequest{
							Request: &iotexapi.ReadStakingDataRequest_BucketGuard_{
								BucketGuard: &iotexapi.ReadStakingDataRequest_BucketGuard{Index: b.GetIndex()},
							},
						}, g)
						if gerr != nil || g.GetGeneration() == 0 {
							targetIdx = b.GetIndex()
							found = true
							break
						}
					}
				}
				if found || time.Now().After(waitDeadline) {
					break
				}
				select {
				case <-ctx.Done():
					setupErrs[i] = ctx.Err()
					return
				case <-time.After(150 * time.Millisecond):
				}
			}
			if !found {
				if readErr != nil {
					setupErrs[i] = fmt.Errorf("read buckets %d: %w", i, readErr)
				} else {
					setupErrs[i] = fmt.Errorf("no unguarded bucket found for wallet %s", w.AddrStr)
				}
				return
			}

			gKey, err := deriveBucketGuardKey(domain, w.PriKey.Bytes(), targetIdx, 1)
			if err != nil {
				setupErrs[i] = err
				return
			}
			pub := gKey.PublicKey().Bytes()
			accSig, err := gKey.Sign([]byte(bucketguard.AcceptContext),
				bucketguard.EncodeAccept(domain, targetIdx, 1, w.Addr, pqcrypto.AlgSLHDSA192s, pub, [bucketguard.CallHashLen]byte{}))
			if err != nil {
				setupErrs[i] = err
				return
			}
			bindAct := action.NewBindBucketGuard(&bucketguard.BindBucketGuard{
				BucketIndex: targetIdx,
				AlgID:       pqcrypto.AlgSLHDSA192s,
				PublicKey:   pub,
				AcceptSig:   accSig,
			})
			gas, err := bindAct.IntrinsicGas()
			if err != nil {
				setupErrs[i] = err
				return
			}
			stats.TxCreated.Add(1)
			_, bRcpt, bLat, err := SignAndSend(ctx, pool, w, bindAct, gas+20_000, cfg.GasPrice, true)
			if err != nil {
				setupErrs[i] = fmt.Errorf("bind bucket %d: %w", targetIdx, err)
				return
			}
			stats.TxAccepted.Add(1)
			if bRcpt.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
				setupErrs[i] = fmt.Errorf("bind bucket %d status %d: %s", targetIdx, bRcpt.GetStatus(), bRcpt.GetExecutionRevertMsg())
				return
			}
			stats.TxConfirmed.Add(1)
			stats.TotalGasConsumed.Add(bRcpt.GetGasConsumed())
			stats.RecordLatency(bLat)

			buckets[i] = &bucketState{
				idx:         i,
				bucketIndex: targetIdx,
				owner:       w,
				guardKey:    gKey,
				generation:  1,
				nonce:       0,
				candName:    candNames[cIdx],
				candID:      candIDs[cIdx],
				duration:    7,
				autoStake:   false,
				minHeight:   bRcpt.GetBlkHeight(),
			}
		}(i)
	}
	setupWG.Wait()
	for i, serr := range setupErrs {
		if serr != nil {
			return fmt.Errorf("bucketguard setup[%d]: %w", i, serr)
		}
	}

	wrapEthContainer := func(sender *Wallet, act *action.GuardedBucketOp, gas uint64) (*action.SealedEnvelope, error) {
		data, err := act.EthData()
		if err != nil {
			return nil, err
		}
		stakingAddr, err := address.FromString(address.StakingProtocolAddr)
		if err != nil {
			return nil, err
		}
		to := common.BytesToAddress(stakingAddr.Bytes())
		n := sender.PopNonce()
		tx := types.MustSignNewTx(
			sender.PriKey.EcdsaPrivateKey().(*ecdsa.PrivateKey),
			types.LatestSignerForChainID(new(big.Int).SetUint64(uint64(pool.EVMNetworkID))),
			&types.LegacyTx{Nonce: n, GasPrice: cfg.GasPrice, Gas: gas, To: &to, Value: new(big.Int), Data: data},
		)
		raw, err := tx.MarshalBinary()
		if err != nil {
			sender.RollbackNonce(n)
			return nil, err
		}
		_, sig, pub, err := action.ExtractTypeSigPubkey(tx)
		if err != nil {
			sender.RollbackNonce(n)
			return nil, err
		}
		core, err := action.EthRawToContainer(pool.ChainID, hex.EncodeToString(raw))
		if err != nil {
			sender.RollbackNonce(n)
			return nil, err
		}
		return (&action.Deserializer{}).SetEvmNetworkID(pool.EVMNetworkID).ActionToSealedEnvelope(&iotextypes.Action{
			Core:         core,
			SenderPubKey: pub.Bytes(),
			Signature:    sig,
			Encoding:     iotextypes.Encoding_TX_CONTAINER,
		})
	}

	var wg sync.WaitGroup
	for wID := 0; wID < numBuckets; wID++ {
		wg.Add(1)
		go func(wID int) {
			defer wg.Done()
			bs := buckets[wID]
			step := 0
			for {
				select {
				case <-ctx.Done():
					return
				default:
				}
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

				// Trigger adversarial rounds at a coprime period (every 5th step)
				// so all 4 valid operation kinds (0..3, including OpTransfer) remain reachable.
				if step%5 == 4 {
					runBucketGuardAdversarial(ctx, pool, bs, wallets, candNames, candIDs, anchorH, anchorHash[:], domain, cfg, stats)
					step++
					continue
				}

				bs.mu.Lock()
				opKind := step % 4
				var op *bucketguard.GuardedBucketOp
				var newKey *signer.PrivateKey
				var newOwner *Wallet
				var nextCandIdx int

				switch opKind {
				case 0: // OpRestake
					newDur := bs.duration + 7
					if newDur > 1050 {
						// checkRestake rejects duration reductions before maturity; hold at cap.
						newDur = 1050
					}
					op = &bucketguard.GuardedBucketOp{
						BucketIndex:  bs.bucketIndex,
						Generation:   bs.generation,
						Nonce:        bs.nonce,
						Deadline:     anchorH + 1000,
						AnchorHeight: anchorH,
						AnchorHash:   anchorHash[:],
						Op:           bucketguard.OpRestake,
						Duration:     newDur,
						AutoStake:    false,
					}
				case 1: // OpChangeCandidate
					nextCandIdx = 1
					if bs.candName == candNames[1] {
						nextCandIdx = 0
					}
					op = &bucketguard.GuardedBucketOp{
						BucketIndex:         bs.bucketIndex,
						Generation:          bs.generation,
						Nonce:               bs.nonce,
						Deadline:            anchorH + 1000,
						AnchorHeight:        anchorH,
						AnchorHash:          anchorHash[:],
						Op:                  bucketguard.OpChangeCandidate,
						CandidateName:       candNames[nextCandIdx],
						ExpectedCandidateID: candIDs[nextCandIdx],
					}
				case 2: // OpRotate
					newKey, err = deriveBucketGuardKey(domain, bs.owner.PriKey.Bytes(), bs.bucketIndex, bs.generation+1)
					if err == nil {
						pub := newKey.PublicKey().Bytes()
						op = &bucketguard.GuardedBucketOp{
							BucketIndex:  bs.bucketIndex,
							Generation:   bs.generation,
							Nonce:        bs.nonce,
							Deadline:     anchorH + 1000,
							AnchorHeight: anchorH,
							AnchorHash:   anchorHash[:],
							Op:           bucketguard.OpRotate,
							NewGuard:     &bucketguard.NewGuard{AlgID: pqcrypto.AlgSLHDSA192s, PublicKey: pub},
						}
						ch := bucketguard.CallHash(domain, bs.owner.Addr, op)
						op.NewGuard.AcceptSig, err = newKey.Sign([]byte(bucketguard.AcceptContext),
							bucketguard.EncodeAccept(domain, bs.bucketIndex, bs.generation+1, bs.owner.Addr, pqcrypto.AlgSLHDSA192s, pub, ch))
					}
				case 3: // OpTransfer (with bound sponsor & new guard key!)
					newOwner = wallets[(bs.idx+step+1)%len(wallets)]
					if newOwner.AddrStr == bs.owner.AddrStr {
						newOwner = wallets[(bs.idx+step+2)%len(wallets)]
					}
					newKey, err = deriveBucketGuardKey(domain, newOwner.PriKey.Bytes(), bs.bucketIndex, bs.generation+1)
					if err == nil {
						pub := newKey.PublicKey().Bytes()
						op = &bucketguard.GuardedBucketOp{
							BucketIndex:  bs.bucketIndex,
							Generation:   bs.generation,
							Nonce:        bs.nonce,
							Deadline:     anchorH + 1000,
							AnchorHeight: anchorH,
							AnchorHash:   anchorHash[:],
							Op:           bucketguard.OpTransfer,
							NewOwner:     newOwner.Addr.Bytes(),
							NewGuard:     &bucketguard.NewGuard{AlgID: pqcrypto.AlgSLHDSA192s, PublicKey: pub},
							Sponsor:      bs.owner.Addr.Bytes(),
						}
						ch := bucketguard.CallHash(domain, bs.owner.Addr, op)
						op.NewGuard.AcceptSig, err = newKey.Sign([]byte(bucketguard.AcceptContext),
							bucketguard.EncodeAccept(domain, bs.bucketIndex, bs.generation+1, newOwner.Addr, pqcrypto.AlgSLHDSA192s, pub, ch))
					}
				}

				if err == nil && op != nil {
					op.Sig, err = bs.guardKey.Sign([]byte(bucketguard.CallContext), bucketguard.EncodeCall(domain, bs.owner.Addr, op))
				}
				if err != nil {
					bs.mu.Unlock()
					stats.RecordError(err)
					step++
					continue
				}

				act := action.NewGuardedBucketOp(op)
				gas, gerr := act.IntrinsicGas()
				if gerr != nil {
					bs.mu.Unlock()
					stats.RecordError(gerr)
					step++
					continue
				}

				settleDur := AdvSettleDuration(cfg.BlockInterval)
				var rcpt *iotextypes.Receipt
				var serr error
				// Send every 2nd OpRestake via TX_CONTAINER Web3 encoding path!
				if opKind == 0 && step%2 == 0 {
					if ctx.Err() != nil {
						bs.mu.Unlock()
						return
					}
					bs.owner.LockSend()
					selp, cerr := wrapEthContainer(bs.owner, act, gas)
					if cerr != nil {
						bs.owner.UnlockSend()
						bs.mu.Unlock()
						stats.TxFailed.Add(1)
						stats.RecordError(cerr)
						step++
						continue
					}
					rcpt, serr = submitSealedValidLocked(ctx, pool, bs.owner, selp.Nonce(), selp, settleDur, stats, fmt.Sprintf("bucket %d op 0 container", bs.bucketIndex))
				} else {
					rcpt, serr = SubmitValid(ctx, pool, bs.owner, act, gas+20_000, cfg.GasPrice, settleDur, stats, fmt.Sprintf("bucket %d op %d", bs.bucketIndex, opKind))
				}

				if serr != nil {
					resyncBucketGuardState(ctx, pool, bs)
					bs.mu.Unlock()
					step++
					continue
				}

				if rcpt.GetBlkHeight() > bs.minHeight {
					bs.minHeight = rcpt.GetBlkHeight()
				}
				if rcpt.GetStatus() == uint64(iotextypes.ReceiptStatus_Success) {
					bs.lastSignedOp = act
					bs.nonce++
					switch opKind {
					case 0:
						bs.duration = op.Duration
					case 1:
						bs.candName = candNames[nextCandIdx]
						bs.candID = candIDs[nextCandIdx]
					case 2:
						bs.generation++
						bs.guardKey = newKey
					case 3:
						bs.generation++
						bs.guardKey = newKey
						bs.owner = newOwner
					}
				} else {
					resyncBucketGuardState(ctx, pool, bs)
				}
				bs.mu.Unlock()
				step++
			}
		}(wID)
	}

	wg.Wait()
	return nil
}

func resyncBucketGuardState(ctx context.Context, pool *EndpointPool, bs *bucketState) {
	g := &iotextypes.BucketGuard{}
	if readH, err := pool.ReadStakingStateAtHeight(ctx, iotexapi.ReadStakingDataMethod_BUCKET_GUARD, &iotexapi.ReadStakingDataRequest{
		Request: &iotexapi.ReadStakingDataRequest_BucketGuard_{
			BucketGuard: &iotexapi.ReadStakingDataRequest_BucketGuard{Index: bs.bucketIndex},
		},
	}, g, bs.minHeight); err == nil && g.GetGeneration() > 0 {
		if g.GetGeneration() < bs.generation || (g.GetGeneration() == bs.generation && g.GetNonce() < bs.nonce) {
			return
		}
		if readH > bs.minHeight {
			bs.minHeight = readH
		}
		bs.generation = g.GetGeneration()
		bs.nonce = g.GetNonce()
	}
}

func runBucketGuardAdversarial(
	ctx context.Context,
	pool *EndpointPool,
	bs *bucketState,
	wallets []*Wallet,
	candNames []string,
	candIDs [][]byte,
	anchorH uint64,
	anchorHash []byte,
	domain bucketguard.Domain,
	cfg Config,
	stats *WorkloadStats,
) {
	settleDur := AdvSettleDuration(cfg.BlockInterval)
	submitAdv := func(w *Wallet, act ActionPayload, gas uint64, expect AdversarialExpectation) {
		SubmitAdversarialExpect(ctx, pool, w, act, gas, cfg.GasPrice, settleDur, stats, expect,
			fmt.Sprintf("ADVERSARIAL BUG: %T unexpectedly succeeded on guarded bucket %d", act, bs.bucketIndex))
	}
	expectGuardedBucket := AdversarialExpectation{
		AllowSendReject:  false,
		AllowReceiptFail: true,
		ReceiptStatuses:  []iotextypes.ReceiptStatus{iotextypes.ReceiptStatus_ErrBucketGuarded, iotextypes.ReceiptStatus_Failure},
	}
	expectGuardMismatch := AdversarialExpectation{
		AllowSendReject:  false,
		AllowReceiptFail: true,
		ReceiptStatuses:  []iotextypes.ReceiptStatus{iotextypes.ReceiptStatus_ErrGuardMismatch},
	}
	expectSponsorMismatch := AdversarialExpectation{
		AllowSendReject:  false,
		AllowReceiptFail: true,
		ReceiptStatuses:  []iotextypes.ReceiptStatus{iotextypes.ReceiptStatus_ErrUnauthorizedOperator},
	}
	expectGuardSignature := AdversarialExpectation{
		AllowSendReject:  false,
		AllowReceiptFail: true,
		ReceiptStatuses:  []iotextypes.ReceiptStatus{iotextypes.ReceiptStatus_ErrGuardSignature},
	}

	bs.mu.Lock()
	bIdx := bs.bucketIndex
	owner := bs.owner
	gKey := bs.guardKey
	gen := bs.generation
	nonce := bs.nonce
	lastOp := bs.lastSignedOp
	dur := bs.duration
	bs.mu.Unlock()

	otherWallet := wallets[(bs.idx+1)%len(wallets)]
	if otherWallet == owner {
		otherWallet = wallets[(bs.idx+2)%len(wallets)]
	}

	// 1. Classical staking mutations on guarded bucket (must all fail with ErrBucketGuarded).
	submitAdv(owner, action.NewUnstake(bIdx, nil), 1_000_000, expectGuardedBucket)
	submitAdv(owner, action.NewRestake(bIdx, dur+7, true, nil), 1_000_000, expectGuardedBucket)
	submitAdv(owner, action.NewChangeCandidate(candNames[0], bIdx, nil), 1_000_000, expectGuardedBucket)
	if ts, err := action.NewTransferStake(otherWallet.AddrStr, bIdx, nil); err == nil {
		submitAdv(owner, ts, 1_000_000, expectGuardedBucket)
	}

	// 2. Replay of previously confirmed GuardedBucketOp.
	if lastOp != nil {
		g, _ := lastOp.IntrinsicGas()
		submitAdv(owner, lastOp, g+20_000, expectGuardMismatch)
	}

	// 3. Wrong sponsor (op bound to owner, submitted signed by otherWallet).
	wrongSponsorOp := &bucketguard.GuardedBucketOp{
		BucketIndex: bIdx, Generation: gen, Nonce: nonce,
		Deadline: anchorH + 50, AnchorHeight: anchorH, AnchorHash: anchorHash,
		Op: bucketguard.OpRestake, Duration: dur + 7, Sponsor: owner.Addr.Bytes(),
	}
	if sig, err := gKey.Sign([]byte(bucketguard.CallContext), bucketguard.EncodeCall(domain, owner.Addr, wrongSponsorOp)); err == nil {
		wrongSponsorOp.Sig = sig
		act := action.NewGuardedBucketOp(wrongSponsorOp)
		g, _ := act.IntrinsicGas()
		submitAdv(otherWallet, act, g+20_000, expectSponsorMismatch)
	}

	// 4. Tampered 1-bit SLH-DSA signature & wrong anchorHash.
	badSigOp := &bucketguard.GuardedBucketOp{
		BucketIndex: bIdx, Generation: gen, Nonce: nonce,
		Deadline: anchorH + 50, AnchorHeight: anchorH, AnchorHash: anchorHash,
		Op: bucketguard.OpRestake, Duration: dur + 7,
	}
	if sig, err := gKey.Sign([]byte(bucketguard.CallContext), bucketguard.EncodeCall(domain, owner.Addr, badSigOp)); err == nil {
		sig[0] ^= 0x01
		badSigOp.Sig = sig
		act := action.NewGuardedBucketOp(badSigOp)
		g, _ := act.IntrinsicGas()
		submitAdv(owner, act, g+20_000, expectGuardSignature)
	}

	badHash := append([]byte(nil), anchorHash...)
	badHash[0] ^= 0xff
	badHashOp := &bucketguard.GuardedBucketOp{
		BucketIndex: bIdx, Generation: gen, Nonce: nonce,
		Deadline: anchorH + 50, AnchorHeight: anchorH, AnchorHash: badHash,
		Op: bucketguard.OpRestake, Duration: dur + 7,
	}
	if sig, err := gKey.Sign([]byte(bucketguard.CallContext), bucketguard.EncodeCall(domain, owner.Addr, badHashOp)); err == nil {
		badHashOp.Sig = sig
		act := action.NewGuardedBucketOp(badHashOp)
		g, _ := act.IntrinsicGas()
		submitAdv(owner, act, g+20_000, expectGuardMismatch)
	}

	// 5. Concurrent conflicting ops with same (Generation, Nonce) racing across endpoints!
	bs.mu.Lock()
	raceGen, raceNonce := bs.generation, bs.nonce
	opA := &bucketguard.GuardedBucketOp{
		BucketIndex: bIdx, Generation: raceGen, Nonce: raceNonce,
		Deadline: anchorH + 200, AnchorHeight: anchorH, AnchorHash: anchorHash,
		Op: bucketguard.OpChangeCandidate, CandidateName: candNames[0], ExpectedCandidateID: candIDs[0],
	}
	opB := &bucketguard.GuardedBucketOp{
		BucketIndex: bIdx, Generation: raceGen, Nonce: raceNonce,
		Deadline: anchorH + 200, AnchorHeight: anchorH, AnchorHash: anchorHash,
		Op: bucketguard.OpChangeCandidate, CandidateName: candNames[1], ExpectedCandidateID: candIDs[1],
	}
	sigA, errA := bs.guardKey.Sign([]byte(bucketguard.CallContext), bucketguard.EncodeCall(domain, bs.owner.Addr, opA))
	sigB, errB := bs.guardKey.Sign([]byte(bucketguard.CallContext), bucketguard.EncodeCall(domain, bs.owner.Addr, opB))
	if errA == nil && errB == nil {
		opA.Sig, opB.Sig = sigA, sigB
		actA, actB := action.NewGuardedBucketOp(opA), action.NewGuardedBucketOp(opB)
		gA, _ := actA.IntrinsicGas()
		gB, _ := actB.IntrinsicGas()
		var raceWG sync.WaitGroup
		var successes atomic.Int32
		var winIdx atomic.Int32
		var maxRaceH atomic.Uint64
		for idx, item := range []struct {
			w   *Wallet
			act *action.GuardedBucketOp
			gas uint64
			ep  int
		}{
			{owner, actA, gA + 20_000, 0},
			{otherWallet, actB, gB + 20_000, len(pool.Clients) - 1},
		} {
			raceWG.Add(1)
			go func(idx int, w *Wallet, act *action.GuardedBucketOp, gas uint64, ep int) {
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
					ClassifySendRejection(stats, expectGuardMismatch, fmt.Sprintf("bucket race (bucket=%d)", bIdx), serr)
					if strings.Contains(strings.ToLower(serr.Error()), "nonce") {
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
				rcpt, _, rerr := pool.WaitReceiptFrom(waitCtx, pool.Clients[ep], h, settleDur)
				waitCancel()
				if rerr != nil || rcpt == nil {
					stats.AdversarialUnresolved.Add(1)
					stats.InvariantFailures.Add(1)
					var acctDiag string
					dCtx, dCancel := context.WithTimeout(context.Background(), 2*time.Second)
					if resp, derr := pool.Clients[ep].GetAccount(dCtx, &iotexapi.GetAccountRequest{Address: w.AddrStr}); derr == nil && resp.GetAccountMeta() != nil {
						am := resp.GetAccountMeta()
						acctDiag = fmt.Sprintf(" [sender=%s txNonce=%d acctNonce=%d pendingNonce=%d]", w.AddrStr, n, am.GetNonce(), am.GetPendingNonce())
					}
					dCancel()
					stats.RecordError(fmt.Errorf("unresolved bucket race tx %s (bucket=%d)%s: %v", h, bIdx, acctDiag, rerr))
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
					winIdx.Store(int32(idx))
				} else {
					ClassifyReceiptFailure(stats, expectGuardMismatch, fmt.Sprintf("bucket race loser (bucket=%d)", bIdx), rcpt, "bucket race unexpected pass")
				}
			}(idx, item.w, item.act, item.gas, item.ep)
		}
		raceWG.Wait()
		if h := maxRaceH.Load(); h > bs.minHeight {
			bs.minHeight = h
		}
		if successes.Load() > 1 {
			stats.AdversarialUnexpectedPass.Add(1)
			stats.RecordError(fmt.Errorf("RACE BUG: both conflicting bucket ops at (bucket=%d, gen=%d, nonce=%d) succeeded", bIdx, raceGen, raceNonce))
		} else if successes.Load() == 1 {
			wIdx := int(winIdx.Load())
			bs.nonce++
			bs.candName = candNames[wIdx]
			bs.candID = candIDs[wIdx]
		}
	}
	resyncBucketGuardState(ctx, pool, bs)
	bs.mu.Unlock()
}

func deriveBucketGuardKey(domain bucketguard.Domain, ownerSecret []byte, bucketIdx, gen uint64) (*signer.PrivateKey, error) {
	secretTag := sha256.Sum256(ownerSecret)
	return NewDeterministicSLHDSAKey(fmt.Sprintf("pqai-bkt-guard-%x-%x-%d-gen-%d", domain[:8], secretTag[:16], bucketIdx, gen))
}

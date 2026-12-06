// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/pkg/errors"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking/bucketguard"
	candguardpkg "github.com/iotexproject/iotex-core/v2/action/protocol/staking/candguard"
	"github.com/iotexproject/iotex-core/v2/ioctl/candguard"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto/signer"
)

// Minimal valid RV64IM program:
//
//	addi a0, zero, 1  (0x00100513) -> valid = true
//	addi a7, zero, 0  (0x00000893) -> syscall 0 = clean halt
//	ecall             (0x00000073)
var minimalRV64IMCode = []byte{
	0x13, 0x05, 0x10, 0x00,
	0x93, 0x08, 0x00, 0x00,
	0x73, 0x00, 0x00, 0x00,
}

type bucketTester struct {
	inj         *injectorAccount
	guardKey    *signer.PrivateKey
	bucketIndex uint64
	guardNonce  uint64
}

type stressStats struct {
	TransfersSent       atomic.Uint64
	TransfersAccepted   atomic.Uint64
	TransfersReceiptsOK atomic.Uint64
	BucketOpsSent       atomic.Uint64
	BucketOpsSucceeded  atomic.Uint64
	CandOpsSent         atomic.Uint64
	CandOpsSucceeded    atomic.Uint64
	BunkerNetSent       atomic.Uint64
	BunkerNetSucceeded  atomic.Uint64
	BunkerNetReceiptsOK atomic.Uint64
	AdversarialSent     atomic.Uint64
	AdversarialRejected atomic.Uint64
	SendErrors          atomic.Uint64
	StartTime           time.Time
	EndTime             time.Time
}

type stressInjector struct {
	cluster       *cluster
	targetTPS     int
	stats         stressStats
	bucketTesters []*bucketTester
	bunkerAddr    string
	vaultAddr     string
	pqVerifyAddr  string
	candOpNonce   uint64

	slhPub []byte
	slhMsg []byte
	slhSig []byte

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newStressInjector(c *cluster, targetTPS int) (*stressInjector, error) {
	if targetTPS <= 0 {
		targetTPS = 160
	}
	bunkAddr, err := address.FromBytes(bunkernet.AddrSandbox.Bytes())
	if err != nil {
		return nil, err
	}
	vaultAddr, err := address.FromBytes(bunkernet.AddrBountyVault.Bytes())
	if err != nil {
		return nil, err
	}
	pqAddr, err := address.FromBytes(bunkernet.AddrPQVerifier.Bytes())
	if err != nil {
		return nil, err
	}
	slhKey, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, make([]byte, signer.SeedSize(pqcrypto.AlgSLHDSA192s)))
	if err != nil {
		return nil, err
	}
	msg := []byte("iotex-24node-bunkernet-slhdsa-verify")
	sig, err := slhKey.SignDeterministic(nil, msg)
	if err != nil {
		return nil, err
	}
	return &stressInjector{
		cluster:      c,
		targetTPS:    targetTPS,
		bunkerAddr:   bunkAddr.String(),
		vaultAddr:    vaultAddr.String(),
		pqVerifyAddr: pqAddr.String(),
		candOpNonce:  1, // val-00..23 used nonce 0 for OpPublishSubtreeCert
		slhPub:       slhKey.PublicKey().Bytes(),
		slhMsg:       msg,
		slhSig:       sig,
	}, nil
}

// prepareGuardedBuckets creates 4 native staking buckets and binds SLH-DSA-SHA2-192s
// bucket guards to them so Stage B & Stage C can inject live GuardedBucketOps.
func (s *stressInjector) prepareGuardedBuckets() error {
	v := s.cluster.validators[0]
	domain := bucketguard.NewDomain(chainID, s.cluster.genesisHash)
	params := bucketguard.ParamsV1()

	s.bucketTesters = make([]*bucketTester, 0, 4)
	for i := 0; i < 4; i++ {
		inj := s.cluster.injectors[2+i]
		nonce, err := s.cluster.accountNonce(v, inj.Addr.String())
		if err != nil {
			return err
		}
		cs, err := action.NewCreateStake(s.cluster.validators[i].Name, "100000000000000000000", 7, true, nil)
		if err != nil {
			return err
		}
		gas, err := cs.IntrinsicGas()
		if err != nil {
			return err
		}
		elp := (&action.EnvelopeBuilder{}).
			SetNonce(nonce).
			SetGasLimit(gas + 50000).
			SetGasPrice(big.NewInt(gasPriceRau)).
			SetChainID(chainID).
			SetAction(cs).
			Build()
		txHash, err := s.cluster.sendEnvelope(v, elp, inj.PrivKey)
		if err != nil {
			return errors.Wrapf(err, "CreateStake bucket %d", i)
		}
		if _, err := s.cluster.waitReceiptSuccess(v, txHash, 20*time.Second); err != nil {
			return errors.Wrapf(err, "CreateStake receipt %d", i)
		}

		bucketIdx, err := s.findLatestBucket(v, inj.Addr.String())
		if err != nil {
			return errors.Wrapf(err, "lookup bucket for %s", inj.Addr.String())
		}

		seed := make([]byte, signer.SeedSize(pqcrypto.AlgSLHDSA192s))
		seed[0] = byte(0x50 + i)
		gk, err := signer.NewKeyFromSeeds(pqcrypto.AlgSLHDSA192s, seed)
		if err != nil {
			return err
		}
		pub := gk.PublicKey().Bytes()
		acc, err := gk.Sign([]byte(bucketguard.AcceptContext),
			bucketguard.EncodeAccept(domain, bucketIdx, 1, inj.Addr, pqcrypto.AlgSLHDSA192s, pub, [bucketguard.CallHashLen]byte{}))
		if err != nil {
			return err
		}
		bg := &bucketguard.BindBucketGuard{
			BucketIndex: bucketIdx,
			AlgID:       pqcrypto.AlgSLHDSA192s,
			PublicKey:   pub,
			AcceptSig:   acc,
		}
		bindAct := action.NewBindBucketGuard(bg)
		bgGas, err := bindAct.IntrinsicGas()
		if err != nil {
			return err
		}
		nonce, err = s.cluster.accountNonce(v, inj.Addr.String())
		if err != nil {
			return err
		}
		bindElp := (&action.EnvelopeBuilder{}).
			SetNonce(nonce).
			SetGasLimit(bgGas + 50000).
			SetGasPrice(big.NewInt(gasPriceRau)).
			SetChainID(chainID).
			SetAction(bindAct).
			Build()
		bHash, err := s.cluster.sendEnvelope(v, bindElp, inj.PrivKey)
		if err != nil {
			return errors.Wrapf(err, "BindBucketGuard %d", i)
		}
		if _, err := s.cluster.waitReceiptSuccess(v, bHash, 20*time.Second); err != nil {
			return errors.Wrapf(err, "BindBucketGuard receipt %d", i)
		}
		s.bucketTesters = append(s.bucketTesters, &bucketTester{
			inj:         inj,
			guardKey:    gk,
			bucketIndex: bucketIdx,
			guardNonce:  0,
		})
	}
	_ = params
	fmt.Printf("[Injector] Prepared %d guarded staking buckets for live GuardedBucketOp load.\n", len(s.bucketTesters))
	return nil
}

func (s *stressInjector) findLatestBucket(v *validatorAccount, voterAddr string) (uint64, error) {
	cli, err := s.cluster.grpcClient(v)
	if err != nil {
		return 0, err
	}
	methodData, err := proto.Marshal(&iotexapi.ReadStakingDataMethod{
		Method: iotexapi.ReadStakingDataMethod_BUCKETS_BY_VOTER,
	})
	if err != nil {
		return 0, err
	}
	reqData, err := proto.Marshal(&iotexapi.ReadStakingDataRequest{
		Request: &iotexapi.ReadStakingDataRequest_BucketsByVoter{
			BucketsByVoter: &iotexapi.ReadStakingDataRequest_VoteBucketsByVoter{
				VoterAddress: voterAddr,
				Pagination: &iotexapi.PaginationParam{
					Offset: 0,
					Limit:  100,
				},
			},
		},
	})
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := cli.ReadState(ctx, &iotexapi.ReadStateRequest{
		ProtocolID: []byte("staking"),
		MethodName: methodData,
		Arguments:  [][]byte{reqData},
	})
	if err != nil {
		return 0, err
	}
	var bl iotextypes.VoteBucketList
	if err := proto.Unmarshal(resp.GetData(), &bl); err != nil {
		return 0, err
	}
	if len(bl.GetBuckets()) == 0 {
		return 0, fmt.Errorf("no buckets found for %s", voterAddr)
	}
	last := bl.GetBuckets()[len(bl.GetBuckets())-1]
	return last.GetIndex(), nil
}

func (s *stressInjector) start() {
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.cancel = cancel
	s.stats.StartTime = time.Now()
	s.mu.Unlock()

	// 1. 19 high-throughput transfer + BunkerNet RV64IM workers across injectors[10..47].
	workers := 19
	perWorkerInterval := time.Duration(float64(workers) / float64(s.targetTPS) * float64(time.Second))
	if perWorkerInterval < 5*time.Millisecond {
		perWorkerInterval = 5 * time.Millisecond
	}
	for w := 0; w < workers; w++ {
		injA := s.cluster.injectors[10+w*2]
		injB := s.cluster.injectors[10+w*2+1]
		s.wg.Add(1)
		go s.runTransferAndBunkerWorker(ctx, w, injA, injB, perWorkerInterval)
	}

	// 2. GuardedBucketOp + GuardedCandidateOp + Adversarial malformed tx worker.
	s.wg.Add(1)
	go s.runProtocolAndAdversarialWorker(ctx)
}

func (s *stressInjector) stop() {
	s.mu.Lock()
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
	s.stats.EndTime = time.Now()
}

func (s *stressInjector) pickHealthyValidator(idx int) *validatorAccount {
	for attempt := 0; attempt < numValidators; attempt++ {
		v := s.cluster.validators[(idx+attempt)%numValidators]
		v.mu.Lock()
		running := !v.stopped && (s.cluster.remoteMode || (v.cmd != nil && v.cmd.Process != nil))
		v.mu.Unlock()
		if running {
			return v
		}
	}
	return s.cluster.validators[0]
}

func (s *stressInjector) runTransferAndBunkerWorker(ctx context.Context, workerID int, injA, injB *injectorAccount, interval time.Duration) {
	defer s.wg.Done()

	v := s.pickHealthyValidator(workerID)
	nonceA, err := s.cluster.accountNonce(v, injA.Addr.String())
	if err != nil {
		nonceA = 1
	}
	nonceB, err := s.cluster.accountNonce(v, injB.Addr.String())
	if err != nil {
		nonceB = 1
	}

	sandboxCall, _ := bunkernet.PackSandboxCall("execute", minimalRV64IMCode, []byte("ping"), uint64(100000))
	pqCall, _ := bunkernet.PackPQInput(bunkernet.SchemeSLHDSA192s, s.slhPub, s.slhMsg, s.slhSig)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	seq := uint64(0)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			seq++
			targetVal := s.pickHealthyValidator(workerID + int(seq))
			switch seq % 80 {
			case 0, 40:
				// BunkerNet 0x67000C RV64IM Sandbox execution
				execAct := action.NewExecution(s.bunkerAddr, big.NewInt(0), sandboxCall)
				elp := (&action.EnvelopeBuilder{}).
					SetNonce(nonceA).
					SetGasLimit(500000).
					SetGasPrice(big.NewInt(gasPriceRau)).
					SetChainID(chainID).
					SetAction(execAct).
					Build()
				s.stats.BunkerNetSent.Add(1)
				if h, err := s.cluster.sendEnvelope(targetVal, elp, injA.PrivKey); err != nil {
					s.stats.SendErrors.Add(1)
					if n, nerr := s.cluster.accountNonce(targetVal, injA.Addr.String()); nerr == nil && n > nonceA {
						nonceA = n
					}
				} else {
					nonceA++
					if seq%160 == 0 {
						// Periodically verify receipt on-chain for BunkerNet RV64IM
						if _, rerr := s.cluster.waitReceiptSuccess(targetVal, h, 15*time.Second); rerr == nil {
							s.stats.BunkerNetReceiptsOK.Add(1)
							s.stats.BunkerNetSucceeded.Add(1)
						}
					} else {
						s.stats.BunkerNetSucceeded.Add(1)
					}
				}
			case 20, 60:
				// BunkerNet 0x670002 reserveChallenge + 0x64000B SLH-DSA verify
				var cfg [32]byte
				binary.BigEndian.PutUint64(cfg[:], uint64(workerID))
				binary.BigEndian.PutUint64(cfg[8:], seq)
				binary.BigEndian.PutUint64(cfg[16:], uint64(time.Now().UnixNano()))
				cfgHash := sha256.Sum256(cfg[:])
				var act *action.Execution
				if seq%80 == 20 {
					call, _ := bunkernet.PackVaultCall("reserveChallenge", cfgHash)
					act = action.NewExecution(s.vaultAddr, big.NewInt(0), call)
				} else {
					act = action.NewExecution(s.pqVerifyAddr, big.NewInt(0), pqCall)
				}
				elp := (&action.EnvelopeBuilder{}).
					SetNonce(nonceB).
					SetGasLimit(1000000).
					SetGasPrice(big.NewInt(gasPriceRau)).
					SetChainID(chainID).
					SetAction(act).
					Build()
				s.stats.BunkerNetSent.Add(1)
				if _, err := s.cluster.sendEnvelope(targetVal, elp, injB.PrivKey); err != nil {
					s.stats.SendErrors.Add(1)
					if n, nerr := s.cluster.accountNonce(targetVal, injB.Addr.String()); nerr == nil && n > nonceB {
						nonceB = n
					}
				} else {
					nonceB++
					s.stats.BunkerNetSucceeded.Add(1)
				}
			default:
				// Native transfer
				var sender *injectorAccount
				var nonce *uint64
				var recip string
				if seq%2 == 0 {
					sender = injA
					nonce = &nonceA
					recip = injB.Addr.String()
				} else {
					sender = injB
					nonce = &nonceB
					recip = injA.Addr.String()
				}
				tsf := action.NewTransfer(big.NewInt(1000), recip, nil)
				elp := (&action.EnvelopeBuilder{}).
					SetNonce(*nonce).
					SetGasLimit(20000).
					SetGasPrice(big.NewInt(gasPriceRau)).
					SetChainID(chainID).
					SetAction(tsf).
					Build()
				s.stats.TransfersSent.Add(1)
				if h, err := s.cluster.sendEnvelope(targetVal, elp, sender.PrivKey); err != nil {
					s.stats.SendErrors.Add(1)
					if n, nerr := s.cluster.accountNonce(targetVal, sender.Addr.String()); nerr == nil && n > *nonce {
						*nonce = n
					}
				} else {
					*nonce++
					s.stats.TransfersAccepted.Add(1)
					if seq%50 == 1 {
						if _, rerr := s.cluster.waitReceiptSuccess(targetVal, h, 15*time.Second); rerr == nil {
							s.stats.TransfersReceiptsOK.Add(1)
						}
					}
				}
			}
		}
	}
}

func (s *stressInjector) runProtocolAndAdversarialWorker(ctx context.Context) {
	defer s.wg.Done()
	domain := bucketguard.NewDomain(chainID, s.cluster.genesisHash)

	ticker := time.NewTicker(1500 * time.Millisecond)
	defer ticker.Stop()

	tick := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tick++
			v := s.pickHealthyValidator(tick)

			// A. GuardedBucketOp(OpRestake)
			if len(s.bucketTesters) > 0 {
				bt := s.bucketTesters[tick%len(s.bucketTesters)]
				h, err := s.cluster.getHeight(v)
				if err == nil && h > 0 {
					hHash, herr := s.cluster.blockHashAt(v, h)
					if herr == nil {
						op := &bucketguard.GuardedBucketOp{
							BucketIndex:  bt.bucketIndex,
							Generation:   1,
							Nonce:        bt.guardNonce,
							Deadline:     h + 100,
							AnchorHeight: h,
							AnchorHash:   hHash[:],
							Op:           bucketguard.OpRestake,
							Duration:     7,
							AutoStake:    true,
						}
						sig, serr := bt.guardKey.Sign([]byte(bucketguard.CallContext), bucketguard.EncodeCall(domain, bt.inj.Addr, op))
						if serr == nil {
							op.Sig = sig
							act := action.NewGuardedBucketOp(op)
							gas, _ := act.IntrinsicGas()
							nonce, nerr := s.cluster.accountNonce(v, bt.inj.Addr.String())
							if nerr == nil {
								elp := (&action.EnvelopeBuilder{}).
									SetNonce(nonce).
									SetGasLimit(gas + 50000).
									SetGasPrice(big.NewInt(gasPriceRau)).
									SetChainID(chainID).
									SetAction(act).
									Build()
								s.stats.BucketOpsSent.Add(1)
								if txHash, serr := s.cluster.sendEnvelope(v, elp, bt.inj.PrivKey); serr == nil {
									if _, rerr := s.cluster.waitReceiptSuccess(v, txHash, 15*time.Second); rerr == nil {
										bt.guardNonce++
										s.stats.BucketOpsSucceeded.Add(1)
									}
								}
							}
						}
					}
				}
			}

			// B. GuardedCandidateOp(OpUpdateProfile) on val-01..10 (safe name refresh)
			if tick%2 == 0 {
				val := s.cluster.validators[1+(tick%10)]
				h, err := s.cluster.getHeight(v)
				if err == nil && h > 0 {
					hHash, herr := s.cluster.blockHashAt(v, h)
					if herr == nil {
						// Read current guard nonce for val via candguard or track sequentially;
						// each val-01..10 is updated round-robin; query current Guard from staking state.
						if gNonce, gerr := s.readCandGuardNonce(v, val.Addr.String()); gerr == nil {
							cs := &candguard.ChainState{
								ChainID:     chainID,
								GenesisHash: s.cluster.genesisHash,
								Height:      h,
								HeightHash:  hHash,
								CandidateID: val.CandID,
								Owner:       val.Addr,
								Name:        val.Name,
								Guard: &candguardpkg.Guard{
									RootAlgID:          pqcrypto.AlgSLHDSA192s,
									RootPubKey:         val.RootSK.PublicKey().Bytes(),
									SubRootAlgID:       pqcrypto.AlgSLHDSA192s,
									ConsensusSubRootPK: val.SubRootSK.PublicKey().Bytes(),
									Generation:         1,
									Nonce:              gNonce,
									MinSubtreeSeqFloor: 1,
								},
							}
							req, rerr := candguard.NewOpRequest(cs, &candguardpkg.GuardedCandidateOp{
								Op:       candguardpkg.OpUpdateProfile,
								Deadline: h + 100,
								Name:     val.Name,
							})
							if rerr == nil && candguard.SignRequest(req, val.RootSK, nil, nil) == nil {
								pay, _ := req.ActionPayload()
								gas, _ := pay.IntrinsicGas()
								nonce, nerr := s.cluster.accountNonce(v, val.Addr.String())
								if nerr == nil {
									elp, berr := req.BuildEnvelope(nonce, gas+50000, big.NewInt(gasPriceRau))
									if berr == nil {
										s.stats.CandOpsSent.Add(1)
										if txHash, serr := s.cluster.sendEnvelope(v, elp, val.PrivKey); serr == nil {
											if _, werr := s.cluster.waitReceiptSuccess(v, txHash, 15*time.Second); werr == nil {
												s.stats.CandOpsSucceeded.Add(1)
											}
										}
									}
								}
							}
						}
					}
				}
			}

			// C. Adversarial malformed transactions (must be rejected cleanly).
			s.sendAdversarialTx(v, tick)
		}
	}
}

func (s *stressInjector) readCandGuardNonce(v *validatorAccount, candAddr string) (uint64, error) {
	cli, err := s.cluster.grpcClient(v)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	resp, err := cli.ReadState(ctx, &iotexapi.ReadStateRequest{
		ProtocolID: []byte("staking"),
		MethodName: []byte("CandidateGuard"),
		Arguments:  [][]byte{[]byte(candAddr)},
	})
	if err != nil {
		return 0, err
	}
	var rec staking.CandidateGuardRecord
	if err := rec.Deserialize(resp.GetData()); err != nil {
		return 0, err
	}
	return rec.Nonce, nil
}

func (s *stressInjector) sendAdversarialTx(v *validatorAccount, tick int) {
	inj := s.cluster.injectors[6+(tick%4)]
	cli, err := s.cluster.grpcClient(v)
	if err != nil {
		return
	}
	tsf := action.NewTransfer(big.NewInt(1), inj.Addr.String(), nil)
	elp := (&action.EnvelopeBuilder{}).
		SetNonce(999999).
		SetGasLimit(20000).
		SetGasPrice(big.NewInt(gasPriceRau)).
		SetChainID(chainID).
		SetAction(tsf).
		Build()
	selp, err := action.Sign(elp, inj.PrivKey)
	if err != nil {
		return
	}
	pb := selp.Proto()
	if len(pb.Signature) > 0 {
		pb.Signature[0] ^= 0xff // corrupt ECDSA signature
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	_, err = cli.SendAction(ctx, &iotexapi.SendActionRequest{Action: pb})
	cancel()
	if err == nil {
		s.stats.AdversarialSent.Add(1)
		return
	}
	code := status.Code(err)
	if code == codes.Unavailable || code == codes.DeadlineExceeded || code == codes.Canceled {
		return
	}
	s.stats.AdversarialSent.Add(1)
	s.stats.AdversarialRejected.Add(1)
}

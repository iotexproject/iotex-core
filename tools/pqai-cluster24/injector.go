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
	"strings"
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

type txKind uint8

const (
	txTransfer txKind = iota
	txBunkerSandbox
	txBunkerVault
	txBunkerPQVerifier
)

type pendingReceiptTask struct {
	kind         txKind
	preferredVal *validatorAccount
	hash         string
}

type stressStats struct {
	TransfersSent       atomic.Uint64
	TransfersAccepted   atomic.Uint64
	TransfersReceiptsOK atomic.Uint64
	TransfersReverted   atomic.Uint64
	TransfersUnresolved atomic.Uint64

	BucketOpsSent       atomic.Uint64
	BucketOpsAccepted   atomic.Uint64
	BucketOpsSucceeded  atomic.Uint64
	BucketOpsReverted   atomic.Uint64
	BucketOpsUnresolved atomic.Uint64

	CandOpsSent       atomic.Uint64
	CandOpsAccepted   atomic.Uint64
	CandOpsSucceeded  atomic.Uint64
	CandOpsReverted   atomic.Uint64
	CandOpsUnresolved atomic.Uint64

	BunkerNetSent             atomic.Uint64
	BunkerNetSucceeded        atomic.Uint64 // accepted into mempool
	BunkerNetReceiptsOK       atomic.Uint64 // confirmed Status=Success
	BunkerNetReverted         atomic.Uint64
	BunkerNetUnresolved       atomic.Uint64
	BunkerSandboxConfirmed    atomic.Uint64
	BunkerVaultConfirmed      atomic.Uint64
	BunkerPQVerifierConfirmed atomic.Uint64

	AdversarialSent     atomic.Uint64
	AdversarialRejected atomic.Uint64
	SendErrors          atomic.Uint64
	StartTime           time.Time
	EndTime             time.Time
}

type stressStatsSnapshot struct {
	TransfersSent             uint64
	TransfersAccepted         uint64
	TransfersConfirmed        uint64
	TransfersReverted         uint64
	TransfersUnresolved       uint64
	BucketOpsSent             uint64
	BucketOpsAccepted         uint64
	BucketOpsConfirmed        uint64
	BucketOpsReverted         uint64
	BucketOpsUnresolved       uint64
	CandOpsSent               uint64
	CandOpsAccepted           uint64
	CandOpsConfirmed          uint64
	CandOpsReverted           uint64
	CandOpsUnresolved         uint64
	BunkerNetSent             uint64
	BunkerNetAccepted         uint64
	BunkerNetConfirmed        uint64
	BunkerNetReverted         uint64
	BunkerNetUnresolved       uint64
	BunkerSandboxConfirmed    uint64
	BunkerVaultConfirmed      uint64
	BunkerPQVerifierConfirmed uint64
	AdversarialSent           uint64
	AdversarialRejected       uint64
	SendErrors                uint64
}

func (st *stressStats) snapshot() stressStatsSnapshot {
	return stressStatsSnapshot{
		TransfersSent:             st.TransfersSent.Load(),
		TransfersAccepted:         st.TransfersAccepted.Load(),
		TransfersConfirmed:        st.TransfersReceiptsOK.Load(),
		TransfersReverted:         st.TransfersReverted.Load(),
		TransfersUnresolved:       st.TransfersUnresolved.Load(),
		BucketOpsSent:             st.BucketOpsSent.Load(),
		BucketOpsAccepted:         st.BucketOpsAccepted.Load(),
		BucketOpsConfirmed:        st.BucketOpsSucceeded.Load(),
		BucketOpsReverted:         st.BucketOpsReverted.Load(),
		BucketOpsUnresolved:       st.BucketOpsUnresolved.Load(),
		CandOpsSent:               st.CandOpsSent.Load(),
		CandOpsAccepted:           st.CandOpsAccepted.Load(),
		CandOpsConfirmed:          st.CandOpsSucceeded.Load(),
		CandOpsReverted:           st.CandOpsReverted.Load(),
		CandOpsUnresolved:         st.CandOpsUnresolved.Load(),
		BunkerNetSent:             st.BunkerNetSent.Load(),
		BunkerNetAccepted:         st.BunkerNetSucceeded.Load(),
		BunkerNetConfirmed:        st.BunkerNetReceiptsOK.Load(),
		BunkerNetReverted:         st.BunkerNetReverted.Load(),
		BunkerNetUnresolved:       st.BunkerNetUnresolved.Load(),
		BunkerSandboxConfirmed:    st.BunkerSandboxConfirmed.Load(),
		BunkerVaultConfirmed:      st.BunkerVaultConfirmed.Load(),
		BunkerPQVerifierConfirmed: st.BunkerPQVerifierConfirmed.Load(),
		AdversarialSent:           st.AdversarialSent.Load(),
		AdversarialRejected:       st.AdversarialRejected.Load(),
		SendErrors:                st.SendErrors.Load(),
	}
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

	mu              sync.Mutex
	started         bool
	stopped         bool
	cancel          context.CancelFunc
	drainCtx        context.Context
	drainCancel     context.CancelFunc
	pendingReceipts chan pendingReceiptTask
	submitWG        sync.WaitGroup
	receiptWG       sync.WaitGroup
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
func (s *stressInjector) prepareGuardedBuckets(ctx context.Context) error {
	v := s.cluster.validators[0]
	domain := bucketguard.NewDomain(chainID, s.cluster.genesisHash)
	params := bucketguard.ParamsV1()

	s.bucketTesters = make([]*bucketTester, 0, 4)
	for i := 0; i < 4; i++ {
		inj := s.cluster.injectors[2+i]
		nonce, err := s.cluster.accountNonce(ctx, v, inj.Addr.String())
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
		txHash, err := s.cluster.sendEnvelope(ctx, v, elp, inj.PrivKey)
		if err != nil {
			return errors.Wrapf(err, "CreateStake bucket %d", i)
		}
		if _, err := s.cluster.waitReceiptSuccess(ctx, v, txHash, 20*time.Second); err != nil {
			return errors.Wrapf(err, "CreateStake receipt %d", i)
		}

		bucketIdx, err := s.findLatestBucket(ctx, v, inj.Addr.String())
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
		nonce, err = s.cluster.accountNonce(ctx, v, inj.Addr.String())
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
		bHash, err := s.cluster.sendEnvelope(ctx, v, bindElp, inj.PrivKey)
		if err != nil {
			return errors.Wrapf(err, "BindBucketGuard %d", i)
		}
		if _, err := s.cluster.waitReceiptSuccess(ctx, v, bHash, 20*time.Second); err != nil {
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

func (s *stressInjector) findLatestBucket(ctx context.Context, v *validatorAccount, voterAddr string) (uint64, error) {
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
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resp, err := cli.ReadState(callCtx, &iotexapi.ReadStateRequest{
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

func (s *stressInjector) start(parentCtx context.Context) {
	submitCtx, cancel := context.WithCancel(parentCtx)
	drainCtx, drainCancel := context.WithCancel(parentCtx)
	receiptWorkers := min(max(s.targetTPS, 16), 64)
	queueCap := max(s.targetTPS*40, 8192)
	pending := make(chan pendingReceiptTask, queueCap)

	s.mu.Lock()
	s.cancel = cancel
	s.drainCtx = drainCtx
	s.drainCancel = drainCancel
	s.pendingReceipts = pending
	s.started = true
	s.stopped = false
	s.stats.StartTime = time.Now()
	s.mu.Unlock()

	for i := 0; i < receiptWorkers; i++ {
		s.receiptWG.Add(1)
		go s.runReceiptVerifier(drainCtx, pending)
	}

	// 1. 19 high-throughput transfer + BunkerNet RV64IM workers across injectors[10..47].
	workers := 19
	perWorkerInterval := time.Duration(float64(workers) / float64(s.targetTPS) * float64(time.Second))
	if perWorkerInterval < 5*time.Millisecond {
		perWorkerInterval = 5 * time.Millisecond
	}
	for w := 0; w < workers; w++ {
		injA := s.cluster.injectors[10+w*2]
		injB := s.cluster.injectors[10+w*2+1]
		s.submitWG.Add(1)
		go s.runTransferAndBunkerWorker(submitCtx, w, injA, injB, perWorkerInterval)
	}

	// 2. GuardedBucketOp + GuardedCandidateOp + Adversarial malformed tx worker.
	s.submitWG.Add(1)
	go s.runProtocolAndAdversarialWorker(submitCtx, drainCtx)
}

func (s *stressInjector) stop() {
	s.mu.Lock()
	if !s.started || s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	cancel := s.cancel
	drainCancel := s.drainCancel
	pending := s.pendingReceipts
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.submitWG.Wait()
	if pending != nil {
		close(pending)
	}
	drainTimer := time.AfterFunc(35*time.Second, func() {
		if drainCancel != nil {
			drainCancel()
		}
	})
	s.receiptWG.Wait()
	drainTimer.Stop()
	if drainCancel != nil {
		drainCancel()
	}
	s.stats.EndTime = time.Now()
}

func (s *stressInjector) recordUnresolved(kind txKind) {
	switch kind {
	case txTransfer:
		s.stats.TransfersUnresolved.Add(1)
	default:
		s.stats.BunkerNetUnresolved.Add(1)
	}
}

func (s *stressInjector) recordReverted(kind txKind) {
	switch kind {
	case txTransfer:
		s.stats.TransfersReverted.Add(1)
	default:
		s.stats.BunkerNetReverted.Add(1)
	}
}

func (s *stressInjector) recordConfirmed(kind txKind) {
	switch kind {
	case txTransfer:
		s.stats.TransfersReceiptsOK.Add(1)
	case txBunkerSandbox:
		s.stats.BunkerNetReceiptsOK.Add(1)
		s.stats.BunkerSandboxConfirmed.Add(1)
	case txBunkerVault:
		s.stats.BunkerNetReceiptsOK.Add(1)
		s.stats.BunkerVaultConfirmed.Add(1)
	case txBunkerPQVerifier:
		s.stats.BunkerNetReceiptsOK.Add(1)
		s.stats.BunkerPQVerifierConfirmed.Add(1)
	}
}

func (s *stressInjector) drainContext() context.Context {
	s.mu.Lock()
	ctx := s.drainCtx
	s.mu.Unlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (s *stressInjector) enqueueReceipt(kind txKind, preferred *validatorAccount, hash string) {
	task := pendingReceiptTask{
		kind:         kind,
		preferredVal: preferred,
		hash:         hash,
	}
	select {
	case s.pendingReceipts <- task:
	case <-s.drainContext().Done():
		s.recordUnresolved(kind)
	}
}

func (s *stressInjector) runReceiptVerifier(ctx context.Context, pending <-chan pendingReceiptTask) {
	defer s.receiptWG.Done()
	for task := range pending {
		r, err := s.cluster.waitReceiptAcrossHealthy(ctx, task.preferredVal, task.hash, 25*time.Second)
		if r != nil {
			if r.GetStatus() == uint64(iotextypes.ReceiptStatus_Success) {
				s.recordConfirmed(task.kind)
			} else {
				s.recordReverted(task.kind)
			}
			continue
		}
		_ = err
		s.recordUnresolved(task.kind)
	}
}

func (s *stressInjector) pickHealthyValidator(idx int) *validatorAccount {
	for attempt := 0; attempt < numValidators; attempt++ {
		v := s.cluster.validators[(idx+attempt)%numValidators]
		if s.cluster.isValidatorRunning(v) {
			return v
		}
	}
	return s.cluster.validators[0]
}

func (s *stressInjector) runTransferAndBunkerWorker(ctx context.Context, workerID int, injA, injB *injectorAccount, interval time.Duration) {
	defer s.submitWG.Done()

	v := s.pickHealthyValidator(workerID)
	nonceA, err := s.cluster.accountNonce(ctx, v, injA.Addr.String())
	if err != nil {
		nonceA = 1
	}
	nonceB, err := s.cluster.accountNonce(ctx, v, injB.Addr.String())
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
				if h, err := s.cluster.sendEnvelope(ctx, targetVal, elp, injA.PrivKey); err != nil {
					s.stats.SendErrors.Add(1)
					if n, nerr := s.cluster.accountNonce(ctx, targetVal, injA.Addr.String()); nerr == nil && n > nonceA {
						nonceA = n
					}
				} else {
					nonceA++
					s.stats.BunkerNetSucceeded.Add(1)
					s.enqueueReceipt(txBunkerSandbox, targetVal, h)
				}
			case 20, 60:
				// BunkerNet 0x670002 reserveChallenge + 0x64000B SLH-DSA verify
				var cfg [32]byte
				binary.BigEndian.PutUint64(cfg[:], uint64(workerID))
				binary.BigEndian.PutUint64(cfg[8:], seq)
				binary.BigEndian.PutUint64(cfg[16:], uint64(time.Now().UnixNano()))
				cfgHash := sha256.Sum256(cfg[:])
				var act *action.Execution
				kind := txBunkerPQVerifier
				if seq%80 == 20 {
					kind = txBunkerVault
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
				if h, err := s.cluster.sendEnvelope(ctx, targetVal, elp, injB.PrivKey); err != nil {
					s.stats.SendErrors.Add(1)
					if n, nerr := s.cluster.accountNonce(ctx, targetVal, injB.Addr.String()); nerr == nil && n > nonceB {
						nonceB = n
					}
				} else {
					nonceB++
					s.stats.BunkerNetSucceeded.Add(1)
					s.enqueueReceipt(kind, targetVal, h)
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
				if h, err := s.cluster.sendEnvelope(ctx, targetVal, elp, sender.PrivKey); err != nil {
					s.stats.SendErrors.Add(1)
					if n, nerr := s.cluster.accountNonce(ctx, targetVal, sender.Addr.String()); nerr == nil && n > *nonce {
						*nonce = n
					}
				} else {
					*nonce++
					s.stats.TransfersAccepted.Add(1)
					s.enqueueReceipt(txTransfer, targetVal, h)
				}
			}
		}
	}
}

func (s *stressInjector) runProtocolAndAdversarialWorker(ctx, drainCtx context.Context) {
	defer s.submitWG.Done()
	if drainCtx == nil {
		drainCtx = s.drainContext()
	}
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
				s.runBucketOpIteration(ctx, drainCtx, v, tick, domain)
			}
			if ctx.Err() != nil {
				return
			}

			// B. GuardedCandidateOp(OpUpdateProfile) on val-01..10 (safe name refresh)
			if tick%2 == 0 {
				s.runCandOpIteration(ctx, drainCtx, v, tick)
			}
			if ctx.Err() != nil {
				return
			}

			// C. Adversarial malformed transactions (must be rejected cleanly).
			s.sendAdversarialTx(ctx, v, tick)
		}
	}
}

func (s *stressInjector) runBucketOpIteration(ctx, drainCtx context.Context, v *validatorAccount, tick int, domain [32]byte) {
	bt := s.bucketTesters[tick%len(s.bucketTesters)]
	h, err := s.cluster.getHeight(ctx, v)
	if err != nil || h == 0 {
		return
	}
	anchorH := h
	if anchorH > 1 {
		anchorH--
	}
	hHash, herr := s.cluster.blockHashAt(ctx, v, anchorH)
	if herr != nil {
		return
	}
	op := &bucketguard.GuardedBucketOp{
		BucketIndex:  bt.bucketIndex,
		Generation:   1,
		Nonce:        bt.guardNonce,
		Deadline:     anchorH + 100,
		AnchorHeight: anchorH,
		AnchorHash:   hHash[:],
		Op:           bucketguard.OpRestake,
		Duration:     7,
		AutoStake:    true,
	}
	sig, serr := bt.guardKey.Sign([]byte(bucketguard.CallContext), bucketguard.EncodeCall(domain, bt.inj.Addr, op))
	if serr != nil {
		return
	}
	op.Sig = sig
	act := action.NewGuardedBucketOp(op)
	gas, _ := act.IntrinsicGas()
	nonce, nerr := s.cluster.accountNonce(ctx, v, bt.inj.Addr.String())
	if nerr != nil {
		return
	}
	elp := (&action.EnvelopeBuilder{}).
		SetNonce(nonce).
		SetGasLimit(gas + 50000).
		SetGasPrice(big.NewInt(gasPriceRau)).
		SetChainID(chainID).
		SetAction(act).
		Build()
	s.stats.BucketOpsSent.Add(1)
	txHash, serr := s.cluster.sendEnvelope(ctx, v, elp, bt.inj.PrivKey)
	if serr != nil {
		s.stats.SendErrors.Add(1)
		return
	}
	s.stats.BucketOpsAccepted.Add(1)
	// Drain accepted op receipt with drainCtx so normal inj.stop() settles in-flight txs instead of marking unresolved.
	r, rerr := s.cluster.waitReceiptAcrossHealthy(drainCtx, v, txHash, 20*time.Second)
	if rerr == nil && r != nil && r.GetStatus() == uint64(iotextypes.ReceiptStatus_Success) {
		bt.guardNonce++
		s.stats.BucketOpsSucceeded.Add(1)
		return
	}
	if r != nil {
		s.stats.BucketOpsReverted.Add(1)
	} else {
		s.stats.BucketOpsUnresolved.Add(1)
	}
	if ctx.Err() == nil {
		if gn, gerr := s.readBucketGuardNonce(ctx, v, bt.bucketIndex); gerr == nil {
			bt.guardNonce = gn
		}
	}
}

func (s *stressInjector) runCandOpIteration(ctx, drainCtx context.Context, v *validatorAccount, tick int) {
	val := s.cluster.validators[1+(tick%10)]
	h, err := s.cluster.getHeight(ctx, v)
	if err != nil || h == 0 {
		return
	}
	anchorH := h
	if anchorH > 1 {
		anchorH--
	}
	hHash, herr := s.cluster.blockHashAt(ctx, v, anchorH)
	if herr != nil {
		return
	}
	// Read current guard nonce for val via candguard; each val-01..10 is updated round-robin.
	gNonce, gerr := s.readCandGuardNonce(ctx, v, val.Addr.String())
	if gerr != nil {
		return
	}
	cs := &candguard.ChainState{
		ChainID:     chainID,
		GenesisHash: s.cluster.genesisHash,
		Height:      anchorH,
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
		Deadline: anchorH + 100,
		Name:     val.Name,
	})
	if rerr != nil || candguard.SignRequest(req, val.RootSK, nil, nil) != nil {
		return
	}
	pay, _ := req.ActionPayload()
	gas, _ := pay.IntrinsicGas()
	nonce, nerr := s.cluster.accountNonce(ctx, v, val.Addr.String())
	if nerr != nil {
		return
	}
	elp, berr := req.BuildEnvelope(nonce, gas+50000, big.NewInt(gasPriceRau))
	if berr != nil {
		return
	}
	s.stats.CandOpsSent.Add(1)
	txHash, serr := s.cluster.sendEnvelope(ctx, v, elp, val.PrivKey)
	if serr != nil {
		s.stats.SendErrors.Add(1)
		return
	}
	s.stats.CandOpsAccepted.Add(1)
	// Drain accepted op receipt with drainCtx so normal inj.stop() settles in-flight txs instead of marking unresolved.
	r, werr := s.cluster.waitReceiptAcrossHealthy(drainCtx, v, txHash, 20*time.Second)
	if werr == nil && r != nil && r.GetStatus() == uint64(iotextypes.ReceiptStatus_Success) {
		s.stats.CandOpsSucceeded.Add(1)
	} else if r != nil {
		s.stats.CandOpsReverted.Add(1)
	} else {
		s.stats.CandOpsUnresolved.Add(1)
	}
}

func (s *stressInjector) readBucketGuardNonce(ctx context.Context, v *validatorAccount, bucketIdx uint64) (uint64, error) {
	cli, err := s.cluster.grpcClient(v)
	if err != nil {
		return 0, err
	}
	methodData, err := proto.Marshal(&iotexapi.ReadStakingDataMethod{
		Method: iotexapi.ReadStakingDataMethod_BUCKET_GUARD,
	})
	if err != nil {
		return 0, err
	}
	reqData, err := proto.Marshal(&iotexapi.ReadStakingDataRequest{
		Request: &iotexapi.ReadStakingDataRequest_BucketGuard_{
			BucketGuard: &iotexapi.ReadStakingDataRequest_BucketGuard{Index: bucketIdx},
		},
	})
	if err != nil {
		return 0, err
	}
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	resp, err := cli.ReadState(callCtx, &iotexapi.ReadStateRequest{
		ProtocolID: []byte("staking"),
		MethodName: methodData,
		Arguments:  [][]byte{reqData},
	})
	if err != nil {
		return 0, err
	}
	var bg iotextypes.BucketGuard
	if err := proto.Unmarshal(resp.GetData(), &bg); err != nil {
		return 0, err
	}
	return bg.GetNonce(), nil
}

func (s *stressInjector) readCandGuardNonce(ctx context.Context, v *validatorAccount, candAddr string) (uint64, error) {
	cli, err := s.cluster.grpcClient(v)
	if err != nil {
		return 0, err
	}
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	resp, err := cli.ReadState(callCtx, &iotexapi.ReadStateRequest{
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

func (s *stressInjector) sendAdversarialTx(ctx context.Context, v *validatorAccount, tick int) {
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
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	_, err = cli.SendAction(callCtx, &iotexapi.SendActionRequest{Action: pb})
	cancel()
	if err == nil {
		s.stats.AdversarialSent.Add(1)
		return
	}
	code := status.Code(err)
	if code == codes.Unavailable || code == codes.DeadlineExceeded || code == codes.Canceled || ctx.Err() != nil {
		return
	}
	s.stats.AdversarialSent.Add(1)
	errLower := strings.ToLower(err.Error())
	if strings.Contains(errLower, "sig") || strings.Contains(errLower, "sender") || strings.Contains(errLower, "invalid") {
		s.stats.AdversarialRejected.Add(1)
	}
}

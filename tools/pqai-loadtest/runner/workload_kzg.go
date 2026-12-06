// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package runner

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotexapi"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"

	"github.com/iotexproject/iotex-core/v2/action"
)

type kzgAdversarialFixture struct {
	sidecar  *types.BlobTxSidecar
	kzgInput []byte
}

var (
	kzgFixtureOnce sync.Once
	kzgFixture     kzgAdversarialFixture
	kzgFixtureErr  error
)

// prepareKZGFixture builds and caches the deterministic Cancun blob/KZG payload
// outside timed load windows so first-time trusted-setup initialization does not
// consume the test duration under -race.
func prepareKZGFixture() (kzgAdversarialFixture, error) {
	kzgFixtureOnce.Do(func() {
		blob := new(kzg4844.Blob)
		blob[0] = 0x01
		blob[32] = 0x42
		commitment, err := kzg4844.BlobToCommitment(blob)
		if err != nil {
			kzgFixtureErr = fmt.Errorf("blob commitment: %w", err)
			return
		}
		blobProof, err := kzg4844.ComputeBlobProof(blob, commitment)
		if err != nil {
			kzgFixtureErr = fmt.Errorf("blob proof: %w", err)
			return
		}
		sidecar := &types.BlobTxSidecar{
			Blobs:       []kzg4844.Blob{*blob},
			Commitments: []kzg4844.Commitment{commitment},
			Proofs:      []kzg4844.Proof{blobProof},
		}
		point := kzg4844.Point{}
		evalProof, claim, err := kzg4844.ComputeProof(blob, point)
		if err != nil {
			kzgFixtureErr = fmt.Errorf("kzg compute proof: %w", err)
			return
		}
		kzgInput := make([]byte, 0, 192)
		bh := sidecar.BlobHashes()[0]
		kzgInput = append(kzgInput, bh[:]...)
		kzgInput = append(kzgInput, point[:]...)
		kzgInput = append(kzgInput, claim[:]...)
		kzgInput = append(kzgInput, commitment[:]...)
		kzgInput = append(kzgInput, evalProof[:]...)

		kzgFixture = kzgAdversarialFixture{
			sidecar:  sidecar,
			kzgInput: kzgInput,
		}
	})
	return kzgFixture, kzgFixtureErr
}

// RunKZGAdversarialWorkload blasts post-QConStageA nodes with EIP-4844 blob transactions
// (both native and TX_CONTAINER), 0x0a KZG point-evaluation precompile calls (direct & via contract),
// and malformed TX_CONTAINER envelopes, asserting 100% rejection/failure and zero mempool poisoning.
func RunKZGAdversarialWorkload(
	ctx context.Context,
	pool *EndpointPool,
	wallets []*Wallet,
	stats *WorkloadStats,
	cfg Config,
) error {
	if len(wallets) == 0 {
		return fmt.Errorf("kzg-adversarial workload requires at least 1 wallet")
	}

	// Construct valid Cancun KZG blob + point evaluation payload so rejections prove sunset enforcement
	// rather than trivial format errors.
	fixture, err := prepareKZGFixture()
	if err != nil {
		return err
	}
	sidecar := fixture.sidecar
	kzgInput := fixture.kzgInput

	kzgAddr := common.HexToAddress("0x000000000000000000000000000000000000000a")
	kzgIoAddr, _ := address.FromBytes(kzgAddr.Bytes())
	kzgIo := kzgIoAddr.String()

	// Verify 0x0a KZG precompile ReadContract explicitly reports KZG disabled.
	if len(wallets) > 0 {
		rcCtx, rcCancel := context.WithTimeout(ctx, 5*time.Second)
		_, kzgRcpt, kzgErr := pool.ReadContract(rcCtx, wallets[0].AddrStr, kzgAddr, kzgInput)
		rcCancel()
		if kzgErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lower := strings.ToLower(kzgErr.Error())
			if !strings.Contains(lower, "kzg") && !strings.Contains(lower, "execution reverted") && !strings.Contains(lower, "disabled") {
				return fmt.Errorf("kzg 0x0a ReadContract self-check failed unexpectedly: %w", kzgErr)
			}
		} else if kzgRcpt == nil || kzgRcpt.GetStatus() == uint64(iotextypes.ReceiptStatus_Success) {
			return fmt.Errorf("SUNSET BUG: 0x0a KZG ReadContract succeeded (receipt=%v)", kzgRcpt)
		}
	}

	// Deploy proxy contract so we also fuzz 0x0a KZG via CALL and DELEGATECALL.
	var proxyIo string
	if len(wallets) > 0 {
		deployer := wallets[0]
		act := action.NewExecution(action.EmptyAddress, big.NewInt(0), BuildPrecompileProxyInitCode())
		rcpt, err := SubmitValid(ctx, pool, deployer, act, 5_000_000, cfg.GasPrice, AdvSettleDuration(cfg.BlockInterval), stats, "kzg proxy deploy")
		if err != nil {
			return fmt.Errorf("kzg proxy deploy: %w", err)
		}
		if rcpt.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
			return fmt.Errorf("kzg proxy deploy failed status %d: %s", rcpt.GetStatus(), rcpt.GetExecutionRevertMsg())
		}
		proxyIo = rcpt.GetContractAddress()
		if pIo, perr := address.FromString(proxyIo); perr == nil {
			if werr := pool.WaitAllNodesHeight(ctx, rcpt.GetBlkHeight()); werr != nil {
				return fmt.Errorf("wait kzg proxy visibility (h=%d): %w", rcpt.GetBlkHeight(), werr)
			}
			if verr := VerifyPrecompileProxy(ctx, pool, deployer.AddrStr, common.BytesToAddress(pIo.Bytes())); verr != nil {
				return fmt.Errorf("kzg proxy self-check: %w", verr)
			}
		}
	}

	workers := cfg.Workers
	if workers > len(wallets) {
		workers = len(wallets)
	}
	if workers < 1 {
		workers = 1
	}

	blobExpect := AdversarialExpectation{
		AllowSendReject:  true,
		RejectSubstrings: []string{"blob transaction is disabled"},
		AllowReceiptFail: false,
	}
	malformedContainerExpect := AdversarialExpectation{
		AllowSendReject:  true,
		RejectSubstrings: []string{"rlp", "nil", "proto", "tx", "type", "invalid", "short", "eof", "signature", "supported", "size", "unmarshal"},
		AllowReceiptFail: false,
	}
	kzgDirectExpect := AdversarialExpectation{
		AllowSendReject:  false,
		AllowReceiptFail: true,
		ReceiptStatuses:  []iotextypes.ReceiptStatus{iotextypes.ReceiptStatus_ErrUnknown},
	}
	kzgProxyExpect := AdversarialExpectation{
		AllowSendReject:  false,
		AllowReceiptFail: true,
		ReceiptStatuses:  []iotextypes.ReceiptStatus{iotextypes.ReceiptStatus_ErrExecutionReverted},
	}

	var wg sync.WaitGroup
	for wID := 0; wID < workers; wID++ {
		wg.Add(1)
		go func(wID int) {
			defer wg.Done()
			w := wallets[wID%len(wallets)]
			step := 0
			for {
				select {
				case <-ctx.Done():
					return
				default:
				}

				switch step % 5 {
				case 0: // Native BlobTx (type 3)
					w.LockSend()
					n := w.PopNonce()
					txc := action.NewBlobTx(
						pool.ChainID, n, 100_000,
						big.NewInt(1), new(big.Int).Add(cfg.GasPrice, big.NewInt(10)), nil,
						action.NewBlobTxData(uint256.NewInt(10), sidecar.BlobHashes(), sidecar),
					)
					elp := action.NewEnvelope(txc, action.NewTransfer(big.NewInt(1), w.AddrStr, nil))
					selp, serr := action.Sign(elp, w.PriKey)
					if serr != nil {
						w.RollbackNonce(n)
						w.UnlockSend()
						step++
						continue
					}
					stats.AdversarialSent.Add(1)
					epClient := pool.Next()
					rpcCtx, rpcCancel := context.WithTimeout(context.Background(), 5*time.Second)
					h, err := pool.SendSealed(rpcCtx, epClient, selp)
					rpcCancel()
					if err != nil {
						ClassifySendRejection(stats, blobExpect, "native BlobTx", err)
						if strings.Contains(strings.ToLower(err.Error()), "nonce") {
							syncCtx, syncCancel := context.WithTimeout(context.Background(), 3*time.Second)
							_ = w.Sync(syncCtx, pool)
							syncCancel()
						} else {
							w.RollbackNonce(n)
						}
						w.UnlockSend()
					} else {
						w.UnlockSend()
						waitCtx, waitCancel := context.WithTimeout(context.Background(), 10*time.Second)
						rcpt, _, rerr := pool.WaitReceiptFrom(waitCtx, epClient, h, 10*time.Second)
						waitCancel()
						if rerr != nil || rcpt == nil {
							stats.AdversarialUnresolved.Add(1)
							stats.InvariantFailures.Add(1)
							stats.RecordError(fmt.Errorf("MEMPOOL POISONING: native BlobTx accepted (%s) without receipt: %v", h, rerr))
						} else {
							ClassifyReceiptFailure(stats, blobExpect, "native BlobTx", rcpt, "SUNSET BUG: native BlobTx succeeded")
						}
					}

				case 1: // Web3 TX_CONTAINER EIP-4844 BlobTx (sent raw over gRPC so server ingress enforces sunset)
					w.LockSend()
					n := w.PopNonce()
					tx := types.MustSignNewTx(
						w.PriKey.EcdsaPrivateKey().(*ecdsa.PrivateKey),
						types.NewCancunSigner(new(big.Int).SetUint64(uint64(pool.EVMNetworkID))),
						&types.BlobTx{
							ChainID:    uint256.NewInt(uint64(pool.EVMNetworkID)),
							Nonce:      n,
							Gas:        100_000,
							GasTipCap:  uint256.NewInt(1),
							GasFeeCap:  uint256.MustFromBig(new(big.Int).Add(cfg.GasPrice, big.NewInt(10))),
							Value:      uint256.NewInt(1),
							To:         w.EVMAddr,
							BlobFeeCap: uint256.NewInt(10),
							BlobHashes: sidecar.BlobHashes(),
							Sidecar:    sidecar,
						},
					)
					raw, _ := tx.MarshalBinary()
					_, sig, pub, perr := action.ExtractTypeSigPubkey(tx)
					if perr == nil && len(raw) > 0 {
						stats.AdversarialSent.Add(1)
						req := &iotextypes.Action{
							Core: &iotextypes.ActionCore{
								ChainID: pool.ChainID,
								Action:  &iotextypes.ActionCore_TxContainer{TxContainer: &iotextypes.TxContainer{Raw: raw}},
							},
							SenderPubKey: pub.Bytes(),
							Signature:    sig,
							Encoding:     iotextypes.Encoding_TX_CONTAINER,
						}
						epClient, epIdx := pool.NextWithIndex()
						rpcCtx, rpcCancel := context.WithTimeout(context.Background(), 5*time.Second)
						resp, serr := epClient.SendAction(rpcCtx, &iotexapi.SendActionRequest{Action: req})
						pool.recordEndpointOutcome(epIdx, isEndpointHealthyRPCError(rpcCtx, serr))
						rpcCancel()
						if serr != nil {
							ClassifySendRejection(stats, blobExpect, "TX_CONTAINER BlobTx", serr)
							if strings.Contains(strings.ToLower(serr.Error()), "nonce") {
								syncCtx, syncCancel := context.WithTimeout(context.Background(), 3*time.Second)
								_ = w.Sync(syncCtx, pool)
								syncCancel()
							} else {
								w.RollbackNonce(n)
							}
							w.UnlockSend()
						} else {
							w.UnlockSend()
							waitCtx, waitCancel := context.WithTimeout(context.Background(), 10*time.Second)
							rcpt, _, rerr := pool.WaitReceiptFrom(waitCtx, epClient, resp.GetActionHash(), 10*time.Second)
							waitCancel()
							if rerr != nil || rcpt == nil {
								stats.AdversarialUnresolved.Add(1)
								stats.InvariantFailures.Add(1)
								stats.RecordError(fmt.Errorf("MEMPOOL POISONING: TX_CONTAINER BlobTx accepted (%s) without receipt: %v", resp.GetActionHash(), rerr))
							} else {
								ClassifyReceiptFailure(stats, blobExpect, "TX_CONTAINER BlobTx", rcpt, "SUNSET BUG: TX_CONTAINER BlobTx succeeded")
							}
						}
					} else {
						w.RollbackNonce(n)
						w.UnlockSend()
					}

				case 2: // Direct Execution to 0x0a (KZG point evaluation precompile)
					act := action.NewExecution(kzgIo, big.NewInt(0), kzgInput)
					SubmitAdversarialExpect(ctx, pool, w, act, 500_000, cfg.GasPrice, AdvSettleDuration(cfg.BlockInterval), stats,
						kzgDirectExpect, "SUNSET BUG: direct 0x0a KZG precompile succeeded")

				case 3: // Contract STATICCALL / CALL to 0x0a via proxy (or direct 0x0a fallback)
					targetIo := kzgIo
					payload := kzgInput
					expect := kzgDirectExpect
					if proxyIo != "" {
						targetIo = proxyIo
						mode := byte(step & 1) // 0=CALL, 1=STATICCALL
						payload = PackProxyCall(mode, kzgAddr, kzgInput)
						expect = kzgProxyExpect
					}
					act := action.NewExecution(targetIo, big.NewInt(0), payload)
					SubmitAdversarialExpect(ctx, pool, w, act, 500_000, cfg.GasPrice, AdvSettleDuration(cfg.BlockInterval), stats,
						expect, fmt.Sprintf("SUNSET BUG: call to 0x0a (proxy=%v) succeeded", proxyIo != ""))

				case 4: // Malformed TX_CONTAINER envelopes (truncated RLP, bogus tx type, wrong chainID, garbage sig)
					malformedVariants := [][]byte{
						{},
						{0x03, 0xc0, 0x01, 0x02},       // truncated type-3
						{0x04, 0xff, 0xff},             // truncated type-4
						{0x7f, 0xde, 0xad, 0xbe, 0xef}, // unknown tx type
						append([]byte{0x02}, make([]byte, 32)...), // bogus EIP-1559 RLP
					}
					raw := malformedVariants[(step/5)%len(malformedVariants)]
					stats.AdversarialSent.Add(1)
					req := &iotextypes.Action{
						Core: &iotextypes.ActionCore{
							ChainID: pool.ChainID,
							Action:  &iotextypes.ActionCore_TxContainer{TxContainer: &iotextypes.TxContainer{Raw: raw}},
						},
						SenderPubKey: w.PriKey.PublicKey().Bytes(),
						Signature:    make([]byte, 65),
						Encoding:     iotextypes.Encoding_TX_CONTAINER,
					}
					epClient, epIdx := pool.NextWithIndex()
					rpcCtx, rpcCancel := context.WithTimeout(context.Background(), 5*time.Second)
					_, err := epClient.SendAction(rpcCtx, &iotexapi.SendActionRequest{Action: req})
					pool.recordEndpointOutcome(epIdx, isEndpointHealthyRPCError(rpcCtx, err))
					rpcCancel()
					if ClassifySendRejection(stats, malformedContainerExpect, "malformed TX_CONTAINER", err) {
						stats.AdversarialUnexpectedPass.Add(1)
						stats.RecordError(fmt.Errorf("ADVERSARIAL BUG: malformed TX_CONTAINER accepted by gRPC SendAction"))
					}
				}
				step++
			}
		}(wID)
	}

	wg.Wait()
	return nil
}

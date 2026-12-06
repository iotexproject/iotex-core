// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package runner

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/binary"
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
)

// RunTPSFloodWorkload executes a high-APS mixed native + EVM transaction flood
// across all configured validator gRPC endpoints, tracking acceptance, confirmation,
// p50/p95/p99 latency, and gas consumption.
func RunTPSFloodWorkload(
	ctx context.Context,
	pool *EndpointPool,
	wallets []*Wallet,
	stats *WorkloadStats,
	cfg Config,
) error {
	if len(wallets) < 2 {
		return fmt.Errorf("tps-flood requires at least 2 funded wallets, got %d", len(wallets))
	}

	contractAddr := cfg.ContractAddr
	if contractAddr == "" {
		deployer := wallets[0]
		stats.TxCreated.Add(1)
		act := action.NewExecution(action.EmptyAddress, big.NewInt(0), BuildTPSStorageContractInitCode())
		_, rcpt, lat, err := SignAndSend(ctx, pool, deployer, act, 2_000_000, cfg.GasPrice, true)
		if err != nil {
			return fmt.Errorf("deploy tps storage contract: %w", err)
		}
		stats.TxAccepted.Add(1)
		stats.TotalGasConsumed.Add(rcpt.GetGasConsumed())
		stats.RecordLatency(lat)
		if rcpt.GetStatus() != uint64(iotextypes.ReceiptStatus_Success) {
			return fmt.Errorf("deploy tps contract status %d: %s", rcpt.GetStatus(), rcpt.GetExecutionRevertMsg())
		}
		stats.TxConfirmed.Add(1)
		contractAddr = rcpt.GetContractAddress()
	}

	contractIo, err := address.FromString(contractAddr)
	if err != nil {
		return fmt.Errorf("invalid contract address %q: %w", contractAddr, err)
	}
	contractEVM := common.BytesToAddress(contractIo.Bytes())

	// Partition wallets cleanly across workers so nonces per sender are submitted strictly in order.
	activeWorkers := cfg.Workers
	if activeWorkers > len(wallets) {
		activeWorkers = len(wallets)
	}
	if activeWorkers < 1 {
		activeWorkers = 1
	}

	// Buffered channel of action dispatch ticks paced at cfg.APS.
	ticks := make(chan uint64, max(activeWorkers*4, 64))
	type inflightTx struct {
		hash       string
		sender     string
		nonce      uint64
		ep         iotexapi.APIServiceClient
		sent       time.Time
		enqueuedAt time.Time
	}
	pendingCh := make(chan inflightTx, max(cfg.APS*20, 4096))

	var workerWG sync.WaitGroup
	var receiptWG sync.WaitGroup
	settleDur := AdvSettleDuration(cfg.BlockInterval)
	drainCtx, drainCancel := context.WithCancel(context.Background())
	defer drainCancel()

	// Receipt tracker goroutines verify confirmations & p50/p95/p99 latency asynchronously
	// without throttling APS injection, draining remaining accepted txs with a bounded
	// settlement context after injection stops.
	receiptWorkers := min(max(cfg.APS, 32), 128)
	for i := 0; i < receiptWorkers; i++ {
		receiptWG.Add(1)
		go func() {
			defer receiptWG.Done()
			for tx := range pendingCh {
				stats.RecordQueueDelay(time.Since(tx.enqueuedAt))
				rcpt, _, rerr := pool.WaitReceiptFrom(drainCtx, tx.ep, tx.hash, settleDur)
				if rerr != nil || rcpt == nil {
					stats.TxFailed.Add(1)
					stats.InvariantFailures.Add(1)
					diag := FormatTimeoutDiag(drainCtx, pool, tx.sender, tx.nonce, tx.hash, tx.ep)
					if rerr != nil {
						stats.RecordError(fmt.Errorf("tps tx %s %s: %w", tx.hash, diag, rerr))
					} else {
						stats.RecordError(fmt.Errorf("missing receipt for accepted tps action %s %s", tx.hash, diag))
					}
					continue
				}
				stats.TotalGasConsumed.Add(rcpt.GetGasConsumed())
				stats.RecordLatency(time.Since(tx.sent))
				if rcpt.GetStatus() == uint64(iotextypes.ReceiptStatus_Success) {
					stats.TxConfirmed.Add(1)
				} else {
					stats.TxFailed.Add(1)
				}
			}
		}()
	}

	var seq atomic.Uint64
	for i := 0; i < activeWorkers; i++ {
		workerWG.Add(1)
		var shard []*Wallet
		for j := i; j < len(wallets); j += activeWorkers {
			shard = append(shard, wallets[j])
		}
		go func(wID int, wShard []*Wallet) {
			defer workerWG.Done()
			localStep := 0
			for tick := range ticks {
				sender := wShard[localStep%len(wShard)]
				localStep++
				recipient := wallets[(int(tick)+1)%len(wallets)]
				sender.LockSend()
				n := sender.PopNonce()
				var selp *action.SealedEnvelope
				var serr error

				switch tick % 3 {
				case 0: // Native Legacy Transfer
					var buf [8]byte
					binary.BigEndian.PutUint64(buf[:], seq.Add(1))
					h := sha256.Sum256(buf[:])
					elp := (&action.EnvelopeBuilder{}).
						SetChainID(pool.ChainID).
						SetNonce(n).
						SetGasLimit(25_000).
						SetGasPrice(cfg.GasPrice).
						SetAction(action.NewTransfer(big.NewInt(1), recipient.AddrStr, h[:])).
						Build()
					selp, serr = action.Sign(elp, sender.PriKey)

				case 1: // DynamicFeeTx (EIP-1559) Transfer via TX_CONTAINER
					feeCap := new(big.Int).Add(cfg.GasPrice, big.NewInt(100))
					toEVM := recipient.EVMAddr
					tx := types.MustSignNewTx(
						sender.PriKey.EcdsaPrivateKey().(*ecdsa.PrivateKey),
						types.NewLondonSigner(new(big.Int).SetUint64(uint64(pool.EVMNetworkID))),
						&types.DynamicFeeTx{
							ChainID:   new(big.Int).SetUint64(uint64(pool.EVMNetworkID)),
							Nonce:     n,
							GasTipCap: big.NewInt(100),
							GasFeeCap: feeCap,
							Gas:       25_000,
							To:        &toEVM,
							Value:     big.NewInt(1),
						},
					)
					_, sig, pub, perr := action.ExtractTypeSigPubkey(tx)
					if perr != nil {
						serr = perr
						break
					}
					raw, _ := tx.MarshalBinary()
					core, cerr := action.EthRawToContainer(pool.ChainID, hex.EncodeToString(raw))
					if cerr != nil {
						serr = cerr
						break
					}
					selp, serr = (&action.Deserializer{}).SetEvmNetworkID(pool.EVMNetworkID).ActionToSealedEnvelope(&iotextypes.Action{
						Core:         core,
						SenderPubKey: pub.Bytes(),
						Signature:    sig,
						Encoding:     iotextypes.Encoding_TX_CONTAINER,
					})

				case 2: // EVM Execution (SSTORE + LOG1) via TX_CONTAINER or native Execution
					if tick%6 == 2 {
						tx := types.MustSignNewTx(
							sender.PriKey.EcdsaPrivateKey().(*ecdsa.PrivateKey),
							types.NewEIP155Signer(new(big.Int).SetUint64(uint64(pool.EVMNetworkID))),
							&types.LegacyTx{Nonce: n, GasPrice: cfg.GasPrice, Gas: 100_000, To: &contractEVM, Value: big.NewInt(0)},
						)
						_, sig, pub, perr := action.ExtractTypeSigPubkey(tx)
						if perr != nil {
							serr = perr
							break
						}
						raw, _ := tx.MarshalBinary()
						core, cerr := action.EthRawToContainer(pool.ChainID, hex.EncodeToString(raw))
						if cerr != nil {
							serr = cerr
							break
						}
						selp, serr = (&action.Deserializer{}).SetEvmNetworkID(pool.EVMNetworkID).ActionToSealedEnvelope(&iotextypes.Action{
							Core:         core,
							SenderPubKey: pub.Bytes(),
							Signature:    sig,
							Encoding:     iotextypes.Encoding_TX_CONTAINER,
						})
					} else {
						elp := (&action.EnvelopeBuilder{}).
							SetChainID(pool.ChainID).
							SetNonce(n).
							SetGasLimit(100_000).
							SetGasPrice(cfg.GasPrice).
							SetAction(action.NewExecution(contractAddr, big.NewInt(0), nil)).
							Build()
						selp, serr = action.Sign(elp, sender.PriKey)
					}
				}

				if serr != nil {
					sender.RollbackNonce(n)
					sender.UnlockSend()
					stats.RecordError(serr)
					continue
				}

				if ctx.Err() != nil {
					sender.RollbackNonce(n)
					sender.UnlockSend()
					continue
				}

				stats.TxCreated.Add(1)
				sentAt := time.Now()
				epClient := pool.Next()
				rpcCtx, rpcCancel := context.WithTimeout(context.Background(), 5*time.Second)
				actHash, err := pool.SendSealed(rpcCtx, epClient, selp)
				rpcCancel()
				if err != nil {
					if strings.Contains(err.Error(), "nonce") || strings.Contains(err.Error(), "Nonce") {
						syncCtx, syncCancel := context.WithTimeout(context.Background(), 3*time.Second)
						_ = sender.Sync(syncCtx, pool)
						syncCancel()
					} else {
						sender.RollbackNonce(n)
					}
					sender.UnlockSend()
					stats.TxFailed.Add(1)
					stats.RecordError(err)
					continue
				}
				sender.UnlockSend()
				stats.TxAccepted.Add(1)
				select {
				case pendingCh <- inflightTx{hash: actHash, sender: sender.AddrStr, nonce: n, ep: epClient, sent: sentAt, enqueuedAt: time.Now()}:
				case <-drainCtx.Done():
					stats.TxFailed.Add(1)
					stats.InvariantFailures.Add(1)
					stats.RecordError(fmt.Errorf("tps drain expired before queuing tx %s for receipt", actHash))
				}
			}
		}(i, shard)
	}

	// Pace ticks at cfg.APS until ctx.Done().
	interval := time.Second / time.Duration(cfg.APS)
	if interval < 100*time.Microsecond {
		interval = 100 * time.Microsecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var count uint64
	for {
		select {
		case <-ctx.Done():
			close(ticks)
			drainTimer := time.AfterFunc(settleDur, drainCancel)
			workerWG.Wait()
			close(pendingCh)
			receiptWG.Wait()
			drainTimer.Stop()
			return nil
		case <-ticker.C:
			select {
			case ticks <- count:
				count++
			default:
				// Workers saturated; drop tick rather than blocking ticker.
			}
		}
	}
}

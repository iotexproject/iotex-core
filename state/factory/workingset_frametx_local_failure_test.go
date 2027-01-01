// Copyright (c) 2026 IoTeX Foundation
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

type frameMintFaultStore struct {
	db.KVStoreWithRangeScan
	fail func(string, []byte) bool
}

func (s *frameMintFaultStore) Get(ns string, key []byte) ([]byte, error) {
	if s.fail(ns, key) {
		return nil, errors.New("injected account read failure")
	}
	return s.KVStoreWithRangeScan.Get(ns, key)
}

func TestFrameTxMintStateReadFailurePreservesQueue(t *testing.T) {
	for _, phase := range []string{"base nonce", "validator", "execution", "business rejection"} {
		t.Run(phase, func(t *testing.T) {
			r := require.New(t)
			ctx := context.Background()
			sender, payer, ordinarySender := identityset.Address(1), identityset.Address(2), identityset.Address(3)
			senderEth, payerEth := common.BytesToAddress(sender.Bytes()), common.BytesToAddress(payer.Bytes())
			rich := new(big.Int).Exp(big.NewInt(10), big.NewInt(22), nil)
			h := newRound5MintHarness(t, 0, map[common.Address]struct {
				code []byte
				bal  *big.Int
			}{
				senderEth: {bal: rich}, payerEth: {bal: rich}, common.BytesToAddress(ordinarySender.Bytes()): {bal: rich},
			})
			sf := h.sf.(*stateDB)
			var entered bool
			for _, p := range sf.registry.All() {
				if ep, ok := p.(*execution.Protocol); ok {
					r.NoError(sf.registry.ForceRegister(ep.Name(), &mintPrefixHook{
						Protocol: ep,
						onFrame: func(context.Context, common.Address) error {
							entered = true
							return nil
						},
					}))
					break
				}
			}
			nonce, err := h.ap.GetPendingNonce(sender.String())
			r.NoError(err)
			frame := makeMintFrameTx(t, senderEth, nonce, &payerEth, 25_000, nil, nil)
			signTransfer := func(signer int, nonce uint64) *action.SealedEnvelope {
				env := (&action.EnvelopeBuilder{}).SetChainID(1).SetNonce(nonce).SetGasLimit(10_000).
					SetGasPrice(big.NewInt(2 * action.InitialBaseFee)).
					SetAction(action.NewTransfer(big.NewInt(1), identityset.Address(4).String(), nil)).Build()
				tx, err := action.Sign(env, identityset.PrivateKey(signer))
				r.NoError(err)
				return tx
			}
			tail := signTransfer(1, nonce+1)
			ordinaryNonce, err := h.ap.GetPendingNonce(ordinarySender.String())
			r.NoError(err)
			ordinary := signTransfer(3, ordinaryNonce)
			for _, act := range []*action.SealedEnvelope{frame, tail, ordinary} {
				r.NoError(h.ap.Add(ctx, act))
			}
			gas := h.ap.GetGasSize()
			blockCtx := h.nextBlockContext(ctx, h.tip.Timestamp.Add(time.Second))
			blockCtx = protocol.WithRegistry(blockCtx, sf.registry)
			height := protocol.MustGetBlockCtx(blockCtx).BlockHeight
			var ws *workingSet
			var matchingReads, faults int
			kv := &frameMintFaultStore{KVStoreWithRangeScan: sf.dao.atHeight(height).(db.KVStoreWithRangeScan), fail: func(ns string, key []byte) bool {
				if ws == nil || ws.mintFrameReadErr == nil || ns != state.AccountKVNamespace || !bytes.Equal(key, sender.Bytes()) {
					return false
				}
				matchingReads++
				inject := phase == "base nonce" || (phase == "validator" && matchingReads == 2) || (phase == "execution" && entered)
				if inject {
					faults++
				}
				return inject
			}}
			ws, err = sf.newWorkingSetWithKVStore(blockCtx, height, kv, sf.views().Fork())
			r.NoError(err)
			defer ws.Close()
			key := identityset.PrivateKey(h.producer)
			builder, err := ws.CreateBuilder(blockCtx, h.ap, func(elp action.Envelope) (*action.SealedEnvelope, error) {
				return action.Sign(elp, key)
			}, h.cfg.Chain.AllowedBlockGasResidue)
			r.NoError(err)
			draft, err := builder.SignAndBuild(key)
			r.NoError(err)
			ordinaryHash, err := ordinary.Hash()
			r.NoError(err)
			var ordinaryIncluded bool
			for _, receipt := range draft.Receipts {
				ordinaryIncluded = ordinaryIncluded || receipt.ActionHash == ordinaryHash
			}
			r.True(ordinaryIncluded, "unrelated ordinary transfer can still be minted")

			mintPool := h.ap.(interface {
				FrameTxPayer(*action.SealedEnvelope) address.Address
				FrameTxStrikes(address.Address, uint64) uint64
			})
			if phase == "business rejection" {
				r.True(entered)
				r.Zero(faults)
				r.Empty(h.ap.GetUnconfirmedActs(sender.String()))
				r.EqualValues(1, mintPool.FrameTxStrikes(sender, height))
			} else {
				r.Positive(faults)
				r.Equal(phase == "execution", entered)
				r.ElementsMatch([]*action.SealedEnvelope{frame, tail}, h.ap.GetUnconfirmedActs(sender.String()))
				r.Equal(gas, h.ap.GetGasSize())
				r.True(address.Equal(payer, mintPool.FrameTxPayer(frame)))
				r.Zero(mintPool.FrameTxStrikes(sender, height))
			}
			r.Zero(mintPool.FrameTxStrikes(payer, height))
		})
	}
}

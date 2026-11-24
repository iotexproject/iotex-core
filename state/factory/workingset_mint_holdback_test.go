// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"math/big"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/account"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rewarding"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_actpool"
)

// newGasFeeFactory is newExecCapFactory with the rewarding protocol, so that
// gas fees are debited from senders and credited to the rewarding fund.
func newGasFeeFactory(t *testing.T, cfg Config) Factory {
	return newGasFeeFactoryWith(t, cfg, false)
}

// newGasFeeFactoryWith is newGasFeeFactory, optionally with the erigon history
// store as secondary store.
func newGasFeeFactoryWith(t *testing.T, cfg Config, withHistory bool) Factory {
	r := require.New(t)
	if withHistory {
		cfg.Chain.HistoryIndexPath = t.TempDir()
	}
	registry := protocol.NewRegistry()
	r.NoError(account.NewProtocol(rewarding.DepositGas).Register(registry))
	r.NoError(execution.NewProtocol(
		func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
		rewarding.DepositGas,
		func(uint64) (time.Time, error) { return time.Time{}, nil },
		nil,
	).Register(registry))
	r.NoError(rewarding.NewProtocol(cfg.Genesis.Rewarding).Register(registry))
	f, err := NewStateDB(cfg, db.NewMemKVStore(), RegistryStateDBOption(registry))
	r.NoError(err)
	startCtx := protocol.WithFeatureCtx(protocol.WithFeatureWithHeightCtx(protocol.WithBlockchainCtx(protocol.WithBlockCtx(
		genesis.WithGenesisContext(context.Background(), cfg.Genesis),
		protocol.BlockCtx{},
	), protocol.BlockchainCtx{ChainID: 1})))
	r.NoError(f.Start(startCtx))
	t.Cleanup(func() {
		// a draft that failed part way keeps its erigon store open, and
		// stopping the factory would then wait on it forever
		if t.Failed() {
			return
		}
		r.NoError(f.Stop(startCtx))
	})
	return f
}

// commit has the validator validate a copy of blk as a peer would, commits it
// on both nodes and returns the validator's receipts by action hash.
func (c *capChain) commit(blk *block.Block) map[hash.Hash256]*action.Receipt {
	r := require.New(c.t)
	ctx := c.ctx()
	r.Equal(c.tip.Height+1, blk.Height())
	vblk, err := (&block.Deserializer{}).SetEvmNetworkID(c.cfg.Chain.EVMNetworkID).FromBlockProto(blk.ConvertToBlockPb())
	r.NoError(err)
	r.NoError(c.validator.Validate(ctx, vblk), "the validator must accept the block")
	r.NoError(c.proposer.Validate(ctx, blk))
	r.NoError(c.proposer.PutBlock(ctx, blk))
	r.NoError(c.validator.PutBlock(ctx, vblk))
	r.Equal(blk.ReceiptRoot(), vblk.ReceiptRoot())
	receipts := make(map[hash.Hash256]*action.Receipt, len(vblk.Receipts))
	for _, receipt := range vblk.Receipts {
		receipts[receipt.ActionHash] = receipt
	}
	c.tip = protocol.TipInfo{
		Height:        blk.Height(),
		Hash:          blk.HashBlock(),
		Timestamp:     blk.Timestamp(),
		GasUsed:       blk.GasUsed(),
		BaseFee:       blk.BaseFee(),
		BlobGasUsed:   blk.BlobGasUsed(),
		ExcessBlobGas: blk.ExcessBlobGas(),
	}
	return receipts
}

// mintEvicting has the proposer mint the next block from pending and bundles,
// commits it on both nodes and returns it with the senders the proposer
// evicted from its pool and the validator's receipts.
func (c *capChain) mintEvicting(pending map[string][]*action.SealedEnvelope, bundles ...[]*action.SealedEnvelope) (*block.Block, []string, map[hash.Hash256]*action.Receipt) {
	r := require.New(c.t)
	mock := mock_actpool.NewMockActPool(gomock.NewController(c.t))
	if len(bundles) > 0 {
		mock.EXPECT().BundlePool().Return(c.bundles(bundles...)).AnyTimes()
	} else {
		mock.EXPECT().BundlePool().Return(nil).AnyTimes()
	}
	// a fresh map on every call, as the pool hands out: the mint consumes it
	mock.EXPECT().PendingActionMap().DoAndReturn(func() map[string][]*action.SealedEnvelope {
		m := make(map[string][]*action.SealedEnvelope, len(pending))
		for k, v := range pending {
			m[k] = append([]*action.SealedEnvelope(nil), v...)
		}
		return m
	}).AnyTimes()
	var evicted []string
	mock.EXPECT().DeleteAction(gomock.Any()).Do(func(sender address.Address) {
		evicted = append(evicted, sender.String())
	}).AnyTimes()
	blk, err := c.proposer.Mint(c.ctx(), mock, _ccProducer)
	r.NoError(err)
	return blk, evicted, c.commit(blk)
}

// unpatchedBlock builds the next block from acts the way a producer without
// the mint-time check would: the actions run through the block validation
// path, so the block carries whatever validation computes for them.
func (c *capChain) unpatchedBlock(acts ...*action.SealedEnvelope) *block.Block {
	r := require.New(c.t)
	sdb := c.proposer.(*stateDB)
	ctx := protocol.WithRegistry(c.ctx(), sdb.registry)
	ws, err := sdb.newWorkingSet(ctx, c.tip.Height+1)
	r.NoError(err)
	defer ws.Close()
	sys, err := ws.generateSignedSystemActions(ctx, func(elp action.Envelope) (*action.SealedEnvelope, error) {
		return action.Sign(elp, _ccProducer)
	})
	r.NoError(err)
	all := make([]*action.SealedEnvelope, 0, len(acts)+len(sys))
	for _, selp := range acts {
		// a producer unfolds tx containers before running them, as mint does
		if container, ok := selp.Envelope.(action.TxContainer); ok {
			r.NoError(container.Unfold(selp, ctx, ws.checkContract))
		}
		all = append(all, selp)
	}
	all = append(all, sys...)
	if err := ws.Process(ctx, all); err != nil {
		r.FailNow(err.Error())
	}
	if !protocol.MustGetFeatureWithHeightCtx(ctx).CandCenterHasAlias(c.tip.Height + 1) {
		r.NoError(ws.views.Commit(ctx, ws))
	}
	digest, err := ws.digest()
	r.NoError(err)
	blkCtx := protocol.MustGetBlockCtx(ctx)
	fCtx := protocol.MustGetFeatureCtx(ctx)
	builder := block.NewBuilder(block.NewRunnableActionsBuilder().AddActions(all...).Build()).
		SetHeight(blkCtx.BlockHeight).
		SetTimestamp(blkCtx.BlockTimeStamp).
		SetPrevBlockHash(c.tip.Hash).
		SetDeltaStateDigest(digest).
		SetReceipts(ws.receipts).
		SetReceiptRoot(calculateReceiptRoot(ws.receipts)).
		SetLogsBloom(calculateLogsBloom(ctx, ws.receipts))
	if fCtx.EnableDynamicFeeTx {
		builder.SetGasUsed(calculateGasUsed(ws.receipts)).SetBaseFee(blkCtx.BaseFee)
	}
	if fCtx.EnableBlobTransaction {
		builder.SetBlobGasUsed(calculateBlobGasUsed(ws.receipts)).SetExcessBlobGas(blkCtx.ExcessBlobGas)
	}
	blk, err := builder.SignAndBuild(_ccProducer)
	r.NoError(err)
	return &blk
}

// dynamicTo returns an eth type-2 tx from signer to to, priced like setCodeTo
func (c *capChain) dynamicTo(signer int, nonce uint64, to address.Address) *action.SealedEnvelope {
	r := require.New(c.t)
	evmID := new(big.Int).SetUint64(uint64(c.cfg.Chain.EVMNetworkID))
	toAddr := common.BytesToAddress(to.Bytes())
	tx := types.MustSignNewTx(identityset.PrivateKey(signer).EcdsaPrivateKey().(*ecdsa.PrivateKey), types.LatestSignerForChainID(evmID), &types.DynamicFeeTx{
		ChainID:   evmID,
		Nonce:     nonce,
		GasTipCap: big.NewInt(action.InitialBaseFee),
		GasFeeCap: big.NewInt(action.InitialBaseFee * 4),
		Gas:       1000000,
		To:        &toAddr,
		Value:     big.NewInt(0),
	})
	_, sig, pubkey, err := action.ExtractTypeSigPubkey(tx)
	r.NoError(err)
	raw, err := tx.MarshalBinary()
	r.NoError(err)
	core, err := action.EthRawToContainer(1, hex.EncodeToString(raw))
	r.NoError(err)
	selp, err := (&action.Deserializer{}).SetEvmNetworkID(c.cfg.Chain.EVMNetworkID).ActionToSealedEnvelope(&iotextypes.Action{
		Core: core, SenderPubKey: pubkey.Bytes(), Signature: sig, Encoding: iotextypes.Encoding_TX_CONTAINER,
	})
	r.NoError(err)
	return selp
}

// writtenBack reads the evm counter of executions whose sender is committed
// from the contract cache, for phase
func writtenBack(t *testing.T, phase string) float64 {
	mfs, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() != "iotex_evm_origin_written_back_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "phase" && l.GetValue() == phase {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

func (c *capChain) balance(i int) *big.Int {
	st, err := accountutil.AccountState(c.ctx(), c.validator, identityset.Address(i))
	require.NoError(c.t, err)
	return st.Balance
}

func fee(receipt *action.Receipt) *big.Int {
	return new(big.Int).Mul(new(big.Int).SetUint64(receipt.GasConsumed), receipt.EffectiveGasPrice)
}

// accounts of the mint hold-back tests
const (
	_gdSponsor   = 10 // relays SetCode txs
	_gdDelegated = 11
	_gdDeployer  = 12
	_gdOther     = 13
)

// newHoldBackChain boots a proposer and a validator and deploys, in block 1,
// a contract that stores to its own storage whenever it is called (runtime
// PUSH1 1 PUSH1 0 SSTORE STOP).
func newHoldBackChain(t *testing.T) (*capChain, address.Address) {
	r := require.New(t)
	cfg := capConfig() // forks through Zanzibar Gamma, incl. Yap, from height 1
	c := &capChain{t: t, cfg: cfg, proposer: newGasFeeFactory(t, cfg), validator: newGasFeeFactory(t, cfg)}
	initCode, err := hex.DecodeString("656001600055006000526006601af3")
	r.NoError(err)
	deploy := c.sign(identityset.Address(_gdDeployer), env(c.pendingNonce(_gdDeployer), 2).SetAction(action.NewExecution("", big.NewInt(0), initCode)).Build())
	blk, evicted, receipts := c.mintEvicting(map[string][]*action.SealedEnvelope{identityset.Address(_gdDeployer).String(): {deploy}})
	r.Equal([]hash.Hash256{hashOf(t, deploy)}, blockHashes(t, blk))
	r.Empty(evicted)
	r.EqualValues(iotextypes.ReceiptStatus_Success, receipts[hashOf(t, deploy)].Status)
	store, err := address.FromString(receipts[hashOf(t, deploy)].ContractAddress)
	r.NoError(err)
	return c, store
}

// delegateUnpatched delegates who to code through a SetCode tx the sponsor
// relays, in a block from a producer without the mint-time check, which the
// patched proposer does not produce.
func (c *capChain) delegateUnpatched(who int, code common.Address) {
	setCode := c.setCodeTo(_gdSponsor, who, c.pendingNonce(_gdSponsor), c.pendingNonce(who), code)
	receipts := c.commit(c.unpatchedBlock(setCode))
	require.EqualValues(c.t, iotextypes.ReceiptStatus_Success, receipts[hashOf(c.t, setCode)].Status)
}

func (c *capChain) hasCode(i int) bool {
	st, err := accountutil.AccountState(c.ctx(), c.validator, identityset.Address(i))
	require.NoError(c.t, err)
	return len(st.CodeHash) > 0 && hash.BytesToHash256(st.CodeHash) != hash.Hash256b(nil)
}

// call is a type-0 execution from i to to, at price times the base fee
func (c *capChain) call(i int, to address.Address, value int64, price int64) *action.SealedEnvelope {
	return c.sign(identityset.Address(i), env(c.pendingNonce(i), price).SetAction(action.NewExecution(to.String(), big.NewInt(value), nil)).Build())
}

// plainTransfer is a transfer from i, at the base fee, so that the mint
// picks it after higher priced actions
func (c *capChain) plainTransfer(i int) *action.SealedEnvelope {
	return c.sign(identityset.Address(i), env(c.pendingNonce(i), 1).SetAction(action.NewTransfer(big.NewInt(1), identityset.Address(_gdSponsor).String(), nil)).Build())
}

func skipCount(t *testing.T, reason, act string) float64 {
	return counterValue(t, _mintSkipMtc.WithLabelValues(reason, act))
}

// TestMint_HoldBackDelegatedSenders checks that a producer holds back, before
// running them, SetCode txs and actions of senders that have code. They stay
// in the pool, and the rest of the pool goes in.
func TestMint_HoldBackDelegatedSenders(t *testing.T) {
	delegated := identityset.Address(_gdDelegated)

	t.Run("SetCode txs are left out", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			signer int
		}{
			{"authorizing its own sender", _gdDelegated},
			{"relayed for another account", _gdSponsor},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := require.New(t)
				c, store := newHoldBackChain(t)
				nonce := c.pendingNonce(tc.signer)
				authNonce := c.pendingNonce(_gdDelegated)
				if tc.signer == _gdDelegated {
					// the sender's nonce moves past the tx first
					authNonce++
				}
				setCode := c.setCodeTo(tc.signer, _gdDelegated, nonce, authNonce, common.BytesToAddress(store.Bytes()))
				next := c.plainTransfer(_gdOther)
				skips := skipCount(t, "setcode_tx", reflectName(setCode))
				blk, evicted, receipts := c.mintEvicting(map[string][]*action.SealedEnvelope{
					identityset.Address(tc.signer).String(): {setCode},
					identityset.Address(_gdOther).String():  {next},
				})
				r.Equal([]hash.Hash256{hashOf(t, next)}, blockHashes(t, blk))
				r.EqualValues(iotextypes.ReceiptStatus_Success, receipts[hashOf(t, next)].Status)
				r.Empty(evicted, "the action stays in the pool")
				r.Equal(skips+1, skipCount(t, "setcode_tx", reflectName(setCode)))
				r.False(c.hasCode(_gdDelegated))
			})
		}
	})

	t.Run("relayed SetCode and the authority's own action in one block", func(t *testing.T) {
		r := require.New(t)
		c, store := newHoldBackChain(t)
		// the SetCode tx is priced above the authority's call, so the mint
		// considers it first; it is left out, so the delegation never takes
		// effect in the draft, and the authority's call to itself runs as a
		// plain call to an account without code
		setCode := c.setCodeTo(_gdSponsor, _gdDelegated, c.pendingNonce(_gdSponsor), c.pendingNonce(_gdDelegated)+1, common.BytesToAddress(store.Bytes()))
		self := c.call(_gdDelegated, delegated, 0, 1)
		before := c.balance(_gdDelegated)
		blk, evicted, receipts := c.mintEvicting(map[string][]*action.SealedEnvelope{
			identityset.Address(_gdSponsor).String(): {setCode},
			delegated.String():                       {self},
		})
		r.Equal([]hash.Hash256{hashOf(t, self)}, blockHashes(t, blk))
		r.Empty(evicted)
		r.False(c.hasCode(_gdDelegated))
		r.EqualValues(iotextypes.ReceiptStatus_Success, receipts[hashOf(t, self)].Status)
		r.Equal(new(big.Int).Sub(before, fee(receipts[hashOf(t, self)])), c.balance(_gdDelegated), "the fee is paid")
	})

	for _, tc := range []struct {
		name string
		act  func(*capChain, address.Address) *action.SealedEnvelope
	}{
		{"calls itself and stores (type 0)", func(c *capChain, _ address.Address) *action.SealedEnvelope {
			return c.call(_gdDelegated, delegated, 0, 10)
		}},
		{"calls itself and stores (type 2)", func(c *capChain, _ address.Address) *action.SealedEnvelope {
			return c.dynamicTo(_gdDelegated, c.pendingNonce(_gdDelegated), delegated)
		}},
		{"calls another contract", func(c *capChain, store address.Address) *action.SealedEnvelope {
			return c.call(_gdDelegated, store, 0, 10)
		}},
		{"sends a transfer", func(c *capChain, _ address.Address) *action.SealedEnvelope {
			return c.sign(delegated, env(c.pendingNonce(_gdDelegated), 10).SetAction(action.NewTransfer(big.NewInt(1), identityset.Address(_gdOther).String(), nil)).Build())
		}},
	} {
		t.Run("delegated sender "+tc.name+" is left out", func(t *testing.T) {
			r := require.New(t)
			c, store := newHoldBackChain(t)
			c.delegateUnpatched(_gdDelegated, common.BytesToAddress(store.Bytes()))
			r.True(c.hasCode(_gdDelegated))
			act, next := tc.act(c, store), c.plainTransfer(_gdOther)
			skips := skipCount(t, "delegated_sender", reflectName(act))
			before := c.balance(_gdDelegated)
			blk, evicted, _ := c.mintEvicting(map[string][]*action.SealedEnvelope{
				delegated.String():                     {act},
				identityset.Address(_gdOther).String(): {next},
			})
			r.Equal([]hash.Hash256{hashOf(t, next)}, blockHashes(t, blk))
			r.Empty(evicted, "the action stays in the pool")
			r.Equal(skips+1, skipCount(t, "delegated_sender", reflectName(act)))
			r.Equal(before, c.balance(_gdDelegated))
		})
	}

	t.Run("a cleared delegation leaves no code", func(t *testing.T) {
		r := require.New(t)
		c, store := newHoldBackChain(t)
		c.delegateUnpatched(_gdDelegated, common.BytesToAddress(store.Bytes()))
		c.delegateUnpatched(_gdDelegated, common.Address{})
		r.False(c.hasCode(_gdDelegated))
		act := c.call(_gdDelegated, delegated, 0, 10)
		blk, evicted, receipts := c.mintEvicting(map[string][]*action.SealedEnvelope{delegated.String(): {act}})
		r.Equal([]hash.Hash256{hashOf(t, act)}, blockHashes(t, blk))
		r.Empty(evicted)
		r.EqualValues(iotextypes.ReceiptStatus_Success, receipts[hashOf(t, act)].Status)
	})

	t.Run("ordinary actions go in", func(t *testing.T) {
		r := require.New(t)
		c, store := newHoldBackChain(t)
		// a transfer, a contract call, and a call to the sender's own
		// address from accounts without code
		transfer := c.plainTransfer(_gdOther)
		callStore := c.call(14, store, 7, 5)
		self := c.call(15, identityset.Address(15), 5, 5)
		before := map[int]*big.Int{_gdOther: c.balance(_gdOther), 14: c.balance(14), 15: c.balance(15)}
		blk, evicted, receipts := c.mintEvicting(map[string][]*action.SealedEnvelope{
			identityset.Address(_gdOther).String(): {transfer},
			identityset.Address(14).String():       {callStore},
			identityset.Address(15).String():       {self},
		})
		r.ElementsMatch([]hash.Hash256{hashOf(t, transfer), hashOf(t, callStore), hashOf(t, self)}, blockHashes(t, blk))
		r.Empty(evicted)
		for _, selp := range []*action.SealedEnvelope{transfer, callStore, self} {
			r.EqualValues(iotextypes.ReceiptStatus_Success, receipts[hashOf(t, selp)].Status)
		}
		r.Equal(new(big.Int).Sub(before[_gdOther], new(big.Int).Add(fee(receipts[hashOf(t, transfer)]), big.NewInt(1))), c.balance(_gdOther))
		r.Equal(new(big.Int).Sub(before[14], new(big.Int).Add(fee(receipts[hashOf(t, callStore)]), big.NewInt(7))), c.balance(14))
		r.Equal(new(big.Int).Sub(before[15], fee(receipts[hashOf(t, self)])), c.balance(15))
	})

	t.Run("bundles holding such an action are left out whole", func(t *testing.T) {
		r := require.New(t)
		c, store := newHoldBackChain(t)
		c.delegateUnpatched(_gdDelegated, common.BytesToAddress(store.Bytes()))
		withSetCode := []*action.SealedEnvelope{
			c.call(14, store, 0, 2),
			c.setCodeTo(_gdSponsor, 16, c.pendingNonce(_gdSponsor), c.pendingNonce(16), common.BytesToAddress(store.Bytes())),
		}
		withDelegated := []*action.SealedEnvelope{c.call(15, store, 0, 2), c.call(_gdDelegated, delegated, 0, 2)}
		fine := []*action.SealedEnvelope{c.plainTransfer(_gdOther)}
		setCodeSkips, delegatedSkips := skipCount(t, "setcode_tx", "Bundle"), skipCount(t, "delegated_sender", "Bundle")
		blk, evicted, _ := c.mintEvicting(map[string][]*action.SealedEnvelope{}, withSetCode, withDelegated, fine)
		r.Equal([]hash.Hash256{hashOf(t, fine[0])}, blockHashes(t, blk))
		r.Empty(evicted)
		r.Equal(setCodeSkips+1, skipCount(t, "setcode_tx", "Bundle"))
		r.Equal(delegatedSkips+1, skipCount(t, "delegated_sender", "Bundle"))
		r.False(c.hasCode(16))
	})
}

// TestValidate_HeldBackActionsUnchanged checks that block validation is
// unchanged: a block from a producer without the mint-time check that
// includes such an action is accepted, executed as before, and reported.
func TestValidate_HeldBackActionsUnchanged(t *testing.T) {
	delegated := identityset.Address(_gdDelegated)
	for _, tc := range []struct {
		name     string
		delegate bool
		act      func(*capChain, address.Address) *action.SealedEnvelope
	}{
		{"SetCode tx authorizing its own sender", false, func(c *capChain, store address.Address) *action.SealedEnvelope {
			n := c.pendingNonce(_gdDelegated)
			return c.setCodeTo(_gdDelegated, _gdDelegated, n, n+1, common.BytesToAddress(store.Bytes()))
		}},
		{"delegated sender calls itself and stores (type 0)", true, func(c *capChain, _ address.Address) *action.SealedEnvelope {
			return c.call(_gdDelegated, delegated, 0, 10)
		}},
		{"delegated sender calls itself and stores (type 2)", true, func(c *capChain, _ address.Address) *action.SealedEnvelope {
			return c.dynamicTo(_gdDelegated, c.pendingNonce(_gdDelegated), delegated)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			c, store := newHoldBackChain(t)
			if tc.delegate {
				c.delegateUnpatched(_gdDelegated, common.BytesToAddress(store.Bytes()))
			}
			before := c.balance(_gdDelegated)
			act := tc.act(c, store)
			blk := c.unpatchedBlock(act)
			r.Equal([]hash.Hash256{hashOf(t, act)}, blockHashes(t, blk))
			processed := writtenBack(t, "process")
			receipts := c.commit(blk)
			receipt := receipts[hashOf(t, act)]
			r.EqualValues(iotextypes.ReceiptStatus_Success, receipt.Status)
			r.Positive(fee(receipt).Sign())
			r.Equal(before, c.balance(_gdDelegated), "balance as before")
			// reported, not rejected, by each node validating the block: the
			// validator and the proposer
			r.Equal(processed+2, writtenBack(t, "process"), "block validation reports the action")
		})
	}
}

// reflectName is the action label countMintSkip gives selp
func reflectName(selp *action.SealedEnvelope) string {
	act := selp.Envelope.Action()
	if act == nil {
		return "unknown"
	}
	t := reflect.TypeOf(act)
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.Name()
}

// TestMint_HoldBackOption checks that the hold-back is set per factory
// at construction: a factory built with DisableMintGasDebitRiskCheckOption
// mints a SetCode tx that a default factory leaves out, while both mint at
// the same time.
func TestMint_HoldBackOption(t *testing.T) {
	r := require.New(t)
	cfg := capConfig()
	chains := []*capChain{
		{t: t, cfg: cfg, proposer: newExecCapFactory(t, cfg), validator: newExecCapFactory(t, cfg)},
		{t: t, cfg: cfg, proposer: newExecCapFactory(t, cfg, DisableMintGasDebitRiskCheckOption()), validator: newExecCapFactory(t, cfg)},
	}
	setCodes := make([]*action.SealedEnvelope, len(chains))
	pools := make([]*mock_actpool.MockActPool, len(chains))
	for i, c := range chains {
		setCodes[i] = c.setCodeTo(_gdSponsor, _gdDelegated, c.pendingNonce(_gdSponsor), c.pendingNonce(_gdDelegated), common.BytesToAddress(identityset.Address(12).Bytes()))
		pending := map[string][]*action.SealedEnvelope{identityset.Address(_gdSponsor).String(): {setCodes[i]}}
		ap := mock_actpool.NewMockActPool(gomock.NewController(t))
		ap.EXPECT().BundlePool().Return(nil).AnyTimes()
		ap.EXPECT().PendingActionMap().Return(pending).AnyTimes()
		pools[i] = ap
	}
	var (
		wg   sync.WaitGroup
		blks = make([]*block.Block, len(chains))
		errs = make([]error, len(chains))
	)
	for i, c := range chains {
		wg.Add(1)
		go func(i int, c *capChain) {
			defer wg.Done()
			blks[i], errs[i] = c.proposer.Mint(c.ctx(), pools[i], _ccProducer)
		}(i, c)
	}
	wg.Wait()
	for i := range chains {
		r.NoError(errs[i])
		chains[i].commit(blks[i])
	}
	r.Empty(blockHashes(t, blks[0]), "left out by default")
	r.Equal([]hash.Hash256{hashOf(t, setCodes[1])}, blockHashes(t, blks[1]), "minted with the option")
}

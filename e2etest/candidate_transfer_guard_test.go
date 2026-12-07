// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package e2etest

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/staking"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/chainservice"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

// TestCandidateTransferGuard runs the guard across two nodes on the same
// genesis. Node A has it off and mints a block with an ownership transfer the
// guard covers; node B has it on and must refuse that block in ValidateBlock,
// and the same transfer at admission.
func TestCandidateTransferGuard(t *testing.T) {
	r := require.New(t)
	var (
		owner, ownerSK = identityset.Address(1), identityset.PrivateKey(1)
		newOwner       = identityset.Address(2)
		registerAmount = "1200000000000000000000000"
		gasLimit       = uint64(10000000)
		gasPrice       = big.NewInt(unit.Qev)
	)
	cfgA, cfgB := initCfg(r), initCfg(r)
	cfgA.Chain.CandidateTransferGuardHeight = 0
	cfgB.Chain.CandidateTransferGuardHeight = 1
	for _, c := range []*config.Config{&cfgA, &cfgB} {
		// the guard needs the per-action validation order
		c.Genesis.VanuatuBlockHeight = 2
		testutil.NormalizeGenesisHeights(&c.Genesis.Blockchain)
		c.Network.Port = testutil.RandomPort()
		c.API.GRPCPort = testutil.RandomPort()
		c.API.HTTPPort = testutil.RandomPort()
		c.API.WebSocketPort = 0
	}
	r.Equal(cfgA.Genesis.Hash(), cfgB.Genesis.Hash())

	producer := newE2ETest(t, cfgA)
	defer producer.teardown()
	validator := newE2ETest(t, cfgB)
	defer validator.teardown()

	var (
		ctx     = context.Background()
		chainID = cfgA.Chain.ID
		bcA     = producer.cs.Blockchain()
		apA     = producer.cs.ActionPool()
		bcB     = validator.cs.Blockchain()
		apB     = validator.cs.ActionPool()
	)

	register := mustNoErr(action.SignedCandidateRegister(0, "cand1", owner.String(), owner.String(), owner.String(),
		registerAmount, 1, true, nil, gasLimit, gasPrice, ownerSK, action.WithChainID(chainID)))
	_, receipt, blk, err := addOneTx(ctx, apA, bcA, &actionWithTime{register, time.Now()})
	r.NoError(err)
	r.EqualValues(iotextypes.ReceiptStatus_Success, receipt.Status)
	r.NoError(bcB.ValidateBlock(blk))
	r.NoError(bcB.CommitBlock(blk))

	transfer := mustNoErr(action.SignedCandidateTransferOwnership(1, newOwner.String(), nil,
		gasLimit, gasPrice, ownerSK, action.WithChainID(chainID)))

	// Node B refuses the transfer at admission.
	_, _, _, err = addOneTx(ctx, apB, bcB, &actionWithTime{transfer, time.Now()})
	r.ErrorIs(err, action.ErrInvalidAct)
	r.EqualValues(1, bcB.TipHeight())

	// Node A, without the guard, mints it and detaches the bucket.
	_, receipt, blk, err = addOneTx(ctx, apA, bcA, &actionWithTime{transfer, time.Now()})
	r.NoError(err)
	r.EqualValues(iotextypes.ReceiptStatus_Success, receipt.Status)

	// Node B rejects the block that carries it.
	err = bcB.ValidateBlock(blk)
	r.ErrorIs(err, action.ErrInvalidAct)
	r.ErrorContains(err, "self-stake bucket is bound")
	r.EqualValues(1, bcB.TipHeight())
}

// guardPair is two nodes on one genesis. The producer runs without the
// guard; the validator enforces it from height 1. The exit queue (Yap) starts
// at height 5, so blocks below it can still register a candidate without a
// BLS key.
type guardPair struct {
	r                   *require.Assertions
	ctx                 context.Context
	chainID             uint32
	producer, validator *e2etest
	nonces              map[int]uint64
}

func newGuardPair(t *testing.T) *guardPair {
	r := require.New(t)
	cfgA, cfgB := initCfg(r), initCfg(r)
	cfgA.Chain.CandidateTransferGuardHeight = 0
	cfgB.Chain.CandidateTransferGuardHeight = 1
	for _, c := range []*config.Config{&cfgA, &cfgB} {
		c.Genesis.VanuatuBlockHeight = 1
		c.Genesis.YapBlockHeight = 5
		c.Genesis.ExitAdmissionInterval = 1
		c.Genesis.DardanellesNumSubEpochs = 1
		testutil.NormalizeGenesisHeights(&c.Genesis.Blockchain)
		c.Network.Port = testutil.RandomPort()
		c.API.GRPCPort = testutil.RandomPort()
		c.API.HTTPPort = testutil.RandomPort()
		c.API.WebSocketPort = 0
	}
	r.Equal(cfgA.Genesis.Hash(), cfgB.Genesis.Hash())
	p := &guardPair{
		r:       r,
		ctx:     context.Background(),
		chainID: cfgA.Chain.ID,
		nonces:  map[int]uint64{},
	}
	p.producer = newE2ETest(t, cfgA)
	t.Cleanup(p.producer.teardown)
	p.validator = newE2ETest(t, cfgB)
	t.Cleanup(p.validator.teardown)
	registerEpochProtocols(r, p.producer)
	registerEpochProtocols(r, p.validator)
	return p
}

func (p *guardPair) nonce(id int) uint64 {
	n := p.nonces[id]
	p.nonces[id] = n + 1
	return n
}

// mint adds acts to node's pool in order and mints a block without
// committing it.
func (p *guardPair) mint(node *e2etest, acts ...*action.SealedEnvelope) *block.Block {
	bc, ap := node.cs.Blockchain(), node.cs.ActionPool()
	ctx, err := bc.Context(p.ctx)
	p.r.NoError(err)
	ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, protocol.BlockCtx{
		BlockHeight: bc.TipHeight() + 1,
	}))
	for _, act := range acts {
		p.r.NoError(ap.Add(ctx, act))
	}
	blk, err := bc.MintNewBlock(time.Now())
	p.r.NoError(err)
	return blk
}

// step mints acts on the producer, requires each to succeed, and commits the
// block on both nodes. The validator validates it first.
func (p *guardPair) step(acts ...*action.SealedEnvelope) {
	blk := p.mint(p.producer, acts...)
	for _, act := range acts {
		receipt := receiptOf(p.r, blk, act)
		p.r.NotNil(receipt)
		p.r.EqualValues(iotextypes.ReceiptStatus_Success, receipt.Status)
	}
	for _, node := range []*e2etest{p.producer, p.validator} {
		bc := node.cs.Blockchain()
		p.r.NoError(bc.ValidateBlock(blk))
		p.r.NoError(bc.CommitBlock(blk))
		node.cs.ActionPool().Reset()
	}
}

func receiptOf(r *require.Assertions, blk *block.Block, act *action.SealedEnvelope) *action.Receipt {
	h, err := act.Hash()
	r.NoError(err)
	for _, receipt := range blk.Receipts {
		if receipt.ActionHash == h {
			return receipt
		}
	}
	return nil
}

func actionIndex(r *require.Assertions, blk *block.Block, act *action.SealedEnvelope) int {
	h, err := act.Hash()
	r.NoError(err)
	for i, a := range blk.Actions {
		if ah, err := a.Hash(); err == nil && ah == h {
			return i
		}
	}
	r.FailNow("action not in block", "%x", h)
	return -1
}

// TestCandidateTransferGuardSameBlock checks that the guard judges a
// transfer against the state left by earlier actions in the same block, in
// both mint and block validation, and that it agrees with the handler.
func TestCandidateTransferGuardSameBlock(t *testing.T) {
	const (
		ownerID     = 1
		recipientID = 2
		stakerID    = 3
	)
	var (
		amount    = "1200000000000000000000000"
		gasLimit  = uint64(10000000)
		lowPrice  = big.NewInt(unit.Qev*2 + 1)
		highPrice = big.NewInt(unit.Qev * 4)
		recipient = identityset.Address(recipientID)
	)
	register := func(p *guardPair, id int, name string, price *big.Int) *action.SealedEnvelope {
		addr := identityset.Address(id).String()
		return mustNoErr(action.SignedCandidateRegister(p.nonce(id), name, addr, addr, addr,
			amount, 1, true, nil, gasLimit, price, identityset.PrivateKey(id), action.WithChainID(p.chainID)))
	}
	stakeFor := func(p *guardPair, id int, cand string) *action.SealedEnvelope {
		return mustNoErr(action.SignedCreateStake(p.nonce(id), cand, amount, 1, true, nil,
			gasLimit, lowPrice, identityset.PrivateKey(id), action.WithChainID(p.chainID)))
	}
	stake := func(p *guardPair, id int) *action.SealedEnvelope {
		return mustNoErr(action.SignedCreateStake(p.nonce(id), "cand1", amount, 1, true, nil,
			gasLimit, lowPrice, identityset.PrivateKey(id), action.WithChainID(p.chainID)))
	}
	endorse := func(p *guardPair, bucket uint64) *action.SealedEnvelope {
		return mustNoErr(action.SignedCandidateEndorsement(p.nonce(stakerID), bucket, action.CandidateEndorsementOpEndorse,
			gasLimit, lowPrice, identityset.PrivateKey(stakerID), action.WithChainID(p.chainID)))
	}
	activate := func(p *guardPair, bucket uint64) *action.SealedEnvelope {
		return mustNoErr(action.SignedCandidateActivate(p.nonce(ownerID), bucket,
			gasLimit, lowPrice, identityset.PrivateKey(ownerID), action.WithChainID(p.chainID)))
	}
	transfer := func(p *guardPair, to address.Address) *action.SealedEnvelope {
		return mustNoErr(action.SignedCandidateTransferOwnership(p.nonce(ownerID), to.String(), nil,
			gasLimit, lowPrice, identityset.PrivateKey(ownerID), action.WithChainID(p.chainID)))
	}
	// cand1 is self-staked with bucket 0 (its owner's) and bucket 1 is the
	// staker's, endorsed for cand1.
	withEndorsedBucket := func(p *guardPair) {
		p.step(register(p, ownerID, "cand1", lowPrice))
		p.step(stake(p, stakerID))
		p.step(endorse(p, 1))
	}
	// requireRefused checks both sides of a transfer that earlier actions in
	// the same block made subject to the guard: the validator, which admitted
	// it against the committed state, leaves it out of its own block, and it
	// rejects the producer's block that carries it.
	requireRefused := func(p *guardPair, first, xfer *action.SealedEnvelope) {
		blk := p.mint(p.producer, first, xfer)
		for _, act := range []*action.SealedEnvelope{first, xfer} {
			receipt := receiptOf(p.r, blk, act)
			p.r.NotNil(receipt)
			p.r.EqualValues(iotextypes.ReceiptStatus_Success, receipt.Status)
		}
		err := p.validator.cs.Blockchain().ValidateBlock(blk)
		p.r.ErrorIs(err, action.ErrInvalidAct)
		p.r.ErrorContains(err, "candidate ownership transfer is not allowed")

		own := p.mint(p.validator, first, xfer)
		receipt := receiptOf(p.r, own, first)
		p.r.NotNil(receipt)
		p.r.EqualValues(iotextypes.ReceiptStatus_Success, receipt.Status)
		p.r.Nil(receiptOf(p.r, own, xfer))
	}
	// requireAccepted checks that the validator accepts the producer's block
	// when earlier actions in it took the transfer out of the guard's scope.
	requireAccepted := func(p *guardPair, first, xfer *action.SealedEnvelope, xferStatus iotextypes.ReceiptStatus) *block.Block {
		blk := p.mint(p.producer, first, xfer)
		p.r.Less(actionIndex(p.r, blk, first), actionIndex(p.r, blk, xfer))
		receipt := receiptOf(p.r, blk, first)
		p.r.NotNil(receipt)
		p.r.EqualValues(iotextypes.ReceiptStatus_Success, receipt.Status)
		receipt = receiptOf(p.r, blk, xfer)
		p.r.NotNil(receipt)
		p.r.EqualValues(xferStatus, receipt.Status)
		p.r.NoError(p.validator.cs.Blockchain().ValidateBlock(blk))
		return blk
	}
	requireRefusedAtAdmission := func(p *guardPair, xfer *action.SealedEnvelope) {
		bc := p.validator.cs.Blockchain()
		ctx, err := bc.Context(p.ctx)
		p.r.NoError(err)
		ctx = protocol.WithFeatureCtx(protocol.WithBlockCtx(ctx, protocol.BlockCtx{
			BlockHeight: bc.TipHeight() + 1,
		}))
		p.r.ErrorIs(p.validator.cs.ActionPool().Add(ctx, xfer), action.ErrInvalidAct)
	}

	t.Run("exit requested earlier in the block", func(t *testing.T) {
		p := newGuardPair(t)
		withEndorsedBucket(p)
		p.step(activate(p, 1))
		p.r.GreaterOrEqual(p.validator.cs.Blockchain().TipHeight()+1, p.validator.cfg.Genesis.YapBlockHeight)
		exit := mustNoErr(action.SignedCandidateDeactivate(p.nonce(ownerID), action.CandidateDeactivateOpRequest,
			gasLimit, lowPrice, identityset.PrivateKey(ownerID), action.WithChainID(p.chainID)))
		requireRefused(p, exit, transfer(p, recipient))
	})
	t.Run("own bucket bound earlier in the block", func(t *testing.T) {
		p := newGuardPair(t)
		withEndorsedBucket(p)
		p.step(activate(p, 1))
		p.step(stake(p, ownerID)) // bucket 2, the owner's
		requireRefused(p, activate(p, 2), transfer(p, recipient))
	})
	t.Run("endorsed bucket bound earlier in the block", func(t *testing.T) {
		p := newGuardPair(t)
		withEndorsedBucket(p)
		bind, xfer := activate(p, 1), transfer(p, recipient)
		requireRefusedAtAdmission(p, xfer)
		requireAccepted(p, bind, xfer, iotextypes.ReceiptStatus_Success)
	})
	t.Run("recipient becomes an owner earlier in the block", func(t *testing.T) {
		p := newGuardPair(t)
		p.step(register(p, ownerID, "cand1", lowPrice))
		reg, xfer := register(p, recipientID, "cand2", highPrice), transfer(p, recipient)
		requireRefusedAtAdmission(p, xfer)
		requireAccepted(p, reg, xfer, iotextypes.ReceiptStatus_ErrCandidateAlreadyExist)
	})
	// The recipient owns cand2 while cand2 keeps its identifier, so only the
	// guard's lookup by owner sees the collision. Mint holds a candidate
	// action back after an owner change in the same block, so the hand-over
	// goes in the block before.
	t.Run("recipient owns a candidate with another identifier", func(t *testing.T) {
		const otherID = 4
		p := newGuardPair(t)
		p.step(register(p, ownerID, "cand1", lowPrice))
		p.step(register(p, otherID, "cand2", lowPrice))
		p.step(stakeFor(p, stakerID, "cand2")) // bucket 2, endorsed for cand2
		p.step(endorse(p, 2))
		p.step(mustNoErr(action.SignedCandidateActivate(p.nonce(otherID), 2,
			gasLimit, lowPrice, identityset.PrivateKey(otherID), action.WithChainID(p.chainID))))
		p.step(mustNoErr(action.SignedCandidateTransferOwnership(p.nonce(otherID), recipient.String(), nil,
			gasLimit, lowPrice, identityset.PrivateKey(otherID), action.WithChainID(p.chainID))))
		xfer := transfer(p, recipient)
		for _, node := range []*e2etest{p.validator, p.producer} {
			blk := p.mint(node, xfer)
			receipt := receiptOf(p.r, blk, xfer)
			p.r.NotNil(receipt)
			p.r.EqualValues(iotextypes.ReceiptStatus_ErrCandidateAlreadyExist, receipt.Status)
			p.r.NoError(p.validator.cs.Blockchain().ValidateBlock(blk))
		}
	})
	t.Run("recipient becomes a contract earlier in the block", func(t *testing.T) {
		p := newGuardPair(t)
		p.step(register(p, ownerID, "cand1", lowPrice))
		// init code that deploys a one-byte runtime (STOP)
		initCode := []byte{0x60, 0x01, 0x60, 0x0c, 0x60, 0x00, 0x39, 0x60, 0x01, 0x60, 0x00, 0xf3, 0x00}
		nonce := p.nonce(stakerID)
		contract, err := address.FromBytes(crypto.CreateAddress(common.BytesToAddress(identityset.Address(stakerID).Bytes()), nonce).Bytes())
		p.r.NoError(err)
		deploy := mustNoErr(action.SignedExecution(action.EmptyAddress, identityset.PrivateKey(stakerID), nonce,
			big.NewInt(0), gasLimit, highPrice, initCode, action.WithChainID(p.chainID)))
		xfer := transfer(p, contract)
		requireRefusedAtAdmission(p, xfer)
		blk := requireAccepted(p, deploy, xfer, iotextypes.ReceiptStatus_ErrUnknown)
		p.r.Equal(contract.String(), receiptOf(p.r, blk, deploy).ContractAddress)
	})
}

// TestCandidateTransferGuardStartupLog checks that the node logs the guard
// height the staking protocol actually uses, including when a build option
// overrides the config.
func TestCandidateTransferGuardStartupLog(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cfg    uint64
		opts   []chainservice.BuildOption
		msg    string
		height uint64
	}{
		{"off", 0, nil, "Candidate transfer guard is off.", 0},
		{"from config", 7, nil, "Candidate transfer guard is on.", 7},
		{"option overrides config", 0, []chainservice.BuildOption{
			chainservice.WithStakingOptions(staking.WithCandidateTransferGuardHeight(3)),
		}, "Candidate transfer guard is on.", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			core, logs := observer.New(zapcore.InfoLevel)
			defer zap.ReplaceGlobals(zap.New(core))()
			cfg := initCfg(r)
			cfg.Chain.CandidateTransferGuardHeight = tc.cfg
			cfg.Network.Port = testutil.RandomPort()
			cfg.API.GRPCPort = testutil.RandomPort()
			cfg.API.HTTPPort = testutil.RandomPort()
			cfg.API.WebSocketPort = 0
			node := newE2ETest(t, cfg, tc.opts...)
			defer node.teardown()
			entries := logs.FilterMessageSnippet("Candidate transfer guard").All()
			r.Len(entries, 1)
			r.Equal(tc.msg, entries[0].Message)
			if tc.height == 0 {
				r.Empty(entries[0].Context)
			} else {
				r.Equal(tc.height, entries[0].ContextMap()["height"])
			}
		})
	}
}

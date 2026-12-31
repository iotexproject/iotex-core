// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func makeSponsoredFrameTx(
	t *testing.T,
	sender common.Address,
	payer common.Address,
	nonce uint64,
	payerVerifyGas uint64,
	tipGwei int64,
	payerData []byte,
) *action.SealedEnvelope {
	t.Helper()
	tip := new(big.Int).Mul(big.NewInt(tipGwei), big.NewInt(1_000_000_000))
	gasPrice := new(big.Int).Add(big.NewInt(action.InitialBaseFee*4), tip)
	maxFee := new(big.Int).Mul(gasPrice, new(big.Int).SetUint64(payerVerifyGas+120_000))
	pCopy := payer
	ftx := types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   nonce,
		Sender:  sender,
		Fees: types.Fees{
			MaxFee:               uint256.MustFromBig(maxFee),
			MaxPriorityFeePerGas: uint256.MustFromBig(tip),
		},
		Frames: []types.Frame{
			{
				Mode:      types.ModeVerify,
				Flags:     types.ApproveExecution,
				GasLimits: types.Limits{Execution: 40_000},
				Value:     new(uint256.Int),
			},
			{
				Mode:      types.ModeVerify,
				Target:    &pCopy,
				Flags:     types.ApprovePayment,
				GasLimits: types.Limits{Execution: payerVerifyGas},
				Value:     new(uint256.Int),
				Data:      payerData,
			},
		},
	})
	selp, err := action.NewFrameTxSealedEnvelope(1, 4689, ftx)
	require.NoError(t, err)
	return selp
}

// round7ReplayActPool wraps a real actpool.ActPool and simulates a parent-state
// replay that attributes the failure back to the sender (blamePayer=false) while
// reporting replayGas consumed during parent-state replay.
type round7ReplayActPool struct {
	actpool.ActPool
	replayGas    uint64
	failureCalls int
}

func (p *round7ReplayActPool) FrameTxPayer(act *action.SealedEnvelope) address.Address {
	if p2, ok := p.ActPool.(interface {
		FrameTxPayer(*action.SealedEnvelope) address.Address
	}); ok {
		return p2.FrameTxPayer(act)
	}
	return nil
}

func (p *round7ReplayActPool) ReportFrameTxMintFailureWithCauseAndGas(
	act *action.SealedEnvelope,
	height uint64,
	cause error,
	skippedSlot bool,
) (bool, uint64) {
	p.failureCalls++
	p.ActPool.DeleteAction(act.SenderAddress())
	// Parent-state replay passes -> blamePayer=false (sender blamed), but replay consumed p.replayGas.
	return false, p.replayGas
}

// TestRound7_P1_2_FirstPassBudgetReplayGasAndAlwaysSkipFailingPayer verifies:
//  1. Pass-1 failed-prefix actual-gas budget is capped at 4,000,000 gas
//     (_maxBlockFirstPassFailedPrefixGas), counting parent-state replay gas too.
//  2. Once the Pass-1 budget is exhausted, remaining Pass-1 FrameTxs are
//     deferred to the late pass after ordinary transactions, while both
//     established and first-time honest senders still get included in the late pass.
//  3. A failing third-party payer is ALWAYS added to skippedFramePayers for the
//     remainder of the current block, even when parent-state replay attributes
//     strikes/cooldown to the sender (blamePayer == false).
//  4. consensusBlockInterval uses post-Wake 2.5s (not legacy 10s genesis.BlockInterval).
func TestRound7_P1_2_FirstPassBudgetReplayGasAndAlwaysSkipFailingPayer(t *testing.T) {
	r := require.New(t)
	r.Equal(uint64(4_000_000), _maxBlockFirstPassFailedPrefixGas)

	// 4. Verify consensusBlockInterval post-Wake vs pre-Dardanelles.
	gTest := genesis.TestDefault()
	gTest.BlockInterval = 10 * time.Second
	gTest.DardanellesBlockHeight = 100
	gTest.WakeBlockHeight = 200
	r.Equal(10*time.Second, consensusBlockInterval(gTest, 50))
	r.Equal(5*time.Second, consensusBlockInterval(gTest, 150))
	r.Equal(2500*time.Millisecond, consensusBlockInterval(gTest, 250))

	rich := new(big.Int).Mul(big.NewInt(1_000), big.NewInt(1e18))

	// gasBurnRevertCode burns ~88.4k actual gas within the 100k VERIFY cap when calldata != empty, then REVERTs;
	// approves immediately when calldata == empty.
	gasBurnRevertCode := []byte{
		byte(vm.CALLDATASIZE),
		byte(vm.ISZERO),
		byte(vm.PUSH1), 0x16,
		byte(vm.JUMPI),
		byte(vm.PUSH2), 0x0d, 0x48, // 3,400 * 26 ~= 88.4k actual gas
		byte(vm.JUMPDEST),
		byte(vm.PUSH1), 0x01,
		byte(vm.SWAP1),
		byte(vm.SUB),
		byte(vm.DUP1),
		byte(vm.PUSH1), 0x08,
		byte(vm.JUMPI),
		byte(vm.POP),
		byte(vm.PUSH0),
		byte(vm.PUSH0),
		byte(vm.REVERT),
		byte(vm.STOP),
		byte(vm.JUMPDEST),
		byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment),
		byte(vm.PUSH0),
		byte(vm.PUSH0),
		byte(vm.APPROVE),
	}

	approveExecOnly := []byte{
		byte(vm.PUSH1), byte(types.ApproveExecution),
		byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE),
	}
	// Paymaster that reverts when calldata != empty (burning ~26k gas inside a 50k payer VERIFY frame),
	// approves payment when empty.
	paymasterBurnOrApprove := append([]byte(nil), gasBurnRevertCode...)
	paymasterBurnOrApprove[5] = 0x03
	paymasterBurnOrApprove[6] = 0xe8 // 1,000 * 26 ~= 26k actual gas
	paymasterBurnOrApprove[23] = byte(types.ApprovePayment)

	establishedHonest := common.HexToAddress("0x000000000000000000000000000000000000d101")
	unprovenHonest := common.HexToAddress("0x000000000000000000000000000000000000d102")
	ordinarySender := common.BytesToAddress(identityset.Address(4).Bytes())
	const numBurns = 8
	burns := make([]common.Address, numBurns)
	pmSender1 := common.HexToAddress("0x000000000000000000000000000000000000d301")
	pmSender2 := common.HexToAddress("0x000000000000000000000000000000000000d302")
	failingPM := common.HexToAddress("0x000000000000000000000000000000000000d401")

	accounts := map[common.Address]struct {
		code []byte
		bal  *big.Int
	}{
		establishedHonest: {code: toggleApproveCode(byte(types.ApproveExecutionAndPayment)), bal: rich},
		unprovenHonest:    {code: toggleApproveCode(byte(types.ApproveExecutionAndPayment)), bal: rich},
		ordinarySender:    {bal: rich},
		pmSender1:         {code: approveExecOnly, bal: rich},
		pmSender2:         {code: approveExecOnly, bal: rich},
		failingPM:         {code: paymasterBurnOrApprove, bal: rich},
	}
	for i := 0; i < numBurns; i++ {
		addr := common.HexToAddress("0x000000000000000000000000000000000000d200")
		addr[19] = byte(i + 1)
		burns[i] = addr
		accounts[addr] = struct {
			code []byte
			bal  *big.Int
		}{code: gasBurnRevertCode, bal: rich}
	}

	h := newRound5MintHarness(t, 20_000_000, accounts)
	ctx := context.Background()

	// Scenario A: First-pass 4M actual-gas budget (including replay gas!) defers remaining
	// Pass-1 FrameTxs behind ordinary transactions, and the late pass still includes both
	// established and first-time honest senders.
	//   1. establishedHonest nonce 1 (tip 20,000 Gwei) -> SUCCEEDS in Pass 1
	//   2. burn0..burn7 (tips 10,000..9,993 Gwei) -> each fails burning ~88.5k + 450k replayGas = ~538.5k
	//      Total: 8 * ~538.5k = ~4.31M (>= 4M cap!), whereas without replay gas 8 * ~88.5k = ~708k << 4M!
	//   3. unprovenHonest nonce 1 (tip 500 Gwei) -> DEFERRED out of Pass 1 into late pass!
	//   4. establishedHonest nonce 2 (tip 400 Gwei) -> DEFERRED out of Pass 1 into late pass!
	//   5. ordinaryTransfer (lowest gas price) -> runs in Pass 1 BEFORE both deferred FrameTxs!
	est1 := makeDeclaredGasFrameTx(t, establishedHonest, 1, 60_000, 20_000, nil)
	est2 := makeDeclaredGasFrameTx(t, establishedHonest, 2, 60_000, 400, nil)
	unp1 := makeDeclaredGasFrameTx(t, unprovenHonest, 1, 60_000, 500, nil)
	r.NoError(h.ap.Add(ctx, est1))
	r.NoError(h.ap.Add(ctx, est2))
	for i, burner := range burns {
		r.NoError(h.ap.Add(ctx, makeDeclaredGasFrameTx(t, burner, 1, 100_000, int64(10_000-i), []byte{0x01})))
	}
	r.NoError(h.ap.Add(ctx, unp1))
	ordNonce, err := h.ap.GetPendingNonce(identityset.Address(4).String())
	r.NoError(err)
	ordEnv := (&action.EnvelopeBuilder{}).SetChainID(1).SetNonce(ordNonce).SetGasLimit(10_000).
		SetGasPrice(big.NewInt(2 * action.InitialBaseFee)).
		SetAction(action.NewTransfer(big.NewInt(1), identityset.Address(5).String(), nil)).Build()
	ordinaryTransfer, err := action.Sign(ordEnv, identityset.PrivateKey(4))
	r.NoError(err)
	r.NoError(h.ap.Add(ctx, ordinaryTransfer))

	// Mint using wrapper that reports 450k replayGas on each failure (so 8 * 538.5k > 4M,
	// whereas without replay gas 8 * 88.5k = 708k < 4M — proving replay gas is counted!).
	nextHeight := h.tip.Height + 1
	nextTS := h.tip.Timestamp.Add(5 * time.Second)
	baseFee := protocol.CalcBaseFee(h.cfg.Genesis.Blockchain, &h.tip)
	mintCtx := protocol.WithRegistry(
		protocol.WithFeatureWithHeightCtx(
			protocol.WithFeatureCtx(
				protocol.WithBlockCtx(
					protocol.WithBlockchainCtx(
						genesis.WithGenesisContext(ctx, h.cfg.Genesis),
						protocol.BlockchainCtx{
							ChainID:      1,
							EvmNetworkID: 4689,
							Tip:          h.tip,
							GetBlockHash: func(uint64) (hash.Hash256, error) { return h.tip.Hash, nil },
							GetBlockTime: func(uint64) (time.Time, error) { return nextTS, nil },
						},
					),
					protocol.BlockCtx{
						BlockHeight:    nextHeight,
						BlockTimeStamp: nextTS,
						Producer:       identityset.Address(h.producer),
						GasLimit:       h.cfg.Genesis.BlockGasLimitByHeight(nextHeight),
						BaseFee:        baseFee,
					},
				),
			),
		),
		h.sf.(*stateDB).registry,
	)

	replayAP := &round7ReplayActPool{ActPool: h.ap, replayGas: 450_000}
	blk2, err := h.sf.Mint(mintCtx, replayAP, identityset.PrivateKey(h.producer))
	r.NoError(err)
	r.NoError(h.sf.Validate(mintCtx, blk2))
	r.Equal(numBurns, replayAP.failureCalls, "all 8 burn senders must execute and fail to cross the 4M Pass-1 budget")

	est1Hash, err := est1.Hash()
	r.NoError(err)
	est2Hash, err := est2.Hash()
	r.NoError(err)
	unp1Hash, err := unp1.Hash()
	r.NoError(err)
	ordHash, err := ordinaryTransfer.Hash()
	r.NoError(err)

	estIo, _ := address.FromBytes(establishedHonest.Bytes())
	unpIo, _ := address.FromBytes(unprovenHonest.Bytes())
	counts := make(map[string]int)
	pos := make(map[hash.Hash256]int)
	for i, a := range blk2.Actions {
		hAct, herr := a.Hash()
		r.NoError(herr)
		pos[hAct] = i
		if a.TxType() == action.FrameTxType {
			counts[a.SenderAddress().String()]++
		}
	}
	r.Equal(2, counts[estIo.String()], "established honest entity must include both nonces")
	r.Equal(1, counts[unpIo.String()], "first-time honest sender must still be included in the late pass")
	r.Contains(pos, ordHash, "ordinary transfer must be included")
	r.Less(pos[est1Hash], pos[ordHash], "Pass-1 FrameTx before budget exhaustion runs before ordinary transfer")
	r.Less(pos[ordHash], pos[unp1Hash], "higher-fee FrameTx after Pass-1 budget exhaustion (including replay gas) must defer behind ordinary transfer")
	r.Less(pos[ordHash], pos[est2Hash], "established sender's remaining FrameTx after Pass-1 budget exhaustion must also defer behind ordinary transfer")

	// Commit blk2 so we can test Scenario B cleanly on block 3.
	r.NoError(h.sf.PutBlock(mintCtx, blk2))
	r.NoError(h.ap.ReceiveBlock(blk2))
	h.tip = protocol.TipInfo{
		Height:    blk2.Height(),
		Hash:      blk2.HashBlock(),
		Timestamp: blk2.Timestamp(),
		GasUsed:   blk2.GasUsed(),
		BaseFee:   blk2.BaseFee(),
	}

	// Scenario B: Always skip a failing payer for the remainder of the current block,
	// even when parent-state replay returns blamePayer=false!
	//   - pmSender1 (tip 10,000 Gwei) uses failingPM (40k sender + 50k payer = 90k <= 100k cap) with reverting calldata ->
	//     fails in payer VERIFY frame; replayAP3 returns blamePayer=false!
	//   - pmSender2 (tip 10 Gwei) uses failingPM (90k <= 100k cap) with VALID (empty) calldata -> MUST STILL BE SKIPPED
	//     for the remainder of this block because failingPM was added to skippedFramePayers!
	r.NoError(h.ap.Add(ctx, makeSponsoredFrameTx(t, pmSender1, failingPM, 1, 50_000, 10_000, []byte{0x01})))
	r.NoError(h.ap.Add(ctx, makeSponsoredFrameTx(t, pmSender2, failingPM, 1, 50_000, 10, nil)))

	nextHeight3 := h.tip.Height + 1
	nextTS3 := h.tip.Timestamp.Add(5 * time.Second)
	baseFee3 := protocol.CalcBaseFee(h.cfg.Genesis.Blockchain, &h.tip)
	mintCtx3 := protocol.WithRegistry(
		protocol.WithFeatureWithHeightCtx(
			protocol.WithFeatureCtx(
				protocol.WithBlockCtx(
					protocol.WithBlockchainCtx(
						genesis.WithGenesisContext(ctx, h.cfg.Genesis),
						protocol.BlockchainCtx{
							ChainID:      1,
							EvmNetworkID: 4689,
							Tip:          h.tip,
							GetBlockHash: func(uint64) (hash.Hash256, error) { return h.tip.Hash, nil },
							GetBlockTime: func(uint64) (time.Time, error) { return nextTS3, nil },
						},
					),
					protocol.BlockCtx{
						BlockHeight:    nextHeight3,
						BlockTimeStamp: nextTS3,
						Producer:       identityset.Address(h.producer),
						GasLimit:       h.cfg.Genesis.BlockGasLimitByHeight(nextHeight3),
						BaseFee:        baseFee3,
					},
				),
			),
		),
		h.sf.(*stateDB).registry,
	)

	replayAP3 := &round7ReplayActPool{ActPool: h.ap, replayGas: 100_000}
	blk3, err := h.sf.Mint(mintCtx3, replayAP3, identityset.PrivateKey(h.producer))
	r.NoError(err)
	r.NoError(h.sf.Validate(mintCtx3, blk3))
	r.Equal(1, replayAP3.failureCalls, "pmSender1 must execute and fail in payer VERIFY")

	pmS2Io, _ := address.FromBytes(pmSender2.Bytes())
	blk3Counts := make(map[string]int)
	for _, a := range blk3.Actions {
		if a.TxType() == action.FrameTxType {
			blk3Counts[a.SenderAddress().String()]++
		}
	}
	r.Equal(0, blk3Counts[pmS2Io.String()], "failing payer must ALWAYS be skipped for rest of block even when replay attributes strikes to sender")
}

// round7CountReplayActPool wraps actpool.ActPool and counts how many failing
// FrameTxs actually executed and triggered failure reporting.
type round7CountReplayActPool struct {
	actpool.ActPool
	replayGas    uint64
	failureCalls int
}

func (p *round7CountReplayActPool) FrameTxPayer(act *action.SealedEnvelope) address.Address {
	if p2, ok := p.ActPool.(interface {
		FrameTxPayer(*action.SealedEnvelope) address.Address
	}); ok {
		return p2.FrameTxPayer(act)
	}
	return nil
}

func (p *round7CountReplayActPool) ReportFrameTxMintFailureWithCauseAndGas(
	act *action.SealedEnvelope,
	height uint64,
	cause error,
	skippedSlot bool,
) (bool, uint64) {
	p.failureCalls++
	p.ActPool.DeleteAction(act.SenderAddress())
	return false, p.replayGas
}

// TestRound7_EstablishedSenderOnlyAndPayerSkipAfterBudget verifies that:
//  1. A payer having a prior successful FrameTx inclusion in the current block
//     does NOT exempt arbitrary new senders sponsored by that payer once the
//     4M Pass-1 failed-prefix gas budget is reached.
//  2. With 4 payers each succeeding 1 tx and then each sponsoring 15 failing
//     senders (60 failing txs total), execution stops once the 4M budget is
//     reached rather than executing all 60 failing txs.
func TestRound7_EstablishedSenderOnlyAndPayerSkipAfterBudget(t *testing.T) {
	r := require.New(t)
	rich := new(big.Int).Mul(big.NewInt(1_000), big.NewInt(1e18))

	// Sender contract that burns ~72.8k actual gas within an 80k sender VERIFY frame when calldata != empty, then REVERTs;
	// approves execution when calldata == empty.
	senderBurnOrApproveExec := []byte{
		byte(vm.CALLDATASIZE),
		byte(vm.ISZERO),
		byte(vm.PUSH1), 0x16,
		byte(vm.JUMPI),
		byte(vm.PUSH2), 0x0a, 0xf0, // 2,800 * 26 ~= 72.8k actual gas
		byte(vm.JUMPDEST),
		byte(vm.PUSH1), 0x01,
		byte(vm.SWAP1),
		byte(vm.SUB),
		byte(vm.DUP1),
		byte(vm.PUSH1), 0x08,
		byte(vm.JUMPI),
		byte(vm.POP),
		byte(vm.PUSH0),
		byte(vm.PUSH0),
		byte(vm.REVERT),
		byte(vm.STOP),
		byte(vm.JUMPDEST),
		byte(vm.PUSH1), byte(types.ApproveExecution),
		byte(vm.PUSH0),
		byte(vm.PUSH0),
		byte(vm.APPROVE),
	}
	approvePayOnly := []byte{
		byte(vm.PUSH1), byte(types.ApprovePayment),
		byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE),
	}

	const (
		numPayers         = 4
		failSendersPerPay = 15
	)
	accounts := make(map[common.Address]struct {
		code []byte
		bal  *big.Int
	})
	payers := make([]common.Address, numPayers)
	initSenders := make([]common.Address, numPayers)
	failSenders := make([][]common.Address, numPayers)

	for p := 0; p < numPayers; p++ {
		payers[p] = common.HexToAddress("0x000000000000000000000000000000000000e100")
		payers[p][19] = byte(p + 1)
		accounts[payers[p]] = struct {
			code []byte
			bal  *big.Int
		}{code: approvePayOnly, bal: rich}

		initSenders[p] = common.HexToAddress("0x000000000000000000000000000000000000e200")
		initSenders[p][19] = byte(p + 1)
		accounts[initSenders[p]] = struct {
			code []byte
			bal  *big.Int
		}{code: senderBurnOrApproveExec, bal: rich}

		failSenders[p] = make([]common.Address, failSendersPerPay)
		for s := 0; s < failSendersPerPay; s++ {
			addr := common.HexToAddress("0x000000000000000000000000000000000000e300")
			addr[18] = byte(0xe3 + p)
			addr[19] = byte(s + 1)
			failSenders[p][s] = addr
			accounts[addr] = struct {
				code []byte
				bal  *big.Int
			}{code: senderBurnOrApproveExec, bal: rich}
		}
	}

	h := newRound5MintHarness(t, 25_000_000, accounts)
	ctx := context.Background()

	makeSenderFailSponsoredTx := func(sender, payer common.Address, nonce uint64, senderVerifyGas uint64, tipGwei int64, senderData []byte) *action.SealedEnvelope {
		tip := new(big.Int).Mul(big.NewInt(tipGwei), big.NewInt(1_000_000_000))
		gasPrice := new(big.Int).Add(big.NewInt(action.InitialBaseFee*4), tip)
		maxFee := new(big.Int).Mul(gasPrice, new(big.Int).SetUint64(senderVerifyGas+120_000))
		pCopy := payer
		ftx := types.NewTx(&types.FrameTx{
			ChainID: uint256.NewInt(4689),
			Nonce:   nonce,
			Sender:  sender,
			Fees: types.Fees{
				MaxFee:               uint256.MustFromBig(maxFee),
				MaxPriorityFeePerGas: uint256.MustFromBig(tip),
			},
			Frames: []types.Frame{
				{
					Mode:      types.ModeVerify,
					Flags:     types.ApproveExecution,
					GasLimits: types.Limits{Execution: senderVerifyGas},
					Value:     new(uint256.Int),
					Data:      senderData,
				},
				{
					Mode:      types.ModeVerify,
					Target:    &pCopy,
					Flags:     types.ApprovePayment,
					GasLimits: types.Limits{Execution: 20_000},
					Value:     new(uint256.Int),
				},
			},
		})
		selp, err := action.NewFrameTxSealedEnvelope(1, 4689, ftx)
		r.NoError(err)
		return selp
	}

	// Each of the 4 payers first succeeds 1 sponsored tx at highest tip (45k + 20k = 65k <= 100k VERIFY cap).
	for p := 0; p < numPayers; p++ {
		r.NoError(h.ap.Add(ctx, makeSenderFailSponsoredTx(initSenders[p], payers[p], 1, 45_000, 50_000-int64(p), nil)))
	}
	// Then each payer sponsors 15 failing senders (60 failing txs total; 80k + 20k = 100k VERIFY cap).
	for p := 0; p < numPayers; p++ {
		for s := 0; s < failSendersPerPay; s++ {
			tip := int64(10_000 - p*100 - s)
			r.NoError(h.ap.Add(ctx, makeSenderFailSponsoredTx(failSenders[p][s], payers[p], 1, 80_000, tip, []byte{0x01})))
		}
	}

	nextHeight := h.tip.Height + 1
	nextTS := h.tip.Timestamp.Add(5 * time.Second)
	baseFee := protocol.CalcBaseFee(h.cfg.Genesis.Blockchain, &h.tip)
	mintCtx := protocol.WithRegistry(
		protocol.WithFeatureWithHeightCtx(
			protocol.WithFeatureCtx(
				protocol.WithBlockCtx(
					protocol.WithBlockchainCtx(
						genesis.WithGenesisContext(ctx, h.cfg.Genesis),
						protocol.BlockchainCtx{
							ChainID:      1,
							EvmNetworkID: 4689,
							Tip:          h.tip,
							GetBlockHash: func(uint64) (hash.Hash256, error) { return h.tip.Hash, nil },
							GetBlockTime: func(uint64) (time.Time, error) { return nextTS, nil },
						},
					),
					protocol.BlockCtx{
						BlockHeight:    nextHeight,
						BlockTimeStamp: nextTS,
						Producer:       identityset.Address(h.producer),
						GasLimit:       h.cfg.Genesis.BlockGasLimitByHeight(nextHeight),
						BaseFee:        baseFee,
					},
				),
			),
		),
		h.sf.(*stateDB).registry,
	)

	countingAP := &round7CountReplayActPool{ActPool: h.ap, replayGas: 600_000}
	blk, err := h.sf.Mint(mintCtx, countingAP, identityset.PrivateKey(h.producer))
	r.NoError(err)
	r.NoError(h.sf.Validate(mintCtx, blk))

	// All 4 initial valid sponsored txs succeed.
	frameIncluded := 0
	for _, a := range blk.Actions {
		if a.TxType() == action.FrameTxType {
			frameIncluded++
		}
	}
	r.Equal(numPayers, frameIncluded, "all 4 initial valid sponsored txs must be included")
	// Execution stops once the 4M Pass-1 failed-prefix gas budget is reached (~6 failing txs at ~673k each)
	// and each remaining payer fails at most once in the late pass before skippedFramePayers skips the rest,
	// NOT executing all 60 failing txs across the 4 payers!
	r.LessOrEqual(countingAP.failureCalls, 10, "prior payer success must NOT exempt new failing senders from the 4M failed-prefix gas budget and payer skip")
	r.GreaterOrEqual(countingAP.failureCalls, 6, "sanity check: at least 6 failing txs (~673k each) needed to reach 4M budget")
}

// Preserve the baseline test declarations after the interval helper moved.
var consensusBlockInterval = evm.DefaultFrameTxAdmissionBlockInterval

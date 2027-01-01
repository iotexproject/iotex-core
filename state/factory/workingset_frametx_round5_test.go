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
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/actpool"
	"github.com/iotexproject/iotex-core/v2/blockchain"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

type passThroughFrameEvaluator struct{}

func (e passThroughFrameEvaluator) Validate(context.Context, *action.SealedEnvelope) error {
	return nil
}

func (e passThroughFrameEvaluator) EvaluateFrameTx(_ context.Context, selp *action.SealedEnvelope) (address.Address, *big.Int, error) {
	ethTx, err := selp.ToEthTx()
	if err != nil {
		return nil, nil, err
	}
	ftx, _ := ethTx.FrameTxData()
	payer := ftx.Sender
	for i := range ftx.Frames {
		if ftx.Frames[i].Flags&types.ApprovePayment != 0 {
			payer = ftx.Frames[i].ResolvedTarget(ftx.Sender)
			break
		}
	}
	pAddr, err := address.FromBytes(payer.Bytes())
	if err != nil {
		return nil, nil, err
	}
	return pAddr, ftx.Fees.MaxFee.ToBig(), nil
}

type round5MintHarness struct {
	t        *testing.T
	r        *require.Assertions
	cfg      Config
	sf       Factory
	ap       actpool.ActPool
	tip      protocol.TipInfo
	producer int
}

func newRound5MintHarness(t *testing.T, blockGasLimit uint64, accounts map[common.Address]struct {
	code []byte
	bal  *big.Int
}) *round5MintHarness {
	t.Helper()
	r := require.New(t)
	cfg := Config{
		Chain:   blockchain.DefaultConfig,
		Genesis: genesis.TestDefault(),
	}
	cfg.Chain.EVMNetworkID = 4689
	cfg.Genesis.AtlanticBlockHeight = 1
	testutil.NormalizeGenesisHeights(&cfg.Genesis.Blockchain)
	if blockGasLimit > 0 {
		cfg.Genesis.BlockGasLimit = blockGasLimit
		cfg.Genesis.WakeBlockGasLimit = blockGasLimit
	}

	sf := newGasFeeFactory(t, cfg)
	sdb := sf.(*stateDB)

	// Commit block 1 seeding all test accounts and contract bytecodes.
	ts1 := time.Unix(cfg.Genesis.Timestamp+5, 0)
	ctx1 := protocol.WithRegistry(
		protocol.WithFeatureWithHeightCtx(
			protocol.WithFeatureCtx(
				protocol.WithBlockCtx(
					protocol.WithBlockchainCtx(
						genesis.WithGenesisContext(context.Background(), cfg.Genesis),
						protocol.BlockchainCtx{
							ChainID:      1,
							EvmNetworkID: 4689,
							GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
							GetBlockTime: func(uint64) (time.Time, error) { return ts1, nil },
						},
					),
					protocol.BlockCtx{
						BlockHeight:    1,
						BlockTimeStamp: ts1,
						Producer:       identityset.Address(27),
						GasLimit:       cfg.Genesis.BlockGasLimitByHeight(1),
						BaseFee:        big.NewInt(action.InitialBaseFee),
					},
				),
			),
		),
		sdb.registry,
	)
	ctx1 = protocol.WithActionCtx(ctx1, protocol.ActionCtx{
		Caller:     identityset.Address(27),
		ActionHash: hash.Hash256{0x01},
	})
	ctx1 = evm.WithHelperCtx(ctx1, evm.HelperContext{
		GetBlockHash: func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
	})

	ws, err := sdb.newWorkingSet(ctx1, 1)
	r.NoError(err)
	for _, p := range sdb.registry.All() {
		if pp, ok := p.(protocol.PreStatesCreator); ok {
			r.NoError(pp.CreatePreStates(ctx1, ws))
		}
	}
	for ethAddr, spec := range accounts {
		ioAddr, cerr := address.FromBytes(ethAddr.Bytes())
		r.NoError(cerr)
		acc, cerr := accountutil.LoadOrCreateAccount(ws, ioAddr)
		r.NoError(cerr)
		if spec.bal != nil && spec.bal.Sign() > 0 {
			r.NoError(acc.AddBalance(spec.bal))
		}
		r.NoError(accountutil.StoreAccount(ws, ioAddr, acc))
		if len(spec.code) > 0 {
			r.NoError(evm.DeploySystemContracts(ctx1, ws, []address.Address{ioAddr}, [][]byte{spec.code}))
		}
	}
	sysActs, err := ws.generateSignedSystemActions(ctx1, func(elp action.Envelope) (*action.SealedEnvelope, error) {
		return action.Sign(elp, identityset.PrivateKey(27))
	})
	r.NoError(err)
	var receipts []*action.Receipt
	for _, selp := range sysActs {
		actCtx, aerr := withActionCtx(ctx1, selp)
		r.NoError(aerr)
		rec, rerr := ws.runAction(actCtx, selp, true)
		r.NoError(rerr)
		receipts = append(receipts, rec)
	}
	updateReceiptIndex(receipts)
	ws.receipts = receipts
	r.NoError(ws.finalize(ctx1))
	digest, err := ws.digest()
	r.NoError(err)
	blk1, err := block.NewBuilder(block.NewRunnableActionsBuilder().AddActions(sysActs...).Build()).
		SetHeight(1).
		SetTimestamp(ts1).
		SetDeltaStateDigest(digest).
		SetReceipts(receipts).
		SetReceiptRoot(calculateReceiptRoot(receipts)).
		SetLogsBloom(calculateLogsBloom(ctx1, receipts)).
		SetGasUsed(calculateGasUsed(receipts)).
		SetBaseFee(big.NewInt(action.InitialBaseFee)).
		SignAndBuild(identityset.PrivateKey(27))
	r.NoError(err)
	r.NoError(ws.Commit(ctx1, sdb.cfg.Chain.HistoryBlockRetention))
	sdb.protocolViews = ws.views
	sdb.currentChainHeight = 1
	ws.Close()

	apCfg := actpool.DefaultConfig
	apCfg.MinGasPriceStr = "0"
	ap, err := actpool.NewActPool(cfg.Genesis, sf, apCfg, actpool.WithPrivateValidator(passThroughFrameEvaluator{}))
	r.NoError(err)
	t.Cleanup(func() { _ = ap.Stop(context.Background()) })

	return &round5MintHarness{
		t:        t,
		r:        r,
		cfg:      cfg,
		sf:       sf,
		ap:       ap,
		producer: 27,
		tip: protocol.TipInfo{
			Height:    1,
			Hash:      blk1.HashBlock(),
			Timestamp: blk1.Timestamp(),
			GasUsed:   blk1.GasUsed(),
			BaseFee:   blk1.BaseFee(),
		},
	}
}

func (h *round5MintHarness) nextBlockContext(parent context.Context, ts time.Time) context.Context {
	nextHeight := h.tip.Height + 1
	baseFee := protocol.CalcBaseFee(h.cfg.Genesis.Blockchain, &h.tip)
	return protocol.WithRegistry(
		protocol.WithFeatureWithHeightCtx(
			protocol.WithFeatureCtx(
				protocol.WithBlockCtx(
					protocol.WithBlockchainCtx(
						genesis.WithGenesisContext(parent, h.cfg.Genesis),
						protocol.BlockchainCtx{
							ChainID:      1,
							EvmNetworkID: 4689,
							Tip:          h.tip,
							GetBlockHash: func(uint64) (hash.Hash256, error) { return h.tip.Hash, nil },
							GetBlockTime: func(uint64) (time.Time, error) { return ts, nil },
						},
					),
					protocol.BlockCtx{
						BlockHeight:    nextHeight,
						BlockTimeStamp: ts,
						Producer:       identityset.Address(h.producer),
						GasLimit:       h.cfg.Genesis.BlockGasLimitByHeight(nextHeight),
						BaseFee:        baseFee,
					},
				),
			),
		),
		h.sf.(*stateDB).registry,
	)
}

func (h *round5MintHarness) mintBlock() *block.Block {
	nextHeight := h.tip.Height + 1
	ts := time.Unix(h.cfg.Genesis.Timestamp+int64(nextHeight)*5, 0)
	ctx := h.nextBlockContext(context.Background(), ts)
	blk, err := h.sf.Mint(ctx, h.ap, identityset.PrivateKey(h.producer))
	h.r.NoError(err)
	h.r.NoError(h.sf.Validate(ctx, blk))
	h.r.NoError(h.sf.PutBlock(ctx, blk))
	h.r.NoError(h.ap.ReceiveBlock(blk))
	h.tip = protocol.TipInfo{
		Height:    blk.Height(),
		Hash:      blk.HashBlock(),
		Timestamp: blk.Timestamp(),
		GasUsed:   blk.GasUsed(),
		BaseFee:   blk.BaseFee(),
	}
	return blk
}

// toggleApproveCode approves scope when calldata is empty, and reverts when calldata is non-empty!
func toggleApproveCode(scope byte) []byte {
	return []byte{
		byte(vm.CALLDATASIZE),
		byte(vm.ISZERO),
		byte(vm.PUSH1), 0x08,
		byte(vm.JUMPI),
		byte(vm.PUSH0),
		byte(vm.PUSH0),
		byte(vm.REVERT),
		byte(vm.JUMPDEST),
		byte(vm.PUSH1), scope,
		byte(vm.PUSH0),
		byte(vm.PUSH0),
		byte(vm.APPROVE),
	}
}

func makeMintFrameTx(
	t *testing.T,
	sender common.Address,
	nonce uint64,
	payer *common.Address,
	tipGwei int64,
	senderData []byte,
	payerData []byte,
) *action.SealedEnvelope {
	t.Helper()
	tip := new(big.Int).Mul(big.NewInt(tipGwei), big.NewInt(1_000_000_000))
	gasPrice := new(big.Int).Add(big.NewInt(action.InitialBaseFee*4), tip)
	maxFee := new(big.Int).Mul(gasPrice, big.NewInt(300_000))

	var frames []types.Frame
	if payer == nil {
		frames = []types.Frame{
			{
				Mode:      types.ModeVerify,
				Flags:     types.ApproveExecutionAndPayment,
				GasLimits: types.Limits{Execution: 60_000},
				Value:     new(uint256.Int),
				Data:      senderData,
			},
		}
	} else {
		p := *payer
		frames = []types.Frame{
			{
				Mode:      types.ModeVerify,
				Flags:     types.ApproveExecution,
				GasLimits: types.Limits{Execution: 45_000},
				Value:     new(uint256.Int),
				Data:      senderData,
			},
			{
				Mode:      types.ModeVerify,
				Target:    &p,
				Flags:     types.ApprovePayment,
				GasLimits: types.Limits{Execution: 45_000},
				Value:     new(uint256.Int),
				Data:      payerData,
			},
		}
	}
	ftx := types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   nonce,
		Sender:  sender,
		Fees: types.Fees{
			MaxFee:               uint256.MustFromBig(maxFee),
			MaxPriorityFeePerGas: uint256.MustFromBig(tip),
		},
		Frames: frames,
	})
	selp, err := action.NewFrameTxSealedEnvelope(1, 4689, ftx)
	require.NoError(t, err)
	return selp
}

// TestRound5_P1_2_And_P2_9_PerBlockFailedEntityIsolationAndHonestSurvival verifies:
//  1. 6 failing attacker FrameTxs (3 self-paid + 3 claiming an honest public paymaster)
//     do NOT block 3 honest FrameTxs (including a 0xef0101-locked account and an honest
//     tx sponsored by that same public paymaster) in the very same block, and record 0
//     strikes on the honest public paymaster!
//  2. Subsequent FrameTxs in the same block from a payer whose OWN paymaster VERIFY frame
//     failed ARE skipped without blocking unrelated honest FrameTxs.
func TestRound5_P1_2_And_P2_9_PerBlockFailedEntityIsolationAndHonestSurvival(t *testing.T) {
	rich := new(big.Int).Mul(big.NewInt(1_000), big.NewInt(1e18))

	honestPM := common.HexToAddress("0x000000000000000000000000000000000000f100")
	faultyPM := common.HexToAddress("0x000000000000000000000000000000000000f101")
	implSelfBoth := common.HexToAddress("0x000000000000000000000000000000000000f102")
	lockedHonest := common.HexToAddress("0x000000000000000000000000000000000000f103")
	selfHonest := common.HexToAddress("0x000000000000000000000000000000000000f104")
	sponsoredHonest := common.HexToAddress("0x000000000000000000000000000000000000f105")
	faultyUser1 := common.HexToAddress("0x000000000000000000000000000000000000f106")
	faultyUser2 := common.HexToAddress("0x000000000000000000000000000000000000f107")

	accounts := map[common.Address]struct {
		code []byte
		bal  *big.Int
	}{
		honestPM:        {code: toggleApproveCode(byte(types.ApprovePayment)), bal: rich},
		faultyPM:        {code: toggleApproveCode(byte(types.ApprovePayment)), bal: rich},
		implSelfBoth:    {code: toggleApproveCode(byte(types.ApproveExecutionAndPayment)), bal: big.NewInt(0)},
		lockedHonest:    {code: types.AddressToEIP7851Delegation(implSelfBoth), bal: rich},
		selfHonest:      {code: toggleApproveCode(byte(types.ApproveExecutionAndPayment)), bal: rich},
		sponsoredHonest: {code: toggleApproveCode(byte(types.ApproveExecution)), bal: big.NewInt(0)},
		faultyUser1:     {code: toggleApproveCode(byte(types.ApproveExecution)), bal: big.NewInt(0)},
		faultyUser2:     {code: toggleApproveCode(byte(types.ApproveExecution)), bal: big.NewInt(0)},
	}

	var selfAttackers, sponsoredAttackers [3]common.Address
	for i := 0; i < 3; i++ {
		selfAttackers[i] = common.BigToAddress(big.NewInt(int64(0xf120 + i)))
		sponsoredAttackers[i] = common.BigToAddress(big.NewInt(int64(0xf130 + i)))
		accounts[selfAttackers[i]] = struct {
			code []byte
			bal  *big.Int
		}{code: toggleApproveCode(byte(types.ApproveExecutionAndPayment)), bal: rich}
		accounts[sponsoredAttackers[i]] = struct {
			code []byte
			bal  *big.Int
		}{code: toggleApproveCode(byte(types.ApproveExecution)), bal: big.NewInt(0)}
	}

	h := newRound5MintHarness(t, 0, accounts)
	ctx := context.Background()

	// Submit 6 higher-tip failing attacker FrameTxs (tip = 50 Gwei):
	//   - 3 self-paid failing FrameTxs (senderData = 0xff -> sender VERIFY reverts)
	//   - 3 sponsored failing FrameTxs pointing at honestPM (senderData = 0xff -> sender VERIFY reverts, NOT honestPM!)
	for i := 0; i < 3; i++ {
		// note: DeploySystemContracts leaves nonce at 1 on contract accounts, while 0xef0101 delegated account has nonce 1 too.
		h.r.NoError(h.ap.Add(ctx, makeMintFrameTx(t, selfAttackers[i], 1, nil, 50, []byte{0xff}, nil)))
		h.r.NoError(h.ap.Add(ctx, makeMintFrameTx(t, sponsoredAttackers[i], 1, &honestPM, 50, []byte{0xff}, nil)))
	}
	// Also queue a second FrameTx (nonce 2, valid calldata) from selfAttackers[0] to prove
	// subsequent FrameTxs from an already-failed sender in the same block are skipped.
	s0SecondTx := makeMintFrameTx(t, selfAttackers[0], 2, nil, 45, nil, nil)
	s0SecondHash, err := s0SecondTx.Hash()
	h.r.NoError(err)
	h.r.NoError(h.ap.Add(ctx, s0SecondTx))

	// Submit 2 FrameTxs sponsored by faultyPM:
	//   - faultyUser1 (tip = 40 Gwei): faultyPM's OWN VERIFY frame reverts (payerData = 0xff)!
	//   - faultyUser2 (tip = 30 Gwei): valid payerData = nil, MUST be skipped in this block because faultyPM already failed in this block!
	u1Tx := makeMintFrameTx(t, faultyUser1, 1, &faultyPM, 40, nil, []byte{0xff})
	u2Tx := makeMintFrameTx(t, faultyUser2, 1, &faultyPM, 30, nil, nil)
	u2Hash, err := u2Tx.Hash()
	h.r.NoError(err)
	h.r.NoError(h.ap.Add(ctx, u1Tx))
	h.r.NoError(h.ap.Add(ctx, u2Tx))

	// Submit 3 lower-tip honest FrameTxs (tip = 5 Gwei):
	//   - lockedHonest (0xef0101 permanently locked account!)
	//   - selfHonest (ordinary self-paid FrameTx)
	//   - sponsoredHonest (sponsored by honestPM!)
	lockedTx := makeMintFrameTx(t, lockedHonest, 1, nil, 5, nil, nil)
	selfTx := makeMintFrameTx(t, selfHonest, 1, nil, 5, nil, nil)
	sponsoredTx := makeMintFrameTx(t, sponsoredHonest, 1, &honestPM, 5, nil, nil)
	h.r.NoError(h.ap.Add(ctx, lockedTx))
	h.r.NoError(h.ap.Add(ctx, selfTx))
	h.r.NoError(h.ap.Add(ctx, sponsoredTx))

	blk := h.mintBlock()

	minedHashes := make(map[hash.Hash256]bool, len(blk.Actions))
	for _, act := range blk.Actions {
		ah, aerr := act.Hash()
		h.r.NoError(aerr)
		minedHashes[ah] = true
	}
	receiptByHash := make(map[hash.Hash256]*action.Receipt, len(blk.Receipts))
	for _, rcp := range blk.Receipts {
		receiptByHash[rcp.ActionHash] = rcp
	}

	// All 3 honest FrameTxs MUST be mined with ReceiptStatus_Success in the very same block despite 7 preceding failed FrameTxs!
	for name, tx := range map[string]*action.SealedEnvelope{
		"0xef0101-locked honest":    lockedTx,
		"self-paid honest":          selfTx,
		"honestPM-sponsored honest": sponsoredTx,
	} {
		th, terr := tx.Hash()
		h.r.NoError(terr)
		h.r.True(minedHashes[th], "%s FrameTx must be included in the block", name)
		h.r.NotNil(receiptByHash[th], "%s FrameTx must have a receipt", name)
		h.r.EqualValues(iotextypes.ReceiptStatus_Success, receiptByHash[th].Status, "%s FrameTx receipt must succeed", name)
	}

	// faultyUser2 (sponsored by faultyPM after faultyPM's own VERIFY frame failed on faultyUser1)
	// and s0SecondTx (from already-failed sender selfAttackers[0]) MUST have been skipped for the rest of this block!
	h.r.False(minedHashes[s0SecondHash], "subsequent FrameTx from already-failed sender must be skipped in the same block")
	h.r.False(minedHashes[u2Hash], "second FrameTx of already-failed paymaster must be skipped in the same block")
	_, err = h.ap.GetActionByHash(u2Hash)
	h.r.NoError(err, "skipped (non-executed) FrameTx of failed paymaster must stay in actpool for later blocks")

	// Verify strike attribution: honestPM has 0 strikes, faultyPM has 1 strike!
	strikeReader := h.ap.(interface {
		FrameTxStrikes(address.Address, uint64) uint64
	})
	honestPMIo, _ := address.FromBytes(honestPM.Bytes())
	faultyPMIo, _ := address.FromBytes(faultyPM.Bytes())
	h.r.Equal(uint64(0), strikeReader.FrameTxStrikes(honestPMIo, blk.Height()), "honest paymaster must have 0 strikes")
	h.r.Equal(uint64(1), strikeReader.FrameTxStrikes(faultyPMIo, blk.Height()), "faulty paymaster must have 1 strike")
}

// TestRound5_P1_3_CooldownPriorityDemotionUnderNormalAndCongestedBlocks proves:
//   - When block space exists, a cooling-down paymaster's higher-tip FrameTx is demoted
//     behind a normal lower-tip FrameTx (Pass 1 before Pass 2) AND still mined in the SAME block!
//   - When block gas is congested, the normal lower-tip FrameTx takes priority over the
//     cooling-down higher-tip FrameTx, and the cooling-down FrameTx is mined in the next block!
func TestRound5_P1_3_CooldownPriorityDemotionUnderNormalAndCongestedBlocks(t *testing.T) {
	rich := new(big.Int).Mul(big.NewInt(1_000), big.NewInt(1e18))
	coolPM := common.HexToAddress("0x000000000000000000000000000000000000f200")
	triggerUser := common.HexToAddress("0x000000000000000000000000000000000000f201")
	coolUser := common.HexToAddress("0x000000000000000000000000000000000000f202")
	normalUser := common.HexToAddress("0x000000000000000000000000000000000000f203")

	accounts := map[common.Address]struct {
		code []byte
		bal  *big.Int
	}{
		coolPM:      {code: toggleApproveCode(byte(types.ApprovePayment)), bal: rich},
		triggerUser: {code: toggleApproveCode(byte(types.ApproveExecution)), bal: big.NewInt(0)},
		coolUser:    {code: toggleApproveCode(byte(types.ApproveExecution)), bal: big.NewInt(0)},
		normalUser:  {code: toggleApproveCode(byte(types.ApproveExecutionAndPayment)), bal: rich},
	}

	t.Run("uncongested_block_demotes_order_without_blocking_inclusion", func(t *testing.T) {
		h := newRound5MintHarness(t, 0, accounts)
		ctx := context.Background()

		// Block 2: coolPM fails its OWN VERIFY frame -> 1 strike (cooldownUntil = 2 + 1 = 3).
		h.r.NoError(h.ap.Add(ctx, makeMintFrameTx(t, triggerUser, 1, &coolPM, 10, nil, []byte{0xff})))
		blk2 := h.mintBlock()
		h.r.Equal(uint64(2), blk2.Height())

		// Block 3 (height = 3, coolPM in cooldown!):
		//   - coolTx (sponsored by coolPM) offers HIGH tip = 100 Gwei
		//   - normalTx (self-paid by normalUser) offers LOW tip = 2 Gwei
		coolTx := makeMintFrameTx(t, coolUser, 1, &coolPM, 100, nil, nil)
		normalTx := makeMintFrameTx(t, normalUser, 1, nil, 2, nil, nil)
		coolHash, _ := coolTx.Hash()
		normalHash, _ := normalTx.Hash()
		h.r.NoError(h.ap.Add(ctx, coolTx))
		h.r.NoError(h.ap.Add(ctx, normalTx))

		blk3 := h.mintBlock()
		normalIdx, coolIdx := -1, -1
		for idx, act := range blk3.Actions {
			ah, _ := act.Hash()
			if ah == normalHash {
				normalIdx = idx
			}
			if ah == coolHash {
				coolIdx = idx
			}
		}
		h.r.NotEqual(-1, normalIdx, "normal FrameTx must be included")
		h.r.NotEqual(-1, coolIdx, "cooling-down paymaster's honest FrameTx must ALSO be included in Pass 2 when gas exists")
		h.r.Less(normalIdx, coolIdx, "normal low-tip FrameTx (Pass 1) must execute BEFORE demoted high-tip cooling-down FrameTx (Pass 2)")
	})

	t.Run("congested_block_gives_space_to_normal_tx_then_mines_cooldown_tx_next_block", func(t *testing.T) {
		coolTx := makeMintFrameTx(t, coolUser, 1, &coolPM, 100, nil, nil)
		normalTx := makeMintFrameTx(t, normalUser, 1, nil, 2, nil, nil)
		// Tight block gas limit: fits coolTx on an empty block (+5k headroom),
		// but once normalTx consumes >=15k intrinsic gas in Pass 1, remaining
		// gas < coolTx.Gas(), forcing demoted coolTx to wait for Block 4.
		h := newRound5MintHarness(t, coolTx.Gas()+5_000, accounts)
		ctx := context.Background()

		// Block 2: coolPM fails its OWN VERIFY frame -> 1 strike (cooldown in Block 3).
		h.r.NoError(h.ap.Add(ctx, makeMintFrameTx(t, triggerUser, 1, &coolPM, 10, nil, []byte{0xff})))
		_ = h.mintBlock()

		// Block 3 (congested!): high-tip coolTx vs low-tip normalTx.
		coolHash, _ := coolTx.Hash()
		normalHash, _ := normalTx.Hash()
		h.r.NoError(h.ap.Add(ctx, coolTx))
		h.r.NoError(h.ap.Add(ctx, normalTx))

		blk3 := h.mintBlock()
		mined3 := make(map[hash.Hash256]bool)
		for _, act := range blk3.Actions {
			ah, _ := act.Hash()
			mined3[ah] = true
		}
		h.r.True(mined3[normalHash], "normal low-tip tx must win congested block space over cooling-down high-tip tx")
		h.r.False(mined3[coolHash], "demoted high-tip tx must yield when congested block has insufficient remaining gas")

		// Block 4: coolTx is still in actpool and gets mined cleanly!
		blk4 := h.mintBlock()
		mined4 := make(map[hash.Hash256]bool)
		for _, act := range blk4.Actions {
			ah, _ := act.Hash()
			mined4[ah] = true
		}
		h.r.True(mined4[coolHash], "demoted tx must stay in actpool and be mined in the following block")
	})
}

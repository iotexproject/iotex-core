// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"context"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-address/address"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

func TestRound5_P1_3_And_P3_2_EntityAttributionCooldownDemotionAndSkippedSlot(t *testing.T) {
	r := require.New(t)
	// Direct unit tests for AttributeFrameTxFailure across all frame modes and errors:
	sEth := common.HexToAddress("0x1111111111111111111111111111111111111111")
	pmEth := common.HexToAddress("0x2222222222222222222222222222222222222222")
	verifierEth := common.HexToAddress("0xcade8615ff045EB052a6997728B030CeDffD8a16")
	sIo, _ := address.FromBytes(sEth.Bytes())
	pmIo, _ := address.FromBytes(pmEth.Bytes())
	sampleFtx := &types.FrameTx{
		Sender: sEth,
		Frames: []types.Frame{
			{Mode: types.ModeProof, Target: &verifierEth, GasLimits: types.Limits{Execution: 40_000}, Value: new(uint256.Int)},
			{Mode: types.ModeVerify, Flags: types.ApproveExecution, GasLimits: types.Limits{Execution: 40_000}, Value: new(uint256.Int)},
			{Mode: types.ModeVerify, Target: &pmEth, Flags: types.ApprovePayment, GasLimits: types.Limits{Execution: 40_000}, Value: new(uint256.Int)},
		},
	}
	r.False(AttributeFrameTxFailure(sampleFtx, nil, errors.New("VERIFY frame 2 failed: reverted")))
	r.False(AttributeFrameTxFailure(sampleFtx, sIo, errors.New("VERIFY frame 2 failed: reverted")))
	r.False(AttributeFrameTxFailure(sampleFtx, pmIo, errors.New("proof frame 0 claim does not hold")))
	r.False(AttributeFrameTxFailure(sampleFtx, pmIo, errors.New("VERIFY frame 1 failed: execution reverted")))
	r.False(AttributeFrameTxFailure(sampleFtx, pmIo, errors.New("nonce mismatch: have 2, want 1")))
	r.True(AttributeFrameTxFailure(sampleFtx, pmIo, errors.New("VERIFY frame 2 failed: execution reverted")))
	r.True(AttributeFrameTxFailure(sampleFtx, pmIo, errors.New("not approved: no frame approved gas payment")))
	ctrl := gomock.NewController(t)
	g := genesis.TestDefault()
	g.AtlanticBlockHeight = 1
	sf := mock_chainmanager.NewMockStateManager(ctrl)

	var (
		curHeight atomic.Uint64
		accounts  sync.Map
	)
	curHeight.Store(10)

	makeAddr := func(idx int) (address.Address, common.Address) {
		eth := common.BigToAddress(big.NewInt(int64(0x70000 + idx)))
		ioA, err := address.FromBytes(eth.Bytes())
		r.NoError(err)
		return ioA, eth
	}
	putAcct := func(ioA address.Address, bal *big.Int) {
		acc, err := state.NewAccount()
		r.NoError(err)
		if bal.Sign() > 0 {
			r.NoError(acc.AddBalance(bal))
		}
		accounts.Store(string(ioA.Bytes()), acc)
	}

	sf.EXPECT().Height().DoAndReturn(func() (uint64, error) { return curHeight.Load(), nil }).AnyTimes()
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s any, opts ...protocol.StateOption) (uint64, error) {
		var cfg protocol.StateConfig
		for _, opt := range opts {
			opt(&cfg)
		}
		if raw, ok := accounts.Load(string(cfg.Key)); ok {
			data, err := raw.(*state.Account).Serialize()
			if err != nil {
				return curHeight.Load(), err
			}
			return curHeight.Load(), s.(*state.Account).Deserialize(data)
		}
		return curHeight.Load(), state.ErrStateNotExist
	}).AnyTimes()

	rich := new(big.Int).Mul(big.NewInt(1_000), big.NewInt(1e18))
	honestPMIo, honestPMEth := makeAddr(1)
	faultyPMIo, faultyPMEth := makeAddr(2)
	skippedPMIo, skippedPMEth := makeAddr(3)
	putAcct(honestPMIo, rich)
	putAcct(faultyPMIo, rich)
	putAcct(skippedPMIo, rich)

	var forceBlockDep atomic.Bool
	eval := round4Evaluator{
		fn: func(_ context.Context, selp *action.SealedEnvelope, onSnap func(protocol.StateReader, address.Address, []address.Address, bool, uint64)) (address.Address, *big.Int, error) {
			ethTx, err := selp.ToEthTx()
			if err != nil {
				return nil, nil, err
			}
			ftx, _ := ethTx.FrameTxData()
			payerEth := ftx.Frames[1].ResolvedTarget(ftx.Sender)
			payerIo, err := address.FromBytes(payerEth.Bytes())
			if err != nil {
				return nil, nil, err
			}
			if onSnap != nil {
				onSnap(sf, payerIo, []address.Address{payerIo}, forceBlockDep.Load(), selp.Gas())
			}
			return payerIo, big.NewInt(1_000_000_000), nil
		},
	}

	cfg := getActPoolCfg()
	cfg.MinGasPriceStr = "0"
	apIface, err := NewActPool(g, sf, cfg, WithPrivateValidator(eval))
	r.NoError(err)
	ap := apIface.(*actPool)
	t.Cleanup(func() { _ = ap.Stop(context.Background()) })

	// 1. Malicious sender failing its OWN VERIFY frame (frame 0) or PROOF frame while
	//    pointing at honestPMIo -> 0 strikes on honestPMIo, strike ONLY on attacker!
	attackerIo, attackerEth := makeAddr(10)
	honestUserIo, honestUserEth := makeAddr(11)
	putAcct(attackerIo, big.NewInt(0))
	putAcct(honestUserIo, big.NewInt(0))

	atkSelp := makeTestFrameSelp(t, attackerEth, honestPMEth, 0, big.NewInt(1_000_000_000))
	honestSelp := makeTestFrameSelp(t, honestUserEth, honestPMEth, 0, big.NewInt(1_000_000_000))
	r.NoError(ap.Add(context.Background(), atkSelp))
	r.NoError(ap.Add(context.Background(), honestSelp))

	senderFailErr := errors.New("failed to execute frame transaction: invalid frame transaction: verify failed: VERIFY frame 0 failed: execution reverted")
	blamedPayer := ap.ReportFrameTxMintFailureWithCause(atkSelp, 11, senderFailErr, false)
	r.False(blamedPayer, "sender's own VERIFY frame 0 failure must NOT blame third-party paymaster")
	r.Equal(uint64(0), ap.FrameTxStrikes(honestPMIo, 11), "honest paymaster must have 0 strikes")
	r.Equal(uint64(1), ap.FrameTxStrikes(attackerIo, 11), "malicious sender must receive the strike")
	r.False(ap.IsFrameTxPayerCoolingDown(honestSelp, 12), "honest tx sponsored by honestPMIo must NOT be in cooldown")

	// Re-admitting from attackerIo is allowed into actpool, and marked cooling down for demotion!
	atkRetrySelp := makeTestFrameSelp(t, attackerEth, honestPMEth, 0, big.NewInt(1_000_000_000))
	r.NoError(ap.Add(context.Background(), atkRetrySelp))
	r.True(ap.IsFrameTxPayerCoolingDown(atkRetrySelp, 12), "attacker sender's retry tx must be demoted during cooldown")

	// 2. Paymaster failing its OWN VERIFY frame (frame 1) -> strike recorded on faultyPMIo,
	//    cooldown demotes priority (PendingActionMap still includes it and Add still accepts!).
	user2Io, user2Eth := makeAddr(20)
	user3Io, user3Eth := makeAddr(21)
	putAcct(user2Io, big.NewInt(0))
	putAcct(user3Io, big.NewInt(0))
	pmFailSelp := makeTestFrameSelp(t, user2Eth, faultyPMEth, 0, big.NewInt(1_000_000_000))
	r.NoError(ap.Add(context.Background(), pmFailSelp))

	pmFailErr := errors.New("failed to execute frame transaction: invalid frame transaction: verify failed: VERIFY frame 1 failed: execution reverted")
	blamedPayer = ap.ReportFrameTxMintFailureWithCause(pmFailSelp, 11, pmFailErr, false)
	r.True(blamedPayer, "paymaster's own VERIFY frame 1 failure MUST blame paymaster")
	r.Equal(uint64(1), ap.FrameTxStrikes(faultyPMIo, 11))
	r.Equal(uint64(0), ap.FrameTxStrikes(user2Io, 11), "innocent user2 must not be blamed for paymaster's failure")

	// Another user sponsored by faultyPMIo IS still admitted to actpool and exposed in PendingActionMap for Pass 2!
	nextSponsoredSelp := makeTestFrameSelp(t, user3Eth, faultyPMEth, 0, big.NewInt(1_000_000_000))
	r.NoError(ap.Add(context.Background(), nextSponsoredSelp), "cooldown must never reject actpool admission")
	r.True(ap.IsFrameTxPayerCoolingDown(nextSponsoredSelp, 12))
	pendingMap := ap.PendingActionMap()
	r.Len(pendingMap[user3Io.String()], 1, "PendingActionMap must retain cooling-down txs so workingset can demote them to Pass 2")

	// 3. P3-2: Skipped slot (ReadsBlockEnv == true && skippedSlot == true) does NOT penalize third-party payer!
	forceBlockDep.Store(true)
	user4Io, user4Eth := makeAddr(30)
	putAcct(user4Io, big.NewInt(0))
	skipSelp := makeTestFrameSelp(t, user4Eth, skippedPMEth, 0, big.NewInt(1_000_000_000))
	r.NoError(ap.Add(context.Background(), skipSelp))
	blamedPayer = ap.ReportFrameTxMintFailureWithCause(skipSelp, 11, pmFailErr, true)
	r.True(blamedPayer)
	r.Equal(uint64(0), ap.FrameTxStrikes(skippedPMIo, 11), "P3-2: skipped slot with blockDep=true must NOT penalize third-party paymaster")
}

func TestRound5_P2_7_StrikeDecayPruningAndMapCap(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	g := genesis.TestDefault()
	g.AtlanticBlockHeight = 1
	sf := mock_chainmanager.NewMockStateManager(ctrl)
	sf.EXPECT().Height().Return(uint64(10), nil).AnyTimes()
	sf.EXPECT().State(gomock.Any(), gomock.Any()).Return(uint64(10), state.ErrStateNotExist).AnyTimes()

	apIface, err := NewActPool(g, sf, getActPoolCfg())
	r.NoError(err)
	ap := apIface.(*actPool)
	t.Cleanup(func() { _ = ap.Stop(context.Background()) })

	makeIo := func(idx int) address.Address {
		eth := common.BigToAddress(big.NewInt(int64(0x80000 + idx)))
		ioA, cerr := address.FromBytes(eth.Bytes())
		r.NoError(cerr)
		return ioA
	}

	// 1. Accumulate 3 strikes on entityA at height 10 (cooldownUntil = 10 + 4 = 14)
	entityA := makeIo(1)
	ap.gasMu.Lock()
	ap.recordEntityStrikeLocked(entityA.String(), 10)
	ap.recordEntityStrikeLocked(entityA.String(), 10)
	ap.recordEntityStrikeLocked(entityA.String(), 10)
	ap.gasMu.Unlock()

	r.Equal(uint64(3), ap.FrameTxStrikes(entityA, 10))
	r.Equal(uint64(3), ap.FrameTxStrikes(entityA, 25))
	// +16 blocks -> decays from 3 to 2
	r.Equal(uint64(2), ap.FrameTxStrikes(entityA, 26))
	// +32 blocks -> decays from 2 to 1
	r.Equal(uint64(1), ap.FrameTxStrikes(entityA, 42))
	// +48 blocks -> decays to 0 and deletes entry!
	r.Equal(uint64(0), ap.FrameTxStrikes(entityA, 58))
	ap.gasMu.Lock()
	_, exists := ap.frameEntityStrikes[entityA.String()]
	ap.gasMu.Unlock()
	r.False(exists, "decayed 0-strike entry past cooldown must be pruned from map")

	// 2. Cap map at _maxFrameTxStrikeEntries (1024), evicting smallest cooldownUntil / oldest lastFailHeight!
	oldest := makeIo(100)
	ap.gasMu.Lock()
	ap.recordEntityStrikeLocked(oldest.String(), 100) // cooldownUntil = 101, lastFailHeight = 100
	for i := 1; i < _maxFrameTxStrikeEntries; i++ {
		e := makeIo(100 + i)
		ap.recordEntityStrikeLocked(e.String(), 105) // cooldownUntil = 106, lastFailHeight = 105
	}
	r.Len(ap.frameEntityStrikes, _maxFrameTxStrikeEntries)

	// Inserting 1025th entry at height 106 must evict `oldest` and keep size == 1024!
	overflowEntity := makeIo(9999)
	ap.recordEntityStrikeLocked(overflowEntity.String(), 106)
	r.Len(ap.frameEntityStrikes, _maxFrameTxStrikeEntries)
	_, oldestStillThere := ap.frameEntityStrikes[oldest.String()]
	_, newThere := ap.frameEntityStrikes[overflowEntity.String()]
	ap.gasMu.Unlock()
	r.False(oldestStillThere, "entry with smallest cooldownUntil / oldest lastFailHeight must be evicted at cap")
	r.True(newThere)
}

func TestRound5_P3_1_ResetPrioritizesWatchedStateChangeAheadOf64PostponedSlowTxs(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	g := genesis.TestDefault()
	g.AtlanticBlockHeight = 1
	sf := mock_chainmanager.NewMockStateManager(ctrl)

	var (
		curHeight   atomic.Uint64
		accounts    sync.Map
		invalidAddr atomic.Value
	)
	curHeight.Store(10)

	makeAddr := func(idx int) (address.Address, common.Address) {
		eth := common.BigToAddress(big.NewInt(int64(0x90000 + idx)))
		ioA, err := address.FromBytes(eth.Bytes())
		r.NoError(err)
		return ioA, eth
	}
	putAcct := func(ioA address.Address, bal *big.Int) {
		acc, err := state.NewAccount()
		r.NoError(err)
		if bal.Sign() > 0 {
			r.NoError(acc.AddBalance(bal))
		}
		accounts.Store(string(ioA.Bytes()), acc)
	}

	sf.EXPECT().Height().DoAndReturn(func() (uint64, error) { return curHeight.Load(), nil }).AnyTimes()
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s any, opts ...protocol.StateOption) (uint64, error) {
		var cfg protocol.StateConfig
		for _, opt := range opts {
			opt(&cfg)
		}
		if raw, ok := accounts.Load(string(cfg.Key)); ok {
			data, err := raw.(*state.Account).Serialize()
			if err != nil {
				return curHeight.Load(), err
			}
			return curHeight.Load(), s.(*state.Account).Deserialize(data)
		}
		return curHeight.Load(), state.ErrStateNotExist
	}).AnyTimes()

	var slowMode atomic.Bool
	eval := round4Evaluator{
		fn: func(_ context.Context, selp *action.SealedEnvelope, onSnap func(protocol.StateReader, address.Address, []address.Address, bool, uint64)) (address.Address, *big.Int, error) {
			sender := selp.SenderAddress()
			if bad, _ := invalidAddr.Load().(string); bad != "" && sender.String() == bad {
				return nil, nil, errors.Wrap(action.ErrInvalidAct, "watched state change invalidated tx")
			}
			if slowMode.Load() {
				time.Sleep(15 * time.Millisecond)
			}
			if onSnap != nil {
				onSnap(sf, sender, []address.Address{sender}, false, selp.Gas())
			}
			return sender, big.NewInt(1_000_000_000), nil
		},
	}

	cfg := getActPoolCfg()
	cfg.MinGasPriceStr = "0"
	apIface, err := NewActPool(g, sf, cfg, WithPrivateValidator(eval))
	r.NoError(err)
	ap := apIface.(*actPool)
	t.Cleanup(func() { _ = ap.Stop(context.Background()) })

	// Put 64 slow FrameTxs AND 1 victimTx into the SAME worker shard (last byte & 0x0f == 1),
	// and mark all 64 slow FrameTxs as ALREADY postponed (needsReval = true)!
	rich := new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))
	for i := 0; i < 64; i++ {
		ioA, ethA := makeAddr(i*16 + 1)
		putAcct(ioA, rich)
		selp := makeTestFrameSelp(t, ethA, ethA, 0, big.NewInt(1_000_000_000))
		h, herr := selp.Hash()
		r.NoError(herr)
		r.NoError(ap.Add(context.Background(), selp))
		ap.markFrameNeedsReval(h)
	}

	victimIo, victimEth := makeAddr(200*16 + 1)
	putAcct(victimIo, rich)
	victimSelp := makeTestFrameSelp(t, victimEth, victimEth, 0, big.NewInt(1_000_000_000))
	victimHash, err := victimSelp.Hash()
	r.NoError(err)
	r.NoError(ap.Add(context.Background(), victimSelp))

	// Mutate victimIo's watched state (Tier 0) while all 64 slow txs have needsReval=true (Tier 1)!
	// Note that _maxFrameTxRevalidatePerBlock == 32 < 64, so if postponed txs ran before
	// watched-state-changed txs, victimSelp would NOT be evicted in this Reset()!
	putAcct(victimIo, new(big.Int).Sub(rich, big.NewInt(1)))
	invalidAddr.Store(victimIo.String())
	slowMode.Store(true)
	curHeight.Store(11)

	ap.Reset()

	_, err = ap.GetActionByHash(victimHash)
	r.ErrorIs(err, action.ErrNotFound,
		"P3-1: FrameTx whose watched readAccounts state changed must be revalidated and evicted BEFORE 64 postponed slow FrameTxs")
}

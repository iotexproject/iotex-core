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
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

type round4Evaluator struct {
	fn func(ctx context.Context, selp *action.SealedEnvelope, onSnapshot func(sr protocol.StateReader, payer address.Address, readAccounts []address.Address, blockDep bool, maxGas uint64)) (address.Address, *big.Int, error)
}

func (e round4Evaluator) Validate(context.Context, *action.SealedEnvelope) error {
	return nil
}

func (e round4Evaluator) EvaluateFrameTx(ctx context.Context, selp *action.SealedEnvelope) (address.Address, *big.Int, error) {
	return e.fn(ctx, selp, nil)
}

func (e round4Evaluator) EvaluateFrameTxWithDetailedSnapshot(
	ctx context.Context,
	selp *action.SealedEnvelope,
	onSnapshot func(sr protocol.StateReader, payer address.Address, readAccounts []address.Address, blockDep bool, maxGas uint64),
) (address.Address, *big.Int, error) {
	return e.fn(ctx, selp, onSnapshot)
}

func makeTestFrameSelp(t *testing.T, sender common.Address, payer common.Address, nonce uint64, maxFee *big.Int) *action.SealedEnvelope {
	t.Helper()
	pTarget := payer
	ftx := types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   nonce,
		Sender:  sender,
		Fees: types.Fees{
			MaxFee:               uint256.MustFromBig(maxFee),
			MaxPriorityFeePerGas: uint256.NewInt(1),
		},
		Frames: []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecution, GasLimits: types.Limits{Execution: 40_000}, Value: new(uint256.Int)},
			{Mode: types.ModeVerify, Target: &pTarget, Flags: types.ApprovePayment, GasLimits: types.Limits{Execution: 40_000}, Value: new(uint256.Int)},
		},
	})
	selp, err := action.NewFrameTxSealedEnvelope(1, 4689, ftx)
	require.NoError(t, err)
	return selp
}

func TestRound4_P2_5_GappedCountedSeparatelyFromExecutablePayerSlots(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	g := genesis.TestDefault()
	g.AtlanticBlockHeight = 1
	sf := mock_chainmanager.NewMockStateManager(ctrl)

	var accounts sync.Map
	putAcct := func(addr address.Address, bal *big.Int) {
		acc, err := state.NewAccount()
		r.NoError(err)
		if bal.Sign() > 0 {
			r.NoError(acc.AddBalance(bal))
		}
		accounts.Store(addr.String(), acc)
	}

	paymasterIo := identityset.Address(1)
	paymasterEth := common.BytesToAddress(paymasterIo.Bytes())
	putAcct(paymasterIo, new(big.Int).Mul(big.NewInt(10_000), big.NewInt(1e18)))

	sf.EXPECT().Height().Return(uint64(10), nil).AnyTimes()
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s any, opts ...protocol.StateOption) (uint64, error) {
		var cfg protocol.StateConfig
		for _, opt := range opts {
			opt(&cfg)
		}
		for i := 0; i < 40; i++ {
			a := identityset.Address(i)
			if string(cfg.Key) == string(a.Bytes()) {
				if raw, ok := accounts.Load(a.String()); ok {
					data, err := raw.(*state.Account).Serialize()
					if err != nil {
						return 10, err
					}
					return 10, s.(*state.Account).Deserialize(data)
				}
			}
		}
		return 10, state.ErrStateNotExist
	}).AnyTimes()

	eval := round4Evaluator{
		fn: func(_ context.Context, selp *action.SealedEnvelope, onSnap func(protocol.StateReader, address.Address, []address.Address, bool, uint64)) (address.Address, *big.Int, error) {
			if onSnap != nil {
				onSnap(sf, paymasterIo, []address.Address{paymasterIo}, false, selp.Gas())
			}
			return paymasterIo, big.NewInt(1_000_000_000), nil
		},
	}

	cfg := getActPoolCfg()
	cfg.MinGasPriceStr = "0"
	apIface, err := NewActPool(g, sf, cfg, WithPrivateValidator(eval))
	r.NoError(err)
	ap := apIface.(*actPool)

	// 1. 8 accounts try to submit 2 gapped FrameTxs (nonce 2, 3) each against public paymaster:
	//    Gapped quota per payer (_maxGappedFrameTxPerPayer = 4) caps them at 4 total gapped txs!
	gappedAccepted := 0
	for i := 2; i < 10; i++ {
		senderIo := identityset.Address(i)
		putAcct(senderIo, big.NewInt(0))
		senderEth := common.BytesToAddress(senderIo.Bytes())
		for _, n := range []uint64{2, 3} {
			if ap.Add(context.Background(), makeTestFrameSelp(t, senderEth, paymasterEth, n, big.NewInt(1_000_000_000))) == nil {
				gappedAccepted++
			}
		}
	}
	r.Equal(_maxGappedFrameTxPerPayer, gappedAccepted, "gapped FrameTxs per payer must be capped separately at _maxGappedFrameTxPerPayer")

	// 2. ALL 16 executable slots (_maxFrameTxPerPayer = 16) on the public paymaster MUST still be open!
	for i := 10; i < 26; i++ {
		senderIo := identityset.Address(i)
		putAcct(senderIo, big.NewInt(0))
		senderEth := common.BytesToAddress(senderIo.Bytes())
		r.NoError(ap.Add(context.Background(), makeTestFrameSelp(t, senderEth, paymasterEth, 0, big.NewInt(1_000_000_000))),
			"executable user %d must not be blocked by gapped transactions on public paymaster", i)
	}
}

func TestRound4_P2_5_And_P2_8_PriorityEvictionUnderSlowBlockDepAndForcedNeedsReval(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	g := genesis.TestDefault()
	g.AtlanticBlockHeight = 1
	sf := mock_chainmanager.NewMockStateManager(ctrl)

	var (
		curHeight   atomic.Uint64
		stateReads  atomic.Int32
		accounts    sync.Map
		invalidAddr atomic.Value
		revalidated sync.Map
	)
	curHeight.Store(10)

	makeAddr := func(idx int) (address.Address, common.Address) {
		eth := common.BigToAddress(big.NewInt(int64(0x50000 + idx)))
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

	sharedRegistryIo, _ := makeAddr(999_999)
	putAcct(sharedRegistryIo, big.NewInt(1))

	sf.EXPECT().Height().DoAndReturn(func() (uint64, error) {
		return curHeight.Load(), nil
	}).AnyTimes()
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s any, opts ...protocol.StateOption) (uint64, error) {
		stateReads.Add(1)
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
			h, _ := selp.Hash()
			revalidated.Store(h, true)
			if bad, _ := invalidAddr.Load().(string); bad != "" && sender.String() == bad {
				return nil, nil, errors.Wrap(action.ErrInvalidAct, "watched state invalidated sender")
			}
			// Simulate 64 slow blockDep transactions (15ms each -> 960ms total if all ran!)
			isVictim := false
			if bad, _ := invalidAddr.Load().(string); bad != "" && sender.String() == bad {
				isVictim = true
			}
			if slowMode.Load() && !isVictim {
				time.Sleep(15 * time.Millisecond)
			}
			if onSnap != nil {
				onSnap(sf, sender, []address.Address{sharedRegistryIo}, !isVictim, selp.Gas())
			}
			return sender, big.NewInt(1_000_000_000), nil
		},
	}

	cfg := getActPoolCfg()
	cfg.MinGasPriceStr = "0"
	apIface, err := NewActPool(g, sf, cfg, WithPrivateValidator(eval))
	r.NoError(err)
	ap := apIface.(*actPool)

	// Admit 64 slow blockDep=true transactions PLUS 1 victim transaction IN THE SAME WORKER SHARD
	// (last byte & 0x0f == 1 so all 65 share worker[1]!).
	rich := new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))
	for i := 0; i < 64; i++ {
		ioA, ethA := makeAddr(i*16 + 1)
		putAcct(ioA, rich)
		r.NoError(ap.Add(context.Background(), makeTestFrameSelp(t, ethA, ethA, 0, big.NewInt(1_000_000_000))))
	}
	victimIo, victimEth := makeAddr(100*16 + 1)
	putAcct(victimIo, rich)
	victimSelp := makeTestFrameSelp(t, victimEth, victimEth, 0, big.NewInt(1_000_000_000))
	victimHash, err := victimSelp.Hash()
	r.NoError(err)
	r.NoError(ap.Add(context.Background(), victimSelp))

	// Now mutate victimIo's balance (concrete Tier-1 watched-account change!) and mark it invalid,
	// while enabling slowMode (15ms/tx) and advancing height so all 64 slow blockDep txs ALSO become dirty (Tier 2)!
	putAcct(victimIo, new(big.Int).Sub(rich, big.NewInt(1)))
	invalidAddr.Store(victimIo.String())
	slowMode.Store(true)
	curHeight.Store(11)
	stateReads.Store(0)

	ap.Reset()

	// Victim MUST be evicted in 1 SINGLE Reset() (not 44 blocks!), and sharedRegistryIo
	// is deduplicated across workers via sharedFPCache!
	_, err = ap.GetActionByHash(victimHash)
	r.ErrorIs(err, action.ErrNotFound, "P2-5: Tier-1 watched-state invalidation must be evicted in 1 block ahead of 64 slow blockDep txs")
	r.Less(int(stateReads.Load()), 300, "P2-5: Reset state reads must remain tightly bounded via sharedFPCache")

	// P2-8 mutation-proof test for forced revalidation of postponed (needsReval) transactions:
	// Take a non-blockDep tx whose watched accounts have NOT changed at all, mark it needsReval,
	// and verify Reset() STILL forces revalidation of it!
	slowMode.Store(false)
	postponedIo, postponedEth := makeAddr(200*16 + 2)
	putAcct(postponedIo, rich)
	// Temporarily mark invalidAddr empty so admission succeeds with blockDep=false (by matching bad="" -> !isVictim? Wait: let's force blockDep=false!).
	postponedSelp := makeTestFrameSelp(t, postponedEth, postponedEth, 0, big.NewInt(1_000_000_000))
	postponedHash, err := postponedSelp.Hash()
	r.NoError(err)
	r.NoError(ap.Add(context.Background(), postponedSelp))
	// Force blockDep=false in reservation while keeping watched intact and current state UNCHANGED!
	ap.gasMu.Lock()
	res := ap.framePayerByHash[postponedHash]
	res.blockDep = false
	ap.framePayerByHash[postponedHash] = res
	ap.gasMu.Unlock()

	revalidated.Delete(postponedHash)
	ap.markFrameNeedsReval(postponedHash)
	// Notice: curHeight is NOT changed and NO account state changed — ONLY res.needsReval is true!
	ap.Reset()
	_, wasReval := revalidated.Load(postponedHash)
	r.True(wasReval, "P2-8: postponed transaction (needsReval=true) MUST be forcibly revalidated even when watched state is unchanged")

	// P1-2 / Round 5 P1-3 payer mint-failure cooldown demotion test:
	// Cooldown is priority demotion during block building, NOT pool admission rejection.
	coolIo, coolEth := makeAddr(300*16 + 3)
	putAcct(coolIo, rich)
	coolSelp := makeTestFrameSelp(t, coolEth, coolEth, 0, big.NewInt(1_000_000_000))
	r.NoError(ap.Add(context.Background(), coolSelp))
	ap.ReportFrameTxMintFailure(coolSelp, 12)
	nextCoolSelp := makeTestFrameSelp(t, coolEth, coolEth, 0, big.NewInt(1_000_000_000))
	r.NoError(ap.Add(context.Background(), nextCoolSelp), "cooldown must demote priority, not reject actpool admission")
	r.True(ap.IsFrameTxPayerCoolingDown(nextCoolSelp, 13), "entity must be marked cooling down during cooldown block")
	// Once height advances past cooldown (height 13 -> next block 14 > 13), cooldown clears!
	curHeight.Store(13)
	ap.Reset()
	r.False(ap.IsFrameTxPayerCoolingDown(nextCoolSelp, 14))
}

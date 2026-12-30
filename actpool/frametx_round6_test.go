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

	"github.com/ethereum/go-ethereum/common"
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

type round6Evaluator struct {
	evalFn   func(ctx context.Context, selp *action.SealedEnvelope, onSnap func(protocol.StateReader, address.Address, []address.Address, []address.Address, bool, uint64)) (address.Address, *big.Int, error)
	parentFn func(ctx context.Context, selp *action.SealedEnvelope) error
}

func (e round6Evaluator) Validate(context.Context, *action.SealedEnvelope) error { return nil }

func (e round6Evaluator) EvaluateFrameTx(ctx context.Context, selp *action.SealedEnvelope) (address.Address, *big.Int, error) {
	return e.evalFn(ctx, selp, nil)
}

func (e round6Evaluator) EvaluateFrameTxWithFullSnapshot(
	ctx context.Context,
	selp *action.SealedEnvelope,
	onSnap func(protocol.StateReader, address.Address, []address.Address, []address.Address, bool, uint64),
) (address.Address, *big.Int, error) {
	return e.evalFn(ctx, selp, onSnap)
}

func (e round6Evaluator) VerifyFrameTxPrefixFresh(ctx context.Context, selp *action.SealedEnvelope) error {
	if e.parentFn != nil {
		return e.parentFn(ctx, selp)
	}
	return nil
}

// TestRound6_ItemC_EcrecoverThirdPartySignerFanoutCap verifies that at most
// _maxFrameTxPerEcrecoverSigner (4) pooled FrameTxs may share the same
// third-party ecrecover signer, preventing a single SET_DELEGATE lock from
// invalidating dozens of pooled FrameTxs at once.
func TestRound6_ItemC_EcrecoverThirdPartySignerFanoutCap(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	g := genesis.TestDefault()
	g.AtlanticBlockHeight = 1
	sf := mock_chainmanager.NewMockStateManager(ctrl)

	var accounts sync.Map
	makeAddr := func(idx int) (address.Address, common.Address) {
		eth := common.BigToAddress(big.NewInt(int64(0x61000 + idx)))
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
	sf.EXPECT().Height().Return(uint64(10), nil).AnyTimes()
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s any, opts ...protocol.StateOption) (uint64, error) {
		var cfg protocol.StateConfig
		for _, opt := range opts {
			opt(&cfg)
		}
		if raw, ok := accounts.Load(string(cfg.Key)); ok {
			data, err := raw.(*state.Account).Serialize()
			if err != nil {
				return 10, err
			}
			return 10, s.(*state.Account).Deserialize(data)
		}
		return 10, state.ErrStateNotExist
	}).AnyTimes()

	rich := new(big.Int).Mul(big.NewInt(1_000), big.NewInt(1e18))
	sharedSignerIo, _ := makeAddr(1)
	pmIo, pmEth := makeAddr(2)
	putAcct(pmIo, rich)

	eval := round6Evaluator{
		evalFn: func(_ context.Context, selp *action.SealedEnvelope, onSnap func(protocol.StateReader, address.Address, []address.Address, []address.Address, bool, uint64)) (address.Address, *big.Int, error) {
			if onSnap != nil {
				onSnap(sf, pmIo, []address.Address{pmIo, sharedSignerIo}, []address.Address{sharedSignerIo}, false, selp.Gas())
			}
			return pmIo, big.NewInt(1_000_000_000), nil
		},
	}

	cfg := getActPoolCfg()
	cfg.MinGasPriceStr = "0"
	apIface, err := NewActPool(g, sf, cfg, WithPrivateValidator(eval))
	r.NoError(err)
	ap := apIface.(*actPool)
	t.Cleanup(func() { _ = ap.Stop(context.Background()) })

	// 1. Admitting _maxFrameTxPerEcrecoverSigner (4) distinct senders sharing sharedSignerIo succeeds.
	var firstSenderIo address.Address
	for i := 0; i < _maxFrameTxPerEcrecoverSigner; i++ {
		sIo, sEth := makeAddr(10 + i)
		if i == 0 {
			firstSenderIo = sIo
		}
		putAcct(sIo, big.NewInt(0))
		selp := makeTestFrameSelp(t, sEth, pmEth, 0, big.NewInt(1_000_000_000))
		r.NoError(ap.Add(context.Background(), selp))
	}

	// 2. The 5th tx sharing sharedSignerIo MUST be rejected with ErrTxPoolOverflow!
	fifthIo, fifthEth := makeAddr(99)
	putAcct(fifthIo, big.NewInt(0))
	fifthSelp := makeTestFrameSelp(t, fifthEth, pmEth, 0, big.NewInt(1_000_000_000))
	err = ap.Add(context.Background(), fifthSelp)
	r.ErrorIs(err, action.ErrTxPoolOverflow)
	r.ErrorContains(err, "ecrecover signer")

	// 3. Removing one existing tx frees a slot so fifthSelp can now enter!
	ap.DeleteAction(firstSenderIo)
	r.NoError(ap.Add(context.Background(), fifthSelp))
}

// TestRound6_ItemD_PayerVsSenderAttributionAndSingleTxEviction verifies:
//   - When a payer VERIFY frame fails in-block because sender-associated state
//     (e.g., ERC-20 balanceOf[sender]) changed earlier in the same block, the
//     prefix still passes on parent state -> 0 strikes on paymaster, strike on sender.
//   - When a payer VERIFY frame fails with "out of gas" (e.g. empty sender
//     +25,000 gas surcharge), the sender is blamed -> 0 strikes on paymaster.
//   - When a payer VERIFY frame failure reproduces on parent state -> paymaster
//     IS blamed, AND only that single tx is evicted (sender's other queued nonces survive).
//   - On a skipped slot with blockDep=true, neither payer nor sender receives a strike.
func TestRound6_ItemD_PayerVsSenderAttributionAndSingleTxEviction(t *testing.T) {
	r := require.New(t)
	ctrl := gomock.NewController(t)
	g := genesis.TestDefault()
	g.AtlanticBlockHeight = 1
	sf := mock_chainmanager.NewMockStateManager(ctrl)

	var accounts sync.Map
	makeAddr := func(idx int) (address.Address, common.Address) {
		eth := common.BigToAddress(big.NewInt(int64(0x62000 + idx)))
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
	sf.EXPECT().Height().Return(uint64(10), nil).AnyTimes()
	sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s any, opts ...protocol.StateOption) (uint64, error) {
		var cfg protocol.StateConfig
		for _, opt := range opts {
			opt(&cfg)
		}
		if raw, ok := accounts.Load(string(cfg.Key)); ok {
			data, err := raw.(*state.Account).Serialize()
			if err != nil {
				return 10, err
			}
			return 10, s.(*state.Account).Deserialize(data)
		}
		return 10, state.ErrStateNotExist
	}).AnyTimes()

	rich := new(big.Int).Mul(big.NewInt(1_000), big.NewInt(1e18))
	honestPMIo, honestPMEth := makeAddr(1)
	faultyPMIo, faultyPMEth := makeAddr(2)
	putAcct(honestPMIo, rich)
	putAcct(faultyPMIo, rich)

	var parentFailAddr atomic.Value
	var forceBlockDep atomic.Bool
	eval := round6Evaluator{
		evalFn: func(_ context.Context, selp *action.SealedEnvelope, onSnap func(protocol.StateReader, address.Address, []address.Address, []address.Address, bool, uint64)) (address.Address, *big.Int, error) {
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
				onSnap(sf, payerIo, []address.Address{payerIo}, nil, forceBlockDep.Load(), selp.Gas())
			}
			return payerIo, big.NewInt(1_000_000_000), nil
		},
		parentFn: func(_ context.Context, selp *action.SealedEnvelope) error {
			ethTx, _ := selp.ToEthTx()
			ftx, _ := ethTx.FrameTxData()
			payerEth := ftx.Frames[1].ResolvedTarget(ftx.Sender)
			if bad, _ := parentFailAddr.Load().(common.Address); bad == payerEth {
				return errors.New("VERIFY frame 1 failed: paymaster balance too low")
			}
			return nil
		},
	}

	cfg := getActPoolCfg()
	cfg.MinGasPriceStr = "0"
	apIface, err := NewActPool(g, sf, cfg, WithPrivateValidator(eval))
	r.NoError(err)
	ap := apIface.(*actPool)
	t.Cleanup(func() { _ = ap.Stop(context.Background()) })

	// 1. Same-block ERC-20 balanceOf[sender] drain: payer VERIFY frame 1 reverted in-block,
	//    but prefix STILL SUCCEEDS on parent state -> blame sender, 0 strikes on honestPMIo!
	atkIo, atkEth := makeAddr(10)
	putAcct(atkIo, big.NewInt(0))
	atkSelp := makeTestFrameSelp(t, atkEth, honestPMEth, 0, big.NewInt(1_000_000_000))
	r.NoError(ap.Add(context.Background(), atkSelp))

	pmRevertErr := errors.New("VERIFY frame 1 failed: execution reverted")
	blamedPayer := ap.ReportFrameTxMintFailureWithCause(atkSelp, 11, pmRevertErr, false)
	r.False(blamedPayer, "in-block sender-state mutation that passes on parent state must NOT blame paymaster")
	r.Equal(uint64(0), ap.FrameTxStrikes(honestPMIo, 11))
	r.Equal(uint64(1), ap.FrameTxStrikes(atkIo, 11))

	// 2. Empty-sender +25,000 gas OOG in payer VERIFY frame 1 -> NEVER blame paymaster!
	oogIo, oogEth := makeAddr(11)
	putAcct(oogIo, big.NewInt(0))
	oogSelp := makeTestFrameSelp(t, oogEth, faultyPMEth, 0, big.NewInt(1_000_000_000))
	r.NoError(ap.Add(context.Background(), oogSelp))
	parentFailAddr.Store(faultyPMEth) // even if parent fails, OOG is always sender's gas limit!
	blamedPayer = ap.ReportFrameTxMintFailureWithCause(oogSelp, 11, errors.New("VERIFY frame 1 failed: out of gas"), false)
	r.False(blamedPayer, "out of gas in payer VERIFY frame must blame sender, not paymaster")
	r.Equal(uint64(0), ap.FrameTxStrikes(faultyPMIo, 11))
	r.Equal(uint64(1), ap.FrameTxStrikes(oogIo, 11))

	// 3. Genuine faulty paymaster (failure reproduces on parent state):
	//    blame paymaster, 0 strikes on sender, and delete ONLY nonce 0 (leaving nonce 1 intact)!
	uIo, uEth := makeAddr(12)
	putAcct(uIo, big.NewInt(0))
	uTx0 := makeTestFrameSelp(t, uEth, faultyPMEth, 0, big.NewInt(1_000_000_000))
	uTx1 := makeTestFrameSelp(t, uEth, honestPMEth, 1, big.NewInt(1_000_000_000))
	r.NoError(ap.Add(context.Background(), uTx0))
	r.NoError(ap.Add(context.Background(), uTx1))

	blamedPayer = ap.ReportFrameTxMintFailureWithCause(uTx0, 11, pmRevertErr, false)
	r.True(blamedPayer, "payer failure reproducing on parent state must blame paymaster")
	r.Equal(uint64(1), ap.FrameTxStrikes(faultyPMIo, 11))
	r.Equal(uint64(0), ap.FrameTxStrikes(uIo, 11))
	remaining := ap.GetUnconfirmedActs(uIo.String())
	r.Len(remaining, 1, "payer failure must delete only the failed tx, not the sender's whole queue")
	r.Equal(uint64(1), remaining[0].Nonce())

	// 4. Skipped slot with blockDep=true -> 0 strikes on BOTH sender and payer!
	forceBlockDep.Store(true)
	skipSenderIo, skipSenderEth := makeAddr(13)
	putAcct(skipSenderIo, big.NewInt(0))
	skipSelp := makeTestFrameSelp(t, skipSenderEth, honestPMEth, 0, big.NewInt(1_000_000_000))
	r.NoError(ap.Add(context.Background(), skipSelp))
	ap.ReportFrameTxMintFailureWithCause(skipSelp, 11, errors.New("VERIFY frame 0 failed: expired"), true)
	r.Equal(uint64(0), ap.FrameTxStrikes(skipSenderIo, 11), "skipped slot with blockDep must not strike sender")
	r.Equal(uint64(0), ap.FrameTxStrikes(honestPMIo, 11), "skipped slot with blockDep must not strike payer")
}

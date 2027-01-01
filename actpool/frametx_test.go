// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package actpool

import (
	"bytes"
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	"github.com/iotexproject/go-pkgs/hash"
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

func buildTestFrameTx(t *testing.T, sender common.Address, nonce uint64, paymaster *common.Address) *action.SealedEnvelope {
	t.Helper()
	var frames []types.Frame
	if paymaster != nil {
		frames = []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecution, Value: new(uint256.Int), GasLimits: types.Limits{Execution: 50_000}},
			{Mode: types.ModeVerify, Target: paymaster, Flags: types.ApprovePayment, Value: new(uint256.Int), GasLimits: types.Limits{Execution: 50_000}},
		}
	} else {
		frames = []types.Frame{
			{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, Value: new(uint256.Int), GasLimits: types.Limits{Execution: 50_000}},
		}
	}
	ethTx := types.NewTx(&types.FrameTx{
		ChainID: uint256.NewInt(4689),
		Nonce:   nonce,
		Sender:  sender,
		Fees: types.Fees{
			MaxFee:               uint256.NewInt(1_000_000_000_000_000),
			MaxPriorityFeePerGas: uint256.NewInt(1),
		},
		Frames: frames,
	})
	selp, err := action.NewFrameTxSealedEnvelope(1, 4689, ethTx)
	require.NoError(t, err)
	return selp
}

func TestFrameTxActPoolAdmission(t *testing.T) {
	r := require.New(t)
	senderAddr := identityset.Address(1)
	senderEth := common.BytesToAddress(senderAddr.Bytes())
	paymasterAddr := identityset.Address(2)
	paymasterEth := common.BytesToAddress(paymasterAddr.Bytes())
	pqCodeHash := hash.Hash256b(append([]byte{0xef, 0x01, 0x01}, identityset.Address(5).Bytes()...))

	t.Run("delegated sender validator allows FrameTx but blocks ECDSA", func(t *testing.T) {
		v := NewDelegatedSenderRejectValidator(newCodeHashStateReader(t, map[int][]byte{1: pqCodeHash[:]}))
		frameSelp := buildTestFrameTx(t, senderEth, 0, nil)
		r.NoError(v.Validate(context.Background(), frameSelp))
		r.Equal(action.ErrInvalidAct, errors.Cause(v.Validate(context.Background(), signedTransferFrom(t, 1))))
	})

	t.Run("self-paying and sponsored FrameTx admission", func(t *testing.T) {
		r := require.New(t)
		ctrl := gomock.NewController(t)
		sf := mock_chainmanager.NewMockStateReader(ctrl)
		sf.EXPECT().Height().Return(uint64(10), nil).AnyTimes()
		balances := map[string]*big.Int{
			senderAddr.String():    big.NewInt(0), // zero-balance sender!
			paymasterAddr.String(): big.NewInt(1e18),
		}
		sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s interface{}, opts ...protocol.StateOption) (uint64, error) {
			acct, ok := s.(*state.Account)
			if !ok {
				return 0, state.ErrStateNotExist
			}
			cfg := &protocol.StateConfig{}
			for _, opt := range opts {
				opt(cfg)
			}
			for _, idx := range []int{1, 2} {
				a := identityset.Address(idx)
				if bytes.Equal(cfg.Key, a.Bytes()) {
					r.NoError(acct.AddBalance(balances[a.String()]))
					if idx == 1 {
						acct.CodeHash = pqCodeHash[:]
					}
					return 10, nil
				}
			}
			return 0, state.ErrStateNotExist
		}).AnyTimes()

		g := genesis.TestDefault()
		g.AtlanticBlockHeight = 5
		cfg := getActPoolCfg()
		cfg.MinGasPriceStr = "0"
		ap, err := NewActPool(g, sf, cfg, WithPrivateValidator(NewDelegatedSenderRejectValidator(sf)))
		r.NoError(err)

		nonce, err := ap.GetPendingNonce(senderAddr.String())
		r.NoError(err)

		// Self-paying FrameTx from zero-balance sender fails with insufficient funds.
		selfPay := buildTestFrameTx(t, senderEth, nonce, nil)
		r.Equal(action.ErrInsufficientFunds, errors.Cause(ap.Add(context.Background(), selfPay)))

		// Paymaster-sponsored FrameTx from zero-balance sender (with 0xef0101 code!) succeeds.
		sponsored := buildTestFrameTx(t, senderEth, nonce, &paymasterEth)
		r.NoError(ap.Add(context.Background(), sponsored))
		pending := ap.PendingActionMap()
		r.Len(pending[senderAddr.String()], 1)

		// Funded sender can submit self-paying FrameTx at next nonce.
		balances[senderAddr.String()] = big.NewInt(1e18)
		ap.Reset()
		selfPayNext := buildTestFrameTx(t, senderEth, nonce+1, nil)
		r.NoError(ap.Add(context.Background(), selfPayNext))
	})

	t.Run("sponsored FrameTx rejects unfunded sponsor and tracks pending sponsor budget", func(t *testing.T) {
		r := require.New(t)
		ctrl := gomock.NewController(t)
		sf := mock_chainmanager.NewMockStateReader(ctrl)
		sf.EXPECT().Height().Return(uint64(10), nil).AnyTimes()
		unfundedSponsorAddr := identityset.Address(3)
		unfundedSponsorEth := common.BytesToAddress(unfundedSponsorAddr.Bytes())
		// paymaster has 1.5e15: enough for one 1e15 sponsored tx, not two.
		balances := map[string]*big.Int{
			senderAddr.String():          big.NewInt(0),
			paymasterAddr.String():       big.NewInt(1_500_000_000_000_000),
			unfundedSponsorAddr.String(): big.NewInt(0),
		}
		sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s interface{}, opts ...protocol.StateOption) (uint64, error) {
			acct, ok := s.(*state.Account)
			if !ok {
				return 0, state.ErrStateNotExist
			}
			cfg := &protocol.StateConfig{}
			for _, opt := range opts {
				opt(cfg)
			}
			for _, idx := range []int{1, 2, 3} {
				a := identityset.Address(idx)
				if bytes.Equal(cfg.Key, a.Bytes()) {
					r.NoError(acct.AddBalance(balances[a.String()]))
					if idx == 1 {
						acct.CodeHash = pqCodeHash[:]
					}
					return 10, nil
				}
			}
			return 0, state.ErrStateNotExist
		}).AnyTimes()

		g := genesis.TestDefault()
		g.AtlanticBlockHeight = 5
		cfg := getActPoolCfg()
		cfg.MinGasPriceStr = "0"
		ap, err := NewActPool(g, sf, cfg)
		r.NoError(err)

		nonce, err := ap.GetPendingNonce(senderAddr.String())
		r.NoError(err)

		// Fake unfunded sponsor must be rejected.
		fakeSponsored := buildTestFrameTx(t, senderEth, nonce, &unfundedSponsorEth)
		r.Equal(action.ErrInsufficientFunds, errors.Cause(ap.Add(context.Background(), fakeSponsored)))

		// First sponsored tx (1e15) fits in paymaster's 1.5e15 balance.
		sponsored1 := buildTestFrameTx(t, senderEth, nonce, &paymasterEth)
		r.NoError(ap.Add(context.Background(), sponsored1))

		// Second sponsored tx (another 1e15) exceeds paymaster's remaining 0.5e15 budget.
		sponsored2 := buildTestFrameTx(t, senderEth, nonce+1, &paymasterEth)
		r.Equal(action.ErrInsufficientFunds, errors.Cause(ap.Add(context.Background(), sponsored2)))

		// Replacement at the SAME nonce with higher MaxFee (1.1e15 <= 1.5e15) and higher tip succeeds
		// because the replaced tx's 1.0e15 reservation is credited back.
		replacedTx := types.NewTx(&types.FrameTx{
			ChainID: uint256.NewInt(4689),
			Nonce:   nonce,
			Sender:  senderEth,
			Fees: types.Fees{
				MaxFee:               uint256.NewInt(1_100_000_000_000_000),
				MaxPriorityFeePerGas: uint256.NewInt(2),
			},
			Frames: []types.Frame{
				{Mode: types.ModeVerify, Flags: types.ApproveExecution, Value: new(uint256.Int), GasLimits: types.Limits{Execution: 50_000}},
				{Mode: types.ModeVerify, Target: &paymasterEth, Flags: types.ApprovePayment, Value: new(uint256.Int), GasLimits: types.Limits{Execution: 50_000}},
			},
		})
		replacedSelp, err := action.NewFrameTxSealedEnvelope(1, 4689, replacedTx)
		r.NoError(err)
		r.NoError(ap.Add(context.Background(), replacedSelp))

		// Shared balance accounting: paymaster already backs 1.1e15 externally, so
		// paymaster's own self-paying tx of 1.0e15 (total 2.1e15 > 1.5e15) is rejected!
		pmNonce, err := ap.GetPendingNonce(paymasterAddr.String())
		r.NoError(err)
		pmSelfTx := buildTestFrameTx(t, paymasterEth, pmNonce, nil)
		r.Equal(action.ErrInsufficientFunds, errors.Cause(ap.Add(context.Background(), pmSelfTx)))

		// Reverse direction: after deleting sender's sponsored tx, paymaster submits
		// self-paying 1.0e15 tx first, then external sponsorship of 1.0e15 by paymaster
		// (total 2.0e15 > 1.5e15) is rejected!
		ap.DeleteAction(senderAddr)
		r.NoError(ap.Add(context.Background(), buildTestFrameTx(t, paymasterEth, pmNonce, nil)))
		r.Equal(action.ErrInsufficientFunds, errors.Cause(ap.Add(context.Background(), buildTestFrameTx(t, senderEth, nonce, &paymasterEth))))
	})

	t.Run("multi-target ApprovePayment EOA griefing prevented and Reset evicts stale FrameTx", func(t *testing.T) {
		r := require.New(t)
		ctrl := gomock.NewController(t)
		sf := mock_chainmanager.NewMockStateReader(ctrl)
		sf.EXPECT().Height().Return(uint64(10), nil).AnyTimes()
		victimAddr := identityset.Address(4)
		victimEth := common.BytesToAddress(victimAddr.Bytes())
		blacklistedAddr := identityset.Address(6)
		blacklistedEth := common.BytesToAddress(blacklistedAddr.Bytes())

		balances := map[string]*big.Int{
			senderAddr.String():      big.NewInt(0),
			paymasterAddr.String():   big.NewInt(1_500_000_000_000_000),
			victimAddr.String():      big.NewInt(1_000_000_000_000_000),
			blacklistedAddr.String(): big.NewInt(1e18),
		}
		senderRoot := hash.ZeroHash256
		sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s interface{}, opts ...protocol.StateOption) (uint64, error) {
			acct, ok := s.(*state.Account)
			if !ok {
				return 0, state.ErrStateNotExist
			}
			cfg := &protocol.StateConfig{}
			for _, opt := range opts {
				opt(cfg)
			}
			for _, idx := range []int{1, 2, 4, 6} {
				a := identityset.Address(idx)
				if bytes.Equal(cfg.Key, a.Bytes()) {
					r.NoError(acct.AddBalance(balances[a.String()]))
					if idx == 1 {
						acct.CodeHash = pqCodeHash[:]
						acct.Root = senderRoot
					}
					return 10, nil
				}
			}
			return 0, state.ErrStateNotExist
		}).AnyTimes()

		// Multi-target FrameTx naming victimEOA first and real paymaster second.
		buildMultiTarget := func(nonce uint64, targets ...common.Address) *action.SealedEnvelope {
			frames := []types.Frame{
				{Mode: types.ModeVerify, Flags: types.ApproveExecution, Value: new(uint256.Int), GasLimits: types.Limits{Execution: 50_000}},
			}
			for i := range targets {
				tgt := targets[i]
				frames = append(frames, types.Frame{
					Mode: types.ModeVerify, Target: &tgt, Flags: types.ApprovePayment, Value: new(uint256.Int), GasLimits: types.Limits{Execution: 50_000},
				})
			}
			ethTx := types.NewTx(&types.FrameTx{
				ChainID: uint256.NewInt(4689),
				Nonce:   nonce,
				Sender:  senderEth,
				Fees: types.Fees{
					MaxFee:               uint256.NewInt(1_000_000_000_000_000),
					MaxPriorityFeePerGas: uint256.NewInt(1),
				},
				Frames: frames,
			})
			selp, err := action.NewFrameTxSealedEnvelope(1, 4689, ethTx)
			r.NoError(err)
			return selp
		}

		g := genesis.TestDefault()
		g.AtlanticBlockHeight = 5
		cfg := getActPoolCfg()
		cfg.MinGasPriceStr = "0"
		cfg.BlackList = []string{blacklistedAddr.String()}

		// (1) Without an evaluator, ambiguous multi-target ApprovePayment MUST be rejected.
		apNoEval, err := NewActPool(g, sf, cfg)
		r.NoError(err)
		nonce, err := apNoEval.GetPendingNonce(senderAddr.String())
		r.NoError(err)
		r.Equal(action.ErrInvalidAct, errors.Cause(apNoEval.Add(context.Background(), buildMultiTarget(nonce, victimEth, paymasterEth))))

		// (2) With an evaluator returning the exact authenticated payer (paymaster),
		// victimEOA's balance MUST NOT be locked — victim can still spend its full balance!
		stubEval := &stubFrameEvaluator{
			payer:   paymasterAddr,
			maxCost: big.NewInt(1_000_000_000_000_000),
		}
		ap, err := NewActPool(g, sf, cfg, WithPrivateValidator(stubEval))
		r.NoError(err)
		r.NoError(ap.Add(context.Background(), buildMultiTarget(nonce, victimEth, paymasterEth)))
		// Victim's own self-paying FrameTx succeeds because victim was NOT reserved!
		stubEval.payer = victimAddr
		vNonce, err := ap.GetPendingNonce(victimAddr.String())
		r.NoError(err)
		r.NoError(ap.Add(context.Background(), buildTestFrameTx(t, victimEth, vNonce, nil)))

		// (3) Blacklisted payer returned by evaluator MUST be rejected.
		stubEval.payer = blacklistedAddr
		r.Equal(action.ErrAddress, errors.Cause(ap.Add(context.Background(), buildTestFrameTx(t, senderEth, nonce+1, &blacklistedEth))))

		// (4) Reset skips EVM revalidation when watched account state is unchanged (0 calls),
		// then revalidates and evicts stale FrameTxs when watched state changes (e.g. key rotation).
		callsBefore := stubEval.calls
		ap.Reset()
		r.Equal(callsBefore, stubEval.calls, "Reset must NOT re-run evaluator when watched state is unchanged")
		r.Len(ap.PendingActionMap()[senderAddr.String()], 1)

		senderRoot = hash.Hash256b([]byte("rotated-key-storage-root"))
		stubEval.err = errors.Wrap(action.ErrInvalidAct, "key rotated")
		ap.Reset()
		r.Greater(stubEval.calls, callsBefore, "Reset must revalidate when watched state changed")
		r.Empty(ap.PendingActionMap()[senderAddr.String()])
		r.Equal(0, ap.(*actPool).externalSponsoredCost(paymasterAddr.String()).Sign(), "payer reservation must be released on Reset eviction")

		// (5) Per-account queued FrameTx cap (_maxFrameTxPerAccount) blocks unbounded future queuing.
		stubEval.err = nil
		stubEval.payer = paymasterAddr
		stubEval.maxCost = big.NewInt(1)
		balances[paymasterAddr.String()] = big.NewInt(1e18)
		for i := 0; i < _maxFrameTxPerAccount; i++ {
			r.NoError(ap.Add(context.Background(), buildTestFrameTx(t, senderEth, nonce+uint64(i), &paymasterEth)))
		}
		err = ap.Add(context.Background(), buildTestFrameTx(t, senderEth, nonce+uint64(_maxFrameTxPerAccount), &paymasterEth))
		r.ErrorIs(err, action.ErrTxPoolOverflow)
	})

	t.Run("BundlePool rejects FrameTx", func(t *testing.T) {
		r := require.New(t)
		g := genesis.TestDefault()
		g.AtlanticBlockHeight = 5
		bp := NewBundlePool(g)
		frameSelp := buildTestFrameTx(t, senderEth, 0, nil)
		b := action.NewBundle()
		r.NoError(b.Add(frameSelp))
		b.SetTargetBlockHeight(10)
		err := bp.AddBundle(context.Background(), senderAddr, "frame-bundle-1", b)
		r.Error(err)
		r.Contains(err.Error(), "frame transactions are not allowed in a bundle")
	})

	t.Run("block-dependent FrameTx revalidates on new height and Reset does not evict concurrent replacement", func(t *testing.T) {
		r := require.New(t)
		ctrl := gomock.NewController(t)
		sf := mock_chainmanager.NewMockStateReader(ctrl)
		curHeight := uint64(10)
		sf.EXPECT().Height().DoAndReturn(func() (uint64, error) {
			return curHeight, nil
		}).AnyTimes()
		sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s interface{}, opts ...protocol.StateOption) (uint64, error) {
			acct, ok := s.(*state.Account)
			if !ok {
				return 0, state.ErrStateNotExist
			}
			cfg := &protocol.StateConfig{}
			for _, opt := range opts {
				opt(cfg)
			}
			if bytes.Equal(cfg.Key, senderAddr.Bytes()) {
				r.NoError(acct.AddBalance(big.NewInt(1e18)))
				acct.CodeHash = pqCodeHash[:]
				return curHeight, nil
			}
			return 0, state.ErrStateNotExist
		}).AnyTimes()

		g := genesis.TestDefault()
		g.AtlanticBlockHeight = 5
		cfg := getActPoolCfg()
		cfg.MinGasPriceStr = "0"

		var (
			ap             ActPool
			replaceOnce    bool
			replacementSel *action.SealedEnvelope
		)
		eval := &snapshotStubEvaluator{
			sr:       sf,
			payer:    senderAddr,
			maxCost:  big.NewInt(1_000_000_000_000_000),
			blockDep: true,
			onEval: func(ctx context.Context, selp *action.SealedEnvelope) error {
				if replaceOnce && replacementSel != nil {
					h1, _ := selp.Hash()
					h2, _ := replacementSel.Hash()
					if h1 != h2 {
						replaceOnce = false
						// Simulate concurrent valid replacement at the same nonce while
						// Reset is running off-lock against the older tx.
						r.NoError(ap.Add(context.Background(), replacementSel))
						return errors.Wrap(action.ErrInvalidAct, "old tx expired")
					}
					return nil
				}
				if curHeight >= 12 {
					return errors.Wrap(action.ErrInvalidAct, "expired at height 12")
				}
				return nil
			},
		}
		var err error
		ap, err = NewActPool(g, sf, cfg, WithPrivateValidator(eval))
		r.NoError(err)

		nonce, err := ap.GetPendingNonce(senderAddr.String())
		r.NoError(err)
		txOld := buildTestFrameTx(t, senderEth, nonce, nil)
		r.NoError(ap.Add(context.Background(), txOld))
		r.Len(ap.PendingActionMap()[senderAddr.String()], 1)

		// Build higher-priced replacement at the same nonce.
		repEthTx := types.NewTx(&types.FrameTx{
			ChainID: uint256.NewInt(4689),
			Nonce:   nonce,
			Sender:  senderEth,
			Fees: types.Fees{
				MaxFee:               uint256.NewInt(2_000_000_000_000_000),
				MaxPriorityFeePerGas: uint256.NewInt(2),
			},
			Frames: []types.Frame{
				{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, Value: new(uint256.Int), GasLimits: types.Limits{Execution: 50_000}},
			},
		})
		replacementSel, err = action.NewFrameTxSealedEnvelope(1, 4689, repEthTx)
		r.NoError(err)

		// Advance height to 11 with NO watched-account changes: blockDep=true forces
		// Reset to revalidate txOld. During txOld's off-lock evaluation, replacementSel
		// concurrently replaces nonce 0; Reset must NOT evict replacementSel!
		curHeight = 11
		replaceOnce = true
		ap.Reset()
		pending := ap.PendingActionMap()[senderAddr.String()]
		r.Len(pending, 1, "concurrent valid replacement must not be evicted by Reset")
		gotHash, _ := pending[0].Hash()
		wantHash, _ := replacementSel.Hash()
		r.Equal(wantHash, gotHash)

		// Advance height to 12 with NO watched-account changes: blockDep=true forces
		// Reset to revalidate replacementSel, which now expires and is evicted.
		curHeight = 12
		ap.Reset()
		r.Empty(ap.PendingActionMap()[senderAddr.String()], "expired block-dependent FrameTx must be evicted on height advance")
	})
}

type snapshotStubEvaluator struct {
	sr       protocol.StateReader
	payer    address.Address
	maxCost  *big.Int
	blockDep bool
	onEval   func(context.Context, *action.SealedEnvelope) error
}

func (s *snapshotStubEvaluator) Validate(ctx context.Context, selp *action.SealedEnvelope) error {
	_, _, err := s.EvaluateFrameTx(ctx, selp)
	return err
}

func (s *snapshotStubEvaluator) EvaluateFrameTx(ctx context.Context, selp *action.SealedEnvelope) (address.Address, *big.Int, error) {
	return s.EvaluateFrameTxWithSnapshot(ctx, selp, nil)
}

func (s *snapshotStubEvaluator) EvaluateFrameTxWithSnapshot(
	ctx context.Context,
	selp *action.SealedEnvelope,
	onSnapshot func(sr protocol.StateReader, payer address.Address, readAccounts []address.Address, blockDep bool),
) (address.Address, *big.Int, error) {
	if s.onEval != nil {
		if err := s.onEval(ctx, selp); err != nil {
			return nil, nil, err
		}
	}
	if onSnapshot != nil {
		onSnapshot(s.sr, s.payer, []address.Address{selp.SenderAddress()}, s.blockDep)
	}
	return s.payer, new(big.Int).Set(s.maxCost), nil
}

type stubFrameEvaluator struct {
	payer   address.Address
	maxCost *big.Int
	err     error
	calls   int
}

func (s *stubFrameEvaluator) Validate(ctx context.Context, selp *action.SealedEnvelope) error {
	_, _, err := s.EvaluateFrameTx(ctx, selp)
	return err
}

func (s *stubFrameEvaluator) EvaluateFrameTx(_ context.Context, selp *action.SealedEnvelope) (address.Address, *big.Int, error) {
	if selp.TxType() != action.FrameTxType {
		return nil, nil, nil
	}
	s.calls++
	if s.err != nil {
		return nil, nil, s.err
	}
	return s.payer, new(big.Int).Set(s.maxCost), nil
}

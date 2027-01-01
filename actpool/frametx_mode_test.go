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
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-address/address"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/state"
	"github.com/iotexproject/iotex-core/v2/systemcontracts/pq"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_chainmanager"
)

func TestFrameTxAdmissionModeActPool(t *testing.T) {
	ctx := context.Background()

	// Canonical official contracts + test accounts backed by an in-memory mock StateReader.
	adapterAddr := common.HexToAddress(pq.PQProofVerifierAdapterAddr)
	frameOpsAddr := common.HexToAddress(pq.EIP8141FrameOpsAddr)
	singletonAddr := common.HexToAddress(pq.IoTeXPQAccountSingletonAddr)
	canonicalSingletonCode := pq.IoTeXPQAccountRuntimeCodeWithImmutables(
		singletonAddr,
		common.HexToAddress(pq.CanonicalCreate2Deployer),
		adapterAddr,
		frameOpsAddr,
	)

	deleg7702Io := identityset.Address(1)
	deleg7702Eth := common.BytesToAddress(deleg7702Io.Bytes())
	deleg7851Io := identityset.Address(2)
	deleg7851Eth := common.BytesToAddress(deleg7851Io.Bytes())
	directIo := identityset.Address(3)
	directEth := common.BytesToAddress(directIo.Bytes())
	customIo := identityset.Address(4)
	customEth := common.BytesToAddress(customIo.Bytes())
	payerIo := identityset.Address(5)
	payerEth := common.BytesToAddress(payerIo.Bytes())
	transferSenderIo := identityset.Address(6)
	codelessEOAIo := identityset.Address(7)
	codelessEOAEth := common.BytesToAddress(codelessEOAIo.Bytes())

	directCode := pq.IoTeXPQAccountRuntimeCodeWithImmutables(
		directEth,
		common.HexToAddress(pq.IoTeXPQAccountFactoryAddr),
		adapterAddr,
		frameOpsAddr,
	)
	customCode := []byte{0x60, byte(types.ApproveExecutionAndPayment), 0x5f, 0x5f, 0xaa}

	newStateReader := func(t *testing.T) protocol.StateReader {
		ctrl := gomock.NewController(t)
		sf := mock_chainmanager.NewMockStateReader(ctrl)
		sf.EXPECT().Height().Return(uint64(10), nil).AnyTimes()

		codeByAddr := map[common.Address][]byte{
			adapterAddr:   pq.MustDecodeHex(pq.PQProofVerifierAdapterRuntimeBin),
			frameOpsAddr:  pq.MustDecodeHex(pq.EIP8141FrameOpsRuntimeBin),
			singletonAddr: canonicalSingletonCode,
			deleg7702Eth:  types.AddressToDelegation(singletonAddr),
			deleg7851Eth:  types.AddressToEIP7851Delegation(singletonAddr),
			directEth:     directCode,
			customEth:     customCode,
			payerEth:      customCode,
		}
		codeByHash := make(map[common.Hash][]byte, len(codeByAddr))
		for _, c := range codeByAddr {
			codeByHash[crypto.Keccak256Hash(c)] = c
		}
		funded := map[common.Address]*big.Int{
			deleg7702Eth: big.NewInt(1e18),
			deleg7851Eth: big.NewInt(1e18),
			directEth:    big.NewInt(1e18),
			customEth:    big.NewInt(1e18),
			payerEth:     big.NewInt(1e18),
			common.BytesToAddress(transferSenderIo.Bytes()): big.NewInt(1e18),
			codelessEOAEth: big.NewInt(1e18),
		}

		sf.EXPECT().State(gomock.Any(), gomock.Any()).DoAndReturn(func(s any, opts ...protocol.StateOption) (uint64, error) {
			cfg := &protocol.StateConfig{}
			for _, opt := range opts {
				opt(cfg)
			}
			if cfg.Namespace == state.CodeKVNameSpace {
				code, ok := codeByHash[common.BytesToHash(cfg.Key)]
				if !ok {
					return 0, state.ErrStateNotExist
				}
				sb, ok := s.(*protocol.SerializableBytes)
				if !ok {
					return 0, state.ErrStateNotExist
				}
				*sb = append([]byte(nil), code...)
				return 10, nil
			}
			acct, ok := s.(*state.Account)
			if !ok {
				return 0, state.ErrStateNotExist
			}
			addr := common.BytesToAddress(cfg.Key)
			bal, hasBal := funded[addr]
			code, hasCode := codeByAddr[addr]
			if !hasBal && !hasCode {
				return 0, state.ErrStateNotExist
			}
			if hasBal {
				require.NoError(t, acct.AddBalance(bal))
			}
			if hasCode {
				h := crypto.Keccak256Hash(code)
				acct.CodeHash = bytes.Clone(h.Bytes())
			}
			return 10, nil
		}).AnyTimes()
		return sf
	}

	newPool := func(t *testing.T, mode string) (*actPool, *stubFrameEvaluator) {
		g := genesis.TestDefault()
		g.AtlanticBlockHeight = 5
		cfg := getActPoolCfg()
		cfg.MinGasPriceStr = "0"
		cfg.FrameTxAdmissionMode = mode
		eval := &stubFrameEvaluator{maxCost: big.NewInt(1_000_000)}
		sf := newStateReader(t)
		apIface, err := NewActPool(g, sf, cfg, WithPrivateValidator(eval))
		require.NoError(t, err)
		t.Cleanup(func() { _ = apIface.Stop(ctx) })
		return apIface.(*actPool), eval
	}

	t.Run("invalid mode fails fast in NewActPool", func(t *testing.T) {
		g := genesis.TestDefault()
		cfg := getActPoolCfg()
		cfg.FrameTxAdmissionMode = "bogus"
		_, err := NewActPool(g, newStateReader(t), cfg)
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid frameTxAdmissionMode")
	})

	t.Run("off mode rejects FrameTxs at pool/relay checks while allowing ordinary transfers and consensus Validate", func(t *testing.T) {
		r := require.New(t)
		ap, eval := newPool(t, FrameTxAdmissionModeOff)
		r.Equal(evm.FrameTxAdmissionModeOff, ap.FrameTxAdmissionMode())

		officialTx := buildTestFrameTx(t, deleg7851Eth, 0, nil)
		sponsoredTx := buildTestFrameTx(t, deleg7851Eth, 0, &payerEth)

		r.ErrorIs(ap.Add(ctx, officialTx), action.ErrFrameTxAdmissionDisabled)
		r.ErrorIs(ap.Add(ctx, sponsoredTx), action.ErrFrameTxAdmissionDisabled)
		r.ErrorIs(ap.CheckFrameTxAcceptable(ctx, officialTx, deleg7851Io, big.NewInt(1)), action.ErrFrameTxAdmissionDisabled)
		r.ErrorIs(ap.CheckFrameTxReplacement(officialTx), action.ErrFrameTxAdmissionDisabled)
		r.ErrorIs(ap.CheckFrameTxRelayNonceWindow(deleg7851Io, 0), action.ErrFrameTxAdmissionDisabled)
		r.Zero(eval.calls, "off mode must reject before calling evaluator")

		// Ordinary transfers continue to work normally.
		r.NoError(ap.Add(ctx, signedTransferFrom(t, 6)))

		// Consensus Validate remains untouched.
		r.NoError(ap.Validate(ctx, officialTx))
		r.NoError(ap.Validate(ctx, sponsoredTx))
	})

	t.Run("official mode accepts official self-paid accounts and rejects custom or sponsored FrameTxs", func(t *testing.T) {
		r := require.New(t)
		ap, eval := newPool(t, FrameTxAdmissionModeOfficial)
		r.Equal(evm.FrameTxAdmissionModeOfficial, ap.FrameTxAdmissionMode())

		// Delegated 0xef0100, locked 0xef0101, and direct official IoTeXPQAccount succeed.
		for name, tc := range map[string]struct {
			eth common.Address
			io  address.Address
		}{
			"eip7702": {deleg7702Eth, deleg7702Io},
			"eip7851": {deleg7851Eth, deleg7851Io},
			"direct":  {directEth, directIo},
		} {
			eval.payer = tc.io
			nonce, err := ap.GetPendingNonce(tc.io.String())
			r.NoError(err, name)
			tx := buildTestFrameTx(t, tc.eth, nonce, nil)
			r.NoError(ap.CheckFrameTxAcceptable(ctx, tx, tc.io, big.NewInt(1_000_000)), name)
			r.NoError(ap.Add(ctx, tx), name)
		}

		// Custom VERIFY contract is rejected at Add and CheckFrameTxAcceptable without calling evaluator.
		callsBefore := eval.calls
		eval.payer = customIo
		customNonce, err := ap.GetPendingNonce(customIo.String())
		r.NoError(err)
		customTx := buildTestFrameTx(t, customEth, customNonce, nil)
		r.ErrorIs(ap.Add(ctx, customTx), action.ErrFrameTxPolicyRejected)
		r.ErrorIs(ap.CheckFrameTxAcceptable(ctx, customTx, customIo, big.NewInt(1_000_000)), action.ErrFrameTxPolicyRejected)
		r.Equal(callsBefore, eval.calls)

		// Third-party paymaster (official sender + custom payer, or custom sender + official payer) is rejected.
		delegNonce, err := ap.GetPendingNonce(deleg7851Io.String())
		r.NoError(err)
		officialSenderSponsored := buildTestFrameTx(t, deleg7851Eth, delegNonce, &payerEth)
		customSenderOfficialPayer := buildTestFrameTx(t, customEth, customNonce, &directEth)
		for _, selp := range []*action.SealedEnvelope{officialSenderSponsored, customSenderOfficialPayer} {
			r.ErrorIs(ap.Add(ctx, selp), action.ErrFrameTxPolicyRejected)
			r.ErrorIs(ap.CheckFrameTxAcceptable(ctx, selp, payerIo, big.NewInt(1_000_000)), action.ErrFrameTxPolicyRejected)
			r.ErrorIs(ap.CheckFrameTxReplacement(selp), action.ErrFrameTxPolicyRejected)
		}
		r.Equal(callsBefore, eval.calls)

		// Codeless EOA SET_DELEGATE in official mode requires atomic IoTeXPQAccount initialization.
		accountABI := pq.IoTeXPQAccountABI()
		singleInitCD, err := accountABI.Pack("initializeSingle", uint16(0x0002), make([]byte, 32), uint64(100), make([]byte, 64))
		r.NoError(err)
		hybridInitCD, err := accountABI.Pack("initializeHybrid", uint16(0x0002), make([]byte, 32), uint16(0x0012), make([]byte, 48), true, uint64(100), make([]byte, 64), make([]byte, 64))
		r.NoError(err)
		setDelData := append(append([]byte(nil), types.FrameTxSetDelegateSelector...), singletonAddr.Bytes()...)
		buildEOAUpgradeTx := func(nonce uint64, bodyFrames ...types.Frame) *action.SealedEnvelope {
			secpV := params.Secp256k1VerifierAddress
			proofData := make([]byte, 64+65)
			copy(proofData[:32], types.AddressClaimKey(codelessEOAEth).Bytes())
			frames := []types.Frame{
				{Mode: types.ModeProof, Target: &secpV, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: proofData},
				{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
			}
			frames = append(frames, bodyFrames...)
			ethTx := types.NewTx(&types.FrameTx{
				ChainID: uint256.NewInt(4689),
				Nonce:   nonce,
				Sender:  codelessEOAEth,
				Fees: types.Fees{
					MaxFee:               uint256.NewInt(1_000_000_000_000_000),
					MaxPriorityFeePerGas: uint256.NewInt(1),
				},
				Frames: frames,
			})
			selp, serr := action.NewFrameTxSealedEnvelope(1, 4689, ethTx)
			r.NoError(serr)
			return selp
		}

		eval.payer = codelessEOAIo
		eoaNonce, err := ap.GetPendingNonce(codelessEOAIo.String())
		r.NoError(err)
		for name, badUpgrade := range map[string]*action.SealedEnvelope{
			"standalone_set_delegate": buildEOAUpgradeTx(eoaNonce,
				types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: setDelData},
			),
			"non_atomic_set_delegate_init": buildEOAUpgradeTx(eoaNonce,
				types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: setDelData},
				types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 2_000_000}, Value: new(uint256.Int), Data: singleInitCD},
			),
			"atomic_set_delegate_non_init_selector": buildEOAUpgradeTx(eoaNonce,
				types.Frame{Mode: types.ModeSender, Flags: types.AtomicBatchFlag, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: setDelData},
				types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int), Data: append([]byte{0xde, 0xad, 0xbe, 0xef}, make([]byte, 128)...)},
			),
		} {
			r.ErrorIs(ap.Add(ctx, badUpgrade), action.ErrFrameTxPolicyRejected, name)
			r.ErrorIs(ap.CheckFrameTxAcceptable(ctx, badUpgrade, codelessEOAIo, big.NewInt(1_000_000)), action.ErrFrameTxPolicyRejected, name)
		}
		r.Equal(callsBefore, eval.calls, "rejected codeless-EOA upgrades must fail before evaluator")

		atomicSingleUpgrade := buildEOAUpgradeTx(eoaNonce,
			types.Frame{Mode: types.ModeSender, Flags: types.AtomicBatchFlag, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: setDelData},
			types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 2_000_000}, Value: new(uint256.Int), Data: singleInitCD},
		)
		r.NoError(ap.CheckFrameTxAcceptable(ctx, atomicSingleUpgrade, codelessEOAIo, big.NewInt(1_000_000)))
		r.NoError(ap.Add(ctx, atomicSingleUpgrade))

		atomicHybridUpgrade := buildEOAUpgradeTx(eoaNonce+1,
			types.Frame{Mode: types.ModeSender, Flags: types.AtomicBatchFlag, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int), Data: setDelData},
			types.Frame{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 3_000_000}, Value: new(uint256.Int), Data: hybridInitCD},
		)
		r.NoError(ap.CheckFrameTxAcceptable(ctx, atomicHybridUpgrade, codelessEOAIo, big.NewInt(1_000_000)))

		// Consensus Validate remains untouched for custom & sponsored FrameTxs.
		r.NoError(ap.Validate(ctx, customTx))
		r.NoError(ap.Validate(ctx, officialSenderSponsored))
	})

	t.Run("all and empty modes preserve default behavior", func(t *testing.T) {
		for _, rawMode := range []string{"", FrameTxAdmissionModeAll} {
			r := require.New(t)
			ap, eval := newPool(t, rawMode)
			r.Equal(evm.FrameTxAdmissionModeAll, ap.FrameTxAdmissionMode())

			eval.payer = customIo
			customNonce, err := ap.GetPendingNonce(customIo.String())
			r.NoError(err)
			r.NoError(ap.Add(ctx, buildTestFrameTx(t, customEth, customNonce, nil)))

			eval.payer = payerIo
			delegNonce, err := ap.GetPendingNonce(deleg7851Io.String())
			r.NoError(err)
			r.NoError(ap.Add(ctx, buildTestFrameTx(t, deleg7851Eth, delegNonce, &payerEth)))
		}
	})
}

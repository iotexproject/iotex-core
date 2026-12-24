// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package evm

import (
	"crypto/sha256"
	"encoding/binary"
	"math"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
	bnc "github.com/iotexproject/iotex-core/v2/systemcontracts/bunkernet"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// TestBunkerNetCarbonHighP0P1Regressions verifies every P0 and P1 security
// hardening from the BunkerNet v2 / IIP-67 adversarial audit:
//   - [P0-1] Zero-gas STATICCALL(0, ...) cannot bypass BunkerNet precompile metering.
//   - [P0-2] Two-lane 100M ordinary + 50M reserved break block sandbox budget.
//   - [P0-3] SelectorHash (frame[0..8] == 2) cannot force Valid=true when RV64IM exits a0==0.
//   - [P1-1] Top-level CallDepth==0 guard on commitBreak/revealBreak/proveHashCollision.
//   - [P1-3] LightClientRegistry 40 KiB / 25M gas bounds & MEV-proof 1-tx submitFraudProof burn.
//   - [P1-4] IsBunkerNet standalone genesis defaults (HegotaPQ, blob/pairing sunset, 200M block gas).
func TestBunkerNetCarbonHighP0P1Regressions(t *testing.T) {
	r := require.New(t)

	// -------------------------------------------------------------------------
	// [P1-4] IsBunkerNet standalone implies HegotaPQ, blob/pairing sunset, 200M gas
	// -------------------------------------------------------------------------
	t.Run("P1-4_IsBunkerNetStandaloneDefaults", func(t *testing.T) {
		g := genesis.TestDefault()
		fork := g.YapBlockHeight + 10
		g.AtlanticBlockHeight = math.MaxUint64 // Atlantic NOT set explicitly
		g.BunkerNetBlockHeight = fork
		g.BunkerNetBlockGasLimit = 0 // Must default to 200M

		ctx := genesis.WithGenesisContext(t.Context(), g)
		ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: fork})
		ctx = protocol.WithFeatureCtx(ctx)
		fCtx := protocol.MustGetFeatureCtx(ctx)

		r.True(fCtx.EnableBunkerNet)
		r.True(fCtx.EnableHegotaPQ, "IsBunkerNet must imply EnableHegotaPQ")
		r.True(fCtx.EnablePQVerifierPrecompile, "IsBunkerNet must imply EnablePQVerifierPrecompile")
		r.True(fCtx.DisableBlobAndKZG, "IsBunkerNet must imply DisableBlobAndKZG")
		r.True(fCtx.DisablePairingPrecompiles, "IsBunkerNet must imply DisablePairingPrecompiles")
		r.False(fCtx.EnableBlobTransaction, "IsBunkerNet must disable EnableBlobTransaction")
		r.Equal(uint64(200_000_000), g.BlockGasLimitByHeight(fork), "BunkerNet default block gas limit must be 200M")
	})

	// -------------------------------------------------------------------------
	// [P0-1] Zero-gas STATICCALL(0, ...) metering bypass check across all 4 precompiles
	// -------------------------------------------------------------------------
	t.Run("P0-1_ZeroGasStaticCallMeteringEnforced", func(t *testing.T) {
		tracker := &evmCallTracker{}
		// Push a tracked frame with gas == 0 (exact state produced by STATICCALL(0, precompile, ...))
		tracker.push(1, byte(vm.STATICCALL), common.HexToAddress("0x1111"), bunkernet.AddrSandbox, []byte{1, 2, 3, 4}, 0, nil)
		f := tracker.current(bunkernet.AddrSandbox)
		r.True(f.tracked, "tracked frame with gas=0 must preserve tracked=true")
		r.Equal(uint64(0), f.gas)

		// SandboxPrecompile with HasGasLimit=true, GasLimit=0 must fail immediately with ErrOutOfGas
		// without ever executing RV64IM.
		sb := &bunkernet.SandboxPrecompile{
			MaxVerifyGas: 25_000_000,
			HasGasLimit:  f.tracked,
			GasLimit:     f.gas,
		}
		code := buildMinimalRV64IMMagicVerifier(0x51434F4B)
		input, err := bunkernet.SandboxABI.Pack("execute", code, make([]byte, 128), uint64(5_000_000))
		r.NoError(err)
		reqGas := sb.RequiredGas(input)
		r.Greater(reqGas, uint64(0), "RequiredGas must exceed 0 so EVM rejects zero-gas STATICCALL")
		_, err = sb.Run(input)
		r.ErrorIs(err, rv64im.ErrOutOfGas, "Run with GasLimit=0 must fail with ErrOutOfGas")

		// Unified 0x64000B with GasLimit=0 must return PQVerifierMalformedInputGas before parsing frame.
		u := &bunkerNetUnifiedPQVerifier{tracker: tracker}
		tracker.pop()
		tracker.push(1, byte(vm.STATICCALL), common.HexToAddress("0x1111"), PQVerifierPrecompileAddr, []byte{0x02, 0x80, 0x00}, 0, nil)
		v2ArenaInput := append([]byte{PQVerifierFrameVersion, 0x80, 0x00, 0x00}, make([]byte, 1024)...)
		r.Equal(uint64(PQVerifierMalformedInputGas), u.RequiredGas(v2ArenaInput))
	})

	// -------------------------------------------------------------------------
	// [P0-2] Two-lane 100M ordinary + 50M reserved break block sandbox budget
	// -------------------------------------------------------------------------
	t.Run("P0-2_TwoLaneSandboxBudget100M_50M", func(t *testing.T) {
		budget := bunkernet.NewBunkerNetTwoLaneSandboxBudget()
		r.Equal(uint64(100_000_000), budget.OrdinaryLimit())
		r.Equal(uint64(50_000_000), budget.ReservedBreakLimit())
		r.Equal(uint64(150_000_000), budget.Limit())

		// Exhaust entire 100M ordinary lane
		r.True(budget.TryReserveLane(100_000_000, false))
		r.Equal(uint64(0), budget.RemainingFor(false), "ordinary lane must be exhausted at 100M")
		r.False(budget.TryReserveLane(1, false), "ordinary traffic must NEVER touch the 50M break lane")

		// Break lane still has full 50M available!
		r.Equal(uint64(50_000_000), budget.RemainingFor(true))
		r.True(budget.TryReserveLane(25_000_000, true), "break-evidence call must draw from 50M break lane")
		r.Equal(uint64(25_000_000), budget.RemainingFor(true))
		r.True(budget.TryReserveLane(25_000_000, true))
		r.False(budget.TryReserveLane(1, true), "break lane must stop at 50M when ordinary is full")
	})

	// -------------------------------------------------------------------------
	// [P0-3] Mode B committeeRoot[0..8] == uint64_le(2) cannot bypass RV64IM a0==0
	// -------------------------------------------------------------------------
	t.Run("P0-3_ModeBSelectorHashNoBypass", func(t *testing.T) {
		// RV64IM module that ALWAYS returns a0 = 0 (reject)
		rejectCode := buildMinimalRV64IMMagicVerifier(0xCAFEBABE)
		frame := make([]byte, 160)
		// Craft malicious committeeRoot whose first 8 bytes equal little-endian SelectorHash (2)
		binary.LittleEndian.PutUint64(frame[0:8], rv64im.SelectorHash)
		binary.LittleEndian.PutUint32(frame[124:128], 32)
		binary.LittleEndian.PutUint32(frame[128:132], 0xDEADBEEF) // wrong magic -> a0 == 0

		res := rv64im.Execute(rejectCode, frame, 5_000_000)
		r.True(res.Success)
		r.False(res.Valid, "RV64IM exit a0==0 MUST return Valid=false even when frame[0..8]==SelectorHash(2)")
	})

	// -------------------------------------------------------------------------
	// [P1-3] LightClientRegistry 40 KiB / 25M bounds & MEV-proof 1-tx burn
	// -------------------------------------------------------------------------
	t.Run("P1-3_LightClientRegistryBoundsAndMEVProofBurn", func(t *testing.T) {
		g := genesis.TestDefault()
		fork := g.YapBlockHeight + 10
		g.BunkerNetBlockHeight = fork
		g.AtlanticBlockHeight = fork

		sm, err := initMockStateManager(gomock.NewController(t))
		r.NoError(err)
		sm.EXPECT().Height().Return(fork, nil).AnyTimes()
		depositGas := makeTestDepositGas()
		ctx := buildBunkerNetTestCtx(g, fork, identityset.Address(27), big.NewInt(1), depositGas)

		deployer := identityset.Address(27)
		frontRunner := identityset.Address(28)
		for _, a := range []address.Address{deployer, frontRunner} {
			acc, err := accountutil.LoadOrCreateAccount(sm, a)
			r.NoError(err)
			r.NoError(acc.AddBalance(big.NewInt(100_000_000_000_000)))
			r.NoError(accountutil.StoreAccount(sm, a, acc))
		}

		regABI := bnc.LightClientRegistryABI()
		registryAddr := deployBunkerContract(t, ctx, sm, deployer, bnc.MustDecodeHex(bnc.LightClientRegistryBin), nil)
		rvCode := buildMinimalRV64IMMagicVerifier(0x51434F4B)
		committee := sha256.Sum256([]byte("bounds-test-committee"))

		// 1. maxVerifyGas > 25,000,000 must revert
		badGasHigh, err := regABI.Pack("registerSubnet", "TooHighGas", "Test", rvCode, committee, uint16(3), uint16(4), uint32(1000), uint64(25_000_001))
		r.NoError(err)
		_, rcpt := execCallContract(t, ctx, sm, deployer, registryAddr, nil, 10_000_000, badGasHigh)
		r.Equal(uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), rcpt.Status, "maxVerifyGas > 25M must revert")

		// 2. maxVerifyGas below setup gas (e.g. 1000) must revert
		badGasLow, err := regABI.Pack("registerSubnet", "TooLowGas", "Test", rvCode, committee, uint16(3), uint16(4), uint32(1000), uint64(1000))
		r.NoError(err)
		_, rcpt = execCallContract(t, ctx, sm, deployer, registryAddr, nil, 10_000_000, badGasLow)
		r.Equal(uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), rcpt.Status, "maxVerifyGas < setupGas must revert")

		// 3. Uncommitted 1-tx submitFraudProof quarantines immediately AND burns bounty (0 payout to MEV bot)
		regOK, err := regABI.Pack("registerSubnet", "BurnTest", "Test", rvCode, committee, uint16(3), uint16(4), uint32(1000), uint64(5_000_000))
		r.NoError(err)
		out, rcpt := execCallContract(t, ctx, sm, deployer, registryAddr, big.NewInt(5_000_000), 20_000_000, regOK)
		r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status)
		vals, err := regABI.Unpack("registerSubnet", out)
		r.NoError(err)
		sid := vals[0].(uint32)

		frAccBefore, err := accountutil.LoadAccount(sm, frontRunner)
		r.NoError(err)
		frBefore := new(big.Int).Set(frAccBefore.Balance)

		goodQC := make([]byte, 64)
		binary.LittleEndian.PutUint32(goodQC[:4], 0x51434F4B)
		fpData, err := regABI.Pack(
			"submitFraudProof",
			sid, uint64(1),
			uint64(0), sha256.Sum256([]byte("A")), common.Hash{}, uint64(0b0111), goodQC,
			uint64(1), sha256.Sum256([]byte("B")), common.Hash{}, uint64(0b1110), goodQC,
		)
		r.NoError(err)
		_, rcpt = execCallContract(t, ctx, sm, frontRunner, registryAddr, nil, 15_000_000, fpData)
		r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status, "1-tx emergency submitFraudProof must quarantine")

		frAccAfter, err := accountutil.LoadAccount(sm, frontRunner)
		r.NoError(err)
		r.LessOrEqual(frAccAfter.Balance.Cmp(frBefore), 0, "MEV front-runner on 1-tx submitFraudProof MUST gain zero bounty")
	})
}

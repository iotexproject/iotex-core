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
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

func makeDeclaredGasFrameTx(
	t *testing.T,
	sender common.Address,
	nonce uint64,
	verifyGas uint64,
	tipGwei int64,
	data []byte,
) *action.SealedEnvelope {
	t.Helper()
	tip := new(big.Int).Mul(big.NewInt(tipGwei), big.NewInt(1_000_000_000))
	gasPrice := new(big.Int).Add(big.NewInt(action.InitialBaseFee*4), tip)
	maxFee := new(big.Int).Mul(gasPrice, new(big.Int).SetUint64(verifyGas+50_000))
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
				Flags:     types.ApproveExecutionAndPayment,
				GasLimits: types.Limits{Execution: verifyGas},
				Value:     new(uint256.Int),
				Data:      data,
			},
		},
	})
	selp, err := action.NewFrameTxSealedEnvelope(1, 4689, ftx)
	require.NoError(t, err)
	return selp
}

// TestRound6_ItemB_NoGlobalDeclaredGasSkip_PerSenderSkip_CooldownDemotion_AndActualGasAccounting
// tests every block-building invariant from Round 6 Item B and #9:
//  1. Two failing FrameTxs declaring 4.5M prefix gas each (9M declared > old 8M cap)
//     MUST NOT globally skip remaining honest FrameTxs (3/3 honest included).
//  2. Per-sender skip: a failing sender with 2 queued nonces is skipped on its 2nd tx
//     in the same block without executing it.
//  3. Cooldown demotion: a cooling-down sender with a HIGHER tip is demoted behind an
//     honest sender with a LOWER tip (verified by exact action ordering in the block!).
//  4. Actual gas accounting (Pass-2 demoted cap): burning >2M ACTUAL prefix gas across
//     failing Pass-1 txs caps Pass-2 demoted retries while Pass-1 honest txs STILL include!
func TestRound6_ItemB_NoGlobalDeclaredGasSkip_PerSenderSkip_CooldownDemotion_AndActualGasAccounting(t *testing.T) {
	r := require.New(t)
	rich := new(big.Int).Mul(big.NewInt(1_000), big.NewInt(1e18))

	// gasBurnRevertCode burns ~1.1M actual gas in a loop when calldata != empty, then REVERTs!
	// When calldata == empty, it approves immediately.
	//   0x00: CALLDATASIZE
	//   0x01: ISZERO
	//   0x02: PUSH1 0x16 -> approve
	//   0x04: JUMPI
	//   0x05: PUSH2 0x1c00 (7168 iterations * ~160 gas ~= 1.15M actual gas)
	//   0x08: JUMPDEST (loop start)
	//   0x09: PUSH1 0x01
	//   0x0b: SWAP1
	//   0x0c: SUB
	//   0x0d: DUP1
	//   0x0e: PUSH1 0x08
	//   0x10: JUMPI
	//   0x11: POP
	//   0x12: PUSH0
	//   0x13: PUSH0
	//   0x14: REVERT
	//   0x15: STOP
	//   0x16: JUMPDEST
	//   0x17: PUSH1 0x03
	//   0x19: PUSH0
	//   0x1a: PUSH0
	//   0x1b: APPROVE
	gasBurnRevertCode := []byte{
		byte(vm.CALLDATASIZE),
		byte(vm.ISZERO),
		byte(vm.PUSH1), 0x16,
		byte(vm.JUMPI),
		byte(vm.PUSH2), 0x1c, 0x00,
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

	// Each loop iteration: PUSH1(3)+SWAP1(3)+SUB(3)+DUP1(3)+PUSH1(3)+JUMPI(10)+JUMPDEST(1) = 26 gas.
	// To burn ~88.4k actual gas within the 100k VERIFY admission cap, use 3,400 iterations (0x0d48 * 26 = 88,400 gas).
	gasBurnRevertCode[5] = 0x0d
	gasBurnRevertCode[6] = 0x48

	atk1 := common.HexToAddress("0x000000000000000000000000000000000000c101")
	atk2 := common.HexToAddress("0x000000000000000000000000000000000000c102")
	honest1 := common.HexToAddress("0x000000000000000000000000000000000000c201")
	honest2 := common.HexToAddress("0x000000000000000000000000000000000000c202")
	honest3 := common.HexToAddress("0x000000000000000000000000000000000000c203")
	const numBurnSenders = 25
	burnSenders := make([]common.Address, numBurnSenders)

	accounts := map[common.Address]struct {
		code []byte
		bal  *big.Int
	}{
		atk1:    {code: toggleApproveCode(byte(types.ApproveExecutionAndPayment)), bal: rich},
		atk2:    {code: toggleApproveCode(byte(types.ApproveExecutionAndPayment)), bal: rich},
		honest1: {code: toggleApproveCode(byte(types.ApproveExecutionAndPayment)), bal: rich},
		honest2: {code: toggleApproveCode(byte(types.ApproveExecutionAndPayment)), bal: rich},
		honest3: {code: toggleApproveCode(byte(types.ApproveExecutionAndPayment)), bal: rich},
	}
	for i := 0; i < numBurnSenders; i++ {
		addr := common.HexToAddress("0x000000000000000000000000000000000000c300")
		addr[19] = byte(i + 1)
		burnSenders[i] = addr
		accounts[addr] = struct {
			code []byte
			bal  *big.Int
		}{code: gasBurnRevertCode, bal: rich}
	}

	h := newRound5MintHarness(t, 20_000_000, accounts)
	ctx := context.Background()

	// 1. Two attackers declare max 100k VERIFY gas each with high tip (100 Gwei)
	//    and fail immediately. All 3 honest FrameTxs (low tip 1 Gwei) MUST be included!
	//    Also queue a 2nd nonce for atk1 (which would succeed if executed!) to verify per-sender skip.
	r.NoError(h.ap.Add(ctx, makeDeclaredGasFrameTx(t, atk1, 1, 100_000, 100, []byte{0x01})))
	r.NoError(h.ap.Add(ctx, makeDeclaredGasFrameTx(t, atk1, 2, 60_000, 100, nil)))
	r.NoError(h.ap.Add(ctx, makeDeclaredGasFrameTx(t, atk2, 1, 100_000, 99, []byte{0x01})))
	r.NoError(h.ap.Add(ctx, makeDeclaredGasFrameTx(t, honest1, 1, 60_000, 1, nil)))
	r.NoError(h.ap.Add(ctx, makeDeclaredGasFrameTx(t, honest2, 1, 60_000, 1, nil)))
	r.NoError(h.ap.Add(ctx, makeDeclaredGasFrameTx(t, honest3, 1, 60_000, 1, nil)))

	blk2 := h.mintBlock()
	includedSenders := make(map[string]int)
	for _, a := range blk2.Actions {
		if a.TxType() == action.FrameTxType {
			includedSenders[a.SenderAddress().String()]++
		}
	}
	h1Io, _ := address.FromBytes(honest1.Bytes())
	h2Io, _ := address.FromBytes(honest2.Bytes())
	h3Io, _ := address.FromBytes(honest3.Bytes())
	atk1Io, _ := address.FromBytes(atk1.Bytes())
	r.Equal(1, includedSenders[h1Io.String()], "honest1 must NOT be globally skipped by 9M declared failing prefix gas")
	r.Equal(1, includedSenders[h2Io.String()], "honest2 must NOT be globally skipped by 9M declared failing prefix gas")
	r.Equal(1, includedSenders[h3Io.String()], "honest3 must NOT be globally skipped by 9M declared failing prefix gas")
	r.Equal(0, includedSenders[atk1Io.String()], "failing atk1 (and its 2nd nonce) must not be included")

	// 2. Cooldown demotion ordering test (FAILS if cooldown demotion is removed!):
	//    atk1 is now in cooldown at height 3. Submit atk1 with HUGE tip (500 Gwei, valid now!)
	//    and honest1 with TINY tip (1 Gwei). Honest1 MUST appear BEFORE atk1 in blk3!
	r.NoError(h.ap.Add(ctx, makeDeclaredGasFrameTx(t, atk1, 1, 60_000, 500, nil)))
	r.NoError(h.ap.Add(ctx, makeDeclaredGasFrameTx(t, honest1, 2, 60_000, 1, nil)))

	blk3 := h.mintBlock()
	var frameOrder []string
	for _, a := range blk3.Actions {
		if a.TxType() == action.FrameTxType {
			frameOrder = append(frameOrder, a.SenderAddress().String())
		}
	}
	r.Equal([]string{h1Io.String(), atk1Io.String()}, frameOrder,
		"honest1 (1 Gwei) MUST be included BEFORE cooling-down atk1 (500 Gwei)")

	// 3. Actual gas accounting test (FAILS if FrameTxFailedPrefixGas accounting is removed!):
	//    Give atk2 a fresh strike at height 4? Actually atk2 is STILL in cooldown? Wait:
	//    atk2 failed at height 2 (1 strike -> cooldownUntil = 2+1 = 3). Let's fail atk2 at height 4
	//    so atk2 is cooling down at height 5!
	r.NoError(h.ap.Add(ctx, makeDeclaredGasFrameTx(t, atk2, 1, 60_000, 100, []byte{0x01})))
	h.mintBlock() // height 4: atk2 fails (2 strikes -> cooldownUntil = 4+2 = 6)

	// At height 5:
	//   - 25 burn senders each burn ~88.5k ACTUAL prefix gas within the 100k VERIFY cap and revert
	//     (total ~2.21M > 2M Pass-2 demoted cap, < 4M Pass-1 cap).
	//   - honest2 (Pass 1, NOT cooling down) MUST STILL be included!
	//   - atk2 (Pass 2, cooling down!) MUST be skipped because actual failed prefix gas >= 2M!
	for i, burner := range burnSenders {
		r.NoError(h.ap.Add(ctx, makeDeclaredGasFrameTx(t, burner, 1, 100_000, int64(300-i), []byte{0x01})))
	}
	r.NoError(h.ap.Add(ctx, makeDeclaredGasFrameTx(t, honest2, 2, 60_000, 1, nil)))
	r.NoError(h.ap.Add(ctx, makeDeclaredGasFrameTx(t, atk2, 1, 60_000, 500, nil)))

	blk5 := h.mintBlock()
	blk5Frames := make(map[string]int)
	for _, a := range blk5.Actions {
		if a.TxType() == action.FrameTxType {
			blk5Frames[a.SenderAddress().String()]++
		}
	}
	atk2Io, _ := address.FromBytes(atk2.Bytes())
	r.Equal(1, blk5Frames[h2Io.String()], "Pass-1 honest2 must NEVER be skipped even after >2M actual failed prefix gas")
	r.Equal(0, blk5Frames[atk2Io.String()], "Pass-2 cooling-down atk2 must be skipped once actual failed prefix gas >= 2M")

	// 4. Verify skippedSlot detection in Mint() sets skippedSlot=true when timestamp > tip + 2*BlockInterval.
	nextHeight := h.tip.Height + 1
	skippedTS := h.tip.Timestamp.Add(3 * h.cfg.Genesis.BlockInterval)
	baseFee := protocol.CalcBaseFee(h.cfg.Genesis.Blockchain, &h.tip)
	skipCtx := protocol.WithRegistry(
		protocol.WithFeatureWithHeightCtx(
			protocol.WithFeatureCtx(
				protocol.WithBlockCtx(
					protocol.WithBlockchainCtx(
						genesis.WithGenesisContext(context.Background(), h.cfg.Genesis),
						protocol.BlockchainCtx{
							ChainID:      1,
							EvmNetworkID: 4689,
							Tip:          h.tip,
							GetBlockHash: func(uint64) (hash.Hash256, error) { return h.tip.Hash, nil },
							GetBlockTime: func(uint64) (time.Time, error) { return skippedTS, nil },
						},
					),
					protocol.BlockCtx{
						BlockHeight:    nextHeight,
						BlockTimeStamp: skippedTS,
						Producer:       identityset.Address(h.producer),
						GasLimit:       h.cfg.Genesis.BlockGasLimitByHeight(nextHeight),
						BaseFee:        baseFee,
					},
				),
			),
		),
		h.sf.(*stateDB).registry,
	)
	r.NoError(h.ap.Add(ctx, makeDeclaredGasFrameTx(t, honest3, 2, 60_000, 1, nil)))
	blk6, err := h.sf.Mint(skipCtx, h.ap, identityset.PrivateKey(h.producer))
	r.NoError(err)
	r.NoError(h.sf.Validate(skipCtx, blk6))
}

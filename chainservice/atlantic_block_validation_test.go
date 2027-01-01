// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package chainservice

import (
	"bytes"
	"context"
	"errors"
	"math"
	"math/big"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/mohae/deepcopy"
	"github.com/stretchr/testify/require"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/config"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
)

// TestAtlanticCrossNodeMintAndValidate runs real cross-node block production
// (nodeA.MintNewBlock -> nodeB.ValidateBlock) across the Atlantic activation
// boundary on BOTH StateDB and Erigon backends, exercising:
//   - real NewFrameTxAdmissionValidator + ValidateFrameTxBroadcast
//   - Atlantic height system contract deployment (FrameTxExpiryVerifier)
//   - atomic EOA upgrade to EIP-7851 (0xef0101 || impl) via Type 0x06 FrameTx
//   - FrameTx receipt Payer + FrameReceipts consensus agreement
//   - native IoTeX Transfer directly crediting an upgraded 0xef0101 PQ account
func TestAtlanticCrossNodeMintAndValidate(t *testing.T) {
	for _, useErigon := range []bool{false, true} {
		name := "StateDB"
		if useErigon {
			name = "Erigon"
		}
		t.Run(name, func(t *testing.T) {
			r := require.New(t)

			newNode := func() *ChainService {
				dir := t.TempDir()
				cfg := deepcopy.Copy(config.Default).(config.Config)
				cfg.Consensus.Scheme = config.NOOPScheme
				cfg.Chain.ID = 1
				cfg.Chain.EVMNetworkID = 4689
				cfg.Chain.ProducerPrivKey = identityset.PrivateKey(0).HexString()
				cfg.Chain.ChainDBPath = filepath.Join(dir, "chain.db")
				cfg.Chain.TrieDBPath = filepath.Join(dir, "trie.db")
				cfg.Chain.TrieDBPatchFile = ""
				cfg.Chain.IndexDBPath = filepath.Join(dir, "index.db")
				cfg.Chain.BloomfilterIndexDBPath = filepath.Join(dir, "bloom.db")
				cfg.Chain.CandidateIndexDBPath = filepath.Join(dir, "cand.db")
				cfg.Chain.StakingIndexDBPath = filepath.Join(dir, "staking.db")
				cfg.Chain.ContractStakingIndexDBPath = filepath.Join(dir, "cstaking.db")
				cfg.Chain.SGDIndexDBPath = filepath.Join(dir, "sgd.db")
				cfg.Chain.BlobStoreDBPath = filepath.Join(dir, "blob.db")
				cfg.ActPool.MinGasPriceStr = "0"
				cfg.ActPool.Store = nil
				if useErigon {
					cfg.Chain.HistoryIndexPath = filepath.Join(dir, "erigon")
				}
				g := genesis.TestDefault()
				g.PacificBlockHeight = 0
				g.AleutianBlockHeight = 0
				g.BeringBlockHeight = 0
				g.CookBlockHeight = 0
				g.DardanellesBlockHeight = 0
				g.DaytonaBlockHeight = 0
				g.EasterBlockHeight = 0
				g.FairbankBlockHeight = 0
				g.FbkMigrationBlockHeight = 0
				g.GreenlandBlockHeight = 0
				g.HawaiiBlockHeight = 0
				g.IcelandBlockHeight = 0
				g.JutlandBlockHeight = 0
				g.KamchatkaBlockHeight = 0
				g.LordHoweBlockHeight = 0
				g.MidwayBlockHeight = 0
				g.NewfoundlandBlockHeight = 0
				g.OkhotskBlockHeight = 0
				g.PalauBlockHeight = 0
				g.QuebecBlockHeight = 0
				g.RedseaBlockHeight = 0
				g.SumatraBlockHeight = 0
				g.TsunamiBlockHeight = 0
				g.UpernavikBlockHeight = 0
				g.VanuatuBlockHeight = 1
				g.WakeBlockHeight = 1
				g.XinguBlockHeight = 1
				g.XinguBetaBlockHeight = 1
				g.YapBlockHeight = 1
				g.YapBetaBlockHeight = 1
				g.ZanzibarBlockHeight = math.MaxUint64
				g.ZanzibarBetaBlockHeight = math.MaxUint64
				g.ZanzibarGammaBlockHeight = math.MaxUint64
				g.AtlanticBlockHeight = 2
				g.InitBalanceMap[identityset.Address(28).String()] = "100000000000000000000000"
				cfg.Genesis = g

				cs, err := NewBuilder(cfg).Build()
				r.NoError(err)
				ctx := context.Background()
				r.NoError(cs.Start(ctx))
				t.Cleanup(func() { _ = cs.Stop(ctx) })
				return cs
			}

			nodeA := newNode()
			nodeB := newNode()

			mintAndCrossValidate := func(ts time.Time) *block.Block {
				blk, err := nodeA.Blockchain().MintNewBlock(ts)
				r.NoError(err)
				r.NoError(nodeA.Blockchain().CommitBlock(blk))
				nodeA.ActionPool().Reset()

				// Clear cached receipts so nodeB MUST re-execute every tx from scratch!
				clonePb := blk.ConvertToBlockPb()
				blkForB, err := (&block.Deserializer{}).SetEvmNetworkID(4689).FromBlockProto(clonePb)
				r.NoError(err)
				r.NoError(nodeB.Blockchain().ValidateBlock(blkForB))
				r.NoError(nodeB.Blockchain().CommitBlock(blkForB))
				nodeB.ActionPool().Reset()
				r.Equal(blk.ReceiptRoot(), blkForB.ReceiptRoot(), "nodeA and nodeB receipt roots must match")
				return blk
			}

			baseTime := time.Unix(nodeA.Blockchain().Genesis().Timestamp, 0).Add(10 * time.Second)

			// Fresh EOA alice (ECDSA) that we fund in Block 1 and upgrade via FrameTx in Block 3.
			aliceKey, err := crypto.GenerateKey()
			r.NoError(err)
			aliceEth := crypto.PubkeyToAddress(aliceKey.PublicKey)
			aliceIo, err := address.FromBytes(aliceEth.Bytes())
			r.NoError(err)

			funderKey := identityset.PrivateKey(28)
			funderNonce := uint64(0)

			// 1. Block 1 (height=1, pre-Atlantic): fund alice + deploy a simple 1-byte STOP contract as target impl.
			fundElp := (&action.EnvelopeBuilder{}).SetNonce(funderNonce).SetGasLimit(100_000).
				SetGasPrice(big.NewInt(1_000_000_000_000)).SetChainID(1).
				SetAction(action.NewTransfer(big.NewInt(1e18), aliceIo.String(), nil)).Build()
			fundTsf, err := action.Sign(fundElp, funderKey)
			r.NoError(err)
			funderNonce++
			r.NoError(nodeA.ActionPool().Add(context.Background(), fundTsf))

			// Deploy initcode returning 1-byte runtime (0x5b JUMPDEST): PUSH1 0x5b, PUSH1 0x00, MSTORE8, PUSH1 0x01, PUSH1 0x00, RETURN
			deployCode := []byte{0x60, 0x5b, 0x60, 0x00, 0x53, 0x60, 0x01, 0x60, 0x00, 0xf3}
			deployElp := (&action.EnvelopeBuilder{}).SetNonce(funderNonce).SetGasLimit(500_000).
				SetGasPrice(big.NewInt(1_000_000_000_000)).SetChainID(1).
				SetAction(action.NewExecution(action.EmptyAddress, big.NewInt(0), deployCode)).Build()
			deployExec, err := action.Sign(deployElp, funderKey)
			r.NoError(err)
			deployHash, err := deployExec.Hash()
			r.NoError(err)
			funderNonce++
			r.NoError(nodeA.ActionPool().Add(context.Background(), deployExec))

			blk1 := mintAndCrossValidate(baseTime)
			r.Equal(uint64(1), blk1.Height())
			var implEth common.Address
			for _, rcpt := range blk1.Receipts {
				if rcpt.ActionHash == deployHash && rcpt.ContractAddress != "" && rcpt.Status == uint64(iotextypes.ReceiptStatus_Success) {
					ioAddr, err := address.FromString(rcpt.ContractAddress)
					r.NoError(err)
					implEth = common.BytesToAddress(ioAddr.Bytes())
				}
			}
			r.NotEqual(common.Address{}, implEth, "impl contract must have deployed in Block 1")

			// 2. Block 2 (height=2, Atlantic activation!): deploys FrameTxExpiryVerifier on-chain.
			blk2 := mintAndCrossValidate(baseTime.Add(3 * time.Second))
			r.Equal(uint64(2), blk2.Height())

			// 3. Block 3 (height=3, post-Atlantic): submit Type 0x06 FrameTx upgrading alice to 0xef0101 || impl!
			secpV := params.Secp256k1VerifierAddress
			setDelData := append(bytes.Clone(types.FrameTxSetDelegateSelector), implEth.Bytes()...)
			ftx := &types.FrameTx{
				ChainID: uint256.NewInt(4689),
				Nonce:   0,
				Sender:  aliceEth,
				Fees: types.Fees{
					MaxFee:               uint256.NewInt(1_000_000_000_000_000_000),
					MaxPriorityFeePerGas: uint256.NewInt(1),
				},
				Frames: []types.Frame{
					{Mode: types.ModeProof, Target: &secpV, GasLimits: types.Limits{Execution: 20_000}, Value: new(uint256.Int), Data: make([]byte, 64+65)},
					{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
					{Mode: types.ModeSender, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int), Data: setDelData},
				},
			}
			copy(ftx.Frames[0].Data[:32], types.AddressClaimKey(aliceEth).Bytes())
			sig, err := crypto.Sign(ftx.SigHash().Bytes(), aliceKey)
			r.NoError(err)
			ftx.Frames[0].Data[64] = sig[64]
			copy(ftx.Frames[0].Data[65:129], sig[:64])

			frameSelp, err := action.NewFrameTxSealedEnvelope(1, 4689, types.NewTx(ftx))
			r.NoError(err)
			frameHash, err := frameSelp.Hash()
			r.NoError(err)

			// Real gossip validator passes BEFORE admission, then returns ErrFrameTxAlreadySeen AFTER admission!
			r.NoError(nodeA.ValidateFrameTxBroadcast(frameSelp))
			r.NoError(nodeA.ActionPool().Add(context.Background(), frameSelp))
			r.ErrorIs(nodeA.ValidateFrameTxBroadcast(frameSelp), ErrFrameTxAlreadySeen)

			blk3 := mintAndCrossValidate(baseTime.Add(6 * time.Second))
			r.Equal(uint64(3), blk3.Height())
			var foundFrameRcpt *action.Receipt
			for _, rcpt := range blk3.Receipts {
				if rcpt.ActionHash == frameHash {
					foundFrameRcpt = rcpt
				}
			}
			r.NotNil(foundFrameRcpt, "FrameTx must be minted in Block 3")
			r.Equal(uint64(iotextypes.ReceiptStatus_Success), foundFrameRcpt.Status, "f0=%+v f1=%+v f2=%+v impl=%s", foundFrameRcpt.FrameReceipts[0], foundFrameRcpt.FrameReceipts[1], foundFrameRcpt.FrameReceipts[2], implEth.Hex())
			r.Equal(aliceIo.String(), foundFrameRcpt.Payer)
			r.Len(foundFrameRcpt.FrameReceipts, 3)

			// Verify alice has 0xef0101 || implEth code on BOTH nodeA and nodeB!
			for _, cs := range []*ChainService{nodeA, nodeB} {
				ctx := genesis.WithGenesisContext(context.Background(), cs.Blockchain().Genesis())
				ctx = protocol.WithBlockchainCtx(ctx, protocol.BlockchainCtx{Tip: protocol.TipInfo{Height: 3}})
				ctx = protocol.WithBlockCtx(ctx, protocol.BlockCtx{BlockHeight: 4, BlockTimeStamp: baseTime.Add(9 * time.Second)})
				ctx = protocol.WithFeatureCtx(ctx)
				ws, err := cs.StateFactory().WorkingSet(ctx)
				r.NoError(err)
				code, err := evm.ReadContractCode(ctx, ws, aliceIo)
				ws.Close()
				r.NoError(err)
				r.Equal(types.AddressToEIP7851Delegation(implEth), code)
			}

			// 4. Block 4 (height=4, post-Atlantic): IoTeX native Transfer directly credits alice's 0xef0101 PQ account!
			beforeAcct, err := accountutil.AccountState(context.Background(), nodeB.StateFactory(), aliceIo)
			r.NoError(err)
			creditAmt := big.NewInt(123456)
			nativeElp := (&action.EnvelopeBuilder{}).SetNonce(funderNonce).SetGasLimit(100_000).
				SetGasPrice(big.NewInt(1_000_000_000_000)).SetChainID(1).
				SetAction(action.NewTransfer(creditAmt, aliceIo.String(), nil)).Build()
			funderNonce++
			nativeTsf, err := action.Sign(nativeElp, funderKey)
			r.NoError(err)
			r.NoError(nodeA.ActionPool().Add(context.Background(), nativeTsf))
			blk4 := mintAndCrossValidate(baseTime.Add(9 * time.Second))
			r.Equal(uint64(4), blk4.Height())

			afterAcct, err := accountutil.AccountState(context.Background(), nodeB.StateFactory(), aliceIo)
			r.NoError(err)
			r.Equal(new(big.Int).Add(beforeAcct.Balance, creditAmt).String(), afterAcct.Balance.String(),
				"native Transfer must directly credit 0xef0101 PQ account on both StateDB and Erigon")

			// 5. Production wiring verification (Must-Fix 1 + P2-12 group 4):
			//    Verify real chainservice builder wires next-block BaseFee (>0),
			//    tip timestamp, and historical BLOCKHASH into ValidateFrameTxBroadcast
			//    and actpool. Specifically replicate envestcc's Must-Fix 1 scenario:
			//    a zero-balance sender sponsored by a contract payer holding 1e-8 IOTX
			//    MUST be rejected at BOTH gossip validation AND actpool.Add!
			nextBF := nodeA.nextBlockBaseFee()
			r.NotNil(nextBF)
			r.Positive(nextBF.Sign(), "production nextBlockBaseFee must be > 0 post-Vanuatu")

			// Deploy a minimal zero-balance APPROVE_EXECUTION sender and a contract payer
			// endowed with only 1e-8 IOTX (1e10 rau), plus a BLOCKHASH+TIMESTAMP verifier!
			deployContractWithEndowment := func(runtimeCode []byte, endowment *big.Int) common.Address {
				// initcode (10 bytes): PUSH1 len, PUSH1 10, PUSH0, CODECOPY, PUSH1 len, PUSH0, RETURN
				initCode := []byte{
					0x60, byte(len(runtimeCode)),
					0x60, 0x0a,
					0x5f,
					0x39,
					0x60, byte(len(runtimeCode)),
					0x5f,
					0xf3,
				}
				initCode = append(initCode, runtimeCode...)
				elp := (&action.EnvelopeBuilder{}).SetNonce(funderNonce).SetGasLimit(500_000).
					SetGasPrice(big.NewInt(1_000_000_000_000)).SetChainID(1).
					SetAction(action.NewExecution(action.EmptyAddress, endowment, initCode)).Build()
				signed, err := action.Sign(elp, funderKey)
				r.NoError(err)
				h, err := signed.Hash()
				r.NoError(err)
				funderNonce++
				r.NoError(nodeA.ActionPool().Add(context.Background(), signed))
				blk := mintAndCrossValidate(baseTime.Add(time.Duration(12+funderNonce) * time.Second))
				for _, rcpt := range blk.Receipts {
					if rcpt.ActionHash == h && rcpt.Status == uint64(iotextypes.ReceiptStatus_Success) {
						ioA, err := address.FromString(rcpt.ContractAddress)
						r.NoError(err)
						return common.BytesToAddress(ioA.Bytes())
					}
				}
				t.Fatalf("failed to deploy test contract")
				return common.Address{}
			}

			zeroSenderContract := deployContractWithEndowment(
				[]byte{byte(vm.PUSH1), byte(types.ApproveExecution), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE)},
				big.NewInt(0),
			)
			tinyPayerContract := deployContractWithEndowment(
				[]byte{byte(vm.PUSH1), byte(types.ApprovePayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE)},
				big.NewInt(10_000_000_000), // 1e-8 IOTX
			)

			// Zero-balance sender + 1e-8 IOTX payer -> MUST be rejected at BOTH gossip & actpool
			// (frame 1 APPROVE_PAYMENT reverts because real nextBlockBaseFee > 0 is passed into ExecuteFramePrefix).
			underfundedSponsored := types.NewTx(&types.FrameTx{
				ChainID: uint256.NewInt(4689),
				Nonce:   1,
				Sender:  zeroSenderContract,
				Fees: types.Fees{
					MaxFee:               uint256.NewInt(1_000_000_000_000_000_000),
					MaxPriorityFeePerGas: uint256.NewInt(1),
				},
				Frames: []types.Frame{
					{Mode: types.ModeVerify, Flags: types.ApproveExecution, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
					{Mode: types.ModeVerify, Target: &tinyPayerContract, Flags: types.ApprovePayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
				},
			})
			underfundedSelp, err := action.NewFrameTxSealedEnvelope(1, 4689, underfundedSponsored)
			r.NoError(err)
			gossipErr := nodeA.ValidateFrameTxBroadcast(underfundedSelp)
			r.Error(gossipErr,
				"Must-Fix 1: gossip MUST reject zero-balance sender + 1e-8 IOTX payer under real nextBaseFee")
			r.Contains(gossipErr.Error(), "VERIFY frame 1 failed",
				"Must-Fix 1: frame 0 sender approves execution; frame 1 payer must fail under real nextBlockBaseFee")
			actpoolErr := nodeA.ActionPool().Add(context.Background(), underfundedSelp)
			r.Error(actpoolErr,
				"Must-Fix 1: actpool MUST reject zero-balance sender + 1e-8 IOTX payer under real nextBaseFee")
			r.Contains(actpoolErr.Error(), "VERIFY frame 1 failed",
				"Must-Fix 1: actpool frame 1 payer must fail under real nextBlockBaseFee")

			// Tight-balance payer (enough for current nextBaseFee, but below Fees.MaxFee=1 IOTX) ->
			// APPROVE_PAYMENT succeeds at current baseFee, then Must-Fix 1 MaxFee reservation rejects!
			tightPayerContract := deployContractWithEndowment(
				[]byte{byte(vm.PUSH1), byte(types.ApprovePayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE)},
				big.NewInt(500_000_000_000_000_000), // 0.5 IOTX (> current baseFee cost, < 1 IOTX MaxFee)
			)
			tightSponsored := types.NewTx(&types.FrameTx{
				ChainID: uint256.NewInt(4689),
				Nonce:   1,
				Sender:  zeroSenderContract,
				Fees: types.Fees{
					MaxFee:               uint256.NewInt(1_000_000_000_000_000_000), // 1 IOTX
					MaxPriorityFeePerGas: uint256.NewInt(1),
				},
				Frames: []types.Frame{
					{Mode: types.ModeVerify, Flags: types.ApproveExecution, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
					{Mode: types.ModeVerify, Target: &tightPayerContract, Flags: types.ApprovePayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
				},
			})
			tightSelp, err := action.NewFrameTxSealedEnvelope(1, 4689, tightSponsored)
			r.NoError(err)
			tightGossipErr := nodeA.ValidateFrameTxBroadcast(tightSelp)
			r.ErrorIs(tightGossipErr, action.ErrInsufficientFunds, "Must-Fix 1: gossip MUST reject payer below Fees.MaxFee reservation")
			tightActpoolErr := nodeA.ActionPool().Add(context.Background(), tightSelp)
			r.ErrorIs(tightActpoolErr, action.ErrInsufficientFunds, "Must-Fix 1: actpool MUST reject payer below Fees.MaxFee reservation")

			// Verify Round 6 Item A (ERC-7562 OP-011) + production wiring:
			// 1. Direct BLOCKHASH / TIMESTAMP / BASEFEE in a ModeVerify frame MUST be rejected
			//    at both gossip and actpool admission.
			// 2. Canonical FrameTxExpiryVerifier (TIMESTAMP inside params.FrameTxExpiryVerifier)
			//    in ModeVerify + real BLOCKHASH / TIMESTAMP / BASEFEE in a ModeSender frame MUST
			//    pass admission and execute with ReceiptStatus_Success across StateDB & Erigon.
			tipH := nodeA.Blockchain().TipHeight()
			tipHdr, err := nodeA.Blockchain().BlockHeaderByHeight(tipH)
			r.NoError(err)
			tipHash := tipHdr.HashBlock()
			tipUnix := uint64(tipHdr.Timestamp().Unix())
			var envCheckBody []byte
			// Check BLOCKHASH(tipH) == tipHash
			envCheckBody = append(envCheckBody, byte(vm.PUSH1), byte(tipH), byte(vm.BLOCKHASH), byte(vm.PUSH32))
			envCheckBody = append(envCheckBody, tipHash[:]...)
			envCheckBody = append(envCheckBody, byte(vm.EQ))
			// Check TIMESTAMP >= tipUnix (i.e. !(TIMESTAMP < tipUnix))
			envCheckBody = append(envCheckBody, byte(vm.PUSH8),
				byte(tipUnix>>56), byte(tipUnix>>48), byte(tipUnix>>40), byte(tipUnix>>32),
				byte(tipUnix>>24), byte(tipUnix>>16), byte(tipUnix>>8), byte(tipUnix),
				byte(vm.TIMESTAMP), byte(vm.LT), byte(vm.ISZERO), byte(vm.AND))
			// Check BASEFEE > 0
			envCheckBody = append(envCheckBody, byte(vm.BASEFEE), byte(vm.ISZERO), byte(vm.ISZERO), byte(vm.AND))
			okJump := byte(len(envCheckBody) + 6)
			wireCheckCode := append(append([]byte(nil), envCheckBody...),
				byte(vm.PUSH1), okJump, byte(vm.JUMPI),
				byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.REVERT),
				byte(vm.JUMPDEST),
				byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE),
			)
			wireContract := deployContractWithEndowment(wireCheckCode, new(big.Int).Mul(big.NewInt(10), big.NewInt(1e18)))
			wireTx := types.NewTx(&types.FrameTx{
				ChainID: uint256.NewInt(4689),
				Nonce:   1,
				Sender:  wireContract,
				Fees: types.Fees{
					MaxFee:               uint256.NewInt(1_000_000_000_000_000_000),
					MaxPriorityFeePerGas: uint256.NewInt(1),
				},
				Frames: []types.Frame{
					{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int)},
				},
			})
			wireSelp, err := action.NewFrameTxSealedEnvelope(1, 4689, wireTx)
			r.NoError(err)
			r.ErrorIs(nodeA.ValidateFrameTxBroadcast(wireSelp), action.ErrInvalidAct, "OP-011: direct BLOCKHASH/TIMESTAMP/BASEFEE in VERIFY must be rejected by gossip")
			r.ErrorIs(nodeA.ActionPool().Add(context.Background(), wireSelp), action.ErrInvalidAct, "OP-011: direct BLOCKHASH/TIMESTAMP/BASEFEE in VERIFY must be rejected by actpool")

			// Now verify end-to-end: clean ModeVerify + canonical FrameTxExpiryVerifier +
			// ModeSender executing real BLOCKHASH, TIMESTAMP, and BASEFEE!
			senderEnvCheckCode := append(append([]byte(nil), envCheckBody...),
				byte(vm.PUSH1), okJump, byte(vm.JUMPI),
				byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.REVERT),
				byte(vm.JUMPDEST),
				byte(vm.STOP),
			)
			envTargetContract := deployContractWithEndowment(senderEnvCheckCode, big.NewInt(0))
			cleanVerifySender := deployContractWithEndowment(
				[]byte{byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE)},
				new(big.Int).Mul(big.NewInt(10), big.NewInt(1e18)),
			)
			expAddr := params.FrameTxExpiryVerifier
			encodeExpiry := func(ts uint64) []byte {
				return []byte{
					byte(ts >> 56), byte(ts >> 48), byte(ts >> 40), byte(ts >> 32),
					byte(ts >> 24), byte(ts >> 16), byte(ts >> 8), byte(ts),
				}
			}
			e2eEnvTx := types.NewTx(&types.FrameTx{
				ChainID: uint256.NewInt(4689),
				Nonce:   1,
				Sender:  cleanVerifySender,
				Fees: types.Fees{
					MaxFee:               uint256.NewInt(1_000_000_000_000_000_000),
					MaxPriorityFeePerGas: uint256.NewInt(1),
				},
				Frames: []types.Frame{
					{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 60_000}, Value: new(uint256.Int)},
					{Mode: types.ModeVerify, Target: &expAddr, GasLimits: types.Limits{Execution: 5_000}, Value: new(uint256.Int), Data: encodeExpiry(tipUnix + 3600)},
					{Mode: types.ModeSender, Target: &envTargetContract, GasLimits: types.Limits{Execution: 100_000}, Value: new(uint256.Int)},
				},
			})
			e2eEnvSelp, err := action.NewFrameTxSealedEnvelope(1, 4689, e2eEnvTx)
			r.NoError(err)
			r.NoError(nodeA.ValidateFrameTxBroadcast(e2eEnvSelp), "FrameTxExpiryVerifier + SENDER env check must pass gossip")
			r.NoError(nodeA.ActionPool().Add(context.Background(), e2eEnvSelp), "FrameTxExpiryVerifier + SENDER env check must pass actpool")
			blkEnv := mintAndCrossValidate(baseTime.Add(50 * time.Second))
			e2eEnvHash, err := e2eEnvSelp.Hash()
			r.NoError(err)
			foundEnvReceipt := false
			for _, rcpt := range blkEnv.Receipts {
				if rcpt.ActionHash == e2eEnvHash {
					foundEnvReceipt = true
					r.Equal(uint64(iotextypes.ReceiptStatus_Success), rcpt.Status, "SENDER frame checking real BLOCKHASH, TIMESTAMP, BASEFEE must succeed")
				}
			}
			r.True(foundEnvReceipt, "FrameTx with FrameTxExpiryVerifier + SENDER env check must be mined and cross-validated")

			// 6. Round 4 P2-8 mutation-proof tests for builder.go tip-time wiring AND
			//    actpool.WithBaseFeeFunc(cs.nextBlockBaseFee) wiring:
			//    6a. Advance tip timestamp by +2 hours (far ahead of genesis.Timestamp + height*BlockInterval!).
			//        With canonical FrameTxExpiryVerifier:
			//        - deadline = baseTime + 30m (after fallback genesis+height*interval, before real +2h tip)
			//          MUST be REJECTED, proving builder.go's getTipTime closure is wired!
			//        - deadline = futureTipUnix + 3600 MUST be ACCEPTED.
			futureTime := baseTime.Add(2 * time.Hour)
			blkFuture := mintAndCrossValidate(futureTime)
			futureUnix := uint64(blkFuture.Timestamp().Unix())
			tipTimeSender := deployContractWithEndowment(
				[]byte{byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE)},
				new(big.Int).Mul(big.NewInt(10), big.NewInt(1e18)),
			)
			// Mint one more block at futureTime + 10s so deployContractWithEndowment's timestamp doesn't rewind!
			blkFuture2 := mintAndCrossValidate(futureTime.Add(10 * time.Second))
			r.GreaterOrEqual(uint64(blkFuture2.Timestamp().Unix()), futureUnix)
			staleDeadlineTx := types.NewTx(&types.FrameTx{
				ChainID: uint256.NewInt(4689),
				Nonce:   1,
				Sender:  tipTimeSender,
				Fees: types.Fees{
					MaxFee:               uint256.NewInt(1_000_000_000_000_000_000),
					MaxPriorityFeePerGas: uint256.NewInt(1),
				},
				Frames: []types.Frame{
					{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 60_000}, Value: new(uint256.Int)},
					{Mode: types.ModeVerify, Target: &expAddr, GasLimits: types.Limits{Execution: 5_000}, Value: new(uint256.Int), Data: encodeExpiry(uint64(baseTime.Add(30 * time.Minute).Unix()))},
				},
			})
			staleDeadlineSelp, err := action.NewFrameTxSealedEnvelope(1, 4689, staleDeadlineTx)
			r.NoError(err)
			r.ErrorIs(nodeA.ActionPool().Add(context.Background(), staleDeadlineSelp), action.ErrFrameTxExpired,
				"P2-8: builder.go getTipTime wiring must supply real tip timestamp (+2h), rejecting +30m deadline")

			validDeadlineTx := types.NewTx(&types.FrameTx{
				ChainID: uint256.NewInt(4689),
				Nonce:   1,
				Sender:  tipTimeSender,
				Fees: types.Fees{
					MaxFee:               uint256.NewInt(1_000_000_000_000_000_000),
					MaxPriorityFeePerGas: uint256.NewInt(1),
				},
				Frames: []types.Frame{
					{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 60_000}, Value: new(uint256.Int)},
					{Mode: types.ModeVerify, Target: &expAddr, GasLimits: types.Limits{Execution: 5_000}, Value: new(uint256.Int), Data: encodeExpiry(futureUnix + 3600)},
				},
			})
			validDeadlineSelp, err := action.NewFrameTxSealedEnvelope(1, 4689, validDeadlineTx)
			r.NoError(err)
			r.NoError(nodeA.ActionPool().Add(context.Background(), validDeadlineSelp),
				"FrameTxExpiryVerifier with future deadline (+3600s) must pass admission")

			//    6b. Mutation-proof test for builder.go actpool.WithBaseFeeFunc(cs.nextBlockBaseFee):
			//        Admit a gapped (nonce=2) FrameTx on a dedicated sender whose MaxFee barely covers
			//        curBaseFee * maxGas. Then burn > 50% block gas on a separate account so
			//        cs.nextBlockBaseFee() rises! Because the gapped sender's watched state did NOT
			//        change and the tx was not mined, ONLY actpool.WithBaseFeeFunc -> Reset()
			//        frameTxCoversBaseFee detects the baseFee rise and evicts the under-cap FrameTx!
			bfContract := deployContractWithEndowment(
				[]byte{byte(vm.PUSH1), byte(types.ApproveExecutionAndPayment), byte(vm.PUSH0), byte(vm.PUSH0), byte(vm.APPROVE)},
				new(big.Int).Mul(big.NewInt(10), big.NewInt(1e18)),
			)
			curBF := nodeA.nextBlockBaseFee()
			r.NotNil(curBF)
			gasProbe := types.NewTx(&types.FrameTx{
				ChainID: uint256.NewInt(4689),
				Nonce:   2, // gapped (confirmed nonce is 1) so it stays in pool across the gas-burner block!
				Sender:  bfContract,
				Fees:    types.Fees{MaxFee: uint256.NewInt(1), MaxPriorityFeePerGas: uint256.NewInt(1)},
				Frames: []types.Frame{
					{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
				},
			})
			exactMaxCost := new(big.Int).Mul(new(big.Int).Add(curBF, big.NewInt(1)), new(big.Int).SetUint64(gasProbe.Gas()))
			exactMaxFeeU256, overflow := uint256.FromBig(exactMaxCost)
			r.False(overflow)
			tightPoolTx := types.NewTx(&types.FrameTx{
				ChainID: uint256.NewInt(4689),
				Nonce:   2,
				Sender:  bfContract,
				Fees:    types.Fees{MaxFee: exactMaxFeeU256, MaxPriorityFeePerGas: uint256.NewInt(1)},
				Frames: []types.Frame{
					{Mode: types.ModeVerify, Flags: types.ApproveExecutionAndPayment, GasLimits: types.Limits{Execution: 50_000}, Value: new(uint256.Int)},
				},
			})
			tightPoolSelp, err := action.NewFrameTxSealedEnvelope(1, 4689, tightPoolTx)
			r.NoError(err)
			tightPoolHash, err := tightPoolSelp.Hash()
			r.NoError(err)
			r.NoError(nodeA.ActionPool().Add(context.Background(), tightPoolSelp))
			_, err = nodeA.ActionPool().GetActionByHash(tightPoolHash)
			r.NoError(err, "tight-MaxFee gapped FrameTx must initially be in pool")

			// Deploy and call a gas-burner contract (3 * 4.5M = 13.5M gas > 50% of 20M BlockGasLimit,
			// each <= 5M TxGasLimit) to raise nextBlockBaseFee!
			burnerContract := deployContractWithEndowment(
				[]byte{byte(vm.JUMPDEST), byte(vm.PUSH0), byte(vm.JUMP)}, // infinite loop burns all forwarded gas
				big.NewInt(0),
			)
			burnerIo, err := address.FromBytes(burnerContract.Bytes())
			r.NoError(err)
			for b := 0; b < 3; b++ {
				burnElp := (&action.EnvelopeBuilder{}).SetNonce(funderNonce).SetGasLimit(4_500_000).
					SetGasPrice(new(big.Int).Mul(curBF, big.NewInt(4))).SetChainID(1).
					SetAction(action.NewExecution(burnerIo.String(), big.NewInt(0), nil)).Build()
				funderNonce++
				burnSigned, err := action.Sign(burnElp, funderKey)
				r.NoError(err)
				r.NoError(nodeA.ActionPool().Add(context.Background(), burnSigned))
			}
			mintAndCrossValidate(futureTime.Add(30 * time.Second))
			newBF := nodeA.nextBlockBaseFee()
			r.Greater(newBF.Cmp(curBF), 0, "nextBlockBaseFee must rise after >50%% full block")

			r.Eventually(func() bool {
				_, err := nodeA.ActionPool().GetActionByHash(tightPoolHash)
				return errors.Is(err, action.ErrNotFound)
			}, 2*time.Second, 10*time.Millisecond, "background revalidation evicts the FrameTx whose MaxFee no longer covers the base fee")
		})
	}
}

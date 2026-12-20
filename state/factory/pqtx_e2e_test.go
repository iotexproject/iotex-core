// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"context"
	"crypto/rand"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/account"
	accountutil "github.com/iotexproject/iotex-core/v2/action/protocol/account/util"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rewarding"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rolldpos"
	"github.com/iotexproject/iotex-core/v2/blockchain/block"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/pkg/pqcrypto"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/systemcontracts"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_actpool"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

func TestPQAccount_EndToEnd_SLHDSA_PreForkAndPostFork(t *testing.T) {
	r := require.New(t)
	const (
		forkHeight = uint64(3)
		chainID    = uint32(1)
		evmChainID = uint32(4689)
	)

	cfg := DefaultConfig
	cfg.Genesis = genesis.TestDefault()
	cfg.Genesis.YapBlockHeight = 1
	testutil.NormalizeGenesisHeights(&cfg.Genesis.Blockchain)
	cfg.Genesis.ToBeEnabledBlockHeight = forkHeight
	cfg.Chain.ID = chainID
	cfg.Chain.EVMNetworkID = evmChainID

	userPriv := identityset.PrivateKey(28)
	userAddr := identityset.Address(28)
	userEvmAddr := common.BytesToAddress(userAddr.Bytes())
	userECDSAKey, err := ethcrypto.HexToECDSA(userPriv.HexString())
	r.NoError(err)

	relayerPriv := identityset.PrivateKey(27)
	recipientAddr := identityset.Address(29)
	recipientEvmAddr := common.BytesToAddress(recipientAddr.Bytes())

	cfg.Genesis.InitBalanceMap[userAddr.String()] = unit.ConvertIotxToRau(1_000_000).String()
	cfg.Genesis.InitBalanceMap[identityset.Address(27).String()] = unit.ConvertIotxToRau(1_000_000).String()

	registry := protocol.NewRegistry()
	r.NoError(account.NewProtocol(rewarding.DepositGas).Register(registry))
	r.NoError(rolldpos.NewProtocol(cfg.Genesis.NumCandidateDelegates, cfg.Genesis.NumDelegates, cfg.Genesis.NumSubEpochs).Register(registry))
	ep := execution.NewProtocol(
		func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil },
		rewarding.DepositGas,
		func(uint64) (time.Time, error) { return time.Now(), nil },
		nil,
	)
	r.NoError(ep.Register(registry))
	r.NoError(rewarding.NewProtocol(cfg.Genesis.Rewarding).Register(registry))

	sf, err := NewStateDB(cfg, db.NewMemKVStore(), RegistryStateDBOption(registry))
	r.NoError(err)

	baseCtx := genesis.WithGenesisContext(context.Background(), cfg.Genesis)
	baseCtx = protocol.WithRegistry(baseCtx, registry)
	baseCtx = protocol.WithFeatureWithHeightCtx(baseCtx)
	r.NoError(sf.Start(baseCtx))
	defer func() { r.NoError(sf.Stop(baseCtx)) }()

	blockCtxFor := func(height uint64) context.Context {
		c := protocol.WithBlockchainCtx(baseCtx, protocol.BlockchainCtx{
			ChainID:      chainID,
			EvmNetworkID: evmChainID,
			Tip: protocol.TipInfo{
				Height:  height - 1,
				Hash:    hash.ZeroHash256,
				BaseFee: big.NewInt(0),
			},
		})
		c = protocol.WithBlockCtx(c, protocol.BlockCtx{
			BlockHeight:    height,
			BlockTimeStamp: time.Unix(int64(height)*3, 0),
			GasLimit:       25_000_000,
			Producer:       identityset.Address(27),
			BaseFee:        big.NewInt(1_000_000_000_000),
		})
		return protocol.WithFeatureCtx(c)
	}

	ctrl := gomock.NewController(t)
	mintAndCommit := func(height uint64, pending map[string][]*action.SealedEnvelope) *block.Block {
		c := blockCtxFor(height)
		ap := mock_actpool.NewMockActPool(ctrl)
		ap.EXPECT().PendingActionMap().Return(pending).Times(1)
		ap.EXPECT().BundlePool().Return(nil).AnyTimes()
		ap.EXPECT().DeleteAction(gomock.Any()).AnyTimes()
		blk, err := sf.Mint(c, ap, relayerPriv)
		r.NoError(err)
		r.NoError(sf.PutBlock(c, blk))
		return blk
	}

	makeRawBlock := func(height uint64, acts ...*action.SealedEnvelope) *block.Block {
		ra := block.NewRunnableActionsBuilder().AddActions(acts...).Build()
		blk, err := block.NewBuilder(ra).
			SetHeight(height).
			SetTimestamp(time.Unix(int64(height)*3, 0)).
			SetBaseFee(big.NewInt(1_000_000_000_000)).
			SignAndBuild(relayerPriv)
		r.NoError(err)
		return &blk
	}

	// Generate SLH-DSA-SHA2-192s (0x0012) keypair for userAddr.
	slhPub, slhPriv, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, rand.Reader)
	r.NoError(err)

	transferAmt := big.NewInt(777_000)
	buildSLHTransfer := func(nonce uint64) *action.SealedEnvelope {
		pqTx := &action.PQTx{
			ChainID:       uint64(evmChainID),
			Nonce:         nonce,
			GasTipCap:     big.NewInt(1),
			GasFeeCap:     big.NewInt(2_000_000_000_000),
			GasLimit:      100_000,
			To:            &recipientEvmAddr,
			Value:         transferAmt,
			PQAlgorithmID: pqcrypto.AlgSLHDSASHA2192s,
			PQPublicKey:   slhPub,
		}
		r.NoError(pqTx.SignPQ(slhPriv, nil))
		selp, err := action.NewPQSealedEnvelope(chainID, evmChainID, pqTx)
		r.NoError(err)
		return selp
	}

	// Block 1: empty pre-fork block.
	mintAndCommit(1, nil)

	// Block 2 (fork - 1): Type 0x05 MUST be rejected pre-fork.
	err = sf.PutBlock(blockCtxFor(2), makeRawBlock(2, buildSLHTransfer(0)))
	r.ErrorIs(err, action.ErrPQTxDisabled)
	mintAndCommit(2, nil)

	// Block 3 (forkHeight): CreatePreStates deploys PQKeyRegistry (0x640001),
	// and relayer enrolls userAddr as PQ_ONLY with SLH-DSA-SHA2-192s (0x0012).
	regABI, err := abi.JSON(strings.NewReader(systemcontracts.PQKeyRegistryABI))
	r.NoError(err)
	bHash := evm.PQBundleHash(pqcrypto.AlgSLHDSASHA2192s, slhPub, 0, nil)
	deadline := forkHeight + 50
	regDigest := evm.PQRegisterDigest(uint64(evmChainID), evm.PQKeyRegistryAddr, userEvmAddr, bHash, false, true, 0, deadline)
	regPQSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhPriv, regDigest.Bytes(), []byte(evm.PQDomainRegister))
	r.NoError(err)
	regECDSASig, err := ethcrypto.Sign(regDigest.Bytes(), userECDSAKey)
	r.NoError(err)
	regECDSASig[64] += 27
	regCalldata, err := regABI.Pack(
		"registerDualSignature",
		userEvmAddr, uint16(pqcrypto.AlgSLHDSASHA2192s), slhPub, true, deadline, regPQSig, regECDSASig,
	)
	r.NoError(err)

	pqRegIoAddr, err := address.FromBytes(evm.PQKeyRegistryAddr.Bytes())
	r.NoError(err)
	regExec := action.NewExecution(pqRegIoAddr.String(), big.NewInt(0), regCalldata)
	regElp := (&action.EnvelopeBuilder{}).
		SetChainID(chainID).
		SetNonce(0).
		SetGasLimit(20_000_000).
		SetGasPrice(big.NewInt(2_000_000_000_000)).
		SetAction(regExec).
		Build()
	regSelp, err := action.Sign(regElp, relayerPriv)
	r.NoError(err)

	blk3 := mintAndCommit(forkHeight, map[string][]*action.SealedEnvelope{
		identityset.Address(27).String(): {regSelp},
	})
	regHash, err := regSelp.Hash()
	r.NoError(err)
	r.GreaterOrEqual(len(blk3.Receipts), 1)
	r.Equal(regHash, blk3.Receipts[0].ActionHash)
	r.EqualValues(iotextypes.ReceiptStatus_Success, blk3.Receipts[0].Status, "revert=%q gas=%d", blk3.Receipts[0].ExecutionRevertMsg(), blk3.Receipts[0].GasConsumed)

	// Block 4 (forkHeight + 1):
	//  (a) Legacy ECDSA transfer from PQ_ONLY userAddr MUST be REJECTED.
	legacyTx := action.NewTransfer(transferAmt, recipientAddr.String(), nil)
	legacyElp := (&action.EnvelopeBuilder{}).
		SetChainID(chainID).
		SetNonce(0).
		SetGasLimit(100_000).
		SetGasPrice(big.NewInt(2_000_000_000_000)).
		SetAction(legacyTx).
		Build()
	legacySelp, err := action.Sign(legacyElp, userPriv)
	r.NoError(err)

	err = sf.PutBlock(blockCtxFor(forkHeight+1), makeRawBlock(forkHeight+1, legacySelp))
	r.ErrorIs(err, action.ErrPQOnlyLegacyRejected)

	//  (b) Real Type 0x05 SLH-DSA-SHA2-192s transfer from userAddr MUST SUCCEED
	//      through Mint + PutBlock and transfer exact IOTX amount to recipientAddr!
	beforeRecip, err := accountutil.AccountState(baseCtx, sf, recipientAddr)
	r.NoError(err)
	beforeBal := new(big.Int).Set(beforeRecip.Balance)

	pqSelp := buildSLHTransfer(0)
	pqHash, err := pqSelp.Hash()
	r.NoError(err)
	blk4 := mintAndCommit(forkHeight+1, map[string][]*action.SealedEnvelope{
		userAddr.String(): {pqSelp},
	})
	r.GreaterOrEqual(len(blk4.Receipts), 1)
	r.Equal(pqHash, blk4.Receipts[0].ActionHash)
	r.EqualValues(iotextypes.ReceiptStatus_Success, blk4.Receipts[0].Status)
	r.Equal(userAddr.String(), blk4.Actions[0].SenderAddress().String())

	afterRecip, err := accountutil.AccountState(baseCtx, sf, recipientAddr)
	r.NoError(err)
	r.Equal(0, new(big.Int).Sub(afterRecip.Balance, beforeBal).Cmp(transferAmt))

	// Block 5: Brand-new NATIVE_PQ SLH-DSA-SHA2-192s account (zero ECDSA key).
	//  (a) Legacy EOA transfers IOTX to the derived NATIVE_PQ 0x/io1 address.
	//  (b) Relayer activates the NATIVE_PQ account via registerNativePQ.
	nativePub, nativePriv, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, rand.Reader)
	r.NoError(err)
	nativeBHash := evm.PQBundleHash(pqcrypto.AlgSLHDSASHA2192s, nativePub, 0, nil)
	nativeEvmAddr := evm.DeriveNativePQAddress(uint64(evmChainID), nativeBHash)
	nativeIoAddr, err := address.FromBytes(nativeEvmAddr.Bytes())
	r.NoError(err)

	fundAmt := unit.ConvertIotxToRau(100)
	fundTx := action.NewTransfer(fundAmt, nativeIoAddr.String(), nil)
	fundElp := (&action.EnvelopeBuilder{}).
		SetChainID(chainID).
		SetNonce(1). // relayer nonce 0 was regSelp in block 3
		SetGasLimit(100_000).
		SetGasPrice(big.NewInt(2_000_000_000_000)).
		SetAction(fundTx).
		Build()
	fundSelp, err := action.Sign(fundElp, relayerPriv)
	r.NoError(err)

	nativeDeadline := forkHeight + 100
	nativeDigest := evm.PQRegisterDigest(uint64(evmChainID), evm.PQKeyRegistryAddr, nativeEvmAddr, nativeBHash, false, true, 0, nativeDeadline)
	nativePQSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, nativePriv, nativeDigest.Bytes(), []byte(evm.PQDomainRegister))
	r.NoError(err)
	nativeRegCall, err := regABI.Pack(
		"registerNativePQ",
		uint16(pqcrypto.AlgSLHDSASHA2192s), nativePub, nativeDeadline, nativePQSig,
	)
	r.NoError(err)
	nativeRegExec := action.NewExecution(pqRegIoAddr.String(), big.NewInt(0), nativeRegCall)
	nativeRegElp := (&action.EnvelopeBuilder{}).
		SetChainID(chainID).
		SetNonce(2).
		SetGasLimit(20_000_000).
		SetGasPrice(big.NewInt(2_000_000_000_000)).
		SetAction(nativeRegExec).
		Build()
	nativeRegSelp, err := action.Sign(nativeRegElp, relayerPriv)
	r.NoError(err)

	blk5 := mintAndCommit(forkHeight+2, map[string][]*action.SealedEnvelope{
		identityset.Address(27).String(): {fundSelp, nativeRegSelp},
	})
	r.GreaterOrEqual(len(blk5.Receipts), 2)
	r.EqualValues(iotextypes.ReceiptStatus_Success, blk5.Receipts[0].Status)
	r.EqualValues(iotextypes.ReceiptStatus_Success, blk5.Receipts[1].Status)

	// Block 6: Brand-new NATIVE_PQ account sends a Type 0x05 SLH-DSA-SHA2-192s
	// transfer BACK to the legacy EOA recipientAddr (bidirectional EOA <-> NativePQ).
	beforeNativeBack, err := accountutil.AccountState(baseCtx, sf, recipientAddr)
	r.NoError(err)
	beforeNativeBackBal := new(big.Int).Set(beforeNativeBack.Balance)

	nativeReturnAmt := big.NewInt(123_456)
	nativePQTx := &action.PQTx{
		ChainID:       uint64(evmChainID),
		Nonce:         0,
		GasTipCap:     big.NewInt(1),
		GasFeeCap:     big.NewInt(2_000_000_000_000),
		GasLimit:      100_000,
		To:            &recipientEvmAddr,
		Value:         nativeReturnAmt,
		PQAlgorithmID: pqcrypto.AlgSLHDSASHA2192s,
		PQPublicKey:   nativePub,
	}
	r.NoError(nativePQTx.SignPQ(nativePriv, nil))
	nativePQSelp, err := action.NewPQSealedEnvelope(chainID, evmChainID, nativePQTx)
	r.NoError(err)
	nativePQHash, err := nativePQSelp.Hash()
	r.NoError(err)

	blk6 := mintAndCommit(forkHeight+3, map[string][]*action.SealedEnvelope{
		nativeIoAddr.String(): {nativePQSelp},
	})
	r.GreaterOrEqual(len(blk6.Receipts), 1)
	r.Equal(nativePQHash, blk6.Receipts[0].ActionHash)
	r.EqualValues(iotextypes.ReceiptStatus_Success, blk6.Receipts[0].Status)
	r.Equal(nativeIoAddr.String(), blk6.Actions[0].SenderAddress().String())

	afterNativeBack, err := accountutil.AccountState(baseCtx, sf, recipientAddr)
	r.NoError(err)
	r.Equal(0, new(big.Int).Sub(afterNativeBack.Balance, beforeNativeBackBal).Cmp(nativeReturnAmt))
}

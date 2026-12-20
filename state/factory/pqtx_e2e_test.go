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
	"github.com/iotexproject/iotex-core/v2/actpool"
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

const (
	testPQChainID    = uint32(1)
	testPQEVMChainID = uint32(4689)
)

type pqTestNode struct {
	cfg     Config
	sf      Factory
	ap      actpool.ActPool
	baseCtx context.Context
}

func newPQTestNode(t *testing.T, forkHeight uint64, withActPool bool) *pqTestNode {
	t.Helper()
	r := require.New(t)

	cfg := DefaultConfig
	cfg.Genesis = genesis.TestDefault()
	cfg.Genesis.YapBlockHeight = 1
	testutil.NormalizeGenesisHeights(&cfg.Genesis.Blockchain)
	cfg.Genesis.ToBeEnabledBlockHeight = forkHeight
	cfg.Chain.ID = testPQChainID
	cfg.Chain.EVMNetworkID = testPQEVMChainID
	cfg.Genesis.InitBalanceMap[identityset.Address(27).String()] = unit.ConvertIotxToRau(1_000_000).String()
	cfg.Genesis.InitBalanceMap[identityset.Address(28).String()] = unit.ConvertIotxToRau(1_000_000).String()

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
	t.Cleanup(func() { r.NoError(sf.Stop(baseCtx)) })

	var ap actpool.ActPool
	if withActPool {
		apCfg := actpool.DefaultConfig
		apCfg.MinGasPriceStr = "0"
		ap, err = actpool.NewActPool(cfg.Genesis, sf, apCfg)
		r.NoError(err)
		ap.AddActionEnvelopeValidators(protocol.NewGenericValidator(sf, accountutil.AccountState))
		r.NoError(ap.Start(baseCtx))
		t.Cleanup(func() { r.NoError(ap.Stop(baseCtx)) })
	}

	return &pqTestNode{cfg: cfg, sf: sf, ap: ap, baseCtx: baseCtx}
}

func (n *pqTestNode) blockCtxFor(height uint64) context.Context {
	c := protocol.WithBlockchainCtx(n.baseCtx, protocol.BlockchainCtx{
		ChainID:      testPQChainID,
		EvmNetworkID: testPQEVMChainID,
		Tip: protocol.TipInfo{
			Height:  height - 1,
			Hash:    hash.ZeroHash256,
			BaseFee: big.NewInt(1_000_000_000_000),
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

func wireDeserializePQTx(t *testing.T, tx *action.PQTx) *action.SealedEnvelope {
	t.Helper()
	r := require.New(t)
	raw, err := tx.Encode()
	r.NoError(err)
	protoAct := &iotextypes.Action{
		Core: &iotextypes.ActionCore{
			ChainID: testPQChainID,
			Action: &iotextypes.ActionCore_TxContainer{
				TxContainer: &iotextypes.TxContainer{Raw: raw},
			},
		},
		Encoding: iotextypes.Encoding_TX_CONTAINER,
	}
	selp, err := (&action.Deserializer{}).SetEvmNetworkID(testPQEVMChainID).ActionToSealedEnvelope(protoAct)
	r.NoError(err)
	return selp
}

func roundTripBlockWire(t *testing.T, blk *block.Block) *block.Block {
	t.Helper()
	r := require.New(t)
	pb := blk.ConvertToBlockPb()
	deser := block.NewDeserializer(testPQEVMChainID)
	out, err := deser.FromBlockProto(pb)
	r.NoError(err)
	return out
}

func TestPQAccount_EndToEnd_SLHDSA_PreForkAndPostFork(t *testing.T) {
	r := require.New(t)
	const forkHeight = uint64(3)

	node := newPQTestNode(t, forkHeight, false)
	userPriv := identityset.PrivateKey(28)
	userAddr := identityset.Address(28)
	userEvmAddr := common.BytesToAddress(userAddr.Bytes())
	userECDSAKey, err := ethcrypto.HexToECDSA(userPriv.HexString())
	r.NoError(err)
	relayerPriv := identityset.PrivateKey(27)
	recipientAddr := identityset.Address(29)
	recipientEvmAddr := common.BytesToAddress(recipientAddr.Bytes())

	ctrl := gomock.NewController(t)
	mintAndCommit := func(height uint64, pending map[string][]*action.SealedEnvelope) *block.Block {
		c := node.blockCtxFor(height)
		ap := mock_actpool.NewMockActPool(ctrl)
		ap.EXPECT().PendingActionMap().Return(pending).Times(1)
		ap.EXPECT().BundlePool().Return(nil).AnyTimes()
		ap.EXPECT().DeleteAction(gomock.Any()).AnyTimes()
		blk, err := node.sf.Mint(c, ap, relayerPriv)
		r.NoError(err)
		r.NoError(node.sf.PutBlock(c, blk))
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

	slhPub, slhPriv, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, rand.Reader)
	r.NoError(err)

	transferAmt := big.NewInt(777_000)
	buildSLHTransfer := func(nonce uint64) *action.SealedEnvelope {
		pqTx := &action.PQTx{
			ChainID:       uint64(testPQEVMChainID),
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
		selp, err := action.NewPQSealedEnvelope(testPQChainID, testPQEVMChainID, pqTx)
		r.NoError(err)
		return selp
	}

	// Block 1 & Block 2 (fork - 1): Type 0x05 MUST be rejected pre-fork.
	mintAndCommit(1, nil)
	err = node.sf.PutBlock(node.blockCtxFor(2), makeRawBlock(2, buildSLHTransfer(0)))
	r.ErrorIs(err, action.ErrPQTxDisabled)
	mintAndCommit(2, nil)

	// Block 3 (forkHeight): PQKeyRegistry deploys and enrolls userAddr as PQ_ONLY.
	regABI, err := abi.JSON(strings.NewReader(systemcontracts.PQKeyRegistryABI))
	r.NoError(err)
	bHash := evm.PQBundleHash(pqcrypto.AlgSLHDSASHA2192s, slhPub, 0, nil)
	deadline := forkHeight + 50
	regDigest := evm.PQRegisterDigest(uint64(testPQEVMChainID), evm.PQKeyRegistryAddr, userEvmAddr, bHash, false, true, 0, deadline)
	regPQSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhPriv, regDigest.Bytes(), []byte(evm.PQDomainRegister))
	r.NoError(err)
	regECDSASig, err := ethcrypto.Sign(regDigest.Bytes(), userECDSAKey)
	r.NoError(err)
	regECDSASig[64] += 27
	regCalldata, err := regABI.Pack("registerDualSignature", userEvmAddr, uint16(pqcrypto.AlgSLHDSASHA2192s), slhPub, true, deadline, regPQSig, regECDSASig)
	r.NoError(err)

	pqRegIoAddr, err := address.FromBytes(evm.PQKeyRegistryAddr.Bytes())
	r.NoError(err)
	regSelp, err := action.Sign((&action.EnvelopeBuilder{}).
		SetChainID(testPQChainID).
		SetNonce(0).
		SetGasLimit(20_000_000).
		SetGasPrice(big.NewInt(2_000_000_000_000)).
		SetAction(action.NewExecution(pqRegIoAddr.String(), big.NewInt(0), regCalldata)).
		Build(), relayerPriv)
	r.NoError(err)

	blk3 := mintAndCommit(forkHeight, map[string][]*action.SealedEnvelope{
		identityset.Address(27).String(): {regSelp},
	})
	regHash, err := regSelp.Hash()
	r.NoError(err)
	r.GreaterOrEqual(len(blk3.Receipts), 1)
	r.Equal(regHash, blk3.Receipts[0].ActionHash)
	r.EqualValues(iotextypes.ReceiptStatus_Success, blk3.Receipts[0].Status)

	// Block 4: legacy ECDSA rejected, Type 0x05 SLH-DSA transfer succeeds.
	legacySelp, err := action.Sign((&action.EnvelopeBuilder{}).
		SetChainID(testPQChainID).
		SetNonce(0).
		SetGasLimit(100_000).
		SetGasPrice(big.NewInt(2_000_000_000_000)).
		SetAction(action.NewTransfer(transferAmt, recipientAddr.String(), nil)).
		Build(), userPriv)
	r.NoError(err)
	err = node.sf.PutBlock(node.blockCtxFor(forkHeight+1), makeRawBlock(forkHeight+1, legacySelp))
	r.ErrorIs(err, action.ErrPQOnlyLegacyRejected)

	beforeRecip, err := accountutil.AccountState(node.baseCtx, node.sf, recipientAddr)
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

	afterRecip, err := accountutil.AccountState(node.baseCtx, node.sf, recipientAddr)
	r.NoError(err)
	r.Equal(0, new(big.Int).Sub(afterRecip.Balance, beforeBal).Cmp(transferAmt))

	// Block 5 & 6: Brand-new NATIVE_PQ account funded by EOA, activated, and sending back to EOA.
	nativePub, nativePriv, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, rand.Reader)
	r.NoError(err)
	nativeBHash := evm.PQBundleHash(pqcrypto.AlgSLHDSASHA2192s, nativePub, 0, nil)
	nativeEvmAddr := evm.DeriveNativePQAddress(uint64(testPQEVMChainID), nativeBHash)
	nativeIoAddr, err := address.FromBytes(nativeEvmAddr.Bytes())
	r.NoError(err)

	fundSelp, err := action.Sign((&action.EnvelopeBuilder{}).
		SetChainID(testPQChainID).
		SetNonce(1).
		SetGasLimit(100_000).
		SetGasPrice(big.NewInt(2_000_000_000_000)).
		SetAction(action.NewTransfer(unit.ConvertIotxToRau(100), nativeIoAddr.String(), nil)).
		Build(), relayerPriv)
	r.NoError(err)

	nativeDeadline := forkHeight + 100
	nativeDigest := evm.PQRegisterDigest(uint64(testPQEVMChainID), evm.PQKeyRegistryAddr, nativeEvmAddr, nativeBHash, false, true, 0, nativeDeadline)
	nativePQSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, nativePriv, nativeDigest.Bytes(), []byte(evm.PQDomainRegister))
	r.NoError(err)
	nativeRegCall, err := regABI.Pack("registerNativePQ", uint16(pqcrypto.AlgSLHDSASHA2192s), nativePub, nativeDeadline, nativePQSig)
	r.NoError(err)
	nativeRegSelp, err := action.Sign((&action.EnvelopeBuilder{}).
		SetChainID(testPQChainID).
		SetNonce(2).
		SetGasLimit(20_000_000).
		SetGasPrice(big.NewInt(2_000_000_000_000)).
		SetAction(action.NewExecution(pqRegIoAddr.String(), big.NewInt(0), nativeRegCall)).
		Build(), relayerPriv)
	r.NoError(err)

	blk5 := mintAndCommit(forkHeight+2, map[string][]*action.SealedEnvelope{
		identityset.Address(27).String(): {fundSelp, nativeRegSelp},
	})
	r.GreaterOrEqual(len(blk5.Receipts), 2)
	r.EqualValues(iotextypes.ReceiptStatus_Success, blk5.Receipts[0].Status)
	r.EqualValues(iotextypes.ReceiptStatus_Success, blk5.Receipts[1].Status)

	beforeNativeBack, err := accountutil.AccountState(node.baseCtx, node.sf, recipientAddr)
	r.NoError(err)
	beforeNativeBackBal := new(big.Int).Set(beforeNativeBack.Balance)

	nativeReturnAmt := big.NewInt(123_456)
	nativePQTx := &action.PQTx{
		ChainID:       uint64(testPQEVMChainID),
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
	nativePQSelp, err := action.NewPQSealedEnvelope(testPQChainID, testPQEVMChainID, nativePQTx)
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

	afterNativeBack, err := accountutil.AccountState(node.baseCtx, node.sf, recipientAddr)
	r.NoError(err)
	r.Equal(0, new(big.Int).Sub(afterNativeBack.Balance, beforeNativeBackBal).Cmp(nativeReturnAmt))
}

// TestPQAccount_RealActPool_RawTx05_EndToEnd exercises the full production path:
// raw EIP-2718 0x05 bytes -> action.Deserializer -> real actpool.ActPool ->
// StateDB.Mint -> wire block serialization -> independent peer block.NewValidator
// (ap2.Validate + sf2.PutBlock) with zero cached working sets.
func TestPQAccount_RealActPool_RawTx05_EndToEnd(t *testing.T) {
	r := require.New(t)
	const forkHeight = uint64(2)

	proposer := newPQTestNode(t, forkHeight, true)
	peer := newPQTestNode(t, forkHeight, true)
	peerValidator := block.NewValidator(peer.sf, peer.ap)

	relayerPriv := identityset.PrivateKey(27)
	userPriv := identityset.PrivateKey(28)
	userAddr := identityset.Address(28)
	userEvmAddr := common.BytesToAddress(userAddr.Bytes())
	userECDSAKey, err := ethcrypto.HexToECDSA(userPriv.HexString())
	r.NoError(err)
	recipientAddr := identityset.Address(29)
	recipientEvmAddr := common.BytesToAddress(recipientAddr.Bytes())

	mintAndReplicate := func(height uint64) *block.Block {
		cProp := proposer.blockCtxFor(height)
		blk, err := proposer.sf.Mint(cProp, proposer.ap, relayerPriv)
		r.NoError(err)
		r.NoError(proposer.sf.PutBlock(cProp, blk))
		r.NoError(proposer.ap.ReceiveBlock(blk))

		// Simulate P2P block gossip to an independent peer with no cached working set.
		wireBlk := roundTripBlockWire(t, blk)
		cPeer := peer.blockCtxFor(height)
		r.NoError(peerValidator.Validate(cPeer, wireBlk))
		r.NoError(peer.sf.PutBlock(cPeer, wireBlk))
		r.NoError(peer.ap.ReceiveBlock(wireBlk))
		return blk
	}

	slhPub, slhPriv, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, rand.Reader)
	r.NoError(err)
	nativePub, nativePriv, err := pqcrypto.GenerateKey(pqcrypto.AlgSLHDSASHA2192s, rand.Reader)
	r.NoError(err)
	nativeBHash := evm.PQBundleHash(pqcrypto.AlgSLHDSASHA2192s, nativePub, 0, nil)
	nativeEvmAddr := evm.DeriveNativePQAddress(uint64(testPQEVMChainID), nativeBHash)
	nativeIoAddr, err := address.FromBytes(nativeEvmAddr.Bytes())
	r.NoError(err)

	// Height 1 (pre-fork): real actpool MUST reject Type 0x05 with ErrPQTxDisabled.
	preTx := &action.PQTx{
		ChainID:       uint64(testPQEVMChainID),
		Nonce:         0,
		GasTipCap:     big.NewInt(1),
		GasFeeCap:     big.NewInt(2_000_000_000_000),
		GasLimit:      100_000,
		To:            &recipientEvmAddr,
		Value:         big.NewInt(100),
		PQAlgorithmID: pqcrypto.AlgSLHDSASHA2192s,
		PQPublicKey:   nativePub,
	}
	r.NoError(preTx.SignPQ(nativePriv, nil))
	r.ErrorIs(proposer.ap.Add(proposer.blockCtxFor(1), wireDeserializePQTx(t, preTx)), action.ErrPQTxDisabled)
	mintAndReplicate(1)

	// Height 2 (forkHeight): deploy PQKeyRegistry, fund & activate nativeIoAddr, upgrade userAddr to PQ_ONLY.
	regABI, err := abi.JSON(strings.NewReader(systemcontracts.PQKeyRegistryABI))
	r.NoError(err)
	pqRegIoAddr, err := address.FromBytes(evm.PQKeyRegistryAddr.Bytes())
	r.NoError(err)

	fundSelp, err := action.Sign((&action.EnvelopeBuilder{}).
		SetChainID(testPQChainID).
		SetNonce(0).
		SetGasLimit(100_000).
		SetGasPrice(big.NewInt(2_000_000_000_000)).
		SetAction(action.NewTransfer(unit.ConvertIotxToRau(100), nativeIoAddr.String(), nil)).
		Build(), relayerPriv)
	r.NoError(err)

	deadline := forkHeight + 50
	nativeDigest := evm.PQRegisterDigest(uint64(testPQEVMChainID), evm.PQKeyRegistryAddr, nativeEvmAddr, nativeBHash, false, true, 0, deadline)
	nativeSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, nativePriv, nativeDigest.Bytes(), []byte(evm.PQDomainRegister))
	r.NoError(err)
	nativeCall, err := regABI.Pack("registerNativePQ", uint16(pqcrypto.AlgSLHDSASHA2192s), nativePub, deadline, nativeSig)
	r.NoError(err)
	nativeRegSelp, err := action.Sign((&action.EnvelopeBuilder{}).
		SetChainID(testPQChainID).
		SetNonce(1).
		SetGasLimit(20_000_000).
		SetGasPrice(big.NewInt(2_000_000_000_000)).
		SetAction(action.NewExecution(pqRegIoAddr.String(), big.NewInt(0), nativeCall)).
		Build(), relayerPriv)
	r.NoError(err)

	userBHash := evm.PQBundleHash(pqcrypto.AlgSLHDSASHA2192s, slhPub, 0, nil)
	userDigest := evm.PQRegisterDigest(uint64(testPQEVMChainID), evm.PQKeyRegistryAddr, userEvmAddr, userBHash, false, true, 0, deadline)
	userPQSig, err := pqcrypto.Sign(pqcrypto.AlgSLHDSASHA2192s, slhPriv, userDigest.Bytes(), []byte(evm.PQDomainRegister))
	r.NoError(err)
	userECDSASig, err := ethcrypto.Sign(userDigest.Bytes(), userECDSAKey)
	r.NoError(err)
	userECDSASig[64] += 27
	userCall, err := regABI.Pack("registerDualSignature", userEvmAddr, uint16(pqcrypto.AlgSLHDSASHA2192s), slhPub, true, deadline, userPQSig, userECDSASig)
	r.NoError(err)
	userRegSelp, err := action.Sign((&action.EnvelopeBuilder{}).
		SetChainID(testPQChainID).
		SetNonce(2).
		SetGasLimit(20_000_000).
		SetGasPrice(big.NewInt(2_000_000_000_000)).
		SetAction(action.NewExecution(pqRegIoAddr.String(), big.NewInt(0), userCall)).
		Build(), relayerPriv)
	r.NoError(err)

	r.NoError(proposer.ap.Add(proposer.blockCtxFor(2), fundSelp))
	r.NoError(proposer.ap.Add(proposer.blockCtxFor(2), nativeRegSelp))
	r.NoError(proposer.ap.Add(proposer.blockCtxFor(2), userRegSelp))
	blk2 := mintAndReplicate(2)
	r.GreaterOrEqual(len(blk2.Receipts), 3)
	r.EqualValues(iotextypes.ReceiptStatus_Success, blk2.Receipts[0].Status)
	r.EqualValues(iotextypes.ReceiptStatus_Success, blk2.Receipts[1].Status)
	r.EqualValues(iotextypes.ReceiptStatus_Success, blk2.Receipts[2].Status)

	// Height 3:
	//  (a) Real actpool MUST reject legacy ECDSA tx from PQ_ONLY userAddr immediately.
	legacySelp, err := action.Sign((&action.EnvelopeBuilder{}).
		SetChainID(testPQChainID).
		SetNonce(0).
		SetGasLimit(100_000).
		SetGasPrice(big.NewInt(2_000_000_000_000)).
		SetAction(action.NewTransfer(big.NewInt(1), recipientAddr.String(), nil)).
		Build(), userPriv)
	r.NoError(err)
	r.ErrorIs(proposer.ap.Add(proposer.blockCtxFor(3), legacySelp), action.ErrPQOnlyLegacyRejected)

	//  (b) Raw 0x05 SLH-DSA-SHA2-192s tx passes real actpool -> Mint -> wire gossip ->
	//      independent peerValidator (ap2.Validate + sf2.PutBlock) and credits exact balance!
	beforeRecip, err := accountutil.AccountState(peer.baseCtx, peer.sf, recipientAddr)
	r.NoError(err)
	beforeBal := new(big.Int).Set(beforeRecip.Balance)

	sendAmt := big.NewInt(555_000)
	pqTx := &action.PQTx{
		ChainID:       uint64(testPQEVMChainID),
		Nonce:         0,
		GasTipCap:     big.NewInt(1),
		GasFeeCap:     big.NewInt(2_000_000_000_000),
		GasLimit:      100_000,
		To:            &recipientEvmAddr,
		Value:         sendAmt,
		PQAlgorithmID: pqcrypto.AlgSLHDSASHA2192s,
		PQPublicKey:   nativePub,
	}
	r.NoError(pqTx.SignPQ(nativePriv, nil))
	wireSelp := wireDeserializePQTx(t, pqTx)
	r.Nil(wireSelp.SenderAddress())

	r.NoError(proposer.ap.Add(proposer.blockCtxFor(3), wireSelp))
	r.Equal(nativeIoAddr.String(), wireSelp.SenderAddress().String())

	pqHash, err := wireSelp.Hash()
	r.NoError(err)
	blk3 := mintAndReplicate(3)
	r.GreaterOrEqual(len(blk3.Receipts), 1)
	r.Equal(pqHash, blk3.Receipts[0].ActionHash)
	r.EqualValues(iotextypes.ReceiptStatus_Success, blk3.Receipts[0].Status)

	// Verify both proposer and independent peer converged on identical recipient balance!
	for _, n := range []*pqTestNode{proposer, peer} {
		afterRecip, err := accountutil.AccountState(n.baseCtx, n.sf, recipientAddr)
		r.NoError(err)
		r.Equal(0, new(big.Int).Sub(afterRecip.Balance, beforeBal).Cmp(sendAmt))
	}

	// Verify permanent historical sender resolution via ResolvePQHistoricalSenderWithSM on peer!
	ws, err := peer.sf.WorkingSet(peer.blockCtxFor(4))
	r.NoError(err)
	defer ws.Close()
	resolvedOwner, err := evm.ResolvePQHistoricalSenderWithSM(peer.blockCtxFor(4), ws, pqTx)
	r.NoError(err)
	r.Equal(nativeEvmAddr, resolvedOwner)
}

// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package factory

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/iotexproject/go-pkgs/hash"
	"github.com/iotexproject/iotex-address/address"
	"github.com/iotexproject/iotex-proto/golang/iotextypes"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/iotexproject/iotex-core/v2/action"
	"github.com/iotexproject/iotex-core/v2/action/protocol"
	"github.com/iotexproject/iotex-core/v2/action/protocol/account"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution"
	"github.com/iotexproject/iotex-core/v2/action/protocol/execution/evm"
	"github.com/iotexproject/iotex-core/v2/action/protocol/rewarding"
	"github.com/iotexproject/iotex-core/v2/blockchain/genesis"
	"github.com/iotexproject/iotex-core/v2/db"
	"github.com/iotexproject/iotex-core/v2/pkg/bunkernet"
	"github.com/iotexproject/iotex-core/v2/pkg/rv64im"
	"github.com/iotexproject/iotex-core/v2/pkg/unit"
	"github.com/iotexproject/iotex-core/v2/test/identityset"
	"github.com/iotexproject/iotex-core/v2/test/mock/mock_actpool"
	"github.com/iotexproject/iotex-core/v2/testutil"
)

func signedBunkerNetContainer(
	t *testing.T,
	chainID uint32,
	evmNetworkID uint32,
	nonce uint64,
	to common.Address,
	data []byte,
	gas uint64,
) *action.SealedEnvelope {
	t.Helper()
	r := require.New(t)
	key := identityset.PrivateKey(28)
	tx := types.NewTx(&types.LegacyTx{
		Nonce:    nonce,
		GasPrice: big.NewInt(unit.Qev),
		Gas:      gas,
		To:       &to,
		Value:    big.NewInt(0),
		Data:     data,
	})
	signed, err := types.SignTx(tx, types.NewEIP155Signer(big.NewInt(int64(evmNetworkID))), key.EcdsaPrivateKey().(*ecdsa.PrivateKey))
	r.NoError(err)

	_, sig, pubkey, err := action.ExtractTypeSigPubkey(signed)
	r.NoError(err)
	raw, err := signed.MarshalBinary()
	r.NoError(err)
	core, err := action.EthRawToContainer(chainID, hex.EncodeToString(raw))
	r.NoError(err)
	selp, err := (&action.Deserializer{}).SetEvmNetworkID(evmNetworkID).ActionToSealedEnvelope(&iotextypes.Action{
		Core:         core,
		SenderPubKey: pubkey.Bytes(),
		Signature:    sig,
		Encoding:     iotextypes.Encoding_TX_CONTAINER,
	})
	r.NoError(err)
	return selp
}

// TestTxContainerUnfoldBunkerNetPrecompiles verifies pre-fork vs post-fork
// routing of raw EVM transactions addressed to BunkerNet precompiles.
func TestTxContainerUnfoldBunkerNetPrecompiles(t *testing.T) {
	r := require.New(t)
	testStateDBPath, err := testutil.PathOfTempFile(_stateDBPath)
	r.NoError(err)
	defer testutil.CleanupPath(testStateDBPath)

	const forkHeight = uint64(2)
	a := identityset.Address(28)
	cfg := DefaultConfig
	cfg.Chain.ID = genesis.BunkerNetNativeChainID
	cfg.Chain.EVMNetworkID = genesis.BunkerNetEVMChainID
	cfg.Genesis = genesis.TestDefault()
	cfg.Genesis.BlockGasLimit = 50_000_000
	cfg.Genesis.TsunamiBlockGasLimit = 50_000_000
	cfg.Genesis.WakeBlockGasLimit = 50_000_000
	cfg.Genesis.ActionGasLimit = 25_000_000
	cfg.Genesis.VanuatuBlockHeight = 1
	cfg.Genesis.YapBlockHeight = 1
	testutil.NormalizeGenesisHeights(&cfg.Genesis.Blockchain)
	cfg.Genesis.ToBeEnabledBlockHeight = forkHeight
	cfg.Genesis.BunkerNetBlockHeight = forkHeight
	cfg.Genesis.InitBalanceMap[a.String()] = unit.ConvertIotxToRau(10_000_000).String()
	cfg.Chain.TrieDBPath = testStateDBPath

	getBlockHash := func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil }
	getBlockTime := func(uint64) (time.Time, error) { return time.Unix(cfg.Genesis.Timestamp, 0), nil }

	registry := protocol.NewRegistry()
	r.NoError(account.NewProtocol(rewarding.DepositGas).Register(registry))
	r.NoError(execution.NewProtocol(getBlockHash, rewarding.DepositGas, getBlockTime, nil).Register(registry))
	r.NoError(rewarding.NewProtocol(cfg.Genesis.Rewarding).Register(registry))

	db2, err := db.CreateKVStoreWithCache(db.DefaultConfig, cfg.Chain.TrieDBPath, cfg.Chain.StateDBCacheSize)
	r.NoError(err)
	sdb, err := NewStateDB(cfg, db2, SkipBlockValidationStateDBOption(), RegistryStateDBOption(registry))
	r.NoError(err)

	ctx := protocol.WithBlockCtx(
		genesis.WithGenesisContext(context.Background(), cfg.Genesis),
		protocol.BlockCtx{},
	)
	ctx = protocol.WithFeatureWithHeightCtx(ctx)
	r.NoError(sdb.Start(ctx))
	defer func() {
		r.NoError(sdb.Stop(context.Background()))
	}()

	canaryCode, err := os.ReadFile(filepath.Join("..", "..", "pkg", "rv64im", "testdata", "canary_hash.bin"))
	r.NoError(err)
	calldata, err := bunkernet.PackRegistryCall(
		"registerArenaScheme",
		uint8(bunkernet.Hash),
		canaryCode,
		uint32(0),
		uint32(0),
		uint32(0),
		uint64(rv64im.MaxVerifyGasMainnet),
		"sha256:canary-test",
	)
	r.NoError(err)

	mintHeight := func(height, nonce uint64) (*action.SealedEnvelope, *action.Receipt) {
		selp := signedBunkerNetContainer(t, cfg.Chain.ID, cfg.Chain.EVMNetworkID, nonce, bunkernet.AddrCipherRegistry, calldata, 5_000_000)
		mintCtx := protocol.WithBlockCtx(ctx, protocol.BlockCtx{
			BlockHeight:    height,
			BlockTimeStamp: time.Unix(cfg.Genesis.Timestamp, 0).Add(time.Duration(height) * time.Second),
			Producer:       identityset.Address(27),
			GasLimit:       50_000_000,
			BaseFee:        big.NewInt(0),
		})
		mintCtx = protocol.WithFeatureCtx(protocol.WithBlockchainCtx(mintCtx, protocol.BlockchainCtx{
			ChainID:      cfg.Chain.ID,
			EvmNetworkID: cfg.Chain.EVMNetworkID,
			GetBlockHash: getBlockHash,
			GetBlockTime: getBlockTime,
			Tip: protocol.TipInfo{
				Height: height - 1,
			},
		}))
		mockActPool := mock_actpool.NewMockActPool(gomock.NewController(t))
		mockActPool.EXPECT().BundlePool().Return(nil).AnyTimes()
		mockActPool.EXPECT().PendingActionMap().Return(map[string][]*action.SealedEnvelope{
			a.String(): {selp},
		}).Times(1)

		blk, err := sdb.Mint(mintCtx, mockActPool, identityset.PrivateKey(27))
		r.NoError(err)
		r.GreaterOrEqual(len(blk.Actions), 1)
		r.Equal(len(blk.Actions), len(blk.Receipts))
		r.NoError(sdb.PutBlock(mintCtx, blk))
		return blk.Actions[0], blk.Receipts[0]
	}

	// Pre-fork (height = forkHeight - 1): AddrCipherRegistry has no contract code and
	// EnableBunkerNet is false, so checkContract returns false and Unfold builds Transfer.
	preAct, preRcpt := mintHeight(forkHeight-1, 0)
	_, isTransfer := preAct.Action().(*action.Transfer)
	r.True(isTransfer, "pre-fork tx to precompile address must unfold as Transfer")
	r.Empty(preRcpt.Logs(), "pre-fork Transfer must emit no EVM SchemeRegistered logs")

	// Post-fork (height = forkHeight): EnableBunkerNet is true, so checkContract returns true
	// and Unfold builds Execution, invoking 0x670001 and emitting SchemeRegistered.
	postAct, postRcpt := mintHeight(forkHeight, 1)
	_, isExecution := postAct.Action().(*action.Execution)
	r.True(isExecution, "post-fork tx to BunkerNet precompile must unfold as Execution")
	r.Equal(uint64(iotextypes.ReceiptStatus_Success), postRcpt.Status)

	regTopic := ethcrypto.Keccak256Hash([]byte("SchemeRegistered(uint16,uint8,uint8,bytes32,address)"))
	var foundSchemeRegistered bool
	for _, lg := range postRcpt.Logs() {
		addr, addrErr := address.FromString(lg.Address)
		r.NoError(addrErr)
		if common.BytesToAddress(addr.Bytes()) == bunkernet.AddrCipherRegistry &&
			len(lg.Topics) > 0 && common.Hash(lg.Topics[0]) == regTopic {
			foundSchemeRegistered = true
		}
	}
	r.True(foundSchemeRegistered, "post-fork 0x670001 execution must emit SchemeRegistered log")

	// Pre-compile helper coverage: all 4 precompiles match, non-precompiles do not.
	r.True(bunkernet.IsPrecompileAddress(bunkernet.AddrCipherRegistry))
	r.True(bunkernet.IsPrecompileAddress(bunkernet.AddrBountyVault))
	r.True(bunkernet.IsPrecompileAddress(bunkernet.AddrSandbox))
	r.True(bunkernet.IsPrecompileAddress(bunkernet.AddrPQVerifier))
	r.False(bunkernet.IsPrecompileAddress(bunkernet.AddrBurnSink))
	r.False(bunkernet.IsPrecompileAddress(common.HexToAddress("0x1234")))

	// Finding #10: direct TX_CONTAINER tx to sunset precompile 0x0a / 0x06 / 0x0b unfolds as Execution post-fork.
	for _, sunsetAddr := range []common.Address{
		common.BytesToAddress([]byte{0x0a}),
		common.BytesToAddress([]byte{0x06}),
		common.BytesToAddress([]byte{0x0b}),
	} {
		preF := genesis.TestDefault()
		preF.VanuatuBlockHeight = 1
		preF.YapBlockHeight = 1
		testutil.NormalizeGenesisHeights(&preF.Blockchain)
		preF.ToBeEnabledBlockHeight = 10
		preF.PairingSunsetBlockHeight = 10
		preF.BunkerNetBlockHeight = 10
		r.False(evm.IsExecutionTarget(preF, 9, sunsetAddr))
		r.True(evm.IsExecutionTarget(preF, 10, sunsetAddr))
	}

	// Unfold a real sunset TX_CONTAINER transaction to 0x06 post-BunkerNet -> Execution failing with ErrUnknown.
	bn254Selp := signedBunkerNetContainer(t, cfg.Chain.ID, cfg.Chain.EVMNetworkID, 2, common.BytesToAddress([]byte{0x06}), make([]byte, 128), 500_000)
	mintCtx := protocol.WithBlockCtx(ctx, protocol.BlockCtx{
		BlockHeight:    forkHeight + 1,
		BlockTimeStamp: time.Unix(cfg.Genesis.Timestamp, 0).Add(time.Duration(forkHeight+1) * time.Second),
		Producer:       identityset.Address(27),
		GasLimit:       50_000_000,
		BaseFee:        big.NewInt(0),
	})
	mintCtx = protocol.WithFeatureCtx(protocol.WithBlockchainCtx(mintCtx, protocol.BlockchainCtx{
		ChainID:      cfg.Chain.ID,
		EvmNetworkID: cfg.Chain.EVMNetworkID,
		GetBlockHash: getBlockHash,
		GetBlockTime: getBlockTime,
		Tip:          protocol.TipInfo{Height: forkHeight},
	}))
	mockAP := mock_actpool.NewMockActPool(gomock.NewController(t))
	mockAP.EXPECT().BundlePool().Return(nil).AnyTimes()
	mockAP.EXPECT().PendingActionMap().Return(map[string][]*action.SealedEnvelope{
		a.String(): {bn254Selp},
	}).Times(1)
	blk, err := sdb.Mint(mintCtx, mockAP, identityset.PrivateKey(27))
	r.NoError(err)
	r.GreaterOrEqual(len(blk.Actions), 1)
	_, isExec := blk.Actions[0].Action().(*action.Execution)
	r.True(isExec, "post-fork tx to 0x06 must unfold as Execution, not Transfer")
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrUnknown), blk.Receipts[0].Status)
}

func TestWorkingSetSandboxBudgetBlockCapAndRollback(t *testing.T) {
	r := require.New(t)
	testStateDBPath, err := testutil.PathOfTempFile(_stateDBPath)
	r.NoError(err)
	defer testutil.CleanupPath(testStateDBPath)

	const forkHeight = uint64(2)
	cfg := DefaultConfig
	cfg.Chain.ID = genesis.BunkerNetNativeChainID
	cfg.Chain.EVMNetworkID = genesis.BunkerNetEVMChainID
	cfg.Genesis = genesis.TestDefault()
	cfg.Genesis.BlockGasLimit = 100_000_000
	cfg.Genesis.TsunamiBlockGasLimit = 100_000_000
	cfg.Genesis.WakeBlockGasLimit = 100_000_000
	cfg.Genesis.ActionGasLimit = 30_000_000
	cfg.Genesis.VanuatuBlockHeight = 1
	cfg.Genesis.YapBlockHeight = 1
	testutil.NormalizeGenesisHeights(&cfg.Genesis.Blockchain)
	cfg.Genesis.ToBeEnabledBlockHeight = forkHeight
	cfg.Genesis.BunkerNetBlockHeight = forkHeight
	cfg.Chain.TrieDBPath = testStateDBPath

	a := identityset.Address(28)
	cfg.Genesis.InitBalanceMap[a.String()] = unit.ConvertIotxToRau(10_000_000).String()

	getBlockHash := func(uint64) (hash.Hash256, error) { return hash.ZeroHash256, nil }
	getBlockTime := func(uint64) (time.Time, error) { return time.Unix(cfg.Genesis.Timestamp, 0), nil }
	registry := protocol.NewRegistry()
	r.NoError(account.NewProtocol(rewarding.DepositGas).Register(registry))
	r.NoError(execution.NewProtocol(getBlockHash, rewarding.DepositGas, getBlockTime, nil).Register(registry))
	r.NoError(rewarding.NewProtocol(cfg.Genesis.Rewarding).Register(registry))

	db2, err := db.CreateKVStoreWithCache(db.DefaultConfig, cfg.Chain.TrieDBPath, cfg.Chain.StateDBCacheSize)
	r.NoError(err)
	sdb, err := NewStateDB(cfg, db2, SkipBlockValidationStateDBOption(), RegistryStateDBOption(registry))
	r.NoError(err)

	ctx := protocol.WithFeatureWithHeightCtx(protocol.WithBlockCtx(
		genesis.WithGenesisContext(context.Background(), cfg.Genesis),
		protocol.BlockCtx{},
	))
	r.NoError(sdb.Start(ctx))
	defer func() { r.NoError(sdb.Stop(context.Background())) }()

	wsTyped, err := sdb.(workingSetCreator).newWorkingSet(ctx, forkHeight)
	r.NoError(err)
	defer wsTyped.Close()

	runCtx := protocol.WithBlockCtx(ctx, protocol.BlockCtx{
		BlockHeight:    forkHeight,
		BlockTimeStamp: time.Unix(cfg.Genesis.Timestamp, 0).Add(time.Duration(forkHeight) * time.Second),
		Producer:       identityset.Address(27),
		GasLimit:       50_000_000,
		BaseFee:        big.NewInt(0),
	})
	runCtx = protocol.WithRegistry(protocol.WithFeatureCtx(protocol.WithBlockchainCtx(runCtx, protocol.BlockchainCtx{
		ChainID:      cfg.Chain.ID,
		EvmNetworkID: cfg.Chain.EVMNetworkID,
		GetBlockHash: getBlockHash,
		GetBlockTime: getBlockTime,
		Tip:          protocol.TipInfo{Height: forkHeight - 1},
	})), registry)

	loopCode := []byte{0x6f, 0x00, 0x00, 0x00}
	sbIn, err := bunkernet.PackSandboxCall("execute", loopCode, make([]byte, 32), uint64(5_000_000))
	r.NoError(err)

	// Snapshot BEFORE lazy initialization of sandboxBudget (sandboxBudget == nil) records zero
	// budget usage. An intra-tx EVM OutOfGas/Revert calls ws.Revert via StateDBAdapter and MUST
	// keep sandbox host CPU debited against the block budget, whereas dropping the action/bundle
	// during mint (revertDuringMint) restores the pre-init zero budget cleanly.
	preInitSnap := wsTyped.Snapshot()
	preInitSelp := signedBunkerNetContainer(t, cfg.Chain.ID, cfg.Chain.EVMNetworkID, 0, bunkernet.AddrSandbox, sbIn, 1_000_000)
	container0, ok := preInitSelp.Envelope.(action.TxContainer)
	r.True(ok)
	r.NoError(container0.Unfold(preInitSelp, runCtx, wsTyped.checkContract))
	actCtx0, err := withActionCtx(runCtx, preInitSelp)
	r.NoError(err)
	rcpt0, err := wsTyped.runAction(actCtx0, preInitSelp, false)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrOutOfGas), rcpt0.Status, "revert=%s", rcpt0.ExecutionRevertMsg())
	r.NotNil(wsTyped.sandboxBudget)
	usedAfterOOG := wsTyped.sandboxBudget.Used()
	r.Greater(usedAfterOOG, uint64(0), "intra-tx OOG/revert must NOT refund block sandbox budget")
	intraSnap := wsTyped.Snapshot()
	r.True(wsTyped.sandboxBudget.TryReserve(1234))
	r.NoError(wsTyped.Revert(intraSnap))
	r.Equal(usedAfterOOG+1234, wsTyped.sandboxBudget.Used(), "ws.Revert must preserve intra-tx sandbox budget charges")
	r.NoError(wsTyped.revertDuringMint(preInitSnap))
	r.Zero(wsTyped.sandboxBudget.Used(), "mint-level bundle/action rollback must restore pre-init sandbox budget")

	// Verify revertDuringMint restores populated SandboxBudget cleanly across rolled-back mint attempts.
	wsTyped.sandboxBudget = bunkernet.NewSandboxBudget(rv64im.MaxSandboxGasPerBlockBunkerNet)
	r.True(wsTyped.sandboxBudget.TryReserve(10_000_000))
	snap := wsTyped.Snapshot()
	r.True(wsTyped.sandboxBudget.TryReserve(15_000_000))
	r.Equal(uint64(25_000_000), wsTyped.sandboxBudget.Used())
	r.NoError(wsTyped.revertDuringMint(snap))
	r.Equal(uint64(10_000_000), wsTyped.sandboxBudget.Used())

	// Exhaust block budget to trigger ErrOutOfBudget on next sandbox invocation in the same workingSet.
	wsTyped.sandboxBudget.Restore(rv64im.MaxSandboxGasPerBlockBunkerNet)
	selp := signedBunkerNetContainer(t, cfg.Chain.ID, cfg.Chain.EVMNetworkID, 0, bunkernet.AddrSandbox, sbIn, 1_000_000)
	container, ok := selp.Envelope.(action.TxContainer)
	r.True(ok)
	r.NoError(container.Unfold(selp, runCtx, wsTyped.checkContract))
	actCtx, err := withActionCtx(runCtx, selp)
	r.NoError(err)
	rcpt, err := wsTyped.runAction(actCtx, selp, true)
	r.NoError(err)
	r.Equal(uint64(iotextypes.ReceiptStatus_ErrExecutionReverted), rcpt.Status)
	r.Contains(rcpt.ExecutionRevertMsg(), "budget exceeded")

	// WorkingSetAtTransaction must replay preceding sandbox actions and expose accumulated SandboxBudget.
	traceCtx := protocol.WithBlockCtx(runCtx, protocol.BlockCtx{
		BlockHeight:    forkHeight,
		BlockTimeStamp: time.Unix(cfg.Genesis.Timestamp, 0).Add(time.Duration(forkHeight) * time.Second),
		Producer:       identityset.Address(27),
		GasLimit:       50_000_000,
		BaseFee:        big.NewInt(0),
		Simulate:       true,
	})
	tracePre := signedBunkerNetContainer(t, cfg.Chain.ID, cfg.Chain.EVMNetworkID, 0, bunkernet.AddrSandbox, sbIn, 1_000_000)
	cTrace, ok := tracePre.Envelope.(action.TxContainer)
	r.True(ok)
	r.NoError(cTrace.Unfold(tracePre, traceCtx, wsTyped.checkContract))
	wsTrace, err := sdb.WorkingSetAtTransaction(traceCtx, forkHeight, tracePre)
	r.NoError(err)
	defer wsTrace.Close()
	provider, ok := wsTrace.(interface {
		SandboxBudget() *bunkernet.SandboxBudget
	})
	r.True(ok)
	r.NotNil(provider.SandboxBudget())
	r.Equal(usedAfterOOG, provider.SandboxBudget().Used())
}
